/*
Copyright 2026 The K8squad Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

// Package runtimes is the runtime-adapter seam of the KSquad shim (arch §7.5,
// stories 5.5 + 5.8). A Runtime declares one coding-agent flavor's honest
// capability set (fed onto the Agent Card, story 5.2), its credential shape
// (story 5.4), and how a Run is turned into a native CLI invocation — while
// the generic shim engine (pkg/shim) owns the A2A task lifecycle, SSE
// sequencing and conformance semantics. Adding a runtime is therefore a new
// file in this package plus a Register call: zero core change (FR-D3).
//
// The v1 shim set registered here is OpenClaw + Hermes (story 5.5) and
// opencode (story 5.8). Claude Code remains Phase 2 (epics §5, note on 5.5).
package runtimes

import (
	"fmt"
	"path/filepath"
	"sort"
	"sync"

	apiv1alpha1 "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/a2a"
	"github.com/K8squad/K8squad/pkg/capability"
)

// CredentialShape is the runtime-native form a generic per-user Secret is
// mapped into (story 5.4, arch §7.3). The shim knows only the shape and the
// destination env var — never persisting or logging the raw secret.
type CredentialShape string

const (
	// ShapeAPIKey maps the credential into an API-key env var (the default
	// for OpenAI-compatible / BYO-endpoint runtimes, story 5.7).
	ShapeAPIKey CredentialShape = "api-key"
	// ShapeOAuthToken maps the credential into an OAuth-token env var (the
	// Claude-family subscription flow, story 7.2 — Phase 2 for the shim set).
	// #nosec G101 -- this is a credential-shape label, not a hardcoded secret.
	ShapeOAuthToken CredentialShape = "oauth-token"
)

// LaunchContext is the resolved, per-Run input a Runtime turns into an
// ExecSpec. Credential is the raw secret value the reconciler env-injected
// (arch §7.3); an adapter maps it into ExecSpec.Env and MUST NOT log it.
type LaunchContext struct {
	// Envelope is the transported context envelope (spec §8.5): system
	// context + concrete work instruction. Passed to the CLI via env, never
	// argv, so it cannot leak through the process table.
	Envelope a2a.Envelope
	// ModelRoute is the resolved model-provider seam (story 5.7). When
	// Endpoint is set the runtime rides the OpenAI-compatible wire to a BYO
	// endpoint; otherwise it uses Model against the runtime's fixed vendor.
	ModelRoute a2a.ModelRoute
	// Model is the resolved model id when no BYO endpoint is set
	// (Agent.spec.model). ModelRoute.Model takes precedence when present.
	Model string
	// Credential is the raw per-user secret value (arch §7.3). Empty when the
	// Agent Card advertised no credential requirement. NEVER logged.
	Credential string
	// WorkDir is the sandbox working directory the CLI runs in.
	WorkDir string
	// MCPEndpoints is the Run's resolved MCP IR (Epic C, ADR-044 step 6:
	// projected into the sandbox as K8SQUAD_MCP_CONFIG, parsed once at shim
	// startup). Each adapter renders its native config from it via the
	// pkg/capability renderers — one IR, four renderers. Empty when the Run
	// demanded no MCP servers.
	MCPEndpoints []capability.Endpoint
}

// WorkDirFile is a file the runner materializes in ExecSpec.WorkDir before
// launching the CLI — the delivery mechanism for rendered native MCP
// configs (files, because the runtimes read config from their workdir). Name
// is a plain file name ("config.toml", ".mcp.json") or a relative subpath
// (".config/goose/config.yaml" — runtimes whose CLI nests its config under
// an XDG root derived from the workdir, goose ISI-6200); parent directories
// are created as needed and traversal is rejected fail-closed.
type WorkDirFile struct {
	Name    string
	Content []byte
}

// Warmup is a bounded pre-launch model-provider warm-up (ISI-5085). A
// coding-agent CLI emits no stdout until the provider streams, so on a
// cold/reloading BYO endpoint — the shared LAN Ollama unloads an idle model
// after its keep-alive — the model-load latency can exceed the runner's
// first-output watchdog window and the run dies loudly. The runner performs
// this warm request BEFORE launching the CLI, while the watchdog is not yet
// armed, so the model is resident when the run's own first request arrives.
// Token is secret material and MUST NOT be logged.
type Warmup struct {
	// Endpoint is the OpenAI-compatible base URL the CLI targets
	// (e.g. http://10.0.0.185:11434/v1).
	Endpoint string
	// Model is the resolved model id to load.
	Model string
	// Token is the bearer credential; empty uses the conventional "ollama"
	// placeholder for an unauthenticated lane.
	Token string
}

// ExecSpec is the native process a shim launches for one Run. Env carries the
// mapped credential and model route; the engine passes it to os/exec verbatim.
type ExecSpec struct {
	Path string
	Args []string
	Env  []string
	// Warmup, when non-nil, is a bounded model-provider warm-up the runner
	// performs BEFORE launching the CLI, so a cold/reloading BYO endpoint does
	// not spend the startup watchdog window on model-load latency (ISI-5085).
	// nil = no warm-up.
	Warmup *Warmup
	// Stdin, when non-empty, is fed to the process's stdin and the stream is
	// then closed (ISI-4188 gap 5): this is how the prompt reaches CLIs that
	// read their message from stdin (opencode `run`), keeping it out of argv
	// and the process table (NFR-SEC1 — same invariant as the codex wrapper).
	Stdin string
	// Parse, when set, maps one stdout line onto zero or more Progress events
	// (ISI-4188 gap 7): runtimes whose stdout is a structured event stream
	// (opencode `--format=json`) decode it here so tool/skill activity reaches
	// the A2A wire and the Epic D telemetry spine as typed events instead of
	// opaque message text. Nil keeps the default line→message mapping.
	// The func MUST be pure: no I/O, no logging, no shared state.
	Parse func(line string) []Progress
	// WorkDir is the sandbox working directory the CLI runs in (from
	// LaunchContext.WorkDir); empty means the process's current directory.
	WorkDir string
	// WorkDirFiles are written into WorkDir before launch (rendered native
	// MCP configs — credentials referenced as env names, never literal).
	WorkDirFiles []WorkDirFile
	// SettleLine is the optional runtime-advertised terminal-output
	// detector (ISI-4224): it reports whether one stdout line is the
	// runtime's "the session's work is done" event (e.g. opencode's
	// step_finish JSON). When set, the OS runner no longer treats process
	// exit / stdout EOF as the ONLY completion signal: once a terminal line
	// was seen and the stream then stays quiet for the runner's settle
	// window (a continuing session would emit further lines first), the
	// runner force-terminates the process and settles the task completed.
	// This exists because a pinned CLI can leave non-daemon handles
	// (inotify watchers, remote fetch retries) holding its event loop open
	// after the work finished, so stdout never EOFs and the Run never
	// settles (ISI-4224: sandbox dispatch stuck in Claiming for ~1h until
	// the sweeper fired). nil = legacy behavior: completion is process
	// exit only. The func must be pure — it is called from the runner's
	// scanner goroutine.
	SettleLine func(line string) bool
	// Finalize, when set, is called once by the runner's scan goroutine
	// immediately after stdout EOF — after all Parse calls, before the
	// scanned channel closes. It may return additional Progress events
	// that are emitted in order before the channel closes. The canonical
	// use-case is emitting a MessageKindDeliverable that accumulates across
	// all scanned lines (ISI-7755): the runtime tracks the final assistant
	// text via Parse and flushes it as the deliverable here, so the event
	// is in-band and guaranteed to precede the engine's terminal backstop.
	// nil = no post-EOF flush.
	Finalize func() []Progress
}

// Progress is one runtime-stream progress event handed from the runner to the
// engine (spec §4): the engine owns the seq, timestamp and task id. Exactly
// one field is set per Progress, selected by Kind. It lives in this package
// (not pkg/shim) so an adapter's ExecSpec.Parse can produce typed events
// without an import cycle; pkg/shim re-exports it as a type alias.
type Progress struct {
	Kind        a2a.EventType
	Message     *a2a.MessagePayload
	Tool        *a2a.ToolPayload
	SkillLoad   *a2a.SkillLoadPayload
	Usage       *a2a.UsagePayload
	Artifact    *a2a.ArtifactRef
	Auth        *a2a.AuthRequiredPayload
	RateLimited *a2a.RateLimitedPayload
	// ToolArgs is the INTERNAL raw-arguments seam for a Kind==EventTool
	// progress (Epic D, plan §2.4): the runtime adapter hands the raw tool
	// call arguments here, and the engine's funnel hashes them onto
	// Tool.ArgsSHA256 before the event is funneled any further — raw args
	// never reach the wire payload, the SSE log, or the telemetry mapper.
	// +optional
	ToolArgs string
}

// Runtime is the adapter contract every conformant coding-agent flavor
// implements (arch §7.5). It is declarative + pure: no I/O, no logging — the
// engine owns process execution, so an adapter is trivially unit-testable and
// its capability claims can be asserted by the conformance suite (story 5.6).
type Runtime interface {
	// Type is the conformant runtime flavor (api/v1alpha1 RuntimeType*).
	Type() string
	// CLIVersion is the pinned coding-agent CLI revision the adapter targets
	// (ADR-017 reproducibility). Advertised on the Agent Card.
	CLIVersion() string
	// Capabilities is the honest, first-class capability set (story 5.2, F15):
	// a gap is advertised, never discovered as a mid-Run failure.
	Capabilities() a2a.Capabilities
	// DefaultModel is the runtime's default model + its context-window budget
	// authority (spec §6.2); Agent.spec.model overrides the id, not the window.
	DefaultModel() a2a.ModelInfo
	// CredentialShape is the native form the generic Secret maps to (5.4).
	CredentialShape() CredentialShape
	// Command builds the native ExecSpec for a Run, mapping the credential and
	// model route into ExecSpec.Env. It MUST NOT log the credential (NFR-SEC3).
	Command(lc LaunchContext) (ExecSpec, error)
}

var (
	regMu    sync.RWMutex
	registry = map[string]Runtime{}
)

// runtimeAliases maps type names that legitimately reach Get but are not
// registry keys onto their registered shim types (ISI-8457). The
// ksquad-shim-* images bake the Dockerfile.shim RUNTIME build-arg (the
// cli-<runtime> stage name - "claude" on ksquad-shim-claude) into ENV
// RUNTIME, while the registry keys the conformant AgentRuntime.spec.type
// ("claude-code"). A sandbox pod the operator does not stamp
// KSQUAD_RUNTIME_TYPE onto (the dynamically created claude-lane pod)
// falls back to ENV RUNTIME and asks Get for "claude"; dispatch must
// resolve rather than 500. The alias set stays a closed, reviewed map:
// anything unmapped still fails closed below.
var runtimeAliases = map[string]string{
	"claude": apiv1alpha1.RuntimeTypeClaudeCode,
}

// canonicalType resolves an alias onto its registered type; unknown names
// pass through unchanged so Get's fail-closed error still names exactly
// what the caller asked for.
func canonicalType(runtimeType string) string {
	if canonical, ok := runtimeAliases[runtimeType]; ok {
		return canonical
	}
	return runtimeType
}

// Register adds rt to the process-wide registry keyed on rt.Type(). It panics
// on a duplicate or empty type — both are programmer errors caught at init.
func Register(rt Runtime) {
	regMu.Lock()
	defer regMu.Unlock()
	t := rt.Type()
	if t == "" {
		panic("runtimes: Register called with empty runtime type")
	}
	if _, dup := registry[t]; dup {
		panic(fmt.Sprintf("runtimes: duplicate runtime registration for %q", t))
	}
	registry[t] = rt
}

// Get returns the registered runtime for the given type, or an error naming
// the type if none is registered (fail-closed: the shim refuses to serve an
// unknown flavor rather than defaulting silently).
func Get(runtimeType string) (Runtime, error) {
	regMu.RLock()
	defer regMu.RUnlock()
	rt, ok := registry[canonicalType(runtimeType)]
	if !ok {
		return nil, fmt.Errorf("runtimes: no shim registered for runtime type %q", runtimeType)
	}
	return rt, nil
}

// Registered returns the sorted set of registered runtime types. Used by the
// conformance suite and cmd/shim to enumerate the v1 shim set.
func Registered() []string {
	regMu.RLock()
	defer regMu.RUnlock()
	out := make([]string, 0, len(registry))
	for t := range registry {
		out = append(out, t)
	}
	sort.Strings(out)
	return out
}

// resolveModel returns the model id a Run should drive, preferring a BYO
// endpoint's model (story 5.7) over the Agent's fixed model, over the
// runtime's default.
func resolveModel(rt Runtime, lc LaunchContext) string {
	switch {
	case lc.ModelRoute.Model != "":
		return lc.ModelRoute.Model
	case lc.Model != "":
		return lc.Model
	default:
		return rt.DefaultModel().ID
	}
}

const (
	// envSystemContext is the inline system-context env var the pre-ISI-5329
	// shim set. Readers still honor it as a fallback, but the shim NO LONGER
	// sets it for env-channel runtimes: a context at the token budget (200K
	// tokens ≈ hundreds of KiB) overruns the kernel's per-env-string ceiling
	// (MAX_ARG_STRLEN, 128 KiB) and makes exec fail with E2BIG ("argument list
	// too long") — the ISI-5328 crash.
	envSystemContext = "KSQUAD_SYSTEM_CONTEXT"
	// envSystemContextFile carries the PATH to the spilled system context
	// (ISI-5329). Only the short path travels in the environment; the context
	// itself rides a sandbox file, lifting the per-string byte ceiling.
	envSystemContextFile = "KSQUAD_SYSTEM_CONTEXT_FILE"
	// envInput is the concrete work-instruction half. It is bounded (the Run's
	// task text, not the assembled context) so it stays inline in the env.
	envInput = "KSQUAD_INPUT"
)

// envelopeFileName is the sandbox workdir file the system-context half of the
// envelope spills to for env-channel runtimes (ISI-5329).
const envelopeFileName = "ksquad-system-context.txt"

// envelopeFileEnv delivers the context envelope to an env-channel runtime
// (codex/hermes/openclaw) WITHOUT placing the large system context in an env
// string. The system-context half spills to a workdir file; only its path rides
// KSQUAD_SYSTEM_CONTEXT_FILE, and the bounded work instruction stays inline in
// KSQUAD_INPUT. Passing via env (not argv) still keeps the prompt out of the
// process table. The returned WorkDirFile is appended to ExecSpec.WorkDirFiles
// so the runner materializes it before launch; readers prefer the file and fall
// back to the inline KSQUAD_SYSTEM_CONTEXT (older reader / tests). opencode does
// NOT use this — its whole prompt rides stdin (see openCode.Command).
func envelopeFileEnv(lc LaunchContext) ([]string, WorkDirFile) {
	env := []string{
		envSystemContextFile + "=" + filepath.Join(lc.WorkDir, envelopeFileName),
		envInput + "=" + lc.Envelope.Input,
	}
	return env, WorkDirFile{Name: envelopeFileName, Content: []byte(lc.Envelope.SystemContext)}
}

// EnvelopePrompt reassembles the single prompt a stdin-reading CLI consumes
// out of the two envelope halves (ISI-4188 gap 5): the system context precedes
// the concrete instruction, separated by a blank line; either half may be
// empty. Mirrors the codex wrapper's buildEnvelope (cmd/ksquad-codex-exec) so
// every runtime delivers the identical prompt text.
func EnvelopePrompt(lc LaunchContext) string {
	switch {
	case lc.Envelope.SystemContext == "":
		return lc.Envelope.Input
	case lc.Envelope.Input == "":
		return lc.Envelope.SystemContext
	default:
		return lc.Envelope.SystemContext + "\n\n" + lc.Envelope.Input
	}
}

// modelRouteEnv maps a resolved BYO model endpoint (story 5.7) onto the
// OpenAI-compatible env the v1 runtimes honor. Empty when no endpoint is set
// (the runtime then uses its own vendor wire + native key). The Ollama lane
// (story 5.6) supplies an empty token, which becomes the conventional
// "ollama" placeholder key so the OpenAI client library still authenticates.
func modelRouteEnv(mr a2a.ModelRoute) []string {
	if mr.Endpoint == "" {
		return nil
	}
	key := mr.Token
	if key == "" {
		key = "ollama"
	}
	return []string{
		"OPENAI_BASE_URL=" + mr.Endpoint,
		"OPENAI_API_KEY=" + key,
	}
}

// mcpWorkDirFile renders the endpoints with the given per-runtime renderer
// into one workdir config file (Epic C, ADR-044 step 6: the native config
// renders at start from the projected IR — credentials already ride as env
// NAMES inside the rendered documents, resolved by the CLI process env).
// Returns nil when the Run demanded no MCP servers.
func mcpWorkDirFile(name string, render func([]capability.Endpoint) ([]byte, error), endpoints []capability.Endpoint) (*WorkDirFile, error) {
	if len(endpoints) == 0 {
		return nil, nil
	}
	content, err := render(endpoints)
	if err != nil {
		return nil, fmt.Errorf("render mcp config %s: %w", name, err)
	}
	return &WorkDirFile{Name: name, Content: content}, nil
}

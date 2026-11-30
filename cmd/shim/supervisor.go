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

// supervisor.go — the in-pod supervisor mode (ADR-0007 D1/D2, M1.2): when the
// sandbox pod's entrypoint runs `shim supervisor`, this process is the pod's
// PID 1 serving the kube contract the warm-pool Boot spec already probes:
//
//	GET /health      liveness — the supervisor process is serving.
//	GET /ready       readiness — the supervisor is up (warm pods go Ready
//	                WITHOUT a bound Run; readiness is not gated on the
//	                credential so unbound pool stock stays claimable).
//	GET /handshake   the Bind→pod handshake (D2): 200 once the run-scoped
//	                task-io credential files have landed under
//	                taskio.CoordMountPath and been parsed — the operator-side
//	                proof that the Secret the Bind-path writer dropped actually
//	                reached the pod. 503 (with detail) before.
//	POST /task       the D1 task envelope endpoint: accepts one A2A Task as
//	                JSON, drives it through the runtime, streams the JSONL
//	                run-event sequence back over the response body — the same
//	                wire contract `shim run` speaks on stdio, so a future
//	                PodProxyTransport bridges to it unchanged.
//
// The credential wait is a poll loop (1s tick), not a fsnotify: the projected
// Secret volume materializes on the kubelet's sync cadence, and ADR-0007
// explicitly accepts that latency ("the supervisor waits on the file rather
// than racing it"). The telemetry spine (OTLP exporter + providers) comes up at
// process start (ISI-5142), so the ksquad-supervisor service entity and early
// spans export before any Run binds; once the credential files land, the
// supervisor Extracts the W3C carrier they carry and runs the task on it, so
// every span the supervisor/runtime emits joins the Run's distributed trace —
// the M1.2 telemetry leg.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/K8squad/K8squad/pkg/a2a"
	"github.com/K8squad/K8squad/pkg/shim"
	"github.com/K8squad/K8squad/pkg/shim/runtimes"
	"github.com/K8squad/K8squad/pkg/taskio"
	"github.com/K8squad/K8squad/pkg/telemetry"
	"github.com/K8squad/K8squad/pkg/telemetry/taskspan"
	"github.com/K8squad/K8squad/pkg/telemetry/toolusage"
)

// supervisorAddr is the listen address. The kube Boot spec probes :8080, which
// is also the ADR-0007 contract; the env override exists for tests and
// non-kube dev runs.
const supervisorAddr = ":8080"

// supervisorCoordMountPath is the credential mount the wait loop polls — a var
// so tests can point it at a temp dir (the const it defaults to is the
// contract).
var supervisorCoordMountPath = taskio.CoordMountPath

// runSupervisor is the `shim supervisor` entrypoint. It never returns nil on
// server failure — a supervisor that cannot serve is a dead sandbox, and the
// kubelet should restart the pod (CrashLoopBackOff is honest degradation).
func runSupervisor(args []string) error {
	addr := supervisorAddr
	if v := os.Getenv("KSQUAD_SUPERVISOR_ADDR"); v != "" {
		addr = v
	}
	if len(args) > 0 && args[0] != "" && os.Getenv("KSQUAD_SUPERVISOR_ADDR") == "" {
		addr = args[0]
	}

	// ISI-5142 (ISI-4540 W3): bring the OTLP trace exporter up at process start —
	// BEFORE the first span and BEFORE the credential handshake. The old design
	// deferred telemetry.Setup until awaitCredential completed the Bind→pod
	// handshake, so supervisor.start and every pre-credential span was recorded
	// by the no-op global tracer and dropped, and an unbound warm pod never
	// registered a service entity at all — exactly Bluebox's "ZERO ksquad-shim
	// spans / no shim service entity over 24h". The exporter does not need the
	// run's trace context to exist: the run's spans still parent onto the Run's
	// distributed trace by SubmitTask running on the carrier-extracted context
	// (s.traceCtx set at handshake), and the CaptureUnsampledRemoteParent sampler
	// makes that decision per span, not at Setup time.
	supTelemetryOpts, filled := supervisorTelemetryOptions(os.Getenv)
	if len(filled) > 0 {
		fmt.Fprintf(os.Stderr, "shim supervisor: OTLP export via OTEL_EXPORTER_OTLP_* env for %v (endpoint=%s)\n",
			filled, os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"))
	} else {
		// No endpoint configured → every signal stays on the stderr default and
		// the shim's spans never reach the gateway/Dynatrace. Surface it loudly
		// so "zero shim spans" reads as a config gap, not a silent void.
		fmt.Fprintln(os.Stderr, "shim supervisor: OTEL_EXPORTER_OTLP_ENDPOINT unset — "+
			"spans stay on stderr and will NOT reach the observability gateway (no ksquad-supervisor service entity)")
	}
	var telemetryShutdown telemetry.ShutdownFunc
	if _, shutdown, terr := telemetry.Setup(context.Background(), supTelemetryOpts); terr == nil {
		telemetryShutdown = shutdown
	} else {
		// A dead spine means the run's spans silently vanish (ISI-4413). Surface
		// it on stderr (stdout is reserved for the /task event wire) instead of
		// masquerading as "OTLP export engaged".
		fmt.Fprintf(os.Stderr, "shim supervisor: telemetry.Setup failed, run spans will not export: %v\n", terr)
	}

	// The exporter is live now, so this root span actually exports and the
	// ksquad-supervisor service entity registers even before a Run binds.
	ctx := context.Background()
	_, supSpan := telemetry.Tracer().Start(ctx, "supervisor.start",
		trace.WithAttributes(
			attribute.String("code.namespace", "github.com/K8squad/K8squad/cmd/shim"),
			attribute.String("code.function", "runSupervisor"),
			attribute.String("ksquad.supervisor.addr", addr),
			attribute.String("ksquad.pod.name", os.Getenv("HOSTNAME")),
		))
	defer supSpan.End()

	sup := &supervisor{
		// toolusage gate mirrors `shim run` (default on; Boot stamps the
		// operator's OTelConfig-derived toggle into the sandbox env).
		toolUsage: env("KSQUAD_TOOL_USAGE_ENABLED", "true") != "false",
		// A real registry backs the tool-usage mapper so the ksquad_tool_* /
		// ksquad_skill_* / ksquad_llm_* series actually register and increment
		// in supervisor-mode pods (ISI-4385: `shim supervisor` used to pass a
		// NIL registry, so the metrics were built but never registered — every
		// increment fell into the void and nothing was ever scrapeable). Unlike
		// `shim run` (a one-shot process that dumps a textfile at exit), the
		// supervisor is long-lived and exposes the exposition on GET /metrics.
		metricsReg:     prometheus.NewRegistry(),
		supervisorSpan: supSpan,
		// Owned here so runSupervisor's exit-path defer flushes the pipelines at
		// process teardown (ISI-4161); populated at start now (ISI-5142), not by
		// the handshake.
		telemetryShutdown: telemetryShutdown,
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health", sup.handleHealth)
	mux.HandleFunc("GET /ready", sup.handleReady)
	mux.HandleFunc("GET /handshake", sup.handleHandshake)
	mux.HandleFunc("POST /task", sup.handleTask)
	// ISI-8036: the read-only crash-recovery state surface. Sibling of
	// POST /task, never taking the busy lock and never re-executing — see
	// handleTaskState.
	mux.HandleFunc("GET /task/state", sup.handleTaskState)
	// D2 pull surface: the in-pod tool-usage exposition. The mapper registers
	// its ksquad_* set on sup.metricsReg the moment the first /task builds the
	// engine; before that the endpoint serves an empty (but live) exposition.
	mux.Handle("GET /metrics", promhttp.HandlerFor(sup.metricsReg, promhttp.HandlerOpts{}))

	srv := &http.Server{
		Addr:              addr,
		Handler:           mux,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Credential wait loop: starts BEFORE the server so the first /ready or
	// /handshake probe can already observe a landed credential.
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	go sup.awaitCredential(ctx)

	// Telemetry lifetime = supervisor lifetime: the OTel global providers
	// the handshake initializes must stay up for the pod's whole life, so
	// their shutdown runs here at process exit — never inside
	// awaitCredential, whose defer would fire at handshake completion and
	// kill the trace/metric/log pipelines for the rest of the pod's run
	// (ISI-4161 review).
	defer func() {
		if sd := sup.teardownTelemetry(); sd != nil {
			_ = sd(context.Background())
		}
	}()

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	fmt.Fprintf(os.Stderr, "shim supervisor: serving on %s (waiting for credential under %s)\n", addr, taskio.CoordMountPath)

	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("supervisor server: %w", err)
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return srv.Shutdown(shutdownCtx)
	}
}

// supervisorTelemetryOptions builds the telemetry spine options for the in-pod
// supervisor (ISI-5142): the ksquad-supervisor service resource, stderr as the
// stdout-default sink (never stdout — /task's body IS the run-event wire), and
// the sandbox's one-Run unsampled-parent capture (ISI-4413). It then layers the
// operator-stamped OTEL_EXPORTER_OTLP_* env (warmpool WithPodEnv, M1.2) over
// every signal still on the stdout default, so supervisor/runtime spans reach
// the observability gateway instead of dying on stderr. The returned slice names
// the signals routed to OTLP (empty when no endpoint is configured), for logging.
func supervisorTelemetryOptions(getenv func(string) string) (telemetry.Options, []string) {
	opts := telemetry.Options{
		ServiceName:                  "ksquad-supervisor",
		Writer:                       os.Stderr,
		CaptureUnsampledRemoteParent: true,
	}
	filled := telemetry.ApplyEnvOTLPFallback(&opts, telemetry.EnvSignalExport(getenv))
	return opts, filled
}

// supervisor is the shared state of the in-pod control surface.
type supervisor struct {
	toolUsage bool
	// metricsReg backs the tool-usage mapper (ISI-4385): a real registry the
	// engine's mapper registers its ksquad_* set on, served on GET /metrics.
	// Created once at startup so the mux handler and the lazily-built engine
	// share the same registry.
	metricsReg *prometheus.Registry
	// supervisorSpan is the root span for this supervisor instance
	supervisorSpan trace.Span

	mu   sync.RWMutex
	cred *taskio.RunCredential
	// telemetryShutdown is the OTel provider shutdown telemetry.Setup returned.
	// Set once at supervisor start (ISI-5142) — the exporter comes up before the
	// credential handshake now — and owned by runSupervisor's exit path so the
	// pipelines flush at process teardown.
	telemetryShutdown telemetry.ShutdownFunc
	// credAt is when the handshake completed (observability).
	credAt time.Time
	// traceCtx is the carrier-extracted context from the handshake
	// (ISI-4238): the per-task SubmitTask hands it to the engine so the
	// run's spans parent onto the Run's distributed trace. It is never a
	// cancellation source. Nil until the handshake lands.
	traceCtx context.Context
	// engine is the lazily-built runtime engine (nil until a /task arrives;
	// a warm unbound pod never pays the runtime construction cost).
	engine     *shim.Engine
	engineOnce sync.Once
	engineErr  error
	// busy guards the one-task-at-a-time D1 contract (one pod = one Run; a
	// concurrent POST is a dispatcher bug and gets a 409, never interleaved
	// event streams).
	busy bool
}

// awaitCredential polls the coord mount until the task-io credential lands,
// then completes the Bind→pod handshake: records the credential, Extracts the
// W3C carrier it carries, and initializes the telemetry spine on that trace
// context so supervisor + runtime spans join the Run's distributed trace.
func (s *supervisor) awaitCredential(ctx context.Context) {
	ticker := time.NewTicker(1 * time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		cred, ok, err := taskio.ReadCredentialFromDir(supervisorCoordMountPath)
		if err != nil || !ok {
			continue // not yet: pre-Bind warm pod or mid-sync partial set — keep waiting
		}
		carrier := map[string]string{}
		if cred.TraceParent != "" {
			carrier["traceparent"] = cred.TraceParent
		}
		if cred.TraceState != "" {
			carrier["tracestate"] = cred.TraceState
		}
		// ISI-5142: the telemetry spine (OTLP exporter, providers, sampler) is
		// already up — runSupervisor initialized it at process start. The
		// handshake only supplies the run's trace context: Extract the injected
		// W3C carrier so SubmitTask, running on this tctx, parents the run's spans
		// onto the Run's distributed trace. The CaptureUnsampledRemoteParent
		// sampler (set at Setup) captures that subtree even when the injected
		// parent carries sampled=0 (ISI-4413), so no second Setup is needed.
		tctx := telemetry.Extract(ctx, carrier)
		toolusage.SetEnabled(s.toolUsage)

		s.mu.Lock()
		s.cred = &cred
		s.credAt = time.Now().UTC()
		s.traceCtx = tctx // ISI-4238: span parent for the /task SubmitTask
		s.mu.Unlock()
		fmt.Fprintf(os.Stderr, "shim supervisor: handshake complete (run=%s work_item=%s)\n",
			shortID(cred.RunID), shortID(cred.WorkItemID))
		return
	}
}

// credential snapshots the handshake state.
func (s *supervisor) credential() (taskio.RunCredential, time.Time, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if s.cred == nil {
		return taskio.RunCredential{}, time.Time{}, false
	}
	return *s.cred, s.credAt, true
}

// graftCarrier extracts carrier's W3C trace context onto base, reporting
// whether a valid remote parent landed. An empty or invalid carrier leaves
// base untouched so the caller can try the next source in the fallback chain.
func graftCarrier(base context.Context, carrier map[string]string) (context.Context, bool) {
	if len(carrier) == 0 {
		return base, false
	}
	out := telemetry.Extract(base, carrier)
	if trace.SpanContextFromContext(out).IsValid() {
		return out, true
	}
	return base, false
}

// requestTraceCarrier lifts the W3C trace-context headers (traceparent/
// tracestate) off an inbound POST into a string carrier — the shape
// telemetry.Extract consumes (ISI-6058/ISI-6059, ISI-6055 P0). The mesh child
// leg and the operator's direct HTTP leg both carry the dispatch/gateway
// trace here; legacy (stdio/sandbox) topologies send nothing, yielding an
// empty carrier.
func requestTraceCarrier(h http.Header) map[string]string {
	carrier := map[string]string{}
	if v := h.Get("traceparent"); v != "" {
		carrier["traceparent"] = v
	}
	if v := h.Get("tracestate"); v != "" {
		carrier["tracestate"] = v
	}
	return carrier
}

// credentialCarrier re-reads the CURRENT task-io credential's W3C carrier
// from the coord mount (ISI-6059, the ISI-5331 R1 warm-pod bleed fix):
// awaitCredential extracts the carrier only on the FIRST handshake into
// s.traceCtx, so a warm-pool supervisor process serving successive runs
// would otherwise graft run #1's traceparent onto every later run's
// supervisor.handle_task — the bluebox symptom of several handle_task spans
// sharing one dangling never-exported parent. Re-reading per task mirrors
// submitTraceContext. Returns nil when no carrier is available (no
// credential yet, read error, or an untraced run).
func (s *supervisor) credentialCarrier() map[string]string {
	cred, ok, err := taskio.ReadCredentialFromDir(supervisorCoordMountPath)
	if err != nil || !ok {
		return nil
	}
	carrier := map[string]string{}
	if cred.TraceParent != "" {
		carrier["traceparent"] = cred.TraceParent
	}
	if cred.TraceState != "" {
		carrier["tracestate"] = cred.TraceState
	}
	if len(carrier) == 0 {
		return nil
	}
	return carrier
}

// runTraceContext grafts the trace context a supervisor span should parent on
// onto base, in priority order (ISI-6055 P0 / ISI-6059):
//  1. the inbound request's W3C carrier (reqCarrier — the traceparent header
//     the mesh dispatcher sends, ISI-6058's wire seam), so each request
//     continues ITS OWN trace;
//  2. the CURRENT credential's carrier, re-read per task — the legacy
//     (stdio/sandbox, no request context) graft with the warm-pod bleed fixed;
//  3. the once-cached handshake context s.traceCtx (pre-credential tests);
//  4. the process-start supervisor span;
//  5. base untouched.
//
// It carries only the chosen parent's span context — preserving base's
// deadline/cancellation — so handle_task, runtime.init and run.start share
// ONE trace ID. The request carrier always wins over any credential graft:
// the credential's traceparent is the operator-injected run trace, while the
// header is the per-request continuation the mesh gateway creates.
func (s *supervisor) runTraceContext(base context.Context, reqCarrier map[string]string) context.Context {
	if tctx, ok := graftCarrier(base, reqCarrier); ok {
		return tctx
	}
	if tctx, ok := graftCarrier(base, s.credentialCarrier()); ok {
		return tctx
	}
	s.mu.RLock()
	tctx := s.traceCtx
	s.mu.RUnlock()
	if tctx != nil {
		if sc := trace.SpanContextFromContext(tctx); sc.IsValid() {
			return trace.ContextWithSpanContext(base, sc)
		}
	}
	if s.supervisorSpan != nil {
		return trace.ContextWithSpan(base, s.supervisorSpan)
	}
	return base
}

// submitTraceContext returns the background-rooted trace context the engine
// should submit the current task on: the run's OWN W3C carrier, re-extracted
// from the credential per task (ISI-5331 R1). awaitCredential extracts the
// carrier only on the first handshake into s.traceCtx; a warm-pool supervisor
// process that serves successive runs would otherwise parent every later run's
// run.start on the FIRST run's distributed span, collapsing two run ids into
// one trace (the R1 "6fa6ec8e, no run.start" symptom). Re-reading the current
// credential (credentialCarrier, ISI-6059) gives run #2 its own traceparent
// so each run roots a distinct trace. It is background-rooted (never the
// request ctx) so the run's span lifetime is not tied to HTTP stream teardown
// (ISI-5144). Falls back to the cached handshake context, then the
// request-header carrier's span context (the mesh/HTTP leg's trace —
// ISI-6058, ISI-6055 P0: the mesh-routed standing process has no per-run
// Bind credential), then the bare background context. Only the SPAN context
// crosses from the request, never its cancellation, so the background
// rooting discipline is preserved.
func (s *supervisor) submitTraceContext(fallback trace.SpanContext) context.Context {
	base := context.Background()
	if tctx, ok := graftCarrier(base, s.credentialCarrier()); ok {
		return tctx
	}
	s.mu.RLock()
	tctx := s.traceCtx
	s.mu.RUnlock()
	if tctx != nil {
		if sc := trace.SpanContextFromContext(tctx); sc.IsValid() {
			return trace.ContextWithSpanContext(base, sc)
		}
	}
	if fallback.IsValid() {
		return trace.ContextWithSpanContext(base, fallback)
	}
	return base
}

// teardownTelemetry snapshots the OTel shutdown for runSupervisor's exit
// path (nil before the handshake initialized the spine).
func (s *supervisor) teardownTelemetry() telemetry.ShutdownFunc {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.telemetryShutdown
}

// handleHealth is the liveness probe: the process is serving.
func (s *supervisor) handleHealth(w http.ResponseWriter, _ *http.Request) {
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write([]byte("ok\n"))
}

// handleReady is the readiness probe. It reports Ready as soon as the server
// serves — readiness is deliberately NOT gated on the credential: an unbound
// warm pool pod must be Ready to be claimable, and the ADR-0007 handshake has
// its own explicit endpoint. The credential state rides the body so operators
// can see both levels in one place.
func (s *supervisor) handleReady(w http.ResponseWriter, _ *http.Request) {
	_, at, ok := s.credential()
	body := map[string]any{"serving": true, "credential": ok}
	if ok {
		body["credentialAt"] = at.UTC().Format(time.RFC3339)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(body)
}

// handleHandshake is the explicit Bind→pod handshake surface (M1.2 AC):
// 200 + the parsed credential's non-secret summary once the task-io files
// landed; 503 with progress detail before.
func (s *supervisor) handleHandshake(w http.ResponseWriter, _ *http.Request) {
	cred, at, ok := s.credential()
	if !ok {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"handshake": false,
			"detail":    fmt.Sprintf("waiting for task-io credential files under %s", taskio.CoordMountPath),
		})
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"handshake":    true,
		"runId":        cred.RunID,
		"workItemId":   cred.WorkItemID,
		"coordUrl":     cred.CoordURL,
		"traced":       cred.TraceParent != "",
		"credentialAt": at.UTC().Format(time.RFC3339),
	})
}

// handleTask is the D1 task-envelope endpoint: one a2a.Task JSON in, the
// JSONL run-event sequence out (chunked, flushed per event) — the same event
// framing `shim run` streams on stdout, so the operator-side bridge can reuse
// the a2a wire contract verbatim. 409 while another task is in flight (one
// pod = one Run), 500 when no runtime flavor was baked into the image.
func (s *supervisor) handleTask(w http.ResponseWriter, r *http.Request) {
	// ISI-5143 (ISI-4540 W1): continue the operator RUN trace. The operator
	// injects the run's W3C trace carrier into the task-io credential; the Bind→pod
	// handshake Extracts it into s.traceCtx (awaitCredential). Parent
	// supervisor.handle_task on THAT context so the span shares the run's traceID —
	// instead of the boot-time supervisor.start root (a run-disjoint trace: the
	// exact "supervisor.handle_task is a fresh trace ROOT (no parent)" orphan
	// Bluebox flagged, where supervisor/agent spans landed disconnected). Before
	// the handshake lands (an unbound warm pod, or a pre-credential test POST) fall
	// back to the process root span, then the bare request context.
	//
	// ISI-4540: SpanKindServer — this is the inbound HTTP edge of the sandbox
	// (operator → pod), so backends can model the supervisor as a service.
	// ISI-5144: parent the supervisor span chain on the Run's distributed trace
	// (the operator-injected credential traceparent, extracted at handshake)
	// rather than the process-start span — otherwise handle_task, runtime.init
	// and run.start each root a fresh trace, fragmenting one run across ≥3 trace
	// IDs. runTraceContext keeps r.Context()'s cancellation while grafting on the
	// run trace, and falls back to supervisor.start before the handshake lands.
	// This same graft satisfies ISI-5143 (W1): handle_task continues the run trace.
	//
	// ISI-6058 (ISI-6055 P0): the inbound POST carries the W3C carrier on its
	// headers — injected by the operator's dispatch (HTTPTransport.HeaderFunc,
	// the sandbox/mesh leg) or the mesh gateway's router (WithRouteHeaders, the
	// child leg). A valid header carrier takes precedence over the credential
	// graft: on the sandbox leg both carry the SAME run trace, and on the mesh
	// leg only the header carrier exists (the standing process has no per-run
	// Bind credential). Without one (a stdio-era test POST, a pre-seam caller)
	// the credential graft and its fallbacks stand unchanged.
	//
	// ISI-6059: the credential graft survives only as the fallback for legacy
	// (stdio/sandbox) topologies that send no request context, and it is
	// re-read per task so each run roots its own trace there too — never the
	// first handshake's cached s.traceCtx (the warm-pod bleed).
	reqCarrier := requestTraceCarrier(r.Header)
	reqSC := trace.SpanContextFromContext(telemetry.Extract(context.Background(), reqCarrier))
	ctx := s.runTraceContext(r.Context(), reqCarrier)

	ctx, taskHandleSpan := telemetry.Tracer().Start(ctx, "supervisor.handle_task",
		trace.WithAttributes(
			attribute.String("code.namespace", "github.com/K8squad/K8squad/cmd/shim"),
			attribute.String("code.function", "handleTask"),
			attribute.String("ksquad.task.id", r.URL.Query().Get("taskid")),
			attribute.String("ksquad.pod.name", os.Getenv("HOSTNAME")),
		),
		trace.WithSpanKind(trace.SpanKindServer))
	defer taskHandleSpan.End()

	s.mu.Lock()
	if s.busy {
		s.mu.Unlock()
		taskHandleSpan.SetStatus(codes.Error, "task already in flight")
		http.Error(w, "task in flight (one pod = one run)", http.StatusConflict)
		return
	}
	s.busy = true
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		s.busy = false
		s.mu.Unlock()
	}()

	engine, err := s.runtime(ctx)
	if err != nil {
		taskHandleSpan.SetStatus(codes.Error, fmt.Sprintf("runtime initialization failed: %v", err))
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	var task a2a.Task
	if err := json.NewDecoder(r.Body).Decode(&task); err != nil {
		taskHandleSpan.SetStatus(codes.Error, fmt.Sprintf("decode task: %v", err))
		http.Error(w, fmt.Sprintf("decode task: %v", err), http.StatusBadRequest)
		return
	}

	// Task correlation attributes. ISI-6061: the shared taskspan identity set
	// (a2a id, work item, human ticket key, agent/team/project, model
	// tier/route) — the same vocabulary the gateway's handle_task stamps, so
	// both dispatch edges carry the same task identity.
	taskHandleSpan.SetAttributes(taskspan.TaskAttrs(task)...)

	// ISI-4238: submit on the handshake's trace context when it landed so
	// the run's spans join the Run's distributed trace; the request ctx
	// (streaming lifetime) stays with the stream below. NB: this is
	// intentionally NOT the handle_task span ctx — that carries r.Context()'s
	// cancellation (ISI-5144 runTraceContext), which would tie the run's
	// lifetime to HTTP stream teardown. The submit context is background-rooted.
	//
	// ISI-5331 R1 (warm-pool process-trace bleed): re-root on THIS run's
	// carrier, not the once-cached s.traceCtx. A warm-pool supervisor process
	// serves successive runs; awaitCredential extracts the carrier only on the
	// first handshake, so reusing s.traceCtx would parent run #2's run.start on
	// run #1's distributed span → both run ids collapse into one trace with no
	// fresh run.start. submitTraceContext re-reads the current credential's W3C
	// carrier per task so each run roots its own trace; it falls back to the
	// cached context, then the bare (background) request context. ISI-6058:
	// the header carrier's span context is the final fallback — the mesh leg's
	// run.start then shares the gateway's trace id across the hop.
	submitCtx := s.submitTraceContext(reqSC)

	if _, err := engine.SubmitTask(submitCtx, task); err != nil {
		taskHandleSpan.SetStatus(codes.Error, fmt.Sprintf("submit task: %v", err))
		http.Error(w, fmt.Sprintf("submit: %v", err), http.StatusInternalServerError)
		return
	}

	_, streamSpan := telemetry.Tracer().Start(ctx, "supervisor.stream_events",
		trace.WithAttributes(
			attribute.String("code.namespace", "github.com/K8squad/K8squad/cmd/shim"),
			attribute.String("code.function", "handleTask"),
			attribute.String("ksquad.task.a2a_id", task.A2ATaskID),
		))
	defer streamSpan.End()

	events, err := engine.StreamEvents(r.Context(), task.A2ATaskID, 0)
	if err != nil {
		streamSpan.SetStatus(codes.Error, fmt.Sprintf("stream events: %v", err))
		http.Error(w, fmt.Sprintf("stream: %v", err), http.StatusInternalServerError)
		return
	}

	// One JSONL line per run event, flushed — the SSE-adjacent framing the
	// a2a contract already defines for `shim run`'s stdout.
	w.Header().Set("Content-Type", "application/x-ndjson")
	w.Header().Set("Cache-Control", "no-cache")
	w.WriteHeader(http.StatusOK)

	// Mark task as successfully submitted
	taskHandleSpan.SetStatus(codes.Ok, "")

	if err := streamRunEvents(r.Context(), w, events, supervisorStreamKeepalive()); err != nil {
		streamSpan.SetStatus(codes.Error, err.Error())
		return
	}

	streamSpan.SetStatus(codes.Ok, "")
}

// taskStateEngine is the read-only slice of the engine the state endpoint
// needs — *shim.Engine satisfies it; tests fake it.
type taskStateEngine interface {
	GetStatus(ctx context.Context, taskID string) (a2a.Status, error)
	StreamEvents(ctx context.Context, taskID string, fromSeq uint64) (<-chan a2a.Event, error)
}

// handleTaskState is the ISI-8036 read-only crash-recovery surface: a bounded
// snapshot of the retained task's status and its ONE deliverable message, for
// the operator-side final-message recovery leg (rundrive.FinalMessageRecoverer
// over internal/a2a.HTTPTransport.FetchTaskState). It never takes the busy
// lock, never submits, never re-executes — a pod whose operator crashed
// mid-run can still answer this GET, so the agent's already-produced final
// message is collectable after the follow goroutine that would have delivered
// it died. 400 without a taskid; 404 when no task was ever served (the engine
// was never built) or the id is unknown to the engine; 200 otherwise. The
// deliverable scan runs ONLY on a terminal task — the journal replay is
// finite there, and a live task is the Submit/re-attach path's business,
// never this read's.
func (s *supervisor) handleTaskState(w http.ResponseWriter, r *http.Request) {
	taskID := r.URL.Query().Get("taskid")
	if taskID == "" {
		http.Error(w, "taskid query parameter required", http.StatusBadRequest)
		return
	}
	engine, ok := s.builtEngine()
	if !ok {
		writeTaskState(w, http.StatusNotFound, taskStateResponse{TaskID: taskID, Error: "no task served by this supervisor"})
		return
	}
	serveTaskState(w, r, engine)
}

// serveTaskState answers one GET /task/state against engine — split from the
// handler so tests drive it with a fake engine.
func serveTaskState(w http.ResponseWriter, r *http.Request, engine taskStateEngine) {
	taskID := r.URL.Query().Get("taskid")
	ctx := r.Context()
	st, err := engine.GetStatus(ctx, taskID)
	if err != nil {
		writeTaskState(w, http.StatusNotFound, taskStateResponse{TaskID: taskID, Error: fmt.Sprintf("unknown task: %v", err)})
		return
	}
	resp := taskStateResponse{TaskID: taskID, State: string(st.State), Reason: st.Reason}
	if st.State.IsTerminal() {
		resp.DeliverableText, resp.DeliverableSeq = drainTaskDeliverable(ctx, engine, taskID)
	}
	writeTaskState(w, http.StatusOK, resp)
}

// builtEngine snapshots the lazily-built runtime engine without ever
// triggering a build: the state read must not pay (or fail on) a runtime
// construction a crashed-pod GET never needed. engineOnce.Do with a no-op
// waits out any in-flight construction so the subsequent field read is
// synchronized with the write that construction performs.
func (s *supervisor) builtEngine() (*shim.Engine, bool) {
	s.engineOnce.Do(func() {})
	return s.engine, s.engine != nil
}

// taskStateResponse is the GET /task/state wire shape. Deliverable fields are
// zero when the task is not terminal, or finished without a deliverable (the
// engine funnel guarantees exactly one, but a read must never assume).
type taskStateResponse struct {
	TaskID          string `json:"taskId"`
	State           string `json:"state"`
	Reason          string `json:"reason,omitempty"`
	DeliverableText string `json:"deliverableText,omitempty"`
	DeliverableSeq  uint64 `json:"deliverableSeq,omitempty"`
	Error           string `json:"error,omitempty"`
}

// writeTaskState emits one state response as JSON.
func writeTaskState(w http.ResponseWriter, code int, resp taskStateResponse) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(resp)
}

// taskStateDrainDeadline bounds the terminal-journal replay behind the
// deliverable scan: a terminal journal is finite, but the read must never
// wedge the handler on a pathological journal either.
const taskStateDrainDeadline = 8 * time.Second

// drainTaskDeliverable replays the terminal task's journal once and returns
// its LAST deliverable-tagged message text and seq (""/0 when none). The
// engine funnel (ISI-7098) allows exactly one deliverable per run; keeping the
// last is belt-and-braces against a second tagged event.
func drainTaskDeliverable(ctx context.Context, engine taskStateEngine, taskID string) (string, uint64) {
	dctx, cancel := context.WithTimeout(ctx, taskStateDrainDeadline)
	defer cancel()
	events, err := engine.StreamEvents(dctx, taskID, 0)
	if err != nil {
		return "", 0
	}
	var text string
	var seq uint64
	for ev := range events {
		if ev.Type != a2a.EventMessage {
			continue
		}
		if p, ok := taskStateMessagePayload(ev.Payload); ok && p.Kind == a2a.MessageKindDeliverable && p.Text != "" {
			text, seq = p.Text, ev.Seq
		}
	}
	return text, seq
}

// taskStateMessagePayload normalizes an EventMessage payload into the typed
// MessagePayload, tolerating both the concrete in-process value and the
// JSON-decoded map form (the same discipline internal/a2a's client applies).
func taskStateMessagePayload(payload any) (a2a.MessagePayload, bool) {
	switch v := payload.(type) {
	case a2a.MessagePayload:
		return v, true
	case *a2a.MessagePayload:
		if v == nil {
			return a2a.MessagePayload{}, false
		}
		return *v, true
	default:
		b, err := json.Marshal(payload)
		if err != nil {
			return a2a.MessagePayload{}, false
		}
		var p a2a.MessagePayload
		if err := json.Unmarshal(b, &p); err != nil || p.Text == "" {
			return a2a.MessagePayload{}, false
		}
		return p, true
	}
}

// defaultSupervisorStreamKeepalive is the silence interval after which the
// task stream emits a keepalive byte (ISI-7694). It is well under any plausible
// network idle timeout between the operator and the pod's :8080, and under the
// operator's default response-header wait (ISI-5524, 90s), so a reasoning model
// whose whole first thinking phase is run-event-silent never idles the follow.
const defaultSupervisorStreamKeepalive = 10 * time.Second

// supervisorStreamKeepalive resolves the task-stream keepalive interval from the
// pod env. An unset/unparseable value uses the default; an explicit
// non-positive value disables the keepalive (the immediate header flush still
// happens). Env-tunable so a cluster with a tighter idle timeout can shorten it
// without a rebuild.
func supervisorStreamKeepalive() time.Duration {
	v := os.Getenv("KSQUAD_SANDBOX_STREAM_KEEPALIVE")
	if v == "" {
		return defaultSupervisorStreamKeepalive
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return defaultSupervisorStreamKeepalive
	}
	if d <= 0 {
		return 0 // explicit disable
	}
	return d
}

// streamRunEvents writes the engine's run-event channel to the client as
// flushed NDJSON and keeps the connection live during event silence (ISI-7694,
// parent root cause ISI-7686). Two runtime-agnostic properties it guarantees,
// neither of which the prior `for ev := range events` loop did:
//
//  1. It flushes the already-written 200 + headers BEFORE the first event. The
//     operator bounds the POST's response-HEADER wait (ResponseHeaderTimeout,
//     ISI-5524); a reasoning model whose first delta is `reasoning_content`
//     (delta.content=null) emits NO run_event for its entire thinking phase, so
//     with the old lazy-flush the 200 sat in net/http's buffer until the first
//     event and the operator aborted the POST before the stream ever opened —
//     surfacing downstream as a follow_error → releaseDead zombie_no_sandbox.
//     Flushing here opens the follow the moment the task is accepted.
//
//  2. It emits a whitespace keepalive every `keepalive` of silence so a long
//     reasoning phase — which streams only delta.reasoning_content and thus
//     produces zero run_events for EVERY runtime — never idles the NDJSON body
//     into a torn connection. A bare newline is inter-value whitespace the
//     operator's json.Decoder skips, so it advances no decode and injects no
//     spurious event; it only keeps bytes moving. This lives in the supervisor's
//     HTTP stream layer, so it is runtime-agnostic — unlike the opencode-only
//     `--print-logs` stderr watchdog re-arm (ISI-5761/5763), which keeps only
//     the shim startup watchdog alive and never touched the operator follow.
//
// It returns nil when the engine closes the channel at the task's terminal
// state, ctx.Err() if the client disconnects, or a write error. keepalive <= 0
// disables the keepalive but keeps the immediate header flush.
func streamRunEvents(ctx context.Context, w http.ResponseWriter, events <-chan a2a.Event, keepalive time.Duration) error {
	flusher, _ := w.(http.Flusher)
	flush := func() {
		if flusher != nil {
			flusher.Flush()
		}
	}
	// Open the stream: push the status line + headers to the socket before the
	// first event so the operator's bounded header wait sees 200 immediately.
	flush()
	enc := json.NewEncoder(w)

	var keepaliveC <-chan time.Time
	if keepalive > 0 {
		ticker := time.NewTicker(keepalive)
		defer ticker.Stop()
		keepaliveC = ticker.C
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case ev, ok := <-events:
			if !ok {
				return nil
			}
			if err := enc.Encode(ev); err != nil {
				return fmt.Errorf("encode event: %w", err)
			}
			flush()
		case <-keepaliveC:
			if _, err := io.WriteString(w, "\n"); err != nil {
				return fmt.Errorf("keepalive write: %w", err)
			}
			flush()
		}
	}
}

// runtime lazily constructs the engine from the image's baked-in flavor
// (Dockerfile.shim ENV KSQUAD_RUNTIME_TYPE) plus the pod env Boot stamped.
// ISI-5144: it takes the caller's live context (handle_task, already grafted
// onto the Run's distributed trace) instead of starting from
// context.Background(), so runtime.init continues the run trace and shares its
// traceID with run.start rather than rooting a disconnected trace.
func (s *supervisor) runtime(ctx context.Context) (*shim.Engine, error) {
	s.engineOnce.Do(func() {
		_, runtimeInitSpan := telemetry.Tracer().Start(ctx, "supervisor.runtime.init",
			trace.WithAttributes(
				attribute.String("code.namespace", "github.com/K8squad/K8squad/cmd/shim"),
				attribute.String("code.function", "runtime"),
				attribute.String("ksquad.runtime.type", env("KSQUAD_RUNTIME_TYPE", os.Getenv("RUNTIME"))),
				attribute.String("ksquad.pod.name", os.Getenv("HOSTNAME")),
			))
		defer runtimeInitSpan.End()

		runtimeType := env("KSQUAD_RUNTIME_TYPE", os.Getenv("RUNTIME"))
		if runtimeType == "" {
			s.engineErr = fmt.Errorf("no runtime selected: image lacks KSQUAD_RUNTIME_TYPE")
			runtimeInitSpan.SetStatus(codes.Error, "no runtime selected")
			return
		}

		rt, err := runtimes.Get(runtimeType)
		if err != nil {
			s.engineErr = err
			runtimeInitSpan.SetStatus(codes.Error, fmt.Sprintf("runtime.Get failed: %v", err))
			runtimeInitSpan.RecordError(err)
			return
		}

		cfg, err := configFromEnv()
		if err != nil {
			s.engineErr = err
			runtimeInitSpan.SetStatus(codes.Error, fmt.Sprintf("configFromEnv failed: %v", err))
			runtimeInitSpan.RecordError(err)
			return
		}

		engine := shim.New(rt, shim.NewOSRunner(), cfg)
		// ISI-4385: register the tool-usage metric set on the supervisor's real
		// registry (was nil → tool/skill/llm metrics never registered in
		// supervisor-mode pods) so ksquad_tool_calls_total, ksquad_skill_loads_total,
		// ksquad_mcp_call_duration_seconds and the llm counters flow from the pod
		// via GET /metrics.
		engine.SetTelemetry(toolusage.NewMapper(telemetry.Tracer(), s.metricsReg))

		// Mark runtime initialization as successful
		runtimeInitSpan.SetStatus(codes.Ok, "")
		s.engine = engine
	})
	return s.engine, s.engineErr
}

// shortID renders a uid for logs without leaking the full identifier into
// stderr noise (they are not secrets, just long).
func shortID(id string) string {
	if len(id) <= 8 {
		return id
	}
	return id[:8] + "…" + strconv.Itoa(len(id))
}

// FR-B3 enforcement — the coordination surface has NO agent-to-agent chat
// channel (Story 2.5 / ISI-2524; Arch §6.1, §8.4; PRD FR-B3).
//
// The v1 coordination model is HUB-MEDIATED BY DESIGN: agents never address
// each other. The ONLY sanctioned inter-agent surfaces are, per Arch §6.1:
//
//   - coord.comment  — append-only, provenanced notes on a work item
//   - work_item.state — the lifecycle transition itself
//
// A "handoff" is a comment plus a state change on a work item, and nothing
// else. Memory is NOT a handoff channel either — that half of the rule is
// enforced in Epic 6 (§6.5 provenance model); this file pins the coord-side
// half. db/migrations/0001_coord_schema.sql already documents the invariant
// ("I4/no-P2P: there is no `message` table"), but a header comment is not a
// guard. These contract tests make FR-B3 executable so the invariant survives
// future stories (apiserver routes, reconcilers, new migrations):
//
//  1. TestFRB3_CoordSurfaceAllowlist      — the pkg/coord exported surface is
//     pinned to the custody-only set; ANY new identifier fails until the
//     allowlist is consciously updated, and chat-shaped identifiers are
//     rejected outright (allowlist edits cannot smuggle a chat channel).
//  2. TestFRB3_NoChatTableInAnyMigration  — no migration may CREATE a
//     chat/DM/inbox/message-shaped table. "There is no message table" stops
//     being an accident of v1 and becomes a tested contract.
//  3. TestFRB3_SanctionedHandoffChannelPinned — the positive half: the
//     sanctioned channels (append-only coord.comment, work_item.state) are
//     structurally present, so FR-B3 pins WHAT handoff IS, not only what it
//     is not.
//  4. TestFRB3_SpineOpensNoDirectPeerSockets — the spine never opens or
//     dials a socket: no listener, no dialer, no embedded HTTP/gRPC server.
//     Mediation goes through the shared coordination store, never a direct
//     peer connection (§6 no-P2P / §8.4).
//
// The scans are deliberately STATIC (AST + SQL text): they run in the default
// `go test ./...` lane with no Postgres, so every PR — not just the chaos
// lane — re-proves FR-B3. When the apiserver coordination routes land
// (Epic 3), extend allowlistDirs / the route scan there in the same story.
package coord_test

import (
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/K8squad/K8squad/pkg/coord"
)

// chatShapeRe matches identifiers / table names that would constitute (or
// read as) an agent-to-agent chat channel. Kept to unambiguous chat nouns —
// "notification" is intentionally NOT matched: notifying a HUMAN via the
// console (e.g. Story 2.12 approval gates) is a different, sanctioned
// channel and is not FR-B3's concern.
var chatShapeRe = regexp.MustCompile(`(?i)chat|message|conversation|inbox|\bdm\b`)

// allowedSurface is the pinned FR-B3 allowlist: every exported identifier of
// pkg/coord, each justified by the §6 mechanism it implements. Adding a
// legitimate custody operation means adding it HERE, in the same PR, with a
// §reference. Adding a chat channel means changing the architecture — not
// this list.
var allowedSurface = map[string]string{
	"Config":                    "table-name binding config (trusted, code-supplied)",
	"Coordinator":               "the coordinator type (stateless beyond db+cfg)",
	"New":                       "constructor",
	"NewForTest":                "chaos-harness constructor (int-keyed schema)",
	"Coordinator.DB":            "harness handle accessor",
	"Coordinator.ClaimNext":     "§6.2 SKIP-LOCKED pop + fence-bump acquire",
	"Coordinator.Acquire":       "§6.2 conditional fence-bump acquire of a specific item",
	"Coordinator.Renew":         "§6.2 lease heartbeat under holder+fence+live-lease guard",
	"Coordinator.Complete":      "§6.3 fenced state-mutating completion",
	"Coordinator.RedriveClaim":  "§6.4 idempotent reconcile re-entry",
	"Coordinator.DispatchOnce":  "§6.4 custody-gated dispatch idempotency marker",
	"Coordinator.ReclaimFenced": "§6.3 fence-BEFORE-release reclaim",
	"Coordinator.WithFencer":    "§6.3 wire the resource-layer fence that gates reclaim release (fail-closed)",
	"ResourceFencer":            "§6.3 resource-layer kill/cordon confirm seam — custody gate, not an A2A channel",

	// §6.2 production SKIP LOCKED claim surface (ISI-2523, story 2.2 —
	// merged to main via PR #27 while this branch was in review).
	"ProdConfig":                 "§6.2 prod claimer config (DSN/backoff), code-supplied",
	"DefaultProdConfig":          "§6.2 sane default prod claimer config",
	"ProdClaimer":                "§6.2 production single-claim SKIP LOCKED claimer type",
	"NewProdClaimer":             "§6.2 constructor",
	"ProdClaimer.ClaimNext":      "§6.2 single-claim under contention (SKIP LOCKED + fence)",
	"ProdClaimer.ClaimableCount": "§6.2 claimable backlog introspection for tests/ops",

	// §6.2 production lease-renewal path + heartbeat loop (Story 2.3 / ISI-2879).
	// Renew is a holder+fence+live-lease-guarded custody heartbeat that only ever
	// stamps renewed_at on the item of record — it carries no worker content and
	// is not an agent-to-agent channel (same contract as Coordinator.Renew, §6.2).
	// RunHeartbeater is a periodic driver over that one custody op; its channel
	// signals only cancel vs lease-lost, never worker payload.
	"ProdClaimer.Renew": "§6.2 lease heartbeat under holder+fence+live-lease guard, stamps renewed_at",
	"RunHeartbeater":    "§6.2 periodic driver for ProdClaimer.Renew; signals cancel vs lease-lost only",

	// AgentMesh endpoint registry (chapter §5.1 D3.2, ISI-5822 P1.1). Service
	// discovery ONLY: a row says "this standing process exists and serves",
	// never "this work is mine". NOT an agent-to-agent channel and NOT custody:
	// exclusivity stays in coord.claim, at-most-once in coord.a2a_dispatch
	// (§5.4 D3.3); gateways register/heartbeat their own pod's endpoints and
	// the Supervisor's route leg is the only reader. No worker content rides
	// any of these ops — endpoint ids, addresses and opaque agent cards.
	"MeshEndpoint":                "AgentMesh §5.1: one registered standing process row (id/team/role/pod/endpoint/card); discovery only",
	"MeshEndpointTTL":             "AgentMesh §2.4 D1.3: routability window past last heartbeat (stale endpoints expire)",
	"MeshRegistry":                "AgentMesh §5.1: the coord.mesh_endpoint store (gateway write side, Supervisor lookup side)",
	"MeshRegistry.Register":       "AgentMesh §5.1: idempotent endpoint upsert by a gateway (no custody, no content)",
	"MeshRegistry.HeartbeatPod":   "AgentMesh §5.1: pod-scoped last_seen_at refresh (same wire as register)",
	"MeshRegistry.PrunePod":       "AgentMesh §5.1: per-heartbeat reconciliation delete of a pod's superseded endpoint ids (row hygiene, no custody, no content)",
	"MeshRegistry.DeregisterPod":  "AgentMesh §2.4: clean-shutdown/drain delete by pod",
	"MeshRegistry.LookupTeamRole": "AgentMesh §5.2 D3.2: live (team, role) endpoint lookup, LRU-ordered; the route leg's only read",
	"MeshRegistry.Sweep":          "AgentMesh §2.4: TTL-expired row hygiene delete (correctness never depends on it)",
	"MeshRegistry.ListEndpoints":  "AgentMesh §2.4 (P1.4, ISI-6010): unfiltered endpoint listing for the supervisor health loop — the TTL-expired rows LookupTeamRole hides are exactly what the loop drains (row hygiene/health, no custody, no content)",
	"MeshRegistryOption":          "AgentMesh: registry test seam option",
	"NewMeshRegistry":             "AgentMesh: registry constructor over the coordination Postgres",
	"WithMeshClock":               "AgentMesh: test clock seam for TTL aging",
	"WithMeshTTL":                 "AgentMesh: test TTL override seam",

	// §17.4 domain-event capture wiring (Story 12.1 / ISI-2260). Emit-only: the
	// option co-commits ONE append-only coord.outbox event in the claim txn. NOT
	// an agent-to-agent channel — events are one-way non-custodial projections
	// (§17.4 no-P2P guard, 12.4), nothing published re-enters coordination.
	"ProdClaimerOption": "§17.4 functional option for the prod claimer (event capture opt-in)",
	"WithOutboxCapture": "§17.4 co-commit a work_item/claimed outbox event in the claim txn (emit-only)",

	// §6.2 acquire-a-named-item surface (Story 2.2 / ISI-2523), the specific-item
	// sibling of ClaimNext — used by the dispatch loop to re-acquire a work item
	// of record. Fenced like every other acquire; carries no worker content.
	"ProdClaimer.AcquireSpecific": "§6.2 conditional fence-bump acquire of a specific prod work item",

	// ISI-4237 terminal settle. The engine's terminal paths write the BOARD's
	// reflection of a settled run: a work_item lane move (state change) plus one
	// provenanced coord.comment summary — exactly the two sanctioned handoff
	// halves (§6.1). No worker-authored content rides either; the summary is
	// engine-derived from the record (terminal step + stamped assignee).
	"SettleLaneOf":       "ISI-4237 terminal-step → board-lane mapping (state change on work_item, §6.1)",
	"SettleTerminalLane": "ISI-4237 terminal settle: lane move + state_transition audit + summary comment (§6.5/§6.1)",

	// §2.9/§6.1 dispatch-of-record (Story 2.9 / ISI-2526). The coordinator reads
	// a completed dependency's handoff VIA THE COORDINATION RECORD and defines the
	// next fenced work item. No parameter carries worker-authored content — the
	// surface is custody-only, never an agent-to-agent channel.
	"ProdDispatcher":                      "§2.9 dispatch-of-record coordinator bound to the prod schema",
	"NewProdDispatcher":                   "§2.9 constructor",
	"ProdDispatcher.DispatchNextOfRecord": "§2.9 decide+prioritize → create the next fenced work item",
	"ProdDispatcher.ReadHandoff":          "§6.1 read a completed dependency's handoff from the record",
	"DispatchDecision":                    "§2.9 coordinator's decide+prioritize input (code-supplied)",
	"DispatchResult":                      "§2.9 outcome of one dispatch-of-record cycle",
	"HandoffDoc":                          "§6.1 the handoff surfaced to the coordinator (read-of-record)",
	"HandoffView":                         "§6.1 read-only projection of a handoff over the record",
	"ArtifactContent":                     "§6.5 content of a coordination artifact surfaced to the coordinator",
	"AdoptRecommendation":                 "§2.9 coordinator adopts a handoff's recommended_next as new work",
	"RecordComment":                       "§6.1 append a provenanced coord.comment (sanctioned handoff half)",

	// §2.8/§6.5 structured handoff artifact writer (Story 2.8 / ISI-2525). On Run
	// complete/pause the agent publishes what the next actor needs as ONE
	// provenance-tagged artifact row + state change — the sanctioned handoff, not
	// a chat channel.
	"ProdHandoffWriter":                "§2.8 structured handoff artifact writer bound to the prod schema",
	"PushUpwardHandoff":                "ISI-7956 WS-B upward hand-off spine: at-most-once marker + upward_handoff_pushed audit (§6.5) + manager wake work item (§6.1)",
	"ProdEffects.WithUpwardManager":    "ISI-7956 WS-B: opt a ProdEffects instance into the terminal upward hand-off push",
	"ProcessPlan":                      "ISI-7957 WS-C: the settling manager's Process resolved for one terminal settle (stages to owner agents)",
	"ProcessStagePlan":                 "ISI-7957 WS-C: one process stage resolved to its push-addressed owner agent",
	"AdvanceManagerProcess":            "ISI-7957 WS-C process engine: at-most-once stage marker + push-addressed next-stage item + §6.5 audit, in the settle tx",
	"MaxProcessHops":                   "ISI-7957 WS-C: the per-chain hop budget guardrail",
	"ProdEffects.WithProcessPlan":      "ISI-7957 WS-C: opt a ProdEffects instance into the terminal process engine",
	"TerminateAtHuman":                 "ISI-7958 WS-E human termination at the CEO: at-most-once ceo_escalation marker + human board card (§6.1) + §6.5 audit — the human is the chain terminator, a board surface not an A2A channel",
	"ProdEffects.WithHumanTermination": "ISI-7958 WS-E: opt a ProdEffects instance into the terminal human termination",
	"NewProdHandoffWriter":             "§2.8 constructor",
	"ProdHandoffWriter.WriteHandoff":   "§2.8 write the handoff artifact + state change (comment+state, §6.1)",
	"HandoffWriteResult":               "§2.8 outcome of a handoff write (artifact id + state)",
	"HandoffKind":                      "§2.8 handoff variant (complete vs pause) discriminator",
	"DraftWorkItem":                    "§2.8 downstream work item drafted from the handoff (custody-only)",
	"ArtifactRef":                      "§6.5 content-addressed reference to a coordination artifact",
	"AuditHandoffContent":              "§6.5 audit projection of handoff content (read-only)",
	"AuditHandoffURI":                  "§6.5 audit projection of a handoff artifact URI (read-only)",
	"ErrCompletingRunMismatch":         "§2.8 guard: only the completing Run may write its handoff",
	"ErrNotHandoffCustodian":           "§2.8 guard: only the item's custodian may write the handoff",
	"ErrSourceNotComplete":             "§2.8 guard: handoff requires the source Run to be complete",

	// §8 tier-2 scheduled resume for Paused(rate_limited) (Story 2.11 / ISI-2527).
	// A single durable wake fires at resume_at; no polling, no agent-to-agent path.
	"ResumeStore":           "§8 durable pause/resume store (single-wake, no polling)",
	"NewResumeStore":        "§8 constructor",
	"NewResumeForTest":      "§8 chaos-harness constructor (int-keyed schema)",
	"ResumeConfig":          "§8 resume store config (backoff/jitter), code-supplied",
	"DefaultResumeConfig":   "§8 sane default resume config",
	"ResumeStore.DB":        "§8 harness handle accessor",
	"ResumeStore.NextWake":  "§8 re-derive the next durable wake from resume_at",
	"ResumeStore.Pause":     "§8 persist resume_at once at pause time",
	"ResumeStore.ResumeDue": "§8 pop pauses whose resume_at has elapsed",
	"ResumeStore.Stats":     "§8 query-counter introspection proving the idle timer does zero reads",
	"PauseInfo":             "§8 a persisted pause (item + resume_at)",
	"DuePause":              "§8 a pause whose resume_at has elapsed and is due to wake",
	"Timer":                 "§8 single-durable-wake timer over the resume store",
	"NewTimer":              "§8 constructor",
	// Timer.Run/Timer.Notify now live on the package-private generic wakeLoop
	// (the harness Timer and the prod ProdTimer share one loop, ISI-2883) —
	// promoted methods, invisible to this scanner by construction.
	"EqualJitter": "§8 equal-jitter backoff helper for resume_at derivation",

	// §2.10/§6.2-6.3 rate-limit re-route to a different-credential Agent (Story
	// 2.10 / ISI-2882). Custody-only, same discipline as reclaim (2.4) and
	// handoff (2.8): fenced RELEASE → coordinator RE-DISPATCH → §6.2 claim —
	// never a P2P lease handoff. The hold names the throttled credential's
	// OPAQUE identity (7.6) so the credentialed claim can refuse the same
	// credential while the window is live; no seat token is ever re-pointed
	// (§11.2/ADR-041) and no parameter carries worker-authored content.
	"ReroutePolicy":                           "§2.10/3.7 escalation policy (repeat attempts / long Retry-After), code-supplied",
	"ReroutePolicy.Validate":                  "§2.10/3.7 fail-open guard: rejects AfterAttempts<2 / non-positive window (ISI-3083 F4)",
	"DefaultReroutePolicy":                    "§2.10 sane default escalation policy",
	"MaxHoldWindow":                           "§2.10/3.7 upper bound on a hold's resume_at, mirrors resume.BackoffCap (ISI-3083 F5)",
	"ShouldReroute":                           "§2.10/3.7 pure verdict: does this escalated pause re-route?",
	"PickAlternateCredential":                 "§2.10/7.6 pure roster pick: an Agent credential that differs from the throttled one",
	"ProdRerouteStore":                        "§2.10 fenced-release + re-dispatch + hold store bound to the prod schema",
	"NewProdRerouteStore":                     "§2.10 constructor",
	"ProdRerouteStore.ReleaseForReroute":      "§2.10/§6.3 fenced release → todo re-dispatch → throttled-credential hold (one txn)",
	"ProdRerouteOption":                       "§2.10 functional option for the reroute store (event capture opt-in)",
	"WithRerouteOutboxCapture":                "§2.10/§17.4 co-commit a work_item/reroute_released outbox event in the release txn (emit-only)",
	"RerouteReleaseResult":                    "§2.10 outcome of a release (installed fence + idempotency marker)",
	"ErrNotRerouteCustodian":                  "§2.10 guard: only the paused Run's own holder/run may be released",
	"ErrRerouteNotInProgress":                 "§2.10 guard: a re-route re-dispatches live (in_progress) work only",
	"ProdClaimer.ClaimNextCredentialed":       "§2.10/§6.2 SKIP-LOCKED pop that skips items a live hold pins for this credential (7.6)",
	"ProdClaimer.AcquireSpecificCredentialed": "§2.10/§6.2 guarded acquire of a named item, refused while a live hold pins this credential (7.6)",

	// §6.4 Run reconcile machine's durable Store binding (Story 3.1 / ISI-2655,
	// physical integration of pkg/reconcile / ISI-2535). Custody-only: every method
	// is a fenced/step-CAS read or a co-committed advance over the coord.claim +
	// §6.5 audit + canonical §6.6 outbox record. No parameter carries worker-authored
	// content and nothing published re-enters coordination (§6.4/§17.4 no-P2P) —
	// from_step/to_step ride in a one-way outbox projection, not an agent-to-agent
	// channel.
	"ProdReconcileStore":                   "§6.4 durable reconcile Store bound to the prod coord schema",
	"NewProdReconcileStore":                "§6.4 constructor (binds one Run's claim row)",
	"ProdReconcileStore.Step":              "§6.4 read the durable reconcile_step (source of truth, AC2)",
	"ProdReconcileStore.Fence":             "§6.3 read the monotonic fence token",
	"ProdReconcileStore.Advance":           "§6.4 conditional step-CAS advance co-committing audit+outbox (AC3/AC6)",
	"ProdReconcileStore.WithTraceID":       "§17.4 bind Run.Status.TraceID into co-committed lifecycle-event payloads (emit-only, ADR-0021 D4/ISI-4386)",
	"ProdReconcileStore.WithA2AFollowGate": "ISI-4435 opt-in the follow-settlement gate: hold collecting→succeeded until the a2a follow durably settles (custody gate on the terminal advance, no content)",
	"ProdReconcileStore.Reclaim":           "§6.3 monotonic fence-first reclaim (bump + stamp reclaim_fenced_at)",
	"ProdReconcileStore.SetStep":           "§8 unguarded re-point for the Failed→Claiming retry re-entry",
	"ProdReconcileStore.AuditRows":         "§6.5 count of reconcile-advance audit rows (co-commit assertion)",
	"ProdReconcileStore.OutboxRows":        "§6.6 count of reconcile-advance outbox rows (co-commit assertion)",
	"ProdReconcileStore.Err":               "§6.4 sticky infrastructure-error accessor (requeue signal)",

	// §6.4 READ side of the durable step (ISI-2655 slice-3): the Run status
	// controller projects reconcile_step → Run.status. Read-only — no advance, no
	// audit/outbox, no agent-to-agent channel; it only reports the committed step.
	"ReconcileStepReader":                 "§6.4 read-only reader of the committed reconcile_step (status projection, AC2)",
	"NewReconcileStepReader":              "§6.4 constructor (binds the read-only step reader to the coord pool)",
	"ReconcileStepReader.StepForWorkItem": "§6.4 read the committed reconcile_step by work_item_id (status projection, AC2)",

	// §6.4 Run reconcile machine's side-effect seam (reconcile.Effects) bound to the
	// prod coord schema (Story 3.1 / ISI-2655, child ISI-2802). Custody/execution-only:
	// each effect is an at-most-once durable marker (coord.sandbox_bind / a2a_dispatch /
	// artifact) plus a §6.5 audit row, keyed by the Run's deterministic id so a §6.4
	// crash-window re-drive reattaches rather than re-applying. No parameter carries
	// worker-authored content, and nothing recorded re-enters coordination (no-P2P). The
	// physical warm-pool/A2A mechanisms are the SandboxBinder/TaskDispatcher execution
	// ports (§10.1 run-execution dispatch), NOT an agent-to-agent chat channel.
	"ProdEffects":             "§6.4 durable reconcile.Effects bound to the prod coord schema",
	"NewProdEffects":          "§6.4 constructor (binds one Run's effect markers + physical ports)",
	"ProdEffects.BindSandbox": "§6.2/§9 warm-pool bind, run_id-keyed (reattach, never re-provision)",
	"ProdEffects.Dispatch":    "§6.4/§10.1 A2A shim submit, a2a_task_id-keyed (reattach, never re-execute)",
	"ProdEffects.Collect":     "§6.1 content-addressed artifact upsert (republish, never dupe)",
	"ProdEffects.Terminal":    "§6.5 record the terminal transition (at-most-once per committed advance)",
	"ProdEffects.Err":         "§6.4 sticky infrastructure-error accessor (requeue signal)",
	"SandboxBinder":           "§9 physical warm-pool bind port (custody/execution, run-id only)",
	"TaskDispatcher":          "§10.1 physical A2A shim submit port (run-execution dispatch, no content)",
	"RunCredentialWriter":     "ADR-0007 topology-2 Bind-path task-io credential delivery port (custody/execution, run-id + sandbox_ref only, no content)",

	// §8.7c build-snapshot capture at Collecting (Story 8.7c / ISI-2903). At Collecting
	// ProdEffects additionally upserts a content-addressed kind='build-snapshot' artifact
	// so a COMPLETED Run still serves its build read-model (live:false). Custody-only: the
	// snapshotter reads the Run's OWN worktree git-natively (read-only) and returns a
	// content hash + summary meta — no worker-authored content, nothing re-enters
	// coordination (no-P2P). A capture failure is a legible audit row, never a channel.
	"BuildSnapshot":                       "§8.7c content-addressed build-snapshot (uri/sha256 + summary meta)",
	"BuildSnapshotter":                    "§8.7c read-only worktree capture seam (custody/execution, no content)",
	"NewBuildbrowserSnapshotter":          "§8.7c constructor binding the git read-model to one Run's worktree",
	"ProdEffects.WithSnapshotter":         "§8.7c opt-in the build-snapshot capture at Collecting (custody-only)",
	"ProdEffects.WithRunCredentialWriter": "ADR-0007 opt-in the Bind-path task-io Secret delivery (custody-only)",

	// M1.2 sandbox-ref surface (ISI-4128): the observer is notified of the
	// bound sandbox_ref under the same at-most-once gating as the credential
	// writer — run-id + ref only, no content; the impl patches the operator-side
	// Run status. Custody-only, no agent-to-agent channel.
	"SandboxRefObserver":                 "M1.2/ISI-4128 Bind-path sandbox_ref notification port (custody/execution, run-id + ref only)",
	"ProdEffects.WithSandboxRefObserver": "M1.2/ISI-4128 opt-in the sandbox_ref surface at Bind (custody-only)",

	// Story 3.7 prod resume binding (resumeprod.go, ISI-2883): the uuid-keyed
	// scheduled-resume surface — custody/schedule operations on the pause
	// episode row, no agent-to-agent channel.
	"ProdResumeStore":           "§8 tier-2 scheduled resume bound to coord.run_pause (custody/schedule)",
	"NewProdResumeStore":        "§8 constructor (uuid-keyed pause-episode store, migration 0009)",
	"DefaultProdResumeConfig":   "§8 v1 policy + the production Pause table binding",
	"ProdResumeStore.Pause":     "§8 record/refresh the single durable pause episode (resume_at)",
	"ProdResumeStore.Pending":   "§8 pending-episode probe (the driver's park guard)",
	"ProdResumeStore.NextWake":  "§8 earliest pending resume_at (the single wake derivation)",
	"ProdResumeStore.ResumeDue": "§8 exactly-once SKIP LOCKED claim of due episodes",
	"ProdResumeStore.Stats":     "§8 statement counters (the no-polling proof surface)",
	"ProdResumeStore.DB":        "§8 backing handle accessor (same surface as ResumeStore.DB)",
	"ProdDuePause":              "§8 one claimed resume: real coord uuids + attempt + resume_at",
	"ProdTimer":                 "§8 the production single-wake scheduler (uuid instantiation)",
	"NewProdTimer":              "§8 constructor (wake loop + OnDue re-entry callback)",

	// §6.3 background crash-safe reclaim sweeper (Story 2.4 / ISI-3104): a
	// periodic scan that reclaims expired leases the same custody way ClaimNext
	// does opportunistically — one data-modifying CTE co-commits the monotonic
	// fence bump (fences the dead holder), the reclaim_fenced_at stamp + holder/
	// lease release, and work_item→open, under FOR UPDATE OF claim SKIP LOCKED.
	// Custody-only: no parameter carries worker-authored content, the loop is
	// stateless (crash-safe re-derivation from durable claim state), and the
	// OnReclaim callback is the §6.3 resource-layer fence seam, not an A2A channel.
	"SweepConfig":                            "§6.3 sweeper config (interval/batch/jitter), code-supplied",
	"DefaultSweepConfig":                     "§6.3 sane default sweeper config",
	"Reclaimed":                              "§6.3 one reclaimed lease (item + fenced holder), custody record",
	"SweepStore":                             "§6.3 durable expired-lease reclaim store bound to coord.claim",
	"NewSweepStore":                          "§6.3 constructor",
	"NewSweepForTest":                        "§6.3 chaos-harness constructor (int-keyed schema)",
	"SweepStore.ReclaimExpired":              "§6.3 fence-first batch reclaim of expired leases (CTE, SKIP LOCKED)",
	"SweepStore.Scans":                       "§6.3 scan-counter introspection for tests/ops",
	"SweepStore.DB":                          "§6.3 harness handle accessor",
	"Sweeper":                                "§6.3 the periodic reclaim loop (stateless, crash-safe)",
	"NewSweeper":                             "§6.3 constructor (store + metrics + OnReclaim fence callback)",
	"Sweeper.Run":                            "§6.3 run the periodic scan until context cancellation",
	"SweeperMetrics":                         "§6.3 sweeper metrics sink interface (cycle/reclaim/duration)",
	"PrometheusSweeperMetrics":               "§6.3 Prometheus metrics sink for the sweeper",
	"NewPrometheusSweeperMetrics":            "§6.3 constructor",
	"PrometheusSweeperMetrics.IncSweepCycle": "§6.3 count one completed sweep cycle",
	"PrometheusSweeperMetrics.AddSweepReclaims":     "§6.3 add the reclaims from one cycle",
	"PrometheusSweeperMetrics.ObserveSweepDuration": "§6.3 record one sweep-cycle duration",
	"PrometheusSweeperMetrics.Signals":              "§6.3 emitted metric names (NFR-OBS3 cardinality proof)",

	// §13.3 blocked-by gauge (ISI-2916): a bounded, periodically-sampled count of
	// the blocked population (work_item.blocked_reason IS NOT NULL). Not an
	// agent-to-agent channel — a read-only observability sink + its one COUNT.
	"BlockedMetrics":                      "§13.3 blocked-by gauge sink interface",
	"NewPrometheusBlockedMetrics":         "§13.3 constructor",
	"PrometheusBlockedMetrics":            "§13.3 Prometheus sink for the blocked-by gauge",
	"PrometheusBlockedMetrics.SetBlocked": "§13.3 set the current blocked-item count",
	"PrometheusBlockedMetrics.Signals":    "§13.3 emitted metric names (NFR-OBS3 cardinality proof)",
	"SweepStore.CountBlocked":             "§13.3 read half — count work items with blocked_reason IS NOT NULL",
	"Sweeper.SetBlockedSampler":           "§13.3 wire the blocked-by gauge sampler onto the sweep loop",

	// NFR-5 per-phase timing observability (ISI-4490 / E7). Not a chat channel:
	// EmitPhaseTransition records a state_transition it did NOT author as a span
	// + BOUNDED metrics (no work_item.ref label — the cardinality firewall). It
	// carries no worker content and mutates no custody; it is the read-only
	// telemetry twin of the state_transition audit row.
	"PhaseTransitionEvent":                        "NFR-5 one phase transition, the emitter input value",
	"PhaseMetrics":                                "NFR-5 phase-timing metrics sink interface (bounded labels)",
	"PrometheusPhaseMetrics":                      "NFR-5 Prometheus phase-timing sink",
	"NewPrometheusPhaseMetrics":                   "NFR-5 constructor",
	"PrometheusPhaseMetrics.IncPhaseTransition":   "NFR-5 count one transition on a (from,to,initiator) edge",
	"PrometheusPhaseMetrics.ObservePhaseDuration": "NFR-5 record time-in-phase seconds",
	"PrometheusPhaseMetrics.Signals":              "NFR-5 emitted metric names (cardinality proof)",
	"SetPhaseMetrics":                             "NFR-5 install the process phase-metrics emitter at bootstrap",
	"EmitPhaseTransition":                         "NFR-5 emit the per-phase timing span + bounded metrics",

	// §8.6/§13 human board-lane status transition (Story 8.14a / ISI-2909, gap
	// ISI-2876). The Kanban board is a PROJECTION of work_item.state; this is the
	// write path for a HUMAN to move a card between lanes. Custody-only in the
	// FR-B3 sense: it changes a work_item's own lane + writes a §6.5 audit row,
	// carries NO worker-authored content, and — ADR-037 — holds no claim and bumps
	// no fence (audit fence_token NULL, the claim untouched). Not an agent channel:
	// agents hand off via comment + Complete (§6.1/§2.8), never through this op.
	"StateTransition":                 "§8.6 outcome of a human lane move (from/to lane projection, read-only)",
	"ErrInvalidState":                 "§8.6 guard: target is not one of the pinned board lanes (→400)",
	"ErrWorkItemNotFound":             "§12.1 guard: item outside the caller's Team scope is 404-not-403",
	"ErrStateConflict":                "§8.6 guard: fromState precondition missed / already in target lane (→409)",
	"ErrTransitionNotAllowed":         "§8.6 guard: valid target but move not in the authored phase-transition graph (→422, ISI-4455)",
	"HumanStateStore":                 "§8.6/§13 human board-lane transition store bound to the prod schema",
	"NewHumanStateStore":              "§8.6 constructor",
	"HumanStateStore.TransitionState": "§8.6/§6.5 conditional lane CAS + audit, no-fence (ADR-037), Team-scoped",
	// §8.6/§6.5 AGENT-initiated lane move (ISI-3601 S2 update-status): the SAME
	// custody-only lane CAS + audit as the human op, differing only in audit
	// initiator="agent"; own-run only (token-scoped, teamID ""). Not a channel —
	// a card's own lane change carries no worker-authored content (§6.1/§8.4).
	"HumanStateStore.AgentTransitionState": "§8.6/§6.5 agent-initiated lane CAS + audit (initiator=agent), own-run",

	// §6.1/§8.6 human work-item CREATE + FIELD-EDIT (S3, ISI-3959): the write
	// siblings of the lane transition. Create authors a card in the default entry
	// lane; edit changes title/body/parent only (state stays on the lane path).
	// Both are custody ops (§6.5 audit, no-fence ADR-037, Team-scoped), NOT an
	// agent-to-agent channel — a card's fields carry no worker-authored handoff.
	"WorkItemRecord":                        "§6.1 persisted work-item a create/edit returns (board projection columns, read-only)",
	"IssueLocalRecord":                      "§13 enriched read model for the GitHub-issue treated-card join (ISI-5678): work-item id + state + assignee_agent, read-only, no handoff channel",
	"CreateWorkItemInput":                   "§6.1 human create input (project/team/parent/title/body/priority/workMode/labels + provenance)",
	"UpdateWorkItemInput":                   "§6.1 human field-edit input (title/body/parent pointers + optimistic guard)",
	"ErrInvalidWorkItem":                    "§6.1 guard: malformed create/edit (empty title, self/cyclic parent) (→400)",
	"WorkItemWriteStore":                    "§6.1/§13 human work-item create+edit store bound to the prod schema",
	"NewWorkItemWriteStore":                 "§6.1 constructor",
	"WorkItemWriteStore.CreateWorkItem":     "§6.1/§6.5 insert in default entry lane + audit, no-fence, Team-scoped",
	"WorkItemWriteStore.UpdateWorkItem":     "§6.1/§6.5 conditional field CAS (expectedUpdatedAt) + audit, Team-scoped",
	"WorkItemWriteStore.AppendHumanComment": "§6.1/§6.5 human comment append + audit, Team-scoped (ISI-4406); server-stamped author, existence-hiding 404; ISI-4495 comment-triggered re-dispatch — parked+unheld lane advance to todo in the same txn (never backlog/terminal/live-run)",
	"HumanCommentOutcome":                   "§6.1/§6.5 the ISI-4406 comment result (embedded TaskComment) + the ISI-4495 re-dispatch outcome (ReTriggered/fromState/toState) — a read-only result value, not a channel",

	// ADR-0024 (ISI-4735, origin ISI-4711): the AGENT-authored, capability-verified,
	// custody-scoped create/edit entry — a SEPARATE trusted lane from the human-only
	// HTTP board wall, reachable only from the MCP tool edge after it verifies the
	// `work_item.author` capability. NOT an agent-to-agent channel: authoring a
	// sub-ticket + assigning it via RequestDispatch is handoff = create/state change
	// on work_item (§6.1, §8.4), never a worker-to-worker message.
	"AgentAuthorMaxDepth":                          "ADR-0024 §4.3 fan-out depth cap (epic→story→task→subtask)",
	"AgentAuthorRunBudget":                         "ADR-0024 §4.3 per-run create budget",
	"ErrAgentAuthorRootDenied":                     "ADR-0024 §4.1 guard: agent create with no parent — root items stay human-only (→400)",
	"ErrAgentAuthorNotInCustody":                   "ADR-0024 §4.1 guard: target not held by the agent (existence-hiding, →404/403)",
	"ErrAgentAuthorDepthExceeded":                  "ADR-0024 §4.3 guard: child depth over the cap (→400)",
	"ErrAgentAuthorRunBudgetExceeded":              "ADR-0024 §4.3 guard: run over its create budget (→400)",
	"AgentCreateWorkItemInput":                     "ADR-0024 §5 agent sub-ticket create input (parent/title/body/attrs + server-stamped agent identity)",
	"AgentUpdateWorkItemInput":                     "ADR-0024 §5 agent field-edit input (title/body/parent pointers + optimistic guard + agent identity)",
	"WorkItemWriteStore.AgentCreateWorkItem":       "ADR-0024 §4/§5 custody-scoped agent sub-ticket create + honest agent audit, depth/run-budget bounded",
	"WorkItemWriteStore.AgentUpdateWorkItem":       "ADR-0024 §4/§5 custody-scoped (item+descendants) agent field CAS + honest agent audit",
	"WorkItemWriteStore.RunHeldWorkItem":           "ADR-0024 §4/ISI-5244 read-only custody lookup — returns the work item a Run holds in live custody (holder set + lease live); server-side source of the coordinator's own in-custody UUID used to DEFAULT work_item_create parent_id when a decomposing agent omits it. Read-only, no-fence, not an agent-to-agent channel; ('' ,nil) keeps root-human-only when the run holds nothing",
	"AgentChangeWorkItemStatusInput":               "ADR-0025 §1 agent lane-move input (constrained target + from-state CAS + server-stamped agent identity)",
	"ErrAgentStatusTargetNotAllowed":               "ADR-0025 §3 guard: target outside the constrained agent set — done/cancelled/backlog/phase lanes are human-owned (→400)",
	"ErrAgentStatusTerminalSource":                 "ADR-0025 §3 guard: a terminal item never moves by agent hand; reopening is human (→400)",
	"IsValidHumanState":                            "§8.6 board-state membership read (ADR-0025): propose-time target validation so a status_change proposal is never confirmable-but-doomed",
	"WorkItemWriteStore.AgentChangeWorkItemStatus": "ADR-0025 §1/§3 custody-scoped (item+ancestors) agent lane CAS constrained to todo|in_progress|in_review, honest agent audit; state change on work_item only — not an agent-to-agent channel (§6.1/§8.4)",

	// ISI-4750 E4 (ISI-4776): the SYSTEM-authored, dedup-idempotent PR-review
	// create used by the review-automation dispatch adapter. A THIRD writer,
	// distinct from the human-only board wall and the ADR-0024 agent-authoring
	// lane: authored under the SYSTEM principal the caller passes (never an agent
	// identity, per D1 / ISI-4711), reusing the same §6.1/§6.5 insert+audit shape
	// as CreateWorkItem. NOT an agent-to-agent channel — a system-executed standing
	// policy materialising one review work item; the dedup label is the only mark.
	"EnsureReviewWorkItemInput":                  "ISI-4750 E4 idempotent review-item create input (project/team/title/body + required SYSTEM principal + dedup label)",
	"EnsureReviewWorkItemResult":                 "ISI-4750 E4 create-if-absent outcome (item record + Created inserted-vs-found discriminator; State enables self-heal of a stuck-backlog orphan)",
	"WorkItemWriteStore.EnsureReviewWorkItem":    "ISI-4750 E4/§6.1/§6.5 create-if-absent PR-review item under SYSTEM principal, atomic on (project,dedupLabel) via pg_advisory_xact_lock — closes the level-triggered reconcile double-create race; no-fence, Team-scoped",
	"EnsureCIFailureWorkItemInput":               "ISI-5595 WS-C idempotent CI-failure triage-item create input (project/team/title/body + required SYSTEM principal + dedup label); sibling of EnsureReviewWorkItemInput",
	"EnsureCIFailureWorkItemResult":              "ISI-5595 WS-C create-if-absent outcome (item record + Created inserted-vs-found discriminator; State enables self-heal of a stuck-backlog orphan)",
	"WorkItemWriteStore.EnsureCIFailureWorkItem": "ISI-5595 WS-C/§6.1/§6.5 create-if-absent CI-failure triage item under SYSTEM principal, atomic on (project,dedupLabel) via pg_advisory_xact_lock — closes the level-triggered reconcile double-create race; no-fence, Team-scoped; audit source:ci-failure",

	// ADR-0022 board dispatch (ISI-4411): the human "assign agent → start Run"
	// custody op. Records the human's pre-run agent choice as durable INTENT on
	// the work item (requested_agent, mig 0021) + advances the lane backlog→todo
	// so the existing operator Intake sweep mints the Run — NOT an agent-to-agent
	// channel: the intent is a human decision on the work_item, consumed by the
	// operator, exactly the §6.1/§8.6 board custody surface. The agent-∈-Team
	// resolver (TeamAgentResolver) is the §D4 authorization seam, not a chat path.
	"ErrAgentNotInTeam":                     "§8.6/D4 guard: requested agent not in owning Team composition (→403)",
	"TeamAgentResolver":                     "§D4 seam: list a Team's agent composition (agent-∈-Team authority), k8s-backed",
	"RequestDispatchInput":                  "§8.6 human dispatch input (workItem/agent/team-scope + provenance)",
	"WorkItemDispatchResult":                "§8.6 dispatch outcome (backlog→todo advance + chosen agent)",
	"WorkItemDispatchStore":                 "§8.6/§13 human board dispatch store bound to the prod schema",
	"NewWorkItemDispatchStore":              "§8.6 constructor (db + Team-agent resolver)",
	"WorkItemDispatchStore.RequestDispatch": "§8.6/§6.5 agent-∈-Team check + intent write + backlog→todo CAS + audit, no-fence, Team-scoped",

	// ISI-5295: a dispatch ErrStateConflict carries a machine-readable reason so
	// the HTTP shell + console render branch-appropriate copy (live run vs stale
	// projection vs undispatchable lane) instead of one generic "moved underneath
	// you". NOT a new channel — it is diagnostic metadata on the existing §8.6 409.
	"DispatchConflictReason":         "ISI-5295 §8.6 classification of a dispatch 409 for precise console copy",
	"ConflictReasonLiveRun":          "ISI-5295 §8.6 reason: a LIVE run holds the checkout (kill it to re-run)",
	"ConflictReasonConcurrentChange": "ISI-5295 §8.6 reason: lane slipped between lock read and CAS (re-sync + retry)",
	"ConflictReasonNotDispatchable":  "ISI-5295 §8.6 reason: item sits in a lane no dispatch verb handles (fail closed)",
	"DispatchConflictError":          "ISI-5295 §8.6 ErrStateConflict carrying a Reason; errors.Is(ErrStateConflict) holds",
	"DispatchConflictError.Error":    "ISI-5295 §8.6 error string (byte-compatible with the old %w-wrapped form)",
	"DispatchConflictError.Is":       "ISI-5295 §8.6 makes the reason-tagged conflict satisfy errors.Is(ErrStateConflict)",
	"DispatchConflict":               "ISI-5295 §8.6 extracts the Reason from a dispatch conflict error for the HTTP shell",

	// ADR-0024 §5 (ISI-4741): the AGENT-facing half of the board dispatch — the
	// PM→implementer handoff. NOT an agent-to-agent channel: it adds one custody
	// gate (caller holds the item or an ancestor) then delegates to the single-
	// sourced RequestDispatch, so the handoff still lands as a coord dispatch
	// (requested_agent intent + backlog→todo CAS + agent-∈-Team guard), never a
	// message. Provenance is honestly stamped initiator=agent.
	"AgentRequestDispatchInput":                  "ADR-0024 §5 agent dispatch input (workItem/assignee + server-stamped agent identity + team scope)",
	"WorkItemDispatchStore.AgentRequestDispatch": "ADR-0024 §5 custody-gated PM→implementer handoff; delegates to RequestDispatch (initiator=agent), inherits agent-∈-Team",

	// §6.1 shared richer work-item read + sanctioned comment append (ISI-3601 S2,
	// designed once with S1/ISI-3600). ReadTaskDetail is a READ of a card's own
	// content + claim/fence state; AppendComment is the SANCTIONED handoff half
	// (a provenanced coord.comment, author server-supplied) — the same §6.1
	// surface RecordComment already pins. Neither is an agent-to-agent channel.
	"ReadTaskDetail":                        "§6.1 shared richer read of one work item + its claim/fence state (S1 push / S2 pull)",
	"AppendComment":                         "§6.1 append a provenanced coord.comment (sanctioned handoff half, server-authored author)",
	"AppendInitialFindings":                 "§6.1/§6.5 append a provenanced coord.comment + co-commit ONE 'initial_findings_authored' audit row (ADR-0029 Option B, ISI-5603) — sanctioned early-note half, author/run server-supplied; not an agent-to-agent channel",
	"AppendProgress":                        "§6.1 append a provenanced kind='progress' coord.comment (ISI-7094) — a run sub-step the ProgressMirror mirrors; stored but excluded from the default thread, author/run server-supplied; not an agent-to-agent channel",
	"AppendSummary":                         "§6.1 append a provenanced kind='summary' coord.comment (ISI-7094) — the run's single end-of-run recap settle counts toward the exactly-one-summary invariant, author/run server-supplied; not an agent-to-agent channel",
	"LiveCommentEventType":                  "§6.6/ISI-7274 the `ticket_comment` outbox event_type of the durable-comment liveness echo — a projection row the apiserver run-event projector fans to the per-run SSE hub so the ticket page materializes the final comment live; transient liveness signal, never a write or an agent-to-agent channel",
	"LiveCommentEcho":                       "§6.6/ISI-7274 the payload envelope of the `ticket_comment` echo — the durable coord.comment triple (author/body/at) plus workItemId/runId/kind, a read projection of an already-committed row; not an agent-to-agent channel",
	"CaptureLiveCommentEcho":                "§6.6/ISI-7274 best-effort post-commit capture of the `ticket_comment` echo onto coord.outbox (ISI-7274): a liveness projection of a DURABLE comment that already committed — never a dispatch, never a lane change, never an agent-to-agent channel (the durable row stays §6.1's record; a lost echo costs liveness only)",
	"ReadRunActivity":                       "§6.1 read the kind='progress' rows (run sub-steps) the default thread excludes (ISI-7094) — the console per-run Activity feed backing query, read-only",
	"TaskDetail":                            "§6.1 the richer work-item read projection (title/body/state/comments/fence, read-only)",
	"TaskComment":                           "§6.1 one append-only provenanced note on a work item (read projection)",
	"CommentRef":                            "§6.1 a structured ticket LINK carried on a comment (ISI-5214) — the `#`-picker's work-item reference (UUID + title), read projection / durable link metadata, never a dispatch or agent-to-agent channel",
	"AgentCommentInput":                     "§6.1/ADR-0024 agent-authored comment input (ISI-7220 B3): provenanced note + ticket links + agent mentions; mentions are durable roster-validated references — never a dispatch, never an agent-to-agent channel (FR-B3)",
	"WorkItemWriteStore.AgentAppendComment": "§6.1/ADR-0024 §4 append one custody-scoped agent comment (refs resolved in-project, mentions persisted as metadata) + §6.5 audit, no lane nudge, no dispatch (ISI-7220 B3)",

	// M1.5 agent change reporting + board read models (ISI-4131, epic ISI-4126):
	// the run's change SUMMARY — commit SHAs / PR links — appended to its OWN card
	// (coord.change_ref, migration 0015), plus the board-side reads that surface
	// comments + status history + change refs. Custody/reporting only: a change
	// ref is provenance (kind/ref/summary, author server-supplied from the run
	// token) — the same §6.1 shape AppendComment pins, not an agent-to-agent
	// channel; the reads are Team-scoped projections of a card's own content.
	"ChangeKindCommit":                         "§6.1 change-ref kind enum: commit (M1.5 tight enum, migration 0015)",
	"ChangeKindPullRequest":                    "§6.1 change-ref kind enum: pull_request (M1.5 tight enum, migration 0015)",
	"ValidChangeKinds":                         "§6.1 closed change-ref kind set (widening is a forward migration)",
	"ErrInvalidChangeRef":                      "§6.1 guard: change-report kind/ref malformed (→400)",
	"ChangeRef":                                "§6.1 one append-only provenanced change ref on a card (read projection)",
	"AppendChangeRef":                          "§6.1 append a provenanced coord.change_ref + §6.5 audit (sanctioned M1.5 report half, author server-supplied)",
	"RunPhaseClaiming":                         "§6.5 run-phase chip token: claiming (ISI-5746/ADR-0032 journal enum, migration 0037)",
	"RunPhaseRunning":                          "§6.5 run-phase chip token: running (ISI-5746/ADR-0032 journal enum, migration 0037)",
	"RunPhaseComplete":                         "§6.5 run-phase chip token: complete (ISI-5746/ADR-0032 journal enum, migration 0037)",
	"RunPhaseFailed":                           "§6.5 run-phase chip token: failed (ISI-5746/ADR-0032 journal enum, migration 0037)",
	"ValidRunPhases":                           "§6.5 closed run-phase chip-token set (widening is a forward migration)",
	"ErrInvalidRunPhaseTransition":             "§6.5 guard: run phase-transition input malformed (→400)",
	"ErrRunPhaseEdgeSuppressed":                "§6.5 journal guard (ISI-7541): uncertified backward phase edge suppressed — crash-path flap, not retry history",
	"RunPhaseTransition":                       "§6.5 one observed Run phase edge — input to the append-only journal write (ISI-5744 WS-1)",
	"RecordRunPhaseTransition":                 "§6.5 append-only Run phase-transition journal write (ADR-0032; derived from Run CR, not work_item; sanctioned, no update/delete path)",
	"RetryReclaimSinceLastPhaseEdge":           "§6.3/§8 reclaim oracle for backward journal edges (ISI-7539): read-only EXISTS over audit_log retry_lap_entered vs the run's last journaled edge; custody verdict, no write)",
	"BoardItem":                                "§13 one board card projection (state/holder/thread counts, read-only)",
	"StatusChange":                             "§6.5 one state_transition audit row projected for the thread (read-only)",
	"WorkItemThread":                           "§6.1/§6.5 ticket thread read: detail + recent status history (read-only)",
	"WorkItemReadStore":                        "§13 board read store (card list + ticket thread) bound to the prod schema",
	"NewWorkItemReadStore":                     "§13 constructor",
	"WorkItemReadStore.ListWorkItems":          "§13 per-Project card list, Team-scoped (404 existence-hiding)",
	"WorkItemReadStore.ListReviewItems":        "§13 cross-Project in_review card list, Team-scoped (admin→fleet) — the ADR-0026 §3.2 review arm of the Needs-Human-Decision read; custody-free board projection, read-only",
	"ReviewItem":                               "§13 one in_review card projected cross-Project (id/projectUID/title/updatedAt/assignee) for the ADR-0026 §3.3 run-join; read-only",
	"WorkItemReadStore.ReadWorkItemThread":     "§6.1/§6.5 one ticket's thread (comments/history/change refs), Team-scoped",
	"WorkItemReadStore.ReadWorkItemActivity":   "§6.1 one ticket's kind='progress' feed (run sub-steps) the thread excludes (ISI-7094) — the console per-run Activity expander backing read (ISI-7095), Team-scoped, read-only",
	"WorkItemReadStore.ProjectStatusSnapshots": "§6.5 project status-history rollup: daily per-status snapshots reconstructed from state_transition audit rows, Team-scoped (ISI-4509 read-only)",
	"WorkItemReadStore.FleetStatusSnapshots":   "§6.5 fleet/Team-wide status-history rollup: daily per-status snapshots across every board Project in scope, Team-scoped (admin→fleet), read-only — the ISI-5706 WS-1c generalization of ProjectStatusSnapshots (project_id filter dropped)",
	"WorkItemReadStore.FleetRunPhaseSnapshots": "§6.5 fleet/Team-wide run-phase-history rollup: daily per-run-phase snapshots reconstructed from the coord.run_phase_transition journal (migration 0037), Team-scoped (admin→fleet), read-only — the ISI-5744 WS-3 (ISI-5750) run-side mirror of FleetStatusSnapshots",
	"WorkItemReadStore.FindWorkItemByLabel":    "§13 label-keyed existence read for create-if-absent idempotency (ISI-4757/ISI-4766), Team-scoped (404 existence-hiding), read-only",
	"WorkItemReadStore.FindIssueLocalByLabel":  "§13 label-keyed enriched read for the GitHub-issue treated-card join (ISI-5678): LEFT JOINs coord.claim for assignee_agent, Team-scoped (404 existence-hiding), read-only",
	"WorkItemReadStore.WorkItemProject":        "§12.1 one work item's owning-project UID + title, Team-scoped (404 existence-hiding), read-only — DB-backed half of the discussion ticket-reference resolver (ISI-5165 seam / ISI-5170)",
	"WorkItemProjectRef":                       "§12.1 owning-project UID + authoritative title returned by WorkItemProject; lets the discussion ticket-ref resolver drop out-of-project links and canonicalize chip labels (ISI-5170)",
	"StatusSnapshot":                           "§6.5 one day's point-in-time per-status count for the overview stacked-area chart (read-only, ISI-4509)",

	// §10 pause/resume + §11 per-user credentials + §7.2 credentialLifecycle
	// (Stories 7.4+7.6 / ISI-2898, gap ISI-2876). Reuses the 2.11/3.7 resume
	// machinery, keyed on the per-user credential (attribution, 7.6) with a
	// legible reason family (7.4). Custody-only: an episode names a credential
	// and moves a Run into a Paused(reason) step + one §6.6 outbox event;
	// ApplyCredentialSignal co-commits the three facts in ONE txn (AC6). No
	// parameter carries worker-authored content, nothing published re-enters
	// coordination (§17.4 no-P2P) — the shim signal is a lifecycle observation,
	// not an agent-to-agent channel. SelectAlternate/EarliestResume are the pure
	// read-side advisories the §2.10 re-route consumes.
	"CredentialPauseStore":                 "§10/7.6 per-credential pause/resume ledger (single-wake, no polling)",
	"NewCredentialPauseStore":              "§10 constructor",
	"NewCredPauseForTest":                  "§10 chaos-harness constructor (self-contained schema)",
	"CredPauseConfig":                      "§10 credential-pause store config (backoff/jitter), code-supplied",
	"DefaultCredPauseConfig":               "§10 sane default credential-pause config",
	"CredPauseReason":                      "§7.4 legible pause reason family (rate_limited|expired|rotated|unreachable)",
	"CredPauseReason.Valid":                "§7.4 fail-closed reason guard",
	"CredPauseReason.TimerResumed":         "§7.4 resume-mode split: timer (rate_limited) vs refresh",
	"CredentialClass":                      "§11 story-pinned credential model tag (claude_oauth|api_key|byo_endpoint)",
	"CredentialClass.Valid":                "§11 fail-closed class guard",
	"CredentialRef":                        "§11 per-user credential identity (the attribution key), code-supplied",
	"CredPauseRequest":                     "§10 one credential-lifecycle observation to record (custody-only)",
	"CredPauseInfo":                        "§10 durable outcome of a credential pause (reason + resume horizon)",
	"CredDuePause":                         "§8 a credential pause whose resume_at elapsed and is due to wake",
	"CredPauseView":                        "§2.10/8.6 advisory read of a held credential (reason + horizon, read-only)",
	"CredentialPauseStore.PauseCredential": "§10 persist/refresh a credential pause episode",
	"CredentialPauseStore.ResumeOnRefresh": "§7.4 clear a refresh-mode hold when fresh material lands (idempotent)",
	"CredentialPauseStore.ResumeDue":       "§8 pop credential pauses whose resume_at has elapsed (SKIP LOCKED)",
	"CredentialPauseStore.NextWake":        "§8 re-derive the next durable timer wake from resume_at",
	"CredentialPauseStore.PausedSet":       "§2.10/8.6 read the pending held set (advisory projection)",
	"CredentialPauseStore.DB":              "§10 harness handle accessor",
	"ReasonRateLimited":                    "§7.6 reason: subscription throttled (timer resume)",
	"ReasonCredentialExpired":              "§7.4 reason: credential expired (refresh resume)",
	"ReasonCredentialRotated":              "§7.4 reason: credential rotated (refresh resume)",
	"ReasonEndpointUnreachable":            "§7.4/7.5 reason: BYO endpoint unreachable (refresh resume)",
	"ReasonCredentialRequired":             "§4/§5 (WS-9 S5 go-live gate, ISI-5849) reason: gated skill's credential type unmaterialized — pre-dispatch admission hold (refresh resume)",
	"ClassClaudeOAuth":                     "§7.2 credential class: per-user Claude OAuth seat token",
	"ClassAPIKey":                          "§7.3 credential class: long-lived provider API key",
	"ClassBYOEndpoint":                     "§7.5 credential class: BYO/Ollama endpoint URL (+ optional token)",
	"SelectAlternate":                      "§2.10/7.6 pure re-route advisory: pick an unheld credential",
	"EarliestResume":                       "§2.10 pure scheduling hint: earliest timer horizon in the held set",
	"ApplyCredentialSignal":                "§10/7.4 atomic shim-signal applier (episode + guarded step + §6.6 outbox, one txn)",
	"ApplyResult":                          "§10 outcome of an applied signal (episode + whether the step moved)",
	"CredentialSignal":                     "§7.2 one credentialLifecycle observation from the shim (custody-only, code-supplied)",
	"CredentialEvent":                      "§7.2 the lifecycle event kind (expired|rotated|rate_limited|unreachable)",
	"EventExpired":                         "§7.2 lifecycle event: token no longer authenticates",
	"EventRotated":                         "§7.2 lifecycle event: Secret rotated mid-Run",
	"EventRateLimited":                     "§7.2 lifecycle event: provider throttle (Retry-After)",
	"EventUnreachable":                     "§7.2/7.5 lifecycle event: BYO endpoint not answering",
	"SignalStep":                           "§7.4 pure map: lifecycle event → durable Paused(reason) step",
	"EventReason":                          "§7.4 pure map: lifecycle event → ledger reason",

	// §3.3 operator-kill custody surface (Story 3.3/8.4 / ISI-2884, gap
	// ISI-2876). CancelEnter (apiserver) moves a running-ish claim → cancelling
	// fence-first; CancelFinish (operator drive loop) commits cancelling →
	// cancelled after the sandbox teardown; Due lists the cancelling backlog for
	// the kill sweep. Custody-only: every op co-commits the fence bump + checkout
	// release + §6.5 audit + §6.6 outbox in one txn, carries NO worker-authored
	// content, and never opens an agent channel — kill is a human/operator custody
	// transition on the claim, not a handoff.
	"CancelOutcome":                         "§3.3 outcome of a kill transition (accepted|conflict|terminal|missing)",
	"CancelAccepted":                        "§3.3 outcome: claim moved to cancelling (fence bumped, checkout released)",
	"CancelConflict":                        "§3.3 outcome: expected fence no longer held (retry lap / concurrent kill)",
	"CancelTerminal":                        "§3.3 outcome: Run already terminal — kill is a no-op",
	"CancelMissing":                         "§3.3 outcome: no claim row exists for the work item",
	"CancelState":                           "§3.3 claim snapshot the kill API reads before entering (fence/step/holder)",
	"ProdCancelStore":                       "§3.3 operator-kill custody store bound to coord.claim",
	"NewProdCancelStore":                    "§3.3 constructor (uuid-keyed kill store)",
	"ProdCancelStore.State":                 "§3.3 read the claim snapshot before a kill (fence-first precondition)",
	"ProdCancelStore.CancelEnter":           "§3.3 fence-first running-ish → cancelling (kill-side entry)",
	"ProdCancelStore.CancelFinish":          "§3.3 guarded cancelling → cancelled after teardown (operator-side finish)",
	"ProdCancelStore.Due":                   "§3.3 list work items parked at cancelling (the kill sweep's backlog)",
	"ProdCancelStore.ReconcileTerminalLane": "§6.5 kill reconciliation: settle a wedged in-progress work-item lane in one tx when all Run CRs are terminal — custody op (ISI-8155)",

	// ADR-0020 (ISI-4348-S1) durable a2a follow-settlement marker: a custody
	// annotation on coord.a2a_dispatch + its §6.5 audit, NOT an agent-to-agent
	// channel — settlement is a post-terminal marker on the follow goroutine.
	"ProdSettler":                              "ADR-0020 §2.2 durable a2a follow-settlement writer bound to coord.a2a_dispatch",
	"NewProdSettleWriter":                      "ADR-0020 §2.2 constructor (follow-settlement marker writer)",
	"ProdSettler.Settle":                       "ADR-0020 §2.2 at-most-once settled_at/settle_outcome marker + a2a_settled audit (§6.5)",
	"ProdSettleReader":                         "ADR-0020 §2.3 durable follow-settlement reader for the restart-safe reaper (ISI-4348-S2)",
	"NewProdSettleReader":                      "ADR-0020 §2.3 constructor (follow-settlement marker reader)",
	"ProdSettleReader.Settled":                 "ADR-0020 §2.3 indexed EXISTS over idx_a2a_dispatch_settled: has this run's follow settled?",
	"ProdSettleReader.SettledForWorkItem":      "ADR-0020 §2.4 (ISI-4403) S3 read path: (dispatched, settled) by work_item_id for the Run status finalize-window hold",
	"ProdSettleReader.RunFollowOutcome":        "ISI-4435 latest-lap (dispatched, settled, outcome) by run_id for the drive-loop terminal gate + death-path guard (read-only, no content)",
	"ProdSettleReader.FailureCauseForWorkItem": "ISI-7498 WS-A terminal-failure cause by work_item_id (a2a settle outcome, else gone-sandbox reap reason) for the Run status Failed message (read-only, no agent-to-agent content)",
	"A2AFollowGateOpen":                        "ISI-4435 pure predicate: may the terminal collecting→succeeded advance commit given the latest lap's settlement (custody decision, no content)",
	"SettleOutcomeSucceeded":                   "ADR-0020 §2.1 follow-settlement outcome enum (coord.a2a_dispatch CHECK)",
	"SettleOutcomeFailed":                      "ADR-0020 §2.1 follow-settlement outcome enum (coord.a2a_dispatch CHECK)",
	"SettleOutcomeFollowError":                 "ADR-0020 §2.1 follow-settlement outcome enum (coord.a2a_dispatch CHECK)",

	// ADR-0020 §5(a) (ISI-4348-S4) leader-elect follow re-attach read side: a
	// read-only lookup of unsettled dispatch laps whose follow must be re-opened
	// after a restart, NOT an agent-to-agent channel — it returns only coord ids
	// (a2a_task_id/run_id), carries no worker content, and reattaches never re-executes.
	"ProdReattachReader":                     "ADR-0020 §5(a) read side: list unsettled non-terminal dispatch laps to re-attach on leader-elect",
	"NewProdReattachReader":                  "ADR-0020 §5(a) constructor (re-attach reader)",
	"ProdReattachReader.UnsettledDispatches": "ADR-0020 §5(a) latest unsettled non-terminal dispatch lap per work item, within the supervisor session-retention window",
	"ReattachTarget":                         "ADR-0020 §5(a) (a2aTaskID, runID) pair a re-attach Submit needs — coord ids only, no content",

	// ISI-7096 (child of ISI-7088) per-completed-run summary-presence
	// observability: a bounded metric read-out of the committed coord.comment
	// summary row (present/length/source), NOT an agent-to-agent channel — it
	// is a post-commit, best-effort telemetry guard over the ISI-7094 two-phase
	// summary invariant, carries no worker content, and emits only bounded enums.
	"EmitRunSummaryObservation":              "ISI-7096 post-commit best-effort summary-presence metric over the committed coord.comment summary row (regression guard for the ISI-7094 two-phase invariant)",
	"RunSummaryObservation":                  "ISI-7096 pure value identifying one completed run to observe (work_item/run/terminal step/engine principal — coord ids only)",
	"RunSummaryMetrics":                      "ISI-7096 bounded summary-presence metric façade (PhaseMetrics discipline; tests assert with a fake)",
	"NewOTelRunSummaryMetrics":               "ISI-7096 constructor registering ksquad.run.summary.present/.length on the operator OTel meter",
	"OTelRunSummaryMetrics":                  "ISI-7096 RunSummaryMetrics impl on real OTel instruments (phasespan PrometheusPhaseMetrics discipline — exported concrete type)",
	"OTelRunSummaryMetrics.RecordRunSummary": "ISI-7096 record one completed-run summary observation (counter + length histogram)",
	"OTelRunSummaryMetrics.Signals":          "ISI-7096 emitted metric names (cardinality proof)",
	"SetRunSummaryMetrics":                   "ISI-7096 bootstrap installer for the process summary-presence emitter (nop until installed; phasespan discipline)",
	"SummarySourceAgent":                     "ISI-7096 summary-source enum: the agent authored its own kind='summary' recap",
	"SummarySourceSynthesized":               "ISI-7096 summary-source enum: the platform synthesized the required summary (settle fallback)",
	"SummarySourceAbsent":                    "ISI-7096 summary-source enum: NO summary on a completed run — the regression the detector alerts on",
}

// forbiddenNetCalls are selector calls the spine must never issue. The
// coordination store mediates ALL interaction (§6 no-P2P / §8.4); the spine
// package holds no listener, dialer, or embedded server.
var forbiddenNetCalls = map[string]map[string]bool{
	"net": {
		"Listen": true, "ListenPacket": true, "ListenTCP": true, "ListenUDP": true,
		"ListenUnix": true, "ListenUnixgram": true, "ListenIP": true,
		"Dial": true, "DialContext": true, "DialTCP": true, "DialUDP": true,
		"DialUnix": true, "DialIP": true,
	},
	"http": {
		"ListenAndServe": true, "ListenAndServeTLS": true, "Serve": true, "ServeTLS": true,
	},
	"grpc": {"NewServer": true},
}

// coordPkgDir is this package's directory (tests run with CWD = package dir).
var coordPkgDir = "."

// migrationsDir is the forward-only migration set, relative to this package.
var migrationsDir = filepath.Join("..", "..", "db", "migrations")

// nonTestGoFiles returns the non-test .go sources of dir (the shipped spine,
// not the guards themselves).
func nonTestGoFiles(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err, "read %s", dir)
	var files []string
	for _, e := range entries {
		name := e.Name()
		if !e.IsDir() && strings.HasSuffix(name, ".go") && !strings.HasSuffix(name, "_test.go") {
			files = append(files, filepath.Join(dir, name))
		}
	}
	require.NotEmpty(t, files, "no non-test sources found in %s — scanner misconfigured", dir)
	return files
}

// exportedSurface parses the package's non-test sources and returns every
// exported identifier, methods qualified as Type.Method.
func exportedSurface(t *testing.T, dir string) map[string]string {
	t.Helper()
	fset := token.NewFileSet()
	surface := map[string]string{}
	for _, file := range nonTestGoFiles(t, dir) {
		f, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err, "parse %s", file)
		for _, decl := range f.Decls {
			switch d := decl.(type) {
			case *ast.FuncDecl:
				if !d.Name.IsExported() {
					continue
				}
				if d.Recv == nil || len(d.Recv.List) == 0 {
					surface[d.Name.Name] = "package-level func"
					continue
				}
				recv := d.Recv.List[0].Type
				if star, ok := recv.(*ast.StarExpr); ok {
					recv = star.X
				}
				if id, ok := recv.(*ast.Ident); ok && id.IsExported() {
					surface[id.Name+"."+d.Name.Name] = "method on " + id.Name
				}
			case *ast.GenDecl:
				for _, spec := range d.Specs {
					switch s := spec.(type) {
					case *ast.TypeSpec:
						if s.Name.IsExported() {
							surface[s.Name.Name] = "type"
						}
					case *ast.ValueSpec:
						for _, n := range s.Names {
							if n.IsExported() {
								surface[n.Name] = "package-level var/const"
							}
						}
					}
				}
			}
		}
	}
	return surface
}

func TestFRB3_CoordSurfaceAllowlist(t *testing.T) {
	surface := exportedSurface(t, coordPkgDir)

	// (a) Hard rejection first: nothing chat-shaped may exist AT ALL, whatever
	// the allowlist says — updating the allowlist cannot smuggle a chat
	// channel past FR-B3.
	for id := range surface {
		require.NotRegexp(t, chatShapeRe, id,
			"FR-B3 violation: %q is chat-shaped. The coordination API has NO agent-to-agent chat channel: handoff = comment + state change on a work item (§6.1). Remove the identifier; do not allowlist it.", id)
	}

	// (b) Allowlist pin: the surface is exactly the custody-only set below.
	// A new identifier fails here so its author must justify it in this file.
	var unexpected []string
	for id := range surface {
		if _, ok := allowedSurface[id]; !ok {
			unexpected = append(unexpected, id)
		}
	}
	sort.Strings(unexpected)
	require.Empty(t, unexpected,
		"pkg/coord grew new exported identifiers %v.\nFR-B3 (Story 2.5): every coordination-surface identifier is pinned in allowedSurface with a §reference. If the addition is a legitimate custody operation, add it to allowedSurface in the same PR. If it is an agent-to-agent channel, it is prohibited — handoff = comment/state change on work_item only (§6.1, §8.4).", unexpected)

	var missing []string
	for id := range allowedSurface {
		if _, ok := surface[id]; !ok {
			missing = append(missing, id)
		}
	}
	sort.Strings(missing)
	require.Empty(t, missing,
		"allowedSurface references %v which no longer exist — prune the allowlist so the pin keeps meaning something.", missing)
}

// migrationSQL concatenates the forward-only migration set in filename order
// (the order the apiserver runner applies them).
func migrationSQL(t *testing.T) (string, []string) {
	t.Helper()
	entries, err := os.ReadDir(migrationsDir)
	require.NoError(t, err, "read %s", migrationsDir)
	var names []string
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".sql") {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	require.NotEmpty(t, names, "no migrations found in %s", migrationsDir)
	var b strings.Builder
	for _, n := range names {
		raw, err := os.ReadFile(filepath.Join(migrationsDir, n))
		require.NoError(t, err, "read migration %s", n)
		b.WriteString("\n-- file: " + n + "\n")
		b.Write(raw)
	}
	return b.String(), names
}

var createTableRe = regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?([\w."]+)`)

func TestFRB3_NoChatTableInAnyMigration(t *testing.T) {
	sqlText, _ := migrationSQL(t)

	matches := createTableRe.FindAllStringSubmatch(sqlText, -1)
	require.NotEmpty(t, matches, "no CREATE TABLE found — scanner misconfigured")
	for _, m := range matches {
		table := strings.Trim(m[1], `"`)
		schema, bare := "", table
		if i := strings.LastIndex(bare, "."); i >= 0 {
			schema, bare = bare[:i], bare[i+1:]
		}
		// FR-B3 forbids an agent-to-agent COORDINATION channel, not every table
		// whose name reads as conversational. The `discussion` schema is the
		// sanctioned Per-Project Discussion Room (Arch §7.5, Story 10.1 / ISI-2709)
		// — "conversation, not custody": it is structurally coordination-free
		// (0004_discussion_schema.sql carries NO claim/lease/fence_token/state/
		// holder/assignee/status column and no custody-transfer expression, proven
		// by AC4), so custody CANNOT move through it. Handoff still happens only via
		// coord.comment + a work_item state change (§6.1, §8.4). We allowlist the
		// whole `discussion` schema (not just today's tables) so the guard keeps its
		// teeth for any un-namespaced or `coord.`-schema chat-shaped table while
		// permitting this architecturally-blessed human/agent room surface.
		if schema == "discussion" {
			continue
		}
		require.NotRegexp(t, chatShapeRe, bare,
			"FR-B3 violation: table %s is chat-shaped (migration set). There is NO agent-to-agent message store: handoff = comment + state change on coord.work_item (§6.1). If this table is a HUMAN-facing channel (console notifications etc.), rename it so it cannot read as agent chat (e.g. notification, announcement).", table)
	}
}

// tableBlock extracts the CREATE TABLE body for schema.table from the full
// migration text.
func tableBlock(t *testing.T, sqlText, table string) string {
	t.Helper()
	start := regexp.MustCompile(`(?is)CREATE\s+TABLE\s+(?:IF\s+NOT\s+EXISTS\s+)?` + regexp.QuoteMeta(table) + `\s*\(`)
	m := start.FindStringIndex(sqlText)
	require.NotNil(t, m, "CREATE TABLE %s not found in migrations", table)
	end := strings.Index(sqlText[m[0]:], "\n);")
	require.Greater(t, end, 0, "terminator for %s not found", table)
	return sqlText[m[0] : m[0]+end]
}

func requireColumn(t *testing.T, block, column, table string) {
	t.Helper()
	require.Regexp(t, regexp.MustCompile(`(?m)^\s*`+column+`\s+\w`), block,
		"%s is missing column %q — the sanctioned handoff channel is pinned by FR-B3; if the schema legitimately changed, update this pin in the same PR with a §reference", table, column)
}

func TestFRB3_SanctionedHandoffChannelPinned(t *testing.T) {
	sqlText, _ := migrationSQL(t)

	// The positive half of FR-B3: handoff = comment + state change on the
	// work item. Pin that those surfaces exist, that a comment carries
	// provenance, and that history is append-only — structurally, via the
	// triggers Story 2.1 shipped (§6.5).
	comment := tableBlock(t, sqlText, "coord.comment")
	requireColumn(t, comment, "work_item_id", "coord.comment")
	requireColumn(t, comment, "author_principal", "coord.comment")
	requireColumn(t, comment, "body", "coord.comment")

	workItem := tableBlock(t, sqlText, "coord.work_item")
	requireColumn(t, workItem, "state", "coord.work_item")

	require.Regexp(t, `(?m)^CREATE\s+TRIGGER\s+comment_append_only\b`, sqlText,
		"coord.comment must stay append-only (§6.5): the comment channel is durable handoff history, not a mutable chat log")
	require.Regexp(t, `(?m)^CREATE\s+TRIGGER\s+comment_no_truncate\b`, sqlText,
		"coord.comment must reject TRUNCATE too (ISI-2339 F2)")
	require.Regexp(t, `(?m)^CREATE\s+FUNCTION\s+coord\.reject_mutation\b`, sqlText,
		"the append-only enforcement function must exist")
}

func TestFRB3_SpineOpensNoDirectPeerSockets(t *testing.T) {
	fset := token.NewFileSet()
	for _, file := range nonTestGoFiles(t, coordPkgDir) {
		f, err := parser.ParseFile(fset, file, nil, 0)
		require.NoError(t, err, "parse %s", file)
		ast.Inspect(f, func(n ast.Node) bool {
			call, ok := n.(*ast.CallExpr)
			if !ok {
				return true
			}
			sel, ok := call.Fun.(*ast.SelectorExpr)
			if !ok {
				return true
			}
			pkg, ok := sel.X.(*ast.Ident)
			if !ok {
				return true
			}
			if names := forbiddenNetCalls[pkg.Name]; names != nil && names[sel.Sel.Name] {
				t.Errorf("FR-B3 / §6 no-P2P violation: %s calls %s.%s — the spine never opens or dials sockets; all mediation goes through the shared coordination store (§8.4)",
					filepath.Base(file), pkg.Name, sel.Sel.Name)
			}
			return true
		})
	}
}

// Compile-time pin: the package under guard is imported by these tests, so a
// rename/move of pkg/coord breaks this suite loudly instead of silently
// guarding a directory that no longer exists.
var _ = coord.New

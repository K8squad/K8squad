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

// Package rundrive is the PRODUCTION drive loop of the Run reconcile machine
// (Story 3.1/3.2/3.7, ISI-2883). Where pkg/controller/run PROJECTS the durable
// reconcile_step onto Run.status (a read-only projection), this package is the
// side that advances the machine: it watches Run CRs and, for each, binds the
// per-Run production Store + Effects (pkg/coord ProdReconcileStore/ProdEffects)
// and drives reconcile.Reconcile — level-triggered, every pass re-derived from
// Postgres alone, safe to kill at ANY point (the machine's §6.4 contract).
//
// The three behaviours beyond the plain happy-path drive:
//
//   - 3.2 death detection + retry lap: a Run in flight (dispatching/running/
//     collecting) whose claim LEASE has expired is treated as a dead holder
//     (sandbox or agent gone, §5.3): the checkout is released for reclaim
//     (fence-first, §6.3), the dead sandbox is torn down, and — within the
//     spec.retryPolicy budget — the Run re-enters claiming_sandbox as a NEW
//     retry lap (fresh a2a_task_id = run_id#lapN) with equal-jitter exponential
//     backoff; outside the budget it enters terminal failed.
//   - 3.7 rate-limit park + single durable wake: a Run parked on
//     paused(rate_limited) with no pending episode gets one recorded
//     (resume_at = now + backoff; Retry-After when the 5.10 signal carries it,
//     wired by the signal consumer when it lands). The wake timer — NOT a
//     requeue poll — fires at resume_at, re-enters the Run into dispatching
//     (guarded step move), and kicks the Run CR back into this loop.
//   - spin guard: the machine drive is bounded (Options.MaxPasses) so a fence
//     raced mid-drive can never wedge a reconcile in an unadvanced loop; the
//     level-triggered next pass re-reads the new fence and continues.
//
// Status discipline: the Driver NEVER writes Run.status — the projector owns
// the status subresource; the Driver owns the durable side of the world.
package rundrive

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/rand"
	"sync"
	"time"

	"github.com/google/uuid"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/trace"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
	"sigs.k8s.io/controller-runtime/pkg/source"

	api "github.com/K8squad/K8squad/api/v1alpha1"
	"github.com/K8squad/K8squad/pkg/capability"
	"github.com/K8squad/K8squad/pkg/contextasm"
	"github.com/K8squad/K8squad/pkg/controller/credential"
	"github.com/K8squad/K8squad/pkg/coord"
	"github.com/K8squad/K8squad/pkg/reconcile"
	"github.com/K8squad/K8squad/pkg/telemetry"
	"github.com/K8squad/K8squad/pkg/telemetry/cphealth"
	"github.com/K8squad/K8squad/pkg/toolcred"
)

// workItemField is the Run index key the resume kick lists Runs by (a work
// item's due wake must re-drive THE Run that owns it, without scanning).
const workItemField = ".spec.workItemRef"

// Defaults for the drive loop's timing knobs.
const (
	// DefaultMaxPasses bounds one machine drive (see reconcile.Options.MaxPasses).
	DefaultMaxPasses = 64
	// DefaultWorkers is the run-drive controller's MaxConcurrentReconciles
	// (ISI-5524). The drive loop defaulted to controller-runtime's implicit 1,
	// so a single Run whose dispatch synchronously blocked (a team whose model
	// endpoint is slow/unreachable held the POST to the sandbox supervisor for
	// up to the header-read bound) monopolised the ONLY worker and starved every
	// other team's Run of reconciles — one wedged team wedged all teams. The
	// loop is level-triggered and the workqueue dedups by object key, so a Run is
	// never reconciled by two workers at once; distinct Runs reconciling in
	// parallel is safe by the §6.2 fence/claim design (and per-BYO-endpoint
	// fairness is the EndpointGate's job). A small pool means N simultaneously
	// wedged teams can still consume N workers, so this is the fairness floor
	// that pairs with the dispatch header-read bound, not a full replacement for
	// it. Env-tunable via KSQUAD_RUN_DRIVE_WORKERS.
	DefaultWorkers = 4
	// continueDelay requeues a non-terminal, non-progressing drive (contention
	// or spin-guard exhaustion) — a short step, not a poll.
	continueDelay = 2 * time.Second
	// defaultBackoffBase is the retry-lap backoff base when spec.retryPolicy
	// carries none (EqualJitter caps growth at 5m).
	defaultBackoffBase = time.Second
	// backoffCap ceilings the retry-lap exponential.
	backoffCap = 5 * time.Minute
	// startupJitterWindow spreads the reconcile herd that a manager replays on
	// operator restart / leader re-election (ISI-8097 #3): 13 active runs were
	// observed first-reconciling within the same millisecond. The first
	// reconcile of each run inside this window after process start is deflected
	// by a per-run random delay in [0, window) so the fleet's heavy drive passes
	// fan out across the window instead of a thundering herd.
	startupJitterWindow = 10 * time.Second
	// defaultInfraRetries is the retry budget an INFRA-class death gets when the
	// Run carries no explicit spec.retryPolicy — which EVERY intake-minted Run
	// does (the M1 "one agent, one ticket" dispatch mints a bare Run CR with no
	// policy). Without it, maxRetries returns 0 and the FIRST death terminal-fails
	// the seat: the ISI-7498 live incident was an operator losing leader election,
	// restarting, and reaping its seats' sandbox pods mid-flight — every parked
	// slot-waiter and the holder then routed through the death path and terminal-
	// failed on pass one, with no retry lap, because the budget was zero. A small
	// nonzero budget lets a transient death (gone sandbox after an operator
	// restart, an API-outage lease lapse, a broken follow stream) consume a lap
	// instead of a seat; a genuinely wedged run still terminalizes within a few
	// §6.3-backed-off laps. A clean BUSINESS failure (the agent finished and its
	// follow settled `failed`) is NOT infra and keeps the zero-retry default —
	// see retryBudget.
	defaultInfraRetries = 2
)

// ClaimState is the durable claim-row snapshot one drive pass decides on.
type ClaimState struct {
	Step           reconcile.Step
	Fence          int64
	Holder         string
	LeaseExpiresAt *time.Time
	// RunID is the claim row's holder run (coord.claim.run_id). The §6.2
	// acquire (M1.3 / ISI-4183) stamps THIS Run's uid there; the drive loop
	// treats "RunID == the Run being driven + live lease" as already holding
	// the checkout and everything else as an acquire (or re-acquire) to make.
	RunID string
	// ItemState is the work item's board lane (coord.work_item.state): the
	// §6.2 claim only advances todo → in_progress (a re-acquire keeps an
	// already-advanced lane). backlog (§13: parked, NOT claimable), in_review
	// and done lanes cannot be acquired — a Run over such an item has no
	// custody path and the drive absorbs instead of polling.
	ItemState string
}

// Claims is the durable coordination surface the driver needs BEYOND the
// machine's own Store/Effects: claim-row reads, the §6.2 acquire + lease
// renewal (M1.3 / ISI-4183), the retry/fail guarded re-entries (§6.3
// fence-first + checkout release), the 3.7 resume re-entry, and the retry-lap
// count (derived from the a2a_dispatch markers).
type Claims interface {
	State(ctx context.Context, workItemID string) (ClaimState, bool, error)
	LapsUsed(ctx context.Context, runID string) (int, error)
	// Acquire is the §6.2 checkout acquire for one Run at drive start: the
	// guarded in-place rewrite of the claim row (holder, run, fence bump,
	// lease) co-committed with the todo → in_progress board-lane advance, the
	// claim_acquired audit row and the claimed outbox event. agentName
	// (ISI-4237) is the Run's spec.agents[0] name additionally stamped as the
	// checkout's assignee_agent in the same transaction — the board's "who is
	// working this" for a dispatched ticket; empty skips the stamp.
	// ok=false means the free-or-expired guard rejected us (a live foreign
	// lease, or a lane the claim does not advance) — nothing changed; the
	// caller re-reads the world on its next pass.
	Acquire(ctx context.Context, workItemID, runID, agentName string) (fence int64, ok bool, err error)
	// Renew extends the lease this Run holds (§6.2 heartbeat, one guarded
	// UPDATE: holder + run + fence + live-lease match). ok=false means
	// custody moved (fenced/reclaimed/lapsed) — the caller must not treat the
	// checkout as ours.
	Renew(ctx context.Context, workItemID, runID string, fence int64) (ok bool, err error)
	// RetryEnter is the §8 retry re-entry: bump the fence (fencing any zombie),
	// release the work-item checkout for reclaim, and re-point the durable step
	// to claiming_sandbox — ONE transaction with its audit + outbox rows. ok is
	// false when the fromFence no longer holds (someone else reclaimed first).
	RetryEnter(ctx context.Context, workItemID, runID string, fromFence int64) (newFence int64, ok bool, err error)
	// FailEnter is the terminal variant: same fence-first discipline, step →
	// failed, checkout released.
	FailEnter(ctx context.Context, workItemID, runID string, fromFence int64) (ok bool, err error)
	// FailClosedPark is the ISI-5543 circuit-breaker terminal: FailEnter PLUS a
	// durable block (work item blocked_reason = reason) so intake stops
	// re-dispatching a run whose failure is DETERMINISTIC and non-retryable
	// (context-overflow — contextasm.IsFailClosed). ok=false when the fromFence
	// no longer holds (someone else settled first).
	FailClosedPark(ctx context.Context, workItemID, runID string, fromFence int64, reason string) (ok bool, err error)
	// CancelEnter is the kill-side entry (apiserver, §3.3): fence-first move
	// running-ish → cancelling; the driver then owes the teardown + finish.
	CancelEnter(ctx context.Context, workItemID, runID string, fromFence int64) (ok bool, err error)
	// CancelFinish is the operator-side kill completion (§3.3): the guarded
	// cancelling → cancelled transition, committed after the driver tears the
	// sandbox down (same fence-first co-commit discipline as the enter side).
	CancelFinish(ctx context.Context, workItemID, runID string, fromFence int64) (ok bool, err error)
	// CancelDue lists work items parked at cancelling — the kill sweep's
	// backlog it hands to the driver's kick.
	CancelDue(ctx context.Context) (due []string, err error)
	// InFlightDue lists work items whose durable reconcile_step is in-flight
	// (dispatching/running/collecting) — the periodic in-flight sweep's
	// (ISI-7536) backlog it hands to the driver's kick, so a Run wedged
	// mid-flight after an operator roll (whose in-memory 2s self-poll chain
	// was dropped) is re-examined within ~a sweep interval regardless of
	// pod-watch coverage.
	InFlightDue(ctx context.Context) (due []string, err error)
	// RequeuePaused is the 3.7 resume re-entry: guarded paused(rate_limited) →
	// dispatching (custody retained — short pauses keep the checkout), audited.
	RequeuePaused(ctx context.Context, workItemID string) (ok bool, err error)
	// GateHold is the WS-9 S5 go-live gate's pre-dispatch admission hold
	// (ISI-5818/ISI-5849): guarded claiming_sandbox → paused(credential_required)
	// when a [sec]-gated skill's declared credential type(s) are unsatisfied for
	// the project. missingTypes rides the outbox payload so the console names
	// which type(s) to add. Custody retained. ok=false ⇒ not at the pre-dispatch
	// edge (already held/advanced/terminal) — a no-op.
	GateHold(ctx context.Context, workItemID string, missingTypes []string) (ok bool, err error)
	// GateResume is the gate's resume re-entry (ISI-5849): guarded
	// paused(credential_required) → claiming_sandbox once the pre-dispatch gate
	// re-evaluates to admitted (a managed-credential Secret landed), so the
	// machine re-drives the edge and dispatches. Custody retained. ok=false ⇒
	// not parked on the gate hold.
	GateResume(ctx context.Context, workItemID string) (ok bool, err error)
	// GateResumeDispatch regresses a dispatching checkout back to
	// claiming_sandbox for a run parked in the BYO endpoint-slot wait whose
	// bound sandbox pod died before anything dispatched (ISI-7487): same
	// guarded-step discipline as GateResume, so the pre-bind hold re-parks
	// the run pod-less instead of the gone-pod death path terminal-failing a
	// never-dispatched contender. ok=false: the step was not dispatching
	// (someone terminalized/reclaimed first) — the caller re-reads the world.
	GateResumeDispatch(ctx context.Context, workItemID string) (ok bool, err error)
}

// Pauses is the 3.7 episode surface (bound to coord.ProdResumeStore).
type Pauses interface {
	Pending(ctx context.Context, workItemID string) (resumeAt time.Time, exists bool, err error)
	Record(ctx context.Context, workItemID, runID string, retryAfter *time.Duration) (coord.PauseInfo, error)
}

// machineStore is the durable Store seam plus the sticky-error probe the
// driver checks after every drive (the coord error-seam discipline).
type machineStore interface {
	reconcile.Store
	Err() error
}

// machineEffects is the side-effect seam plus the same error probe.
type machineEffects interface {
	reconcile.Effects
	Err() error
}

// Runner constructs the per-Run machine bindings (bound to the coord prod
// constructors in store.go; faked in unit tests).
type Runner interface {
	Store(ctx context.Context, run *api.Run) (machineStore, error)
	Effects(ctx context.Context, run *api.Run) (machineEffects, error)
}

// SandboxReleaser tears a dead run's sandbox down (§9.3 teardown-and-replace;
// the warm pool's by-run bind must not reattach a dead sandbox on the retry
// lap). Optional — nil skips (ledger-only mode has nothing physical to tear).
type SandboxReleaser interface {
	Release(ctx context.Context, runID string) error
}

// FollowSettleReader reports a run's latest a2a dispatch lap settlement (ISI-4435,
// bound to coord.ProdSettleReader.RunFollowOutcome). The drive loop uses it to tell
// a successfully-completed run (whose sandbox pod OnDone tears down at agent
// completion) from a true death, so the expected post-success teardown is never
// misread as a dead sandbox. Nil disables the check (unit tests, ledger-only).
type FollowSettleReader interface {
	RunFollowOutcome(ctx context.Context, runID string) (dispatched, settled bool, outcome string, err error)
}

// SandboxBindClearer removes the Run's durable coord.sandbox_bind marker
// (ISI-4310). The marker is what makes a retry lap REATTACH to the bound pod;
// when the bound pod is provably gone, clearing it is what makes the retry lap
// provision fresh warmth instead of re-driving a corpse. Optional — nil skips
// (ledger-only mode has no binder, so no marker to clear).
type SandboxBindClearer interface {
	ClearSandboxBind(ctx context.Context, runID string) error
}

// EndpointLookup resolves a Run's effective BYO model endpoint for the
// ISI-7487 pre-bind slot hold, mirroring the dispatcher's resolution
// (agent/role tier walk, ISI-6054 fallback-active override). endpoint ""
// means the Run has no BYO endpoint (provider-default / mesh) — no hold
// applies and the machine drives unchanged.
type EndpointLookup interface {
	EffectiveBYOEndpoint(ctx context.Context, run *api.Run) (endpoint string, maxConcurrent int, err error)
}

// Driver drives the durable reconcile machine for Run CRs.
type Driver struct {
	client.Client
	Claims    Claims
	Pauses    Pauses
	Runner    Runner
	Sandbox   SandboxReleaser    // optional
	BindClear SandboxBindClearer // optional (ISI-4310 gone-sandbox recovery)
	// EndpointGate, when set, is the per-BYO-endpoint serialization gate
	// (ISI-5037) the dispatcher acquires against at buildTask. The driver
	// only RELEASES defensively on the terminal fail/cancel paths (a run
	// that dies or is killed before a clean follow can never reach the
	// dispatcher's OnDone release) — the primary release stays with OnDone.
	// Optional — nil disables both the wait-condition surface and the
	// defensive release (ledger-only lanes).
	EndpointGate *EndpointGate
	// EndpointLookup, when set, resolves a Run's effective BYO model endpoint
	// for the ISI-7487 pre-bind slot hold: at the claiming_sandbox edge the
	// driver asks the gate for the slot BEFORE the machine binds a sandbox,
	// so a contending run queues pod-less (WaitingForEndpointSlot) instead of
	// holding — and losing — a warm sandbox while it waits (the ISI-4310
	// gone-sandbox death path then terminal-failed never-dispatched
	// contenders with retryPolicy=0). Shares the dispatcher's resolution
	// semantics (NewEndpointLookup). Optional — nil preserves the
	// dispatch-time-only admission (legacy wiring, tests).
	EndpointLookup EndpointLookup
	// AgentGate, when set, is the per-agent non-preemptive dispatch queue
	// (ISI-7499 C4/D3): one in-flight dispatch per (team, agent); the
	// agent's other ready Runs wait in a priority queue
	// (DispatchPriorityKey — board class before discussion, then item
	// priority, then FIFO) and are admitted only when the in-flight run
	// goes terminal; a higher-priority arrival never evicts the incumbent
	// (non-preemption). The driver takes the slot at the
	// pending/claiming_sandbox edge (a refusal parks pod-less at the wait
	// cadence with the legible WaitingForAgentSlot condition — no lap, no
	// retry budget), buildTask re-grants idempotently for the holder
	// (sticky admission, D4), and the terminal paths release. Optional —
	// nil disables the agent axis entirely (legacy wiring, tests).
	AgentGate *AgentGate
	// Settle reads a run's a2a follow-settlement (ISI-4435). When the latest
	// dispatch lap settled SUCCESSFULLY, the drive skips the death / gone-sandbox
	// paths for this pass: the sandbox pod OnDone tears down at agent completion is
	// the EXPECTED teardown of a finished run, not a death, and a lease that lapsed
	// while the agent ran must not retry a completed run — the machine (whose
	// follow gate now opens) finalizes it to succeeded. Nil disables the guard so
	// the death paths behave exactly as pre-4435; it is wired in lockstep with the
	// store's follow gate (ProdRunner + cmd/operator/main.go).
	Settle FollowSettleReader
	Notify func() // kicks the resume timer after a fresh episode (optional)
	// NotifyPhase, when set, is called after a drive pass that committed a
	// durable step transition so the status projector (pkg/controller/run)
	// re-reads coord and projects the new phase IMMEDIATELY, instead of waiting
	// for its bounded non-terminal resync (ISI-4381 Option A). The driver owns
	// the durable step; the projector only watches the Run CR, so without this
	// event-driven kick the projector samples coord once and typically lands on
	// the terminal step — the intermediate Pending→Claiming→Running phases stay
	// invisible. Optional — nil leaves the projector's resync as the sole
	// re-trigger (the backstop when a kick is dropped).
	NotifyPhase func(run *api.Run)
	Now         func() time.Time
	Rand        func() float64
	MaxPasses   int
	// Workers is the controller's MaxConcurrentReconciles (ISI-5524). Zero or
	// negative defaults to DefaultWorkers; a single blocking dispatch can then
	// not starve all teams. See DefaultWorkers.
	Workers int

	// Health, when set, records this controller's reconcile latency + error
	// count onto the operator's OTel meter (ISI-4384/WS-E). Nil is a no-op.
	Health *cphealth.Metrics

	// resumeCh feeds the watched channel source: due 3.7 wakes land here as
	// GenericEvents carrying the Run to re-drive. Buffered; a full channel is
	// dropped on purpose — the level-triggered loop and the periodic resync
	// are the backstop, the kick is latency sugar.
	resumeCh chan event.TypedGenericEvent[client.Object]

	// StartedAt is the process-start instant used by the ISI-8097 startup
	// jitter. Zero (struct-literal Drivers, tests) disables the jitter entirely;
	// NewDriver stamps it so only the production wiring spreads its restart
	// herd. Exported as a test seam (like Rand/Now/MaxPasses): a drive-logic
	// test built through NewDriver zeroes it to opt out of the timing spread.
	StartedAt time.Time
	// startupJittered records the runIDs already deflected by the startup
	// jitter so the spread is one-shot per run (the first post-restart
	// reconcile), never a standing delay on the steady-state drive.
	startupJittered sync.Map // map[string]struct{}
}

// NewDriver wires the Driver; it owns the resume channel handed to
// SetupWithManager's channel source.
func NewDriver(cl client.Client, claims Claims, pauses Pauses, runner Runner) *Driver {
	return &Driver{
		Client:    cl,
		Claims:    claims,
		Pauses:    pauses,
		Runner:    runner,
		MaxPasses: DefaultMaxPasses,
		Rand:      rand.Float64,
		resumeCh:  make(chan event.TypedGenericEvent[client.Object], 64),
		StartedAt: time.Now(),
	}
}

// Reconcile is one level-triggered drive pass over the Run's durable state.
//
// Every drivable Run pass opens exactly one span (ISI-2915 AC3): the operator's
// OTel spine gives each Run a distributed trace. Inbound W3C trace-context on
// the Run's annotations makes this span a child of whoever enqueued the Run;
// absent that, it roots a fresh trace. The span context flows into the
// Claims/Runner/reconcile calls below, and a correlated slog line ties the log
// stream to the trace (AC4). The named err return lets one deferred hook record
// failure on the span across every return path.
func (r *Driver) Reconcile(ctx context.Context, req ctrl.Request) (_ ctrl.Result, err error) {
	var run api.Run
	if err := r.Get(ctx, req.NamespacedName, &run); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if run.DeletionTimestamp != nil || run.Spec.WorkItemRef == "" {
		// ISI-7687: a deleted holder must not drag its BYO endpoint slot
		// (and agent dispatch slot) with it. Before this the deletion exit
		// returned HERE with the in-process permit still held — the projector
		// aborted on "patch run status ... not found" before any
		// ReleaseByRun, and the only release was the sweep backstop (or an
		// operator restart when that did not fire in time). ReleaseByRun and
		// Release are idempotent and nil-safe; a WorkItemRef-less run never
		// acquired a slot (buildTask needs the ref), so only the deletion
		// case pays.
		if run.DeletionTimestamp != nil {
			if r.EndpointGate != nil {
				r.EndpointGate.ReleaseByRun(string(run.UID))
			}
			if r.AgentGate != nil {
				r.AgentGate.Release(string(run.UID))
			}
			// ISI-8097: a gone run keeps no per-run bookkeeping.
			r.forgetRun(string(run.UID))
		}
		return ctrl.Result{}, nil
	}
	runID := string(run.UID)

	// ISI-4354 unparseable-ref terminal path: spec.workItemRef keys the
	// durable world as a coord.work_item.id (a Postgres uuid). A ref that
	// does not parse as one can NEVER resolve a claim row — every read the
	// drive would make casts it ::uuid and 22P02s — so pre-admission CRs
	// (and CRD-bypassing writes) with a malformed ref must be abandoned
	// HERE, loudly on the status, never error-backoff-looped (the observed
	// live defect: ~12 reconciler errors in 41s with no terminal path).
	if _, err := uuid.Parse(run.Spec.WorkItemRef); err != nil {
		return r.abandonInvalidRef(ctx, &run)
	}

	// ISI-8097 #3 startup jitter: on operator restart / leader re-election the
	// manager replays every existing Run into the workqueue in the same instant
	// (observed: 13 active runs all first-reconciling at 06:52:09.6xx). The
	// first reconcile of each run within the startup window is deflected by a
	// per-run random delay so the fleet's heavy drive passes spread across the
	// window instead of hammering Postgres/the dispatch path in lockstep. The
	// deflection returns BEFORE the span opens — one less noop poll span — and
	// is one-shot per run (steady-state reconciles never pay it). Disabled when
	// StartedAt is zero (struct-literal Drivers / tests) so only the production
	// NewDriver wiring spreads its herd.
	if !r.StartedAt.IsZero() && r.now().Before(r.StartedAt.Add(startupJitterWindow)) {
		if _, seen := r.startupJittered.LoadOrStore(runID, struct{}{}); !seen {
			return ctrl.Result{RequeueAfter: time.Duration(r.rand() * float64(startupJitterWindow))}, nil
		}
	}

	// ISI-8097 #4 — per-run trace, not a fleet-wide one. The sweep stamps ONE
	// W3C context onto every Run it mints in a pass (intake.go), so before this
	// every run.reconcile became a CHILD of that sweep span and inherited its
	// trace_id. Across a fleet that collapsed every run onto a handful of
	// sweep trace_ids — the live symptom was 92,900 distinct reconcile span_ids
	// all stamped with the SAME process-scoped trace_id (655ebf0e…), which
	// resolved to nothing useful and never isolated a single run's flow.
	// Instead we root ONE stable trace per run, keyed by run.id, and attach the
	// inbound mint context as a span LINK — the sweep→run correlation ISI-5010
	// wanted survives (navigable as a link) without the shared-trace_id
	// collapse. Downstream dispatch injects THIS ctx, so the sandbox/agent legs
	// join the per-run trace too.
	mintSC := trace.SpanContextFromContext(telemetry.Extract(ctx, run.Annotations))
	ctx = perRunTraceContext(ctx, runID)
	// WS-A (ISI-4382, ADR-0021 D1): mirror the run-trace identity set onto
	// the operator-side reconcile span so one trace filters uniformly by
	// team/project/ticket across shim spans AND run.reconcile. The canonical
	// ksquad.work_item.ref key matches the toolusage span attrs; the legacy
	// ksquad.run.work_item_ref key is retained for existing queries.
	spanAttrs := []attribute.KeyValue{
		attribute.String("ksquad.run.id", runID),
		attribute.String("ksquad.run.work_item_ref", run.Spec.WorkItemRef),
		attribute.String("ksquad.work_item.ref", run.Spec.WorkItemRef),
		attribute.String("ksquad.team.name", run.Spec.TeamRef.Name),
		attribute.String("ksquad.project.name", run.Spec.ProjectRef.Name),
		attribute.String("ksquad.run.namespace", run.Namespace),
		attribute.String("ksquad.run.name", run.Name),
	}
	if len(run.Spec.Agents) > 0 {
		spanAttrs = append(spanAttrs, attribute.String("ksquad.agent.name", run.Spec.Agents[0].Name))
	}
	// ISI-5010: run.reconcile is the flow-first span of the operator's
	// reconcile cycle — mark it as the root so a backend can anchor the
	// operator's flow explicitly instead of inferring it from a missing
	// parent. ISI-8097 #4: it is now the root of the run's OWN per-run trace
	// (see perRunTraceContext above) — superseding ISI-8096's WithNewRoot, which
	// rooted a fresh trace per RECONCILE PASS (fragmenting one run across N
	// disjoint traces and dropping the sweep→run link). Here every pass of a run
	// shares one stable trace_id and the mint context rides along as a span link.
	spanAttrs = append(spanAttrs, attribute.Bool("request.is_root_span", true))
	startOpts := []trace.SpanStartOption{trace.WithAttributes(spanAttrs...)}
	if mintSC.IsValid() {
		// The mint trace is a sibling cause, not the ancestor — a link, so the
		// sweep that minted this run stays one click away without pulling the
		// run onto the sweep's trace_id.
		startOpts = append(startOpts, trace.WithLinks(trace.Link{SpanContext: mintSC}))
	}
	ctx, span := telemetry.Tracer().Start(ctx, "run.reconcile", startOpts...)
	var finalStep reconcile.Step
	// ISI-5145 poll-loop noise: a Run in flight is re-driven every ~2s requeue,
	// and every pass that advances NO durable step is pure poll noise. Such a
	// pass sets noopTick, and the deferred hook stamps AttrReconcileNoop so the
	// export pipeline (telemetry.dropNoopReconcile) drops the span — no-op passes
	// open no child spans, so nothing is orphaned. An errored pass is always
	// kept (worth a span, and the noop stamp is suppressed below), and the poll
	// CADENCE stays visible as the ksquad.controller.reconcile.duration count
	// that cphealth records every pass. ISI-8096: the BYO-slot park path does
	// NOT set noopTick — its passes are backoff-bounded now and their logs
	// must resolve to a real, exported span (see waitEndpointSlot).
	var noopTick bool
	defer func() {
		if noopTick && err == nil {
			span.SetAttributes(attribute.Bool(telemetry.AttrReconcileNoop, true))
		}
		telemetry.SetSpanOutcome(span, reconcile.OutcomeFrom(finalStep, err), err)
		span.End()
	}()
	// ISI-8096 log hygiene: per-pass poll noise, not an event — this line
	// fired on every requeue pass (93.2k lines/92min, 20.6% of the operator's
	// daily log volume). Debug-level now; the reconcile span carries the same
	// identity (ksquad.run.id) at bounded cadence.
	slog.DebugContext(ctx, "rundrive: driving run",
		"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef)

	cs, found, err := r.Claims.State(ctx, run.Spec.WorkItemRef)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: read claim for %s: %w", req.NamespacedName, err)
	}
	// Capture the durable step so the span's outcome reflects a terminal
	// StepFailed absorbed by the IsTerminal early-return below (no Go error is
	// returned for it) — otherwise a failed Run leaves its span status unset
	// (ISI-5011 P0#2).
	finalStep = cs.Step
	if !found {
		// Not enrolled in coord (work item absent or ref dangling): nothing to
		// drive. The projector reports Pending; re-creating coordination rows
		// here would invent a work item that does not exist (ADR-001).
		noopTick = true
		return ctrl.Result{}, nil
	}
	if reconcile.IsTerminal(cs.Step) {
		// ISI-7499 C4: a terminal run frees its per-agent dispatch slot
		// now — the agent's queue admits its best waiter on that waiter's
		// next poll. Idempotent and nil-safe; the sweep's ReclaimInflight
		// is the backstop if this absorb lap never runs.
		if r.AgentGate != nil {
			r.AgentGate.Release(runID)
		}
		// ISI-7788: the endpoint twin of the release above. A run whose item
		// went terminal through any path the driver's release sites missed
		// (projector force-fail, reaper force-fail, a fail-closed park from
		// another leader) must not keep its BYO endpoint permit past the
		// absorbing pass: a Failed run held a single-slot endpoint for
		// 11h44m while its waiter sat "exempt from zombie reap". Idempotent
		// and nil-safe like the agent release.
		if r.EndpointGate != nil {
			r.EndpointGate.ReleaseByRun(runID)
			// The endpoint permit is released: any BYO-slot park counter is
			// obsolete (ISI-8096).
			endpointWaitBackoffReset(runID)
		}
		// ISI-8097: a terminal run keeps no per-run backoff/jitter bookkeeping.
		r.forgetRun(runID)
		noopTick = true
		return ctrl.Result{}, nil // absorbing (AC5): the projector has it
	}

	if isPaused(cs.Step) {
		return r.park(ctx, &run, runID)
	}

	// 3.3 operator-kill completion: a kill was recorded fence-first at the
	// apiserver (CancelEnter → cancelling); the driver owes the sandbox
	// teardown and the guarded finish → cancelled. Kill is a caller-owned
	// transition — never machine-driven — so it short-circuits the happy path.
	if cs.Step == reconcile.StepCancelling {
		return r.cancelFinish(ctx, &run, cs)
	}

	// ISI-4435: a successfully-settled a2a follow means the agent turn FINISHED.
	// At completion OnDone tears down the run-owned sandbox pod, so a "gone" pod
	// here — and a lease that lapsed while the (now-done) agent ran — is the
	// EXPECTED end state, not a death. Skip the death / gone-sandbox paths for such
	// a run and fall through to the machine drive, whose follow-settlement gate now
	// opens and commits collecting→succeeded with the real outcome. A not-settled,
	// failed, or follow_error lap is NOT settledOK and still routes through the
	// death paths below (a failed/errored follow finalizes there, retry-budgeted).
	settledOK := false
	if inFlightStep(cs.Step) {
		ok, ferr := r.followSucceeded(ctx, runID)
		if ferr != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: read follow settlement for %s: %w", req.NamespacedName, ferr)
		}
		settledOK = ok
		// ISI-7524: a durably settled NON-succeeded lap (failed / follow_error)
		// is a terminal agent outcome — finalize it NOW through the §5.3 death
		// path (retry-budgeted) instead of waiting for lease expiry or a gone
		// sandbox. Neither ever fires for a failed lap while its sandbox pod
		// still lives and this loop keeps renewing custody (§6.2): the follow
		// gate parks the machine at running/collecting, so the Run stays
		// Running forever holding its BYO endpoint and per-agent slots — the
		// main-tip wedge that stalled the party batch. Skipped for a foreign
		// holder (that holder's own driver owns the death handling); a queued
		// run that never dispatched re-parks inside retryOrFail instead.
		if !settledOK && cs.RunID == runID {
			if lapOver, ferr := r.followSettledNonSuccess(ctx, runID); ferr != nil {
				return ctrl.Result{}, fmt.Errorf("rundrive: read follow settlement for %s: %w", req.NamespacedName, ferr)
			} else if lapOver {
				slog.InfoContext(ctx, "rundrive: a2a lap settled non-success; finalizing run",
					"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
					"durable_step", string(cs.Step))
				return r.retryOrFail(ctx, &run, cs)
			}
		}
	}

	if !settledOK {
		// 3.2 death detection: in flight with a lease that expired under a holder
		// that stopped heart-keeping — sandbox or agent died mid-execution (§5.3).
		if r.dead(cs) {
			return r.retryOrFail(ctx, &run, cs)
		}

		// ISI-4310 gone-sandbox detection: a Run whose BOUND sandbox pod no longer
		// exists has no terminal path through the machine — dispatch would resolve
		// the pod forever (deploy-restart AdoptOrReap hit this live: a claim that
		// was mid-flight across the restart got its pod reaped as unprovable, and
		// the Run retried `resolve sandbox pod … Pod not found` indefinitely; pod
		// eviction/node loss produce the same shape). The lease-death detector
		// above cannot catch it while the HeartbeatSweeper keeps the held checkout
		// renewed. Route it through the same retry-or-fail death path, with the
		// stale bind cleared so the retry lap provisions fresh warmth.
		if gone, err := r.reapGoneSandbox(ctx, &run, cs); err != nil {
			return ctrl.Result{}, err
		} else if gone {
			// ISI-7487: a run parked in the endpoint-slot wait has
			// dispatched NOTHING — its bound warm pod dying while it queued
			// is not a run death, and retryOrFail must not terminal-fail a
			// never-dispatched contender (retryPolicy=0 makes it terminal).
			// Regress dispatching → claiming_sandbox (the GateResume
			// discipline) so the pre-bind hold re-parks it pod-less. A stale
			// condition on an already-dispatched run is safe: the durable
			// a2a_dispatch marker makes the re-drive reattach, never
			// double-execute.
			if cond := meta.FindStatusCondition(run.Status.Conditions, ConditionEndpointSlotWait); cond != nil && cond.Status == metav1.ConditionTrue {
				if r.EndpointGate != nil {
					r.EndpointGate.ReleaseByRun(runID)
					// The endpoint permit is released: any BYO-slot park counter is
					// obsolete (ISI-8096).
					endpointWaitBackoffReset(runID)
				}
				ok, rerr := r.Claims.GateResumeDispatch(ctx, run.Spec.WorkItemRef)
				if rerr != nil {
					return ctrl.Result{}, fmt.Errorf("rundrive: slot-wait rebind for %s: %w", req.NamespacedName, rerr)
				}
				if !ok {
					// Step moved under us (terminalized/reclaimed) — re-read.
					return ctrl.Result{RequeueAfter: continueDelay}, nil
				}
				if r.NotifyPhase != nil {
					r.NotifyPhase(&run)
				}
				noopTick = true
				// ISI-8097 #1: still parked — re-drive on the backing-off cadence
				// (the condition is cleared past the dispatch gate, which also
				// resets the backoff).
				return ctrl.Result{RequeueAfter: r.endpointWaitBackoff(runID)}, nil
			}
			return r.retryOrFail(ctx, &run, cs)
		}
	}

	// §6.2 checkout acquire (M1.3 / ISI-4183): the drive loop IS the claim-back
	// half of intake dispatch — a Run only drives an item whose checkout it
	// HOLDS. Without this the machine advances reconcile_step to terminal while
	// the board lane stays todo forever (no holder, no fence bump, no
	// claim_acquired audit). Custody is made here, level-triggered, before the
	// machine binds: acquire when the checkout is free-or-expired, renew when
	// it is already ours-and-live, absorb when the lane offers no custody path.
	if held := cs.RunID == runID && !r.leaseExpired(cs); held {
		// Ours and live: keep it ours across passes (the §6.2 heartbeat — one
		// guarded UPDATE; a false return means custody moved under us, so the
		// next pass re-reads the world rather than driving on a stale fence).
		ok, err := r.Claims.Renew(ctx, run.Spec.WorkItemRef, runID, cs.Fence)
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: renew claim for %s: %w", req.NamespacedName, err)
		}
		if !ok {
			noopTick = true
			return ctrl.Result{RequeueAfter: continueDelay}, nil
		}
	} else if cs.ItemState == coord.DefaultProdConfig().ClaimableState || cs.ItemState == coord.DefaultProdConfig().ClaimedState {
		// todo (first acquire: lane advances todo → in_progress) or
		// in_progress (re-acquire: a retry lap after RetryEnter released the
		// checkout, or a takeover of a lapsed holder — the lane stays put).
		_, ok, err := r.Claims.Acquire(ctx, run.Spec.WorkItemRef, runID, firstAgentName(&run))
		if err != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: acquire claim for %s: %w", req.NamespacedName, err)
		}
		if !ok {
			// Live foreign lease (contended) or a lane change raced us —
			// nothing changed; re-read on the next pass. A short step, not a
			// poll: contention is transient by the §6.2 guard design.
			noopTick = true
			return ctrl.Result{RequeueAfter: continueDelay}, nil
		}
	} else {
		// backlog (§13: not claimable), in_review or done: no custody path
		// exists for this Run — absorb. The level-triggered resync re-drives
		// if the lane ever returns to todo (e.g. an intake re-dispatch).
		slog.InfoContext(ctx, "rundrive: work item not claimable; absorbing",
			"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
			"work_item.state", cs.ItemState)
		noopTick = true
		return ctrl.Result{}, nil
	}

	// WS-9 S5 go-live gate (ISI-5818/ISI-5849): PRE-DISPATCH admission. At the
	// claiming_sandbox edge — the step the machine would next advance to
	// dispatching — and on a resume re-entry from a prior hold, evaluate the
	// toolcred gate oracle over the Run's recorded CapabilityManifest against the
	// project's materialized credential types. A Run granting a [sec]-gated skill
	// whose declared type(s) are unsatisfied is withheld on
	// paused(credential_required) (fail-closed, any-of) before the machine
	// provisions the sandbox dispatch; a satisfied or ungated Run advances
	// normally. This is the first production consumer of the credential-pause
	// loop (7.4/7.6 machinery had no callers).
	resumedFromHold := false
	if cs.Step == reconcile.StepClaimingSandbox || cs.Step == reconcile.StepPausedCredentialRequired {
		decision, gerr := r.evaluateGoLiveGate(ctx, &run)
		if gerr != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: go-live gate for %s: %w", req.NamespacedName, gerr)
		}
		if !decision.Admitted {
			if _, herr := r.Claims.GateHold(ctx, run.Spec.WorkItemRef, decision.MissingTypes); herr != nil {
				return ctrl.Result{}, fmt.Errorf("rundrive: gate hold for %s: %w", req.NamespacedName, herr)
			}
			// A fresh hold (claiming_sandbox → paused) moved the durable step;
			// wake the projector so the credential-required Paused renders now.
			if cs.Step == reconcile.StepClaimingSandbox && r.NotifyPhase != nil {
				r.NotifyPhase(&run)
			}
			noopTick = true // withheld pre-dispatch; nothing dispatched this pass
			return ctrl.Result{RequeueAfter: continueDelay}, nil
		}
		// Admitted. If we were parked on the hold, move back onto the happy path
		// so the machine re-drives the edge and dispatches this same pass.
		if cs.Step == reconcile.StepPausedCredentialRequired {
			if ok, rerr := r.Claims.GateResume(ctx, run.Spec.WorkItemRef); rerr != nil {
				return ctrl.Result{}, fmt.Errorf("rundrive: gate resume for %s: %w", req.NamespacedName, rerr)
			} else {
				resumedFromHold = ok
			}
			if r.NotifyPhase != nil {
				r.NotifyPhase(&run)
			}
		}
	}

	// ISI-7487: pre-bind BYO endpoint-slot admission. A contending run must
	// queue OUTSIDE the endpoint with NO sandbox bound: the machine binds the
	// sandbox while advancing the claiming_sandbox edge, so waiting until
	// buildTask (the ISI-5037 placement) left every waiter holding a warm pod
	// for the whole multi-minute wait — and when that pod vanished (GC, node
	// loss, operator restart), the ISI-4310 gone-sandbox death path
	// terminal-failed the never-dispatched run (live audit: c6133517 failed
	// 2026-11-16T09:01:44Z exactly this way; retryPolicy=0 makes the death
	// lap terminal). Take the slot HERE, before the machine runs: a refusal
	// parks the run pod-less at the wait cadence with the legible condition
	// (the ISI-5591 zombie exemption now matches reality), and a grant is
	// held across the bind+dispatch of this same pass — buildTask's Acquire
	// re-grants idempotently, so dispatch behavior is unchanged.
	if r.EndpointGate != nil && r.EndpointLookup != nil &&
		(cs.Step == reconcile.StepClaimingSandbox || resumedFromHold) {
		endpoint, maxConc, lerr := r.EndpointLookup.EffectiveBYOEndpoint(ctx, &run)
		if lerr != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: resolve BYO endpoint for %s: %w", req.NamespacedName, lerr)
		}
		if endpoint != "" {
			if holder, ok := r.EndpointGate.Acquire(endpoint, runID, maxConc, runPriorityKey(&run)); !ok {
				busyErr := fmt.Errorf("rundrive: BYO model endpoint %s has no free slot (held by run %s); run %s waits: %w",
					endpoint, holder, runID, errEndpointSlotBusy)
				noopTick = true // parked pre-bind; nothing dispatched this pass
				return r.waitEndpointSlot(ctx, &run, runID, busyErr), nil
			}
		}
	}

	// ISI-7499 C4/D3: per-agent non-preemptive admission. An agent works one
	// run at a time: take the agent's dispatch slot BEFORE the machine binds
	// a sandbox (and before the mint lap's first machine drive — hence the
	// claiming step too), so a contending run for the same (team, agent)
	// parks pod-less at the wait cadence with the legible
	// WaitingForAgentSlot condition instead of thrashing the roster or
	// racing a dispatch lap. Acquire is idempotent for the holder (re-drive,
	// retry lap, follow re-attach), NON-preemptive (a higher-priority
	// arrival is queued, never evicts the in-flight run), and the queue is
	// priority-ordered (board before discussion, then item priority, then
	// FIFO — see DispatchPriorityKey). Release rides the terminal paths.
	if r.AgentGate != nil &&
		(cs.Step == reconcile.StepPending || cs.Step == reconcile.StepClaimingSandbox || resumedFromHold) {
		if agent := firstAgentName(&run); agent != "" {
			if holder, ok := r.AgentGate.Acquire(run.Spec.TeamRef.Name, agent, runID, agentPriorityKey(&run)); !ok {
				busyErr := fmt.Errorf("rundrive: agent %q (team %q) already has run %s in flight; run %s waits: %w",
					agent, run.Spec.TeamRef.Name, holder, runID, errAgentSlotBusy)
				noopTick = true // parked pre-dispatch; nothing dispatched this pass
				return r.waitAgentSlot(ctx, &run, runID, busyErr), nil
			}
		}
	}

	// 3.1 drive: bind the per-Run machine and run it toward a terminal step.
	store, err := r.Runner.Store(ctx, &run)
	if err != nil {
		return ctrl.Result{}, err
	}
	effects, err := r.Runner.Effects(ctx, &run)
	if err != nil {
		return ctrl.Result{}, err
	}
	laps, err := r.Claims.LapsUsed(ctx, runID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: count laps for %s: %w", req.NamespacedName, err)
	}
	opts := reconcile.Options{Durable: true, Fence: store.Fence(), MaxPasses: r.maxPasses()}
	if laps > 0 {
		// ISI-7763: laps is the count of ACCEPTED retry enters (the
		// retry_lap_entered audit rows LapsUsed counts), so retry enter #N
		// dispatches as lap N — run_id#lapN, a genuine new agent attempt
		// with its own at-most-once marker (the bare run_id stays lap 0,
		// the original dispatch; a crash re-drive re-derives the same id
		// and reattaches). The previous laps+1 skipped an id and, with the
		// pre-ISI-7763 marker-based counter wedged at zero, meant no retry
		// lap EVER carried a fresh task id — every re-drive reattached the
		// original dispatch marker and burned the retry budget on no-ops.
		next := laps
		opts.Lap = &next
	}
	if err := reconcile.Reconcile(effects, store, opts); err != nil {
		if errors.Is(err, errSandboxPending) {
			// Waiting on the sandbox pod to come up — the dominant poll loop
			// (ISI-5145). No step advanced this pass; drop the span.
			noopTick = true
			return r.requeueSandboxPending(ctx, runID), nil
		}
		if errors.Is(err, errEndpointSlotBusy) {
			// Parked behind a busy model-endpoint slot: the wait condition is
			// stamped idempotently, no durable step moves — a poll tick, but
			// ISI-8096: NOT a noopTick. The park is backoff-bounded now, so
			// this pass exports a properly-ended span and its logs resolve to
			// a real span instead of a dropped one.
			return r.waitEndpointSlot(ctx, &run, runID, err), nil
		}
		if errors.Is(err, errMeshPoolSaturated) {
			// ISI-7499 C4/D5: queued at a saturated mesh Supervisor — a
			// wait, not a failure. The transport already stamped the
			// QueuedAtSupervisor legible marker; re-park quietly so no span
			// exception and no retry budget ride the saturation wait.
			noopTick = true
			return r.waitSupervisor(ctx, &run, runID, err), nil
		}
		if errors.Is(err, errSandboxGone) {
			// ISI-7548: a gone bind pod AFTER this lap's follow durably
			// settled SUCCEEDED is the expected end state, not a death —
			// the task finished; teardown-and-replace already recycles the
			// pod. Clear the stale marker and requeue so the follow gate
			// finalizes success; never fail finished work.
			if deferOK, derr := r.settleSucceededDefer(ctx, &run, cs); derr != nil {
				return ctrl.Result{}, derr
			} else if deferOK {
				slog.InfoContext(ctx, "rundrive: bind hit a gone sandbox after a succeeded settle; deferring to success finalize",
					"run.id", string(run.UID), "run.work_item_ref", run.Spec.WorkItemRef,
					"durable_step", string(cs.Step))
				if cerr := r.clearStaleSandbox(ctx, &run); cerr != nil {
					return ctrl.Result{}, cerr
				}
				return ctrl.Result{RequeueAfter: continueDelay}, nil
			}
			// ISI-7538: the bind effect hit a sandbox pod that is provably
			// gone — route through the death path, never the generic
			// requeue (which re-drives BindSandbox into the same error
			// forever behind a corpse BYO-endpoint holder).
			return r.bindGoneDeathPath(ctx, &run, cs)
		}
		if IsEgressBlocked(err) {
			// ISI-7705: the dispatch-time egress guard tripped — an
			// external-FQDN BYO endpoint is unreachable from the proxy-less
			// sandbox behind the namespace's egress NetworkPolicy. This is
			// DETERMINISTIC (config, not transient), so terminalize and park
			// like the fail-closed breaker, with the durable condition.
			finalStep = reconcile.StepFailed
			return r.egressBlockedFail(ctx, &run, runID, store.Fence(), err)
		}
		if contextasm.IsFailClosed(err) {
			finalStep = reconcile.StepFailed
			return r.failClosedPark(ctx, &run, runID, store.Fence(), err)
		}
		return ctrl.Result{}, fmt.Errorf("rundrive: drive %s: %w", req.NamespacedName, err)
	}
	if err := errors.Join(store.Err(), effects.Err()); err != nil {
		if errors.Is(err, errSandboxPending) {
			// Waiting on the sandbox pod to come up — the dominant poll loop
			// (ISI-5145). No step advanced this pass; drop the span.
			noopTick = true
			return r.requeueSandboxPending(ctx, runID), nil
		}
		if errors.Is(err, errEndpointSlotBusy) {
			// Parked behind a busy model-endpoint slot: the wait condition is
			// stamped idempotently, no durable step moves — a poll tick, but
			// ISI-8096: NOT a noopTick. The park is backoff-bounded now, so
			// this pass exports a properly-ended span and its logs resolve to
			// a real span instead of a dropped one.
			return r.waitEndpointSlot(ctx, &run, runID, err), nil
		}
		if errors.Is(err, errMeshPoolSaturated) {
			// ISI-7499 C4/D5: queued at a saturated mesh Supervisor — a
			// wait, not a failure (see the sibling branch above).
			noopTick = true
			return r.waitSupervisor(ctx, &run, runID, err), nil
		}
		if errors.Is(err, errSandboxGone) {
			// ISI-7548: a gone bind pod AFTER this lap's follow durably
			// settled SUCCEEDED is the expected end state, not a death —
			// the task finished; teardown-and-replace already recycles the
			// pod. Clear the stale marker and requeue so the follow gate
			// finalizes success; never fail finished work.
			if deferOK, derr := r.settleSucceededDefer(ctx, &run, cs); derr != nil {
				return ctrl.Result{}, derr
			} else if deferOK {
				slog.InfoContext(ctx, "rundrive: bind hit a gone sandbox after a succeeded settle; deferring to success finalize",
					"run.id", string(run.UID), "run.work_item_ref", run.Spec.WorkItemRef,
					"durable_step", string(cs.Step))
				if cerr := r.clearStaleSandbox(ctx, &run); cerr != nil {
					return ctrl.Result{}, cerr
				}
				return ctrl.Result{RequeueAfter: continueDelay}, nil
			}
			// ISI-7538: the sticky effects error is the gone-sandbox
			// death signal (see the sibling branch above).
			return r.bindGoneDeathPath(ctx, &run, cs)
		}
		if IsEgressBlocked(err) {
			// ISI-7705: the dispatch effect's egress guard failed fast
			// (external BYO FQDN + proxy-less sandbox + egress policy).
			// Deterministic — re-dispatch cannot succeed until the operator
			// carries the proxy env (or the netpol posture changes) — so
			// terminalize + park with the durable condition, exactly like the
			// fail-closed breaker below.
			finalStep = reconcile.StepFailed
			return r.egressBlockedFail(ctx, &run, runID, store.Fence(), err)
		}
		if contextasm.IsFailClosed(err) {
			// ISI-5543: the dispatch effect's context assembly failed closed
			// (must-include > window). This is DETERMINISTIC — the item/comment
			// history will not shrink and the model window is fixed — so the
			// generic requeue below would loop every ~11 min (no sandbox pod →
			// zombie reap → failed→todo settle → intake re-mint) forever, churning
			// a scarce per-endpoint gate slot. Terminalize the run and PARK the
			// item instead, so the breaker stops it here at this generation.
			finalStep = reconcile.StepFailed
			return r.failClosedPark(ctx, &run, runID, store.Fence(), err)
		}
		// An infrastructure error mid-effect must not read as "applied": requeue.
		return ctrl.Result{}, fmt.Errorf("rundrive: effects for %s: %w", req.NamespacedName, err)
	}
	// The drive got past the dispatch step this pass, so no endpoint or
	// agent wait is in effect: clear stale wait conditions left by an
	// earlier busy pass (transition-only — no patch when never stamped).
	r.clearEndpointSlotWait(ctx, &run)
	r.clearAgentSlotWait(ctx, &run)

	// A drive that advanced the durable step wakes the projector so the new
	// phase is projected without waiting for its resync (ISI-4381 Option A). The
	// kick is latency sugar — the projector's non-terminal resync is the
	// correctness backstop — so a nil hook or a full channel is harmless.
	if after := store.Step(); after != cs.Step && r.NotifyPhase != nil {
		r.NotifyPhase(&run)
	}

	switch after := store.Step(); {
	case reconcile.IsTerminal(after):
		finalStep = after
		return ctrl.Result{}, nil // done: succeeded/failed/cancelled
	default:
		// Non-terminal after a bounded drive. Reflect the resolved step on the
		// span's outcome, and if it is the SAME step we entered on (spin guard
		// hit or contention — the level-triggered running-wait poll), this pass
		// advanced nothing: it is a changeless poll tick (ISI-5145). A pass that
		// DID move the step (e.g. claiming → dispatching) keeps its span.
		finalStep = after
		if after == cs.Step {
			noopTick = true
		}
		return ctrl.Result{RequeueAfter: continueDelay}, nil
	}
}

// ConditionInvalidWorkItemRef is the abandonment marker the driver stamps on a
// Run whose spec.workItemRef cannot be a work-item id (ISI-4354): True means
// run-drive will never drive this Run — the ref is not a uuid, so no
// coordination row can exist for it. The projector's Ready condition is
// unaffected (a different condition type survives its SetStatusCondition
// merge), so both signals read side by side on the CR.
const ConditionInvalidWorkItemRef = "InvalidWorkItemRef"

// failClosedPark is the ISI-5543 circuit-breaker terminal for a DETERMINISTIC
// fail-closed dispatch error (context assembly must-include > window —
// contextasm.IsFailClosed). It terminalizes the run (step → failed) AND parks
// the work item (blocked_reason) in one coord transaction via FailClosedPark,
// so the settle's failed→todo lane move no longer feeds intake's re-mint loop:
// the item is blocked, surfaced on the board with the cause, and a human must
// resolve the sizing (shrink the item, split the work, or raise the model
// window per ISI-5540) and clear the block to re-dispatch. Fence-guarded: an
// ok=false means someone else settled the generation first, which is a clean
// absorb (no error, no requeue) — the terminal step the other path committed
// stops the drive exactly the same way.
func (r *Driver) failClosedPark(ctx context.Context, run *api.Run, runID string, fence int64, cause error) (ctrl.Result, error) {
	const reason = "context_window_exceeded"
	ok, err := r.Claims.FailClosedPark(ctx, run.Spec.WorkItemRef, runID, fence, reason)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: park fail-closed run %s: %w", runID, err)
	}
	if !ok {
		// Fence moved / already terminal: another path settled this generation.
		// Absorb — the committed terminal step stops the drive on the next pass.
		return ctrl.Result{}, nil
	}
	// ISI-7788: a fail-closed/egress-blocked park is terminal — release the
	// BYO endpoint permit now. The run never reaches the dispatcher's OnDone
	// and the parked item does not re-drive THIS Run, so the permit would
	// otherwise leak to the sweep backstop (which never fires while the
	// projector phase lags). Idempotent; nil-safe.
	if r.EndpointGate != nil {
		r.EndpointGate.ReleaseByRun(runID)
		// The endpoint permit is released: any BYO-slot park counter is
		// obsolete (ISI-8096).
		endpointWaitBackoffReset(runID)
	}
	slog.WarnContext(ctx, "rundrive: run failed closed (non-retryable); parked work item — not re-dispatching",
		"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
		"blocked_reason", reason, "cause", cause.Error())
	return ctrl.Result{}, nil
}

// ConditionSandboxEgressBlocked is the fail-fast marker the driver stamps on a
// Run whose resolved BYO model endpoint is an external FQDN the sandbox cannot
// reach (no effective KSQUAD_SANDBOX_*_PROXY for the host + egress-policed
// namespace) (ISI-7705): True means the run was terminated AT DISPATCH with a
// durable, non-null cause (this condition + the park's audit rows) instead of
// hanging ~134s on TCP SYN retries into an a2a follow_error →
// zombie_no_sandbox (ISI-7686). The projector's Ready condition is unaffected
// (a different condition type survives its SetStatusCondition merge).
const ConditionSandboxEgressBlocked = "SandboxEgressBlocked"

// egressBlockedFail is the ISI-7705 terminal for the dispatch-time egress
// guard (IsEgressBlocked): stamp the SandboxEgressBlocked condition on the Run
// — the durable, non-null evidence on the CR the ISI-7691 acceptance asks for
// — then FailClosedPark the work item (step → failed + run_failed_entered /
// work_item_parked audit rows + board comment, blocked_reason =
// sandbox_egress_blocked). The failure is DETERMINISTIC (operator proxy-env /
// netpol posture, not a transient fault): re-dispatch would hang the same
// ~134s and settle follow_error again, so the park stops the re-mint loop the
// way the ISI-5543 breaker does. Fence-guarded: ok=false means another path
// settled this generation first — a clean absorb.
func (r *Driver) egressBlockedFail(ctx context.Context, run *api.Run, runID string, fence int64, cause error) (ctrl.Result, error) {
	const reason = "sandbox_egress_blocked"
	r.stampEgressBlocked(ctx, run, cause)
	ok, err := r.Claims.FailClosedPark(ctx, run.Spec.WorkItemRef, runID, fence, reason)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: park egress-blocked run %s: %w", runID, err)
	}
	if !ok {
		// Fence moved / already terminal: another path settled this generation.
		// Absorb — the committed terminal step stops the drive on the next pass.
		return ctrl.Result{}, nil
	}
	// ISI-7788: a fail-closed/egress-blocked park is terminal — release the
	// BYO endpoint permit now. The run never reaches the dispatcher's OnDone
	// and the parked item does not re-drive THIS Run, so the permit would
	// otherwise leak to the sweep backstop (which never fires while the
	// projector phase lags). Idempotent; nil-safe.
	if r.EndpointGate != nil {
		r.EndpointGate.ReleaseByRun(runID)
		// The endpoint permit is released: any BYO-slot park counter is
		// obsolete (ISI-8096).
		endpointWaitBackoffReset(runID)
	}
	slog.WarnContext(ctx, "rundrive: run failed fast at dispatch — external BYO model endpoint unreachable from proxy-less sandbox behind egress NetworkPolicy; parked work item — not re-dispatching",
		"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
		"blocked_reason", reason, "cause", cause.Error())
	return ctrl.Result{}, nil
}

// stampEgressBlocked surfaces the ISI-7705 fail-fast cause as the
// SandboxEgressBlocked Run condition (idempotent — meta.SetStatusCondition is a
// no-op when it already holds). Best-effort like the endpoint-slot wait stamp:
// the park below is the mechanism, so a status hiccup must not turn the
// terminal into a reconcile error. NotFound means the Run left mid-flight.
func (r *Driver) stampEgressBlocked(ctx context.Context, run *api.Run, cause error) {
	patched := run.DeepCopy()
	changed := meta.SetStatusCondition(&patched.Status.Conditions, metav1.Condition{
		Type:               ConditionSandboxEgressBlocked,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "ProxylessExternalEndpoint",
		Message:            cause.Error(),
		LastTransitionTime: metav1.Now(),
	})
	if !changed {
		return
	}
	if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
		slog.WarnContext(ctx, "rundrive: could not surface SandboxEgressBlocked condition on the Run (terminal park continues regardless)",
			"run.id", string(run.UID), "err", err.Error())
	}
}

// abandonInvalidRef is the ISI-4354 terminal path for an unparseable
// spec.workItemRef: stamp the abandonment condition on the status (once —
// meta.SetStatusCondition is a no-op when it already holds), then absorb.
// No error, no requeue: nothing downstream can ever change — the ref is
// immutable spec, and the level-triggered resync is the only re-touch, where
// the guard short-circuits before any DB call.
func (r *Driver) abandonInvalidRef(ctx context.Context, run *api.Run) (ctrl.Result, error) {
	runID := string(run.UID)
	slog.WarnContext(ctx, "rundrive: run abandoned — spec.workItemRef is not a work-item uuid",
		"run.id", runID, "run.name", run.Name, "run.namespace", run.Namespace,
		"run.work_item_ref", run.Spec.WorkItemRef)
	patched := run.DeepCopy()
	changed := meta.SetStatusCondition(&patched.Status.Conditions, metav1.Condition{
		Type:               ConditionInvalidWorkItemRef,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "UnparseableWorkItemRef",
		Message: fmt.Sprintf("spec.workItemRef %q is not a work-item UUID; no coordination row can exist for it. "+
			"run-drive abandons this Run — fix the ref to a coord work-item UUID or delete the Run.",
			run.Spec.WorkItemRef),
		LastTransitionTime: metav1.Now(),
	})
	if !changed {
		return ctrl.Result{}, nil // already surfaced; pure absorb
	}
	if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil {
		// NotFound: the Run left mid-flight — nothing to surface, absorb.
		// Anything else is a real API failure: surface it (transient — the
		// next pass re-stamps idempotently; this is NOT the 22P02 loop).
		if apierrors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		return ctrl.Result{}, fmt.Errorf("rundrive: surface invalid workItemRef for %s/%s: %w",
			run.Namespace, run.Name, err)
	}
	return ctrl.Result{}, nil
}

// park records the single durable wake for a Run parked on a pause step (3.7)
// when none exists, then hands ownership to the timer — no requeue poll.
func (r *Driver) park(ctx context.Context, run *api.Run, runID string) (ctrl.Result, error) {
	_, exists, err := r.Pauses.Pending(ctx, run.Spec.WorkItemRef)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: pause lookup %s: %w", run.Spec.WorkItemRef, err)
	}
	if !exists {
		if _, err := r.Pauses.Record(ctx, run.Spec.WorkItemRef, runID, nil); err != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: record pause %s: %w", run.Spec.WorkItemRef, err)
		}
		if r.Notify != nil {
			r.Notify() // the new episode may wake earlier than the timer's current sleep
		}
	}
	return ctrl.Result{}, nil
}

// followSucceeded reports whether this run's latest a2a dispatch lap durably
// settled with a succeeded outcome (ISI-4435). It returns false (not an error to
// the caller) when no Settle reader is wired — unit tests and ledger-only runs
// keep the pre-4435 death-path behaviour. A read error IS surfaced so the drive
// requeues rather than misclassifying a completed run as a death on a transient
// DB stall.
func (r *Driver) followSucceeded(ctx context.Context, runID string) (bool, error) {
	if r.Settle == nil {
		return false, nil
	}
	_, settled, outcome, err := r.Settle.RunFollowOutcome(ctx, runID)
	if err != nil {
		return false, err
	}
	return settled && outcome == coord.SettleOutcomeSucceeded, nil
}

// settleSucceededDefer (ISI-7548) reports whether THIS run's current a2a lap
// has durably settled SUCCEEDED. It is the last-chance guard on every death
// path: during API-stall windows (host freezes, operator leader-election
// restarts) the settle marker can land between the top-of-pass settledOK read
// and the death-path commit, and the gone-sandbox path then terminal-fails a
// lap whose agent task already finished — live evidence 2026-11-17: laps
// settled succeeded 13:47:42Z / 13:48:06Z terminal-failed 30s later, failing
// one run per verification batch before retry recovery. A foreign holder
// never defers (its own driver owns the death handling); a settle-read error
// surfaces so a transient DB stall is never defaulted into a terminal.
func (r *Driver) settleSucceededDefer(ctx context.Context, run *api.Run, cs ClaimState) (bool, error) {
	if cs.RunID != string(run.UID) {
		return false, nil
	}
	ok, err := r.followSucceeded(ctx, string(run.UID))
	if err != nil {
		return false, fmt.Errorf("rundrive: settle re-read for %s: %w", string(run.UID), err)
	}
	return ok, nil
}

// followSettledNonSuccess reports whether this run's LATEST a2a dispatch lap
// durably settled with a non-succeeded terminal outcome (failed or
// follow_error) — the agent turn is over (ISI-7524). The §5.3 death path must
// finalize such a lap directly: unlike a lease death or a gone sandbox, a
// settled lap can sit on a live pod with a freshly renewed lease forever, so
// no other detector ever fires. Nil Settle keeps the pre-ISI-7524 behaviour
// (unit tests / ledger-only runs); a read error is surfaced so the drive
// requeues rather than misclassifying a transient DB stall as terminal.
func (r *Driver) followSettledNonSuccess(ctx context.Context, runID string) (bool, error) {
	if r.Settle == nil {
		return false, nil
	}
	_, settled, outcome, err := r.Settle.RunFollowOutcome(ctx, runID)
	if err != nil {
		return false, err
	}
	return settled && (outcome == coord.SettleOutcomeFailed || outcome == coord.SettleOutcomeFollowError), nil
}

// dead reports the 3.2 death signal: in flight, held, and the lease expired.
func (r *Driver) dead(cs ClaimState) bool {
	if cs.Holder == "" || cs.LeaseExpiresAt == nil {
		return false
	}
	return inFlightStep(cs.Step) && r.now().After(*cs.LeaseExpiresAt)
}

// reapGoneSandbox is the ISI-4310 gone-sandbox death signal: the Run is in
// flight, holds the checkout, its status.sandboxRef names a pod — and that pod
// is NotFound. When that holds, the stale bind is cleared BEFORE the caller
// routes through retryOrFail (whose §9.3 teardown-and-replace releases the
// pool's dead by-run binding): the durable coord.sandbox_bind marker is
// removed (so the retry lap's BindSandbox provisions a FRESH sandbox instead
// of reattaching to the dead ref), and status.sandboxRef is nulled (the
// console must not point at a corpse while the lap re-claims). Every step is
// idempotent — a crash mid-recovery re-detects the NotFound on the next pass
// and redoes the no-ops. A pod that is merely unreachable/pending is NOT
// gone: only apierrors.IsNotFound counts, everything else is a transient
// infrastructure error the caller requeues on. A checkout held by a foreign
// run is skipped — that holder's own driver owns the death handling (the
// fence-first RetryEnter must never reclaim a live foreign lease).
func (r *Driver) reapGoneSandbox(ctx context.Context, run *api.Run, cs ClaimState) (bool, error) {
	runID := string(run.UID)
	if cs.RunID != runID || !inFlightStep(cs.Step) {
		return false, nil
	}
	ref := run.Status.SandboxRef
	if ref == nil || ref.Name == "" {
		return false, nil
	}
	ns := ref.Namespace
	if ns == "" {
		ns = run.Namespace
	}
	var pod corev1.Pod
	err := r.Get(ctx, client.ObjectKey{Namespace: ns, Name: ref.Name}, &pod)
	if err == nil {
		return false, nil
	}
	if !apierrors.IsNotFound(err) {
		return false, fmt.Errorf("rundrive: probe sandbox pod %s/%s for gone-sandbox check: %w", ns, ref.Name, err)
	}
	slog.InfoContext(ctx, "rundrive: bound sandbox pod is gone; entering death path",
		"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
		"sandbox.pod", ref.Name, "durable_step", string(cs.Step))

	// No pool teardown here: the caller routes through retryOrFail, whose §9.3
	// teardown-and-replace already releases the (dead) by-run binding.
	// The durable marker clear is what turns the retry lap into a FRESH bind;
	// an error here is infrastructure (DB down) — surface it, the level-
	// triggered next pass re-detects the gone pod and redoes the recovery.
	if err := r.clearStaleSandbox(ctx, run); err != nil {
		return false, err
	}
	return true, nil
}

// clearStaleSandbox drops a dead sandbox durable footprint so the next lap
// provisions fresh warmth instead of reattaching to the corpse: the
// coord.sandbox_bind marker (a retry lap BindSandbox would otherwise see
// the marker and hand back the dead ref) and the status.sandboxRef the
// console points at. Idempotent; shared by the ISI-4310 gone-pod probe and
// the ISI-7538 bind-error death path. An error is infrastructure (DB or
// apiserver down) — surface it, the level-triggered next pass re-detects
// and redoes the no-ops.
func (r *Driver) clearStaleSandbox(ctx context.Context, run *api.Run) error {
	runID := string(run.UID)
	if r.BindClear != nil {
		if err := r.BindClear.ClearSandboxBind(ctx, runID); err != nil {
			return fmt.Errorf("rundrive: clear sandbox bind for gone pod: %w", err)
		}
	}
	// Null the stale status ref (idempotent merge patch); nil on a run whose
	// ref was never observed is a harmless no-op patch.
	patch := client.RawPatch(types.MergePatchType, []byte(`{"status":{"sandboxRef":null}}`))
	if err := r.Status().Patch(ctx, run, patch); err != nil {
		return fmt.Errorf("rundrive: clear status.sandboxRef: %w", err)
	}
	return nil
}

// bindGoneDeathPath routes a bind-time gone-sandbox error (ISI-7538) into
// the 5.3 retry-or-fail death path. Before this, the generic requeue
// re-drove BindSandbox into the same NotFound forever (live: run
// intake-db7fa412 on build ddf159d6 looping every few seconds after its
// sandbox pod died mid-run), keeping the unsettled lap as an in-process BYO
// endpoint holder that could never settle — the single-slot gate starved
// every queued run behind the corpse. Clearing the stale bind first makes
// the retry lap provision a fresh sandbox; a spent budget terminalizes,
// releasing the endpoint and agent slots — the wedge is bounded either way.
func (r *Driver) bindGoneDeathPath(ctx context.Context, run *api.Run, cs ClaimState) (ctrl.Result, error) {
	runID := string(run.UID)
	slog.InfoContext(ctx, "rundrive: bind hit a gone sandbox pod; entering death path",
		"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
		"durable_step", string(cs.Step))
	if err := r.clearStaleSandbox(ctx, run); err != nil {
		return ctrl.Result{}, err
	}
	return r.retryOrFail(ctx, run, cs)
}

// inFlightStep reports whether the durable step is one the machine drives
// while a bound sandbox may be executing the Run's task.
func inFlightStep(s reconcile.Step) bool {
	return s == reconcile.StepDispatching ||
		s == reconcile.StepRunning ||
		s == reconcile.StepCollecting
}

// leaseExpired reports whether the claim-row lease has lapsed (absent counts
// as expired: an unheld or lease-less checkout is free-or-expired to the §6.2
// guard, so the drive re-acquires rather than assuming stale custody).
func (r *Driver) leaseExpired(cs ClaimState) bool {
	return cs.LeaseExpiresAt == nil || r.now().After(*cs.LeaseExpiresAt)
}

// retryOrFail executes the §5.3 decision after a death (or a failed attempt):
// within the effective retry budget → §6.3 fence-first RetryEnter + backoff;
// outside it → terminal FailEnter. The dead run's sandbox is torn down first
// so the retry lap provisions a fresh one (never reattaches a corpse). The
// budget is retryBudget (not the raw maxRetries): an intake-minted Run with no
// policy still gets an INFRA-class lap for a transient death (ISI-7498).
func (r *Driver) retryOrFail(ctx context.Context, run *api.Run, cs ClaimState) (ctrl.Result, error) {
	runID := string(run.UID)
	// ISI-7499 C4/D5: a run parked in a dispatch queue (BYO endpoint slot,
	// per-agent slot, or Supervisor mesh saturation) is WAITING, not dying.
	// Its queue wait burns no retry budget for ANY class and can never
	// terminalize the run — the C1 evidence pack (ISI-7508): party-batch
	// waiters were stamped terminal Failed ≤1s after mint when a racing
	// path classified the wrapped EndpointBusy error as a death. Guard:
	// a LIVE wait marker plus no a2a dispatch settlement (the run never
	// reached an agent) re-parks at the wait cadence; a run that HAS
	// dispatched keeps the pre-C4 death semantics (its wait marker, if any,
	// is stale — cleared on the first past-dispatch pass). A settle-read
	// error surfaces so a transient DB stall is never defaulted into a
	// terminal.
	if queuedAwaitingDispatch(run) {
		never, serr := r.neverDispatched(ctx, run)
		if serr != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: queue-wait settle read for %s: %w", runID, serr)
		}
		if never {
			// ISI-8097 #2: demoted INFO→DEBUG — this death-path re-park fires on
			// every poll of a parked waiter and was part of the log storm.
			// ISI-8097 #1: re-drive on the backing-off cadence.
			slog.DebugContext(ctx, "rundrive: run is queued awaiting dispatch; death path re-parks instead of failing",
				"run.id", runID, "run.name", run.Name, "run.namespace", run.Namespace)
			return ctrl.Result{RequeueAfter: r.endpointWaitBackoff(runID)}, nil
		}
	}
	// ISI-7548: a lap whose follow durably settled SUCCEEDED is a finished
	// run, not a death. Re-read the marker one last time before any
	// RetryEnter/FailEnter: if it flipped to succeeded since the top-of-pass
	// read (the stall-window race), defer to the machine drive, whose follow
	// gate finalizes collecting to succeeded. Never fail or re-lap work that
	// already finished.
	if deferOK, derr := r.settleSucceededDefer(ctx, run, cs); derr != nil {
		return ctrl.Result{}, derr
	} else if deferOK {
		slog.InfoContext(ctx, "rundrive: death path deferred; a2a lap settled succeeded",
			"run.id", runID, "run.work_item_ref", run.Spec.WorkItemRef,
			"durable_step", string(cs.Step))
		return ctrl.Result{RequeueAfter: continueDelay}, nil
	}
	if r.Sandbox != nil {
		// Best-effort: a stuck teardown must not block the custody fix; the
		// pool's draining state retries it (§9.3).
		_ = r.Sandbox.Release(ctx, runID)
	}
	budget, err := r.retryBudget(ctx, run)
	if err != nil {
		// A transient follow-read error must not be MISCLASSIFIED as a business
		// failure and terminal-fail the seat — surface it so the level-triggered
		// next pass re-reads and re-decides (same discipline as followSucceeded).
		return ctrl.Result{}, fmt.Errorf("rundrive: retry budget for %s: %w", runID, err)
	}
	laps, err := r.Claims.LapsUsed(ctx, runID)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: count laps for %s: %w", runID, err)
	}
	if laps < budget {
		if _, ok, err := r.Claims.RetryEnter(ctx, run.Spec.WorkItemRef, runID, cs.Fence); err != nil {
			return ctrl.Result{}, fmt.Errorf("rundrive: retry-enter %s: %w", run.Spec.WorkItemRef, err)
		} else if !ok {
			// Fence moved under us (another leader reclaimed): re-read next pass.
			return ctrl.Result{RequeueAfter: continueDelay}, nil
		}
		// ISI-7788: a retry lap entered BEFORE the run ever dispatched (the
		// durable step never got past claiming_sandbox — the sandbox
		// claim-failure requeue path) releases the BYO endpoint permit for
		// the backoff window: a never-dispatched holder is not using the
		// endpoint, and the kept permit starved the queue behind a
		// non-dispatching holder on a 1-slot endpoint. The next lap re-acquires
		// through the gate's queue like any waiter. A run that HAS dispatched
		// (in-flight step) still keeps the permit — its next lap re-attaches
		// the follow and no other run may jump that lap's backoff queue.
		if r.EndpointGate != nil && !inFlightStep(cs.Step) {
			r.EndpointGate.ReleaseByRun(runID)
			// The endpoint permit is released: any BYO-slot park counter is
			// obsolete (ISI-8096).
			endpointWaitBackoffReset(runID)
		}
		return ctrl.Result{RequeueAfter: r.BackoffFor(run, laps+1)}, nil
	}
	if _, err := r.Claims.FailEnter(ctx, run.Spec.WorkItemRef, runID, cs.Fence); err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: fail-enter %s: %w", run.Spec.WorkItemRef, err)
	}
	// ISI-5037 defensive release: a terminally failed run never reaches the
	// dispatcher's OnDone, so its BYO endpoint permit would leak and queue
	// every later run on that endpoint forever. Idempotent; nil-safe. (The
	// retry path KEEPS the permit for a run that HAS dispatched: the same
	// run re-acquires it as a no-op on the next lap, so no other run can jump
	// a lap's backoff queue; a pre-dispatch retry releases it instead,
	// ISI-7788.)
	if r.EndpointGate != nil {
		r.EndpointGate.ReleaseByRun(runID)
		// The endpoint permit is released: any BYO-slot park counter is
		// obsolete (ISI-8096).
		endpointWaitBackoffReset(runID)
	}
	// ISI-7499 C4: same discipline on the agent axis — a terminally failed
	// run frees its per-agent dispatch slot so the agent's queue admits its
	// best waiter. (The retry path KEEPS the slot for the same reason the
	// endpoint permit is kept: the same run re-grants idempotently next
	// lap.)
	if r.AgentGate != nil {
		r.AgentGate.Release(runID)
	}
	return ctrl.Result{}, nil
}

// cancelFinish is the §3.3 operator-side kill completion: tear the killed
// Run's sandbox down (best-effort) then commit the guarded cancelling →
// cancelled finish over the shared coord kill seam. The kill was already
// recorded fence-first at the apiserver (CancelEnter cleared the holder/lease),
// so this NEVER runs the happy-path machine — it just teardown-and-finishes.
func (r *Driver) cancelFinish(ctx context.Context, run *api.Run, cs ClaimState) (ctrl.Result, error) {
	runID := string(run.UID)
	if r.Sandbox != nil {
		// Best-effort: a stuck teardown must not block the terminal finish;
		// the pool's draining state retries it (§9.3).
		_ = r.Sandbox.Release(ctx, runID)
	}
	ok, err := r.Claims.CancelFinish(ctx, run.Spec.WorkItemRef, runID, cs.Fence)
	if err != nil {
		return ctrl.Result{}, fmt.Errorf("rundrive: cancel-finish %s: %w", run.Spec.WorkItemRef, err)
	}
	if !ok {
		// Fence moved under us (another kill/teardown raced): re-read next pass.
		return ctrl.Result{RequeueAfter: continueDelay}, nil
	}
	// ISI-5037 defensive release: a killed run's follow ends errored (or
	// never started), and an errored OnDone keeps the permit by design — so
	// the terminal kill is the last certain chance to free the endpoint slot.
	if r.EndpointGate != nil {
		r.EndpointGate.ReleaseByRun(runID)
		// The endpoint permit is released: any BYO-slot park counter is
		// obsolete (ISI-8096).
		endpointWaitBackoffReset(runID)
	}
	// ISI-7499 C4: the killed run's per-agent dispatch slot frees with the
	// same terminal certainty.
	if r.AgentGate != nil {
		r.AgentGate.Release(runID)
	}
	return ctrl.Result{}, nil
}

// OnCancelDue is the kill sweep's wake: each work item still at cancelling has
// its owning Run(s) kicked back into the drive loop, where cancelFinish tears
// the sandbox down and commits the terminal cancelled transition. Pure latency
// sugar for the kick — correctness is level-triggered off the durable step.
func (r *Driver) OnCancelDue(ctx context.Context, due []string) {
	for _, workItemID := range due {
		r.kickWorkItem(ctx, workItemID)
	}
}

// OnInFlightSweep is the periodic in-flight sweep's wake (ISI-7536): each work
// item still at an in-flight durable step has its owning Run(s) kicked back
// into the drive loop. The level-triggered Reconcile is a cheap no-op for a
// healthy Run; for one wedged against a reaped sandbox it drives
// reapGoneSandbox → retryOrFail — the recovery an operator roll's dropped 2s
// self-poll chain used to be the only prompt carrier of.
func (r *Driver) OnInFlightSweep(ctx context.Context, due []string) {
	for _, workItemID := range due {
		r.kickWorkItem(ctx, workItemID)
	}
}

// OnResumeDue is the 3.7 wake: each due episode re-enters its Run into
// dispatching (guarded) and kicks the Run CR back into the drive loop.
func (r *Driver) OnResumeDue(ctx context.Context, due []coord.ProdDuePause) {
	for _, d := range due {
		ok, err := r.Claims.RequeuePaused(ctx, d.WorkItemID)
		if err != nil || !ok {
			// err: transient infra failure — the episode is already claimed
			// (resumed_at stamped, exactly-once), so the honest backstop is
			// manual/operator re-drive, NOT an automatic retry storm (which
			// is exactly what 3.7 exists to prevent). !ok: the step moved on
			// (already requeued or terminal) — nothing to do.
			continue
		}
		r.kickWorkItem(ctx, d.WorkItemID)
	}
}

// kickWorkItem enqueues every Run owning the work item through the resume
// channel source.
func (r *Driver) kickWorkItem(ctx context.Context, workItemID string) {
	var runs api.RunList
	if err := r.List(ctx, &runs, client.MatchingFields{workItemField: workItemID}); err != nil {
		return
	}
	for i := range runs.Items {
		select {
		case r.resumeCh <- event.TypedGenericEvent[client.Object]{Object: &runs.Items[i]}:
		default: // full: level-triggered resync is the backstop
		}
	}
}

// firstAgentName is the board-attribution agent for one Run (ISI-4237): the
// first entry of spec.agents — the M1 "one agent, one ticket" dispatch the
// intake path builds and the dispatcher binds. "" when the spec names none
// (the acquire then skips the assignee stamp — honest unassigned, never a
// fabricated name).
func firstAgentName(run *api.Run) string {
	if len(run.Spec.Agents) == 0 {
		return ""
	}
	return run.Spec.Agents[0].Name
}

// maxRetries reads the EXPLICIT spec.retryPolicy budget (nil policy = 0: no
// operator-declared automatic retry). retryBudget layers the INFRA-class
// default over this for the nil-policy case.
func maxRetries(run *api.Run) int {
	if run.Spec.RetryPolicy == nil || run.Spec.RetryPolicy.MaxRetries == nil {
		return 0
	}
	return int(*run.Spec.RetryPolicy.MaxRetries)
}

// retryBudget is the effective number of retry laps a death is decided against.
// An explicit spec.retryPolicy.maxRetries wins unconditionally — operator intent
// is honoured for business and infra deaths alike. With no explicit policy (every
// intake-minted Run), the budget depends on the death CLASS, read from the run's
// latest a2a follow settlement:
//
//   - a clean BUSINESS failure — the follow settled `failed`, a terminal
//     non-success the agent itself reported — keeps the pre-ISI-7498 zero-retry
//     default: blindly re-dispatching a deterministic task failure just burns the
//     same work twice (and the failure is already surfaced on the ticket).
//   - every OTHER death is INFRA-class: a follow_error (broken SSE/transport — not
//     proof the agent finished), a death with no settlement at all (a parked
//     slot-waiter whose sandbox was reaped across an operator restart — it never
//     dispatched, so no lap settled), or a lease lapse under a died holder. These
//     get defaultInfraRetries so a transient kill consumes a lap, not a seat.
//
// A nil Settle reader (unit tests / ledger-only, non-a2a runs) disables the
// classification and keeps the explicit-policy-only budget — the same opt-in
// discipline followSucceeded uses. A follow read error is surfaced (not swallowed)
// so the caller requeues rather than defaulting a transient DB stall into either
// direction.
func (r *Driver) retryBudget(ctx context.Context, run *api.Run) (int, error) {
	if run.Spec.RetryPolicy != nil && run.Spec.RetryPolicy.MaxRetries != nil {
		return int(*run.Spec.RetryPolicy.MaxRetries), nil
	}
	if r.Settle == nil {
		return 0, nil
	}
	_, settled, outcome, err := r.Settle.RunFollowOutcome(ctx, string(run.UID))
	if err != nil {
		return 0, err
	}
	if settled && outcome == coord.SettleOutcomeFailed {
		return 0, nil // clean business failure: keep current (zero-retry) semantics
	}
	return defaultInfraRetries, nil
}

// requeueSandboxPending is the quiet requeue for the ISI-4441/ISI-5028
// bind/readiness race: the sandbox is bound but its pod is not yet networked or
// not yet Ready (supervisor :8080 still refusing). It logs at debug (the race is
// normal, not a warning) and requeues with the short continue delay, returning a
// nil error to its caller so the reconcile span records NO exception. A pod that
// never gets an IP or never becomes Ready ages past podIPReadyDeadline and stops
// carrying errSandboxPending, so it surfaces as a loud, recorded error instead.
func (r *Driver) requeueSandboxPending(ctx context.Context, runID string) ctrl.Result {
	slog.DebugContext(ctx, "rundrive: sandbox pod not ready to dispatch yet; requeuing (bind/readiness race)",
		"run.id", runID)
	return ctrl.Result{RequeueAfter: continueDelay}
}

// ConditionEndpointSlotWait is the legible-wait marker the driver stamps on a
// Run whose BYO model endpoint has no free slot (ISI-5037): True means the
// Run is queued OUTSIDE the endpoint — dispatched nowhere, burning no retry
// budget — until the holding run finishes. The projector's Ready condition is
// unaffected (a different condition type survives its SetStatusCondition
// merge), so both signals read side by side on the CR. The driver clears it
// on the first pass that gets past the dispatch step.
const ConditionEndpointSlotWait = "WaitingForEndpointSlot"

// waitEndpointSlot is the quiet requeue for a run whose resolved BYO endpoint
// is fully held by other run(s) (ISI-5037): the single-stream Ollama endpoint
// queues concurrent streams with an unbounded first-token wait, so dispatching
// now would kill the run on the shim's first-output watchdog. Instead the run
// waits here — no lap consumed, no span exception — and retries on a slow
// cadence. The wait is surfaced on the CR so a long hold reads as a queue,
// not as the silent stall ISI-5036 chased. The wrapped error names the
// endpoint and the holding run.
func (r *Driver) waitEndpointSlot(ctx context.Context, run *api.Run, runID string, busyErr error) ctrl.Result {
	patched := run.DeepCopy()
	changed := meta.SetStatusCondition(&patched.Status.Conditions, metav1.Condition{
		Type:               ConditionEndpointSlotWait,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "EndpointBusy",
		Message: fmt.Sprintf("Waiting for a slot on the BYO model endpoint: %s. "+
			"The run is queued and dispatches when the holding run releases the endpoint.",
			busyErr.Error()),
		LastTransitionTime: metav1.Now(),
	})
	// ISI-8097 #2: demoted INFO→DEBUG and EDGE-TRIGGERED — log only when the
	// wait condition actually transitions (changed), not on every poll of an
	// already-parked run. At INFO on every poll this line was 38k of a single
	// trace's 132k daily log lines; edge-triggered + DEBUG it reads as the state
	// change it is, and the live CR condition remains the durable surface.
	if changed {
		slog.DebugContext(ctx, "rundrive: BYO endpoint has no free slot; run waits outside the endpoint",
			"run.id", runID, "run.name", run.Name, "run.namespace", run.Namespace, "err", busyErr.Error())
		// Best-effort: the wait itself is already correct without the surface
		// (the requeue below is the mechanism); a status hiccup must not turn
		// a benign queue into a reconcile error. NotFound means the Run left
		// mid-flight — nothing to surface.
		if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
			slog.WarnContext(ctx, "rundrive: could not surface endpoint-slot wait on the Run (wait continues regardless)",
				"run.id", runID, "err", err.Error())
		}
	}
	// ISI-8096: jittered exponential backoff replaces the fixed poll — see
	// endpointWaitBackoff for the curve and the restart-herd rationale.
	return ctrl.Result{RequeueAfter: r.endpointWaitBackoff(runID)}
}

// clearEndpointSlotWait removes a stale WaitingForEndpointSlot condition once
// a drive pass makes it past the dispatch step (the slot was acquired, or the
// run has no BYO endpoint). Transition-only: no patch when nothing is stamped.
// Best-effort like the stamp — a failed clear replays on the next pass.
func (r *Driver) clearEndpointSlotWait(ctx context.Context, run *api.Run) {
	if meta.FindStatusCondition(run.Status.Conditions, ConditionEndpointSlotWait) == nil {
		return
	}
	patched := run.DeepCopy()
	if !meta.RemoveStatusCondition(&patched.Status.Conditions, ConditionEndpointSlotWait) {
		return
	}
	// The run left the park (slot acquired or no BYO endpoint): restart the
	// backoff curve for any future wait (ISI-8096).
	endpointWaitBackoffReset(string(run.UID))
	if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
		slog.WarnContext(ctx, "rundrive: could not clear endpoint-slot wait condition",
			"run.id", string(run.UID), "err", err.Error())
	}
}

// ConditionAgentSlotWait is the legible-wait marker the driver stamps on a
// Run whose agent already has another run in flight (ISI-7499 C4): True means
// the Run is queued on the per-agent non-preemptive dispatch queue —
// dispatched nowhere, burning no retry budget — until the in-flight run goes
// terminal. Side by side with WaitingForEndpointSlot (a different condition
// type survives the projector's SetStatusCondition merge), the roster reads
// "queued" off a stable marker instead of oscillating (D6's input).
const ConditionAgentSlotWait = "WaitingForAgentSlot"

// waitAgentSlot is the quiet requeue for a run whose agent is busy with
// another run (ISI-7499 C4): mirror of waitEndpointSlot — no lap consumed, no
// span exception, a slow cadence requeue, and the legible CR condition so a
// long hold reads as a queue. The wrapped error names the agent and the
// in-flight run.
func (r *Driver) waitAgentSlot(ctx context.Context, run *api.Run, runID string, busyErr error) ctrl.Result {
	slog.InfoContext(ctx, "rundrive: agent busy with another run; run waits in the per-agent queue",
		"run.id", runID, "run.name", run.Name, "run.namespace", run.Namespace, "err", busyErr.Error())
	patched := run.DeepCopy()
	changed := meta.SetStatusCondition(&patched.Status.Conditions, metav1.Condition{
		Type:               ConditionAgentSlotWait,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "AgentBusy",
		Message: fmt.Sprintf("Waiting for the agent's in-flight run to finish: %s. "+
			"The run is queued on the per-agent dispatch queue and dispatches when the current run goes terminal.",
			busyErr.Error()),
		LastTransitionTime: metav1.Now(),
	})
	if changed {
		// Best-effort like waitEndpointSlot: the requeue below is the
		// mechanism; a status hiccup must not turn a benign queue into a
		// reconcile error.
		if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
			slog.WarnContext(ctx, "rundrive: could not surface agent-slot wait on the Run (wait continues regardless)",
				"run.id", runID, "err", err.Error())
		}
	}
	return ctrl.Result{RequeueAfter: agentSlotWaitDelay}
}

// clearAgentSlotWait removes a stale WaitingForAgentSlot condition once a
// drive pass makes it past the dispatch step (the agent slot was acquired).
// Transition-only; best-effort — a failed clear replays on the next pass.
func (r *Driver) clearAgentSlotWait(ctx context.Context, run *api.Run) {
	if meta.FindStatusCondition(run.Status.Conditions, ConditionAgentSlotWait) == nil {
		return
	}
	patched := run.DeepCopy()
	if !meta.RemoveStatusCondition(&patched.Status.Conditions, ConditionAgentSlotWait) {
		return
	}
	if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
		slog.WarnContext(ctx, "rundrive: could not clear agent-slot wait condition",
			"run.id", string(run.UID), "err", err.Error())
	}
}

// waitSupervisor is the quiet requeue for a mesh-routed run refused by a
// saturated Supervisor pool (ISI-7499 C4/D5 riding ISI-5831 S4): the
// transport stamped the QueuedAtSupervisor legible marker and exempted the
// run from the pod-less zombie reap; this re-park keeps the wait off the
// error/backoff path — no span exception, no retry-lap burn — at the same
// slow cadence as the other dispatch queues. Idempotent condition stamp in
// case the transport's best-effort patch raced.
func (r *Driver) waitSupervisor(ctx context.Context, run *api.Run, runID string, satErr error) ctrl.Result {
	slog.InfoContext(ctx, "rundrive: mesh supervisor pool saturated; run queued at the Supervisor",
		"run.id", runID, "run.name", run.Name, "run.namespace", run.Namespace, "err", satErr.Error())
	patched := run.DeepCopy()
	changed := meta.SetStatusCondition(&patched.Status.Conditions, metav1.Condition{
		Type:               ConditionQueuedAtSupervisor,
		Status:             metav1.ConditionTrue,
		ObservedGeneration: run.Generation,
		Reason:             "MeshPoolSaturated",
		Message: "Mesh route leg refused (pool saturated): the run is queued at the Supervisor " +
			"and re-drives when a standing process frees. Exempt from the pod-less zombie reap (D9.1).",
		LastTransitionTime: metav1.Now(),
	})
	if changed {
		if err := r.Status().Patch(ctx, patched, client.MergeFrom(run)); err != nil && !apierrors.IsNotFound(err) {
			slog.WarnContext(ctx, "rundrive: could not surface Supervisor-queue wait on the Run (wait continues regardless)",
				"run.id", runID, "err", err.Error())
		}
	}
	return ctrl.Result{RequeueAfter: endpointSlotWaitDelay}
}

// endpointWaitPolls counts, per run uid, the consecutive passes a run has
// spent parked on a busy BYO endpoint slot (ISI-8096). Process-local by
// design: a restart resets the curve, and the first re-poll after a restart
// is full-jitter anyway. Entries are dropped when the wait clears
// (clearEndpointSlotWait) and on the terminal defensive releases, so the
// map tracks only live parked runs.
var endpointWaitPolls sync.Map // map[run uid]int

// endpointWaitBackoff paces a BYO-slot-parked run's re-poll (ISI-8096). The
// fixed endpointSlotWaitDelay poll re-drove the whole buildTask read chain
// every 10s per parked run in lockstep, which at 13 parked runs meant 132k
// log lines, ~3.1k drives/min and zero exported spans in 92 minutes.
// Attempt 1 is full jitter over [endpointWaitBackoffBase, endpointSlotWaitDelay]
// so a restart or leader change that enqueues every active run in the same
// instant (the 13-run 06:52:09.6xx thundering herd) spreads its first re-poll
// instead of polling in lockstep; attempts >= 2 grow with equal jitter toward
// endpointWaitBackoffCap (30s, kept well inside the endpoint gate's 90s
// waiter TTL so a re-poll always refreshes the FIFO entry before eviction).
func (r *Driver) endpointWaitBackoff(runID string) time.Duration {
	n := 1
	if v, ok := endpointWaitPolls.LoadOrStore(runID, 1); ok {
		n = v.(int) + 1
		endpointWaitPolls.Store(runID, n)
	}
	if n == 1 {
		jitterWindow := endpointSlotWaitDelay - endpointWaitBackoffBase
		return endpointWaitBackoffBase + time.Duration(r.rand()*float64(jitterWindow))
	}
	return coord.EqualJitter(endpointWaitBackoffBase, endpointWaitBackoffCap, n, r.rand())
}

// endpointWaitBackoffReset drops a run's park-pass counter once it leaves the
// BYO-slot wait (slot acquired, no BYO endpoint, or terminal) so a later park
// restarts the curve from the jittered first attempt.
func endpointWaitBackoffReset(runID string) {
	endpointWaitPolls.Delete(runID)
}

// BackoffFor is the retry-lap delay (attempt is 1-based): equal jitter over
// the capped exponential, base from spec.retryPolicy.backoffSeconds (default 1s).
func (r *Driver) BackoffFor(run *api.Run, attempt int) time.Duration {
	base := defaultBackoffBase
	if run.Spec.RetryPolicy != nil && run.Spec.RetryPolicy.BackoffSeconds != nil &&
		*run.Spec.RetryPolicy.BackoffSeconds >= 1 {
		base = time.Duration(*run.Spec.RetryPolicy.BackoffSeconds) * time.Second
	}
	return coord.EqualJitter(base, backoffCap, attempt, r.rand())
}

// forgetRun drops the ISI-8097 startup-jitter record for a run once it goes
// terminal or is deleted, so the startupJittered map does not grow unbounded
// over the operator's lifetime. The BYO-slot backoff counter is cleaned
// separately by endpointWaitBackoffReset at the gate-release sites. Idempotent
// and nil-safe.
func (r *Driver) forgetRun(runID string) {
	r.startupJittered.Delete(runID)
}

// perRunTraceContext puts a stable, per-run remote span context on ctx so the
// run.reconcile span started from it roots the run's OWN trace (ISI-8097 #4):
// the trace_id is derived deterministically from run.id, so every reconcile
// pass of one run shares one trace_id while distinct runs never collide onto a
// shared (process-scoped) trace. The synthetic parent span is never emitted —
// only the reconcile span and its children export — mirroring the
// trace_id-only reconstruction pkg/events already relies on.
func perRunTraceContext(ctx context.Context, runID string) context.Context {
	sum := sha256.Sum256([]byte(runID))
	var tid trace.TraceID
	copy(tid[:], sum[0:16])
	var sid trace.SpanID
	copy(sid[:], sum[16:24])
	if tid == (trace.TraceID{}) { // never the all-zero (invalid) trace id
		tid[0] = 1
	}
	if sid == (trace.SpanID{}) { // never the all-zero (invalid) span id
		sid[0] = 1
	}
	sc := trace.NewSpanContext(trace.SpanContextConfig{
		TraceID:    tid,
		SpanID:     sid,
		TraceFlags: trace.FlagsSampled,
		Remote:     true,
	})
	return trace.ContextWithRemoteSpanContext(ctx, sc)
}

func (r *Driver) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

func (r *Driver) rand() float64 {
	if r.Rand != nil {
		return r.Rand()
	}
	return 0.5 // deterministic midpoint when unset (tests inject)
}

func (r *Driver) maxPasses() int {
	if r.MaxPasses > 0 {
		return r.MaxPasses
	}
	return DefaultMaxPasses
}

func (r *Driver) workers() int {
	if r.Workers > 0 {
		return r.Workers
	}
	return DefaultWorkers
}

func isPaused(s reconcile.Step) bool {
	return s == reconcile.StepPaused || s == reconcile.StepPausedRateLimited
}

// ResumeEvents exposes the resume channel (the wiring hands it to the
// controller's channel source; tests observe the kicks).
func (r *Driver) ResumeEvents() <-chan event.TypedGenericEvent[client.Object] { return r.resumeCh }

// evaluateGoLiveGate runs the WS-9 S5 go-live gate oracle for a Run
// (ISI-5818/ISI-5849): it reads the gated skills from the Run's recorded
// CapabilityManifest and builds the project's satisfied credential-type set
// fail-closed and PROJECT-SCOPED by the materialized Secret NAME — never a
// namespace label-list, which over-admits across sibling projects that share a
// team namespace. The project name is the Run's canonical ProjectRef.Name (the
// same Project CR name S2 feeds toolcred.MaterializedSecretName), so the probed
// Secret names reproduce exactly what the credential vault materialized. A Run
// with no gated skills admits with no work (nothing to withhold).
func (r *Driver) evaluateGoLiveGate(ctx context.Context, run *api.Run) (toolcred.RunGateDecision, error) {
	gated := capability.GatedSkillsFromManifest(run.Status.CapabilityManifest)
	if len(gated) == 0 {
		return toolcred.RunGateDecision{Admitted: true}, nil
	}
	project := run.Spec.ProjectRef.Name
	ns := run.Namespace
	satisfied := toolcred.ProjectSatisfiedTypes(project, capability.CandidateCredentialTypes(gated),
		func(secretName string) bool {
			var sec corev1.Secret
			if err := r.Get(ctx, types.NamespacedName{Namespace: ns, Name: secretName}, &sec); err != nil {
				return false // NotFound (or any read error) ⇒ unsatisfied: fail closed
			}
			// Defence in depth: only a managed-credential Secret (the vault's S2
			// write path stamps the label) satisfies the gate, never a hand-rolled
			// Secret that happens to collide with the deterministic name.
			return sec.Labels[credential.LabelManagedCredential] != ""
		})
	return toolcred.EvaluateRunGate(gated, satisfied), nil
}

// runsForManagedSecret maps a managed-credential Secret event to re-drive
// requests for every Run in the Secret's namespace (ISI-5849 resume). A
// managed-credential Secret landing (or rotating) in a team namespace means a
// declared credential type for some project just became materialized; re-kicking
// the namespace's Runs lets each one's pre-dispatch gate re-evaluate and, now
// satisfied, advance out of paused(credential_required). The level-triggered
// Reconcile is a no-op for Runs not parked on the hold (the gate short-circuits
// ungated/admitted Runs), so enqueuing the whole namespace is correct and cheap.
// Fail-open on a list error: the projector's periodic resync is the backstop.
func (r *Driver) runsForManagedSecret(ctx context.Context, obj client.Object) []ctrl.Request {
	var runs api.RunList
	if err := r.List(ctx, &runs, client.InNamespace(obj.GetNamespace())); err != nil {
		slog.WarnContext(ctx, "rundrive: list runs for managed-credential secret watch failed",
			"secret", obj.GetNamespace()+"/"+obj.GetName(), "err", err)
		return nil
	}
	reqs := make([]ctrl.Request, 0, len(runs.Items))
	for i := range runs.Items {
		reqs = append(reqs, ctrl.Request{NamespacedName: types.NamespacedName{
			Namespace: runs.Items[i].Namespace, Name: runs.Items[i].Name,
		}})
	}
	return reqs
}

// SetupWithManager registers the Driver: Run watches, the resume channel
// source, and the workItemRef field index the resume kick lists by.
func (r *Driver) SetupWithManager(mgr ctrl.Manager) error {
	if r.Client == nil {
		r.Client = mgr.GetClient()
	}
	if err := mgr.GetFieldIndexer().IndexField(context.Background(), &api.Run{}, workItemField,
		func(obj client.Object) []string {
			return []string{obj.(*api.Run).Spec.WorkItemRef}
		}); err != nil {
		return fmt.Errorf("rundrive: index %s: %w", workItemField, err)
	}
	return ctrl.NewControllerManagedBy(mgr).
		For(&api.Run{}).
		WatchesRawSource(source.Channel(r.resumeCh, &handler.EnqueueRequestForObject{})).
		// WS-9 S5 go-live gate resume (ISI-5849): watch managed-credential
		// Secrets so a Run paused(credential_required) re-drives the moment the
		// vault materializes a declared type for its project. Predicate-filtered
		// to the vault's managed-credential label so unrelated Secret churn in
		// the namespace never wakes the run-drive loop. Neither controller
		// watched Secrets before this.
		Watches(&corev1.Secret{},
			handler.EnqueueRequestsFromMapFunc(r.runsForManagedSecret),
			builder.WithPredicates(predicate.NewPredicateFuncs(func(obj client.Object) bool {
				return obj.GetLabels()[credential.LabelManagedCredential] != ""
			}))).
		Named("run-drive").
		// ISI-5524: more than one worker so a Run whose dispatch blocks (a team
		// with a slow/unreachable model endpoint) cannot monopolise the sole
		// reconcile worker and starve every other team's Run. Safe because the
		// workqueue serialises per object key — a single Run never reconciles
		// concurrently — and the §6.2 claim/fence design already assumes many
		// Runs advancing in parallel.
		WithOptions(controller.Options{MaxConcurrentReconciles: r.workers()}).
		Complete(cphealth.WrapReconciler(r.Health, "run-drive", r))
}

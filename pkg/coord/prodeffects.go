// prodeffects.go — the crash-safe Run reconcile machine's side-effect seam
// (reconcile.Effects) BOUND TO THE PRODUCTION SCHEMA (Story 3.1 / ISI-2655, child
// ISI-2802). Where pkg/coord/prodreconcile.go binds reconcile.Store (the durable
// step/fence the machine CAS-advances) to Postgres, this file binds reconcile.Effects
// — the side-effecting outside world the machine drives at each step: warm-pool bind
// (claiming_sandbox), A2A task dispatch (dispatching), artifact upsert (collecting),
// and the terminal transition record. reconcile/memstore.go's World is the in-memory
// model of exactly these effects the falsification asserts against; ProdEffects is
// the physical §6.4 binding of that model.
//
// The load-bearing property is AT-MOST-ONCE under re-entry (§6.4). The machine fires
// each effect BEFORE it commits the step-advance, so a crash in that window re-drives
// the effect on failover (reconcile.Options.CrashAfterEffect is exactly this window).
// Each effect therefore keys its durability on the deterministic run identifier the
// re-drive lands on, so the second invocation REATTACHES instead of re-applying:
//
//	BindSandbox → coord.sandbox_bind  (run_id PK; 0007)      — reattach, never re-provision
//	Dispatch    → coord.a2a_dispatch  (a2a_task_id PK; 0005) — reattach, never re-execute
//	Collect     → coord.artifact      (UNIQUE work_item,run,kind; 0001) — republish, never dupe
//	Terminal    → coord.audit_log     (§6.5; 0001)           — one row per committed terminal advance
//
// Physical seam (Story 3.4/3.5). The DURABLE marker is the at-most-once GUARD; the
// physical mechanism (warm-pool provision, A2A shim submit) is invoked through the
// SandboxBinder / TaskDispatcher ports. Both ports are optional: a nil binder/
// dispatcher is the LEDGER-ONLY mode — the marker (and its §6.5 audit row) is written
// but no physical call is made — so the reconcile machine's idempotency contract is
// provable and shippable now, ahead of the physical warm-pool/A2A adapters. Wiring
// the real adapters is a drop-in: the marker keeps the physical call at-most-once.
//
// Run-identity note. reconcile.RunID ("run-1") is the machine's FIXTURE run key: the
// happy-path effect calls pass it (and its per-lap suffix) verbatim (runPhase). It is
// NOT a production run id — ProdEffects is bound per Run to the real work_item_id /
// run_id uuids and keys every durable row on THOSE, rewriting the fixture task id to
// the bound run so a2a_task_id / sandbox_bind.run_id / artifact.run_id are all the
// Run's real uuid (or run_uuid#lapN across §8 retry laps). The string params carry
// only the logical shape (which lap, which artifact kind), never the physical key.
//
// Error seam. reconcile.Effects methods return nothing (the machine is level-
// triggered; a failed effect must not be read as "applied"). ProdEffects mirrors
// ProdReconcileStore: it CAPTURES the first infrastructure error in a sticky field
// and the reconcile-loop caller checks Err() after a drive, requeueing on non-nil
// rather than letting the machine advance past an effect that never committed.
package coord

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/K8squad/K8squad/pkg/reconcile"
)

// BuildSnapshot is the content-addressed capture the 8.7c build-snapshot artifact persists. It mirrors
// internal/buildbrowser.Snapshot but keeps pkg/coord decoupled from the git reader: the production
// wiring adapts a buildbrowser.GitReader (bound to the Run's worktree + refs) into a BuildSnapshotter.
// URI/SHA256 are empty for a truncated (byte-less) capture; Meta is always the summary object.
type BuildSnapshot struct {
	URI    string         // "sha256:<hex>", or "" when the capture was truncated (no servable bytes)
	SHA256 string         // hex sha256 of the bundle, or "" when truncated
	Meta   map[string]any // git-native summary → coord.artifact.meta jsonb (base, runRef, commit, fileCount, …)
}

// BuildSnapshotter captures a Run's build at Collecting for the 8.7c artifact. A nil snapshotter
// selects snapshot-off mode (Collect emits only the base patch artifact, exactly as before). The
// production impl reads the Run's live worktree git-natively and MUST be read-only on it.
type BuildSnapshotter interface {
	// Snapshot captures the Run's workspace. A capture FAILURE (err != nil) is a legible "no build
	// view" signal, never a run failure — Collect audits it and continues.
	Snapshot(ctx context.Context) (BuildSnapshot, error)
}

// SandboxBinder is the physical warm-pool bind mechanism (Story 3.4/3.5). ProdEffects
// invokes it at most once per Run — gated by the coord.sandbox_bind marker — to
// provision/attach the run's sandbox, and stamps the returned opaque handle on the
// marker. It is a CUSTODY/execution port, not an agent-to-agent channel: it carries
// only the run identifier and returns an opaque physical handle. A nil binder selects
// ledger-only mode (marker recorded, no physical provision).
type SandboxBinder interface {
	// Bind provisions or reattaches the warm-pool sandbox for runID and returns its
	// opaque physical handle. It MUST be idempotent on runID (a re-drive reattaches).
	Bind(ctx context.Context, runID string) (sandboxRef string, err error)
}

// TaskDispatcher is the physical A2A shim submit mechanism (§10.1, Story 3.5).
// ProdEffects invokes it at most once per a2a_task_id — gated by the
// coord.a2a_dispatch marker — to start the agent execution for a Run. It is a
// CUSTODY/execution port (the sanctioned §10.1 run-execution dispatch), not an
// agent-to-agent chat channel: it carries only the deterministic task/run identifiers
// and no worker-authored content. A nil dispatcher selects ledger-only mode.
type TaskDispatcher interface {
	// Submit hands the A2A task (a2aTaskID, deterministic per §6.4) for runID to the
	// shim. It MUST be idempotent on a2aTaskID (a re-drive reattaches to the in-flight
	// task, never a second execution).
	Submit(ctx context.Context, a2aTaskID, runID string) error
}

// RunCredentialWriter delivers the run-scoped task-io credential to a bound
// warm-pool sandbox (topology 2, ADR-0007 channel A). ProdEffects invokes it at
// most once per Run — right after the sandbox is physically bound, so RUN_ID and
// the bound sandbox_ref (== pod name) both exist — passing ONLY those two
// identifiers. Like the other ports it is CUSTODY/execution and carries no
// worker content: the impl (operator/rundrive layer) owns loading the Run,
// deriving the role scopes/principal, minting, and writing the per-sandbox
// Secret, so pkg/coord stays k8s-free and run-id-only. A nil writer selects
// credential-off mode (no Secret written — the sandbox simply gets no task-io
// file; fail-safe, an absent token makes the coord API refuse, never fail-open).
type RunCredentialWriter interface {
	// WriteRunCredential mints the run-scoped credential and writes it to the
	// per-sandbox Secret named sandboxRef. It MUST be idempotent on
	// (runID, sandboxRef) — a re-drive create-or-updates the same Secret.
	WriteRunCredential(ctx context.Context, runID, sandboxRef string) error
}

// SandboxRefObserver is notified of a Run's sandbox_ref the moment the sandbox
// physically binds (M1.2: surfacing Run.status.sandboxRef, which the status
// projector deliberately preserves-but-never-writes). ProdEffects invokes it
// under the same at-most-once gating as RunCredentialWriter — before the
// durable coord.sandbox_bind marker, so a committed marker implies both the
// credential AND the observed ref. It carries only (runID, sandboxRef): the
// impl owns patching whatever operator-side surface cares (today: the Run CRD
// status). A nil observer selects ref-silent mode (bind unaffected).
type SandboxRefObserver interface {
	// ObserveSandboxRef records the bound sandbox_ref for runID. It MUST be
	// idempotent on (runID, sandboxRef) — a re-drive re-observes harmlessly.
	ObserveSandboxRef(ctx context.Context, runID, sandboxRef string) error
}

// ProdEffects implements reconcile.Effects against the production coord schema for
// ONE Run. Like ProdReconcileStore it is constructed per Run and bound to that Run's
// work_item_id / run_id / principal; those (not the machine's fixture strings) key
// every durable marker and stamp every §6.5 audit row. It holds no mutable state
// beyond the *sql.DB, its bound identifiers, the optional physical ports, and the
// sticky error — a fresh ProdEffects reconstructs nothing, so it is safe to discard
// and rebuild on every reconcile pass (the durable markers carry the idempotency).
type ProdEffects struct {
	upwardManager    string // WS-B (ISI-7956): manager agent for the terminal upward hand-off; "" = spine off
	humanTermination bool
	processPlan      *ProcessPlan // WS-C (ISI-7957): the settling manager's process plan; nil = engine off
	db               *sql.DB
	ctx              context.Context
	workItemID       string // uuid — the item every effect row belongs to
	runID            string // uuid — the deterministic run key (sandbox_bind / a2a_dispatch / artifact / audit)
	principal        string // who is driving (§6.5 provenance on every marker/audit row)
	initiatedBy      string // §12.4 control-plane stamp (may be empty → NULL)

	binder      SandboxBinder       // physical warm-pool bind; nil = ledger-only
	dispatcher  TaskDispatcher      // physical A2A shim submit; nil = ledger-only
	snapshotter BuildSnapshotter    // 8.7c build-snapshot capture; nil = snapshot-off
	credWriter  RunCredentialWriter // topology-2 Bind-path task-io Secret; nil = credential-off
	refObserver SandboxRefObserver  // M1.2: surface Run.status.sandboxRef at Bind; nil = ref-silent

	err error // first infrastructure error; sticky (see the error-seam note above)
}

// NewProdEffects binds the reconcile.Effects seam to one Run's coord rows. workItemID,
// runID and principal are required (every effect is audited as some principal driving
// some Run over some item); initiatedByUserID may be empty (recorded NULL). binder and
// dispatcher are the physical mechanisms and may be nil (ledger-only mode until the
// Story 3.4/3.5 adapters land). ctx bounds every statement and every physical call.
func NewProdEffects(ctx context.Context, db *sql.DB, workItemID, runID, principal, initiatedByUserID string, binder SandboxBinder, dispatcher TaskDispatcher) (*ProdEffects, error) {
	if db == nil {
		return nil, errors.New("coord.NewProdEffects: nil db")
	}
	if workItemID == "" || runID == "" || principal == "" {
		return nil, fmt.Errorf("coord.NewProdEffects: workItemID, runID and principal are required "+
			"(got workItemID=%q runID=%q principal=%q)", workItemID, runID, principal)
	}
	if ctx == nil {
		ctx = context.Background()
	}
	return &ProdEffects{
		db:          db,
		ctx:         ctx,
		workItemID:  workItemID,
		runID:       runID,
		principal:   principal,
		initiatedBy: initiatedByUserID,
		binder:      binder,
		dispatcher:  dispatcher,
	}, nil
}

// WithSnapshotter enables 8.7c build-snapshot capture at Collecting. It is an option (not a
// constructor arg) so the many existing NewProdEffects call sites keep working unchanged and only the
// build-browser wiring opts in. Returns e for chaining. A nil snapshotter leaves snapshot-off mode.
func (e *ProdEffects) WithSnapshotter(s BuildSnapshotter) *ProdEffects {
	e.snapshotter = s
	return e
}

// WithRunCredentialWriter enables topology-2 (ADR-0007) Bind-path task-io Secret
// delivery. Like WithSnapshotter it is an option, not a constructor arg, so the
// existing NewProdEffects call sites keep working; only the warm-pool wiring opts
// in. Returns e for chaining. A nil writer leaves credential-off mode.
func (e *ProdEffects) WithRunCredentialWriter(w RunCredentialWriter) *ProdEffects {
	e.credWriter = w
	return e
}

// WithSandboxRefObserver enables the M1.2 sandbox-ref surface: the observer is
// invoked right after the credential write (same at-most-once gating, before
// the durable marker). Option-style for the same reason as the other With*
// seams. A nil observer leaves ref-silent mode.
func (e *ProdEffects) WithSandboxRefObserver(o SandboxRefObserver) *ProdEffects {
	e.refObserver = o
	return e
}

// Err returns the first infrastructure error captured by any effect, or nil. The
// reconcile-loop caller checks it after a drive and requeues on non-nil rather than
// treating a failed effect as applied (mirrors ProdReconcileStore.Err).
func (e *ProdEffects) Err() error { return e.err }

// fail records the first infrastructure error (sticky).
func (e *ProdEffects) fail(err error) {
	if e.err == nil {
		e.err = err
	}
}

// initiator maps the optional §12.4 user id to a NULL-able driver value.
func (e *ProdEffects) initiator() any {
	if e.initiatedBy == "" {
		return nil
	}
	return e.initiatedBy
}

// BindSandbox provisions/attaches the warm-pool sandbox for the bound Run
// (claiming_sandbox, Story 3.2). keyed=true is the DURABLE path: the coord.sandbox_bind
// run_id PK makes a re-drive a reattach — the physical binder (itself run_id-keyed) is
// called at most once and its handle is stamped on first provision. keyed=false is the
// NAIVE model (no durable marker: every pass re-provisions), retained only so the
// falsification can flip it; production always passes keyed=true. The runID param is
// the machine's fixture run key and is IGNORED — the bound e.runID is authoritative.
func (e *ProdEffects) BindSandbox(runID string, keyed bool) {
	if e.err != nil {
		return
	}
	if !keyed {
		// NAIVE: no durable dedup marker — re-provision every pass (double-provision).
		if e.binder != nil {
			if _, err := e.binder.Bind(e.ctx, e.runID); err != nil {
				e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: naive bind: %w", err))
			}
		}
		return
	}

	// DURABLE: is this Run already bound? A committed marker means a prior pass
	// provisioned the sandbox — reattach with NO physical call and NO second audit row.
	var existing string
	switch err := e.db.QueryRowContext(e.ctx,
		`SELECT sandbox_ref FROM coord.sandbox_bind WHERE run_id = $1::uuid`,
		e.runID).Scan(&existing); {
	case err == nil:
		return // reattach: the Run's sandbox is already bound
	case !errors.Is(err, sql.ErrNoRows):
		e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: lookup: %w", err))
		return
	}

	// First provision: call the physical binder (if wired), then record the marker.
	// The ON CONFLICT DO NOTHING closes the race with a concurrent same-fence leader —
	// the loser's marker no-ops and, because the physical bind is itself run_id-keyed,
	// its bind reattaches rather than provisioning a second sandbox.
	sandboxRef := ""
	if e.binder != nil {
		ref, err := e.binder.Bind(e.ctx, e.runID)
		if err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: bind: %w", err))
			return
		}
		sandboxRef = ref
	}
	// Topology 2 (ADR-0007 channel A): deliver the run-scoped task-io credential
	// to the just-bound sandbox by writing its per-sandbox Secret. Done BEFORE the
	// durable marker below so the at-most-once contract carries it: a crash after
	// the write but before the marker re-drives (the binder reattaches run_id-keyed
	// and the write create-or-updates the same Secret), and a committed marker
	// implies the credential was delivered. credWriter/binder nil ⇒ skipped
	// (ledger/credential-off). Needs the physical sandboxRef, so it never runs on
	// the ledger-only path.
	if e.credWriter != nil && sandboxRef != "" {
		if err := e.credWriter.WriteRunCredential(e.ctx, e.runID, sandboxRef); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: write run credential: %w", err))
			return
		}
	}
	// M1.2: surface the bound sandbox_ref (Run.status.sandboxRef) under the
	// same pre-marker ordering — a committed marker implies the ref was
	// observed, and a crash in between re-drives through the run_id-keyed
	// reattach (the observer is idempotent).
	if e.refObserver != nil && sandboxRef != "" {
		if err := e.refObserver.ObserveSandboxRef(e.ctx, e.runID, sandboxRef); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: observe sandbox ref: %w", err))
			return
		}
	}
	if _, err := e.db.ExecContext(e.ctx, `
		INSERT INTO coord.sandbox_bind (run_id, work_item_id, sandbox_ref, bound_by)
		     VALUES ($1::uuid, $2::uuid, $3, $4)
		ON CONFLICT (run_id) DO NOTHING`,
		e.runID, e.workItemID, sandboxRef, e.principal); err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.BindSandbox: marker: %w", err))
		return
	}
	e.audit("sandbox_bound", reconcile.StepClaimingSandbox, nil)
}

// Dispatch submits the A2A task to the shim (dispatching, §6.4/§10.1). dedup=true is
// the DURABLE path: the machine's fixture taskID is rewritten to the bound Run
// (e.runID, plus any #lapN retry suffix), and the coord.a2a_dispatch a2a_task_id PK
// makes a re-drive a reattach — the physical dispatcher is called at most once.
// dedup=false is the NAIVE model (submit afresh every pass); production always passes
// dedup=true.
//
// SUBMIT-THEN-MARK (ISI-3617). The marker records a SUCCESSFUL submit: it is written
// only AFTER the physical dispatcher accepts the task — exactly the ordering the
// already-correct BindSandbox uses (bind, then mark). The prior order (mark, then
// submit) committed the dedup marker BEFORE the submit ran, so a submit/builder error
// left a committed marker with no in-flight task: a re-drive hit ON CONFLICT
// DO NOTHING → reattach → skipped the dispatch permanently, yet (with the machine's
// effect-applied gate absent) the run could still advance. Now a submit error leaves
// NO marker, so the next re-drive re-submits. Re-submission is at-most-once because
// TaskDispatcher.Submit MUST be idempotent on a2a_task_id (reattach, never a second
// execution) — the same contract BindSandbox's binder already leans on for the
// crash-between-bind-and-marker window. The step-advance is gated on Err() in
// reconcile.runPhase, so a failed submit blocks advancement instead of sailing to a
// terminal step.
func (e *ProdEffects) Dispatch(taskID string, dedup bool) {
	if e.err != nil {
		return
	}
	a2aTaskID := e.boundTaskID(taskID)
	if !dedup {
		// NAIVE: no durable marker — a fresh submit each pass (double-dispatch).
		if e.dispatcher != nil {
			if err := e.dispatcher.Submit(e.ctx, a2aTaskID, e.runID); err != nil {
				e.fail(fmt.Errorf("coord.ProdEffects.Dispatch: naive submit: %w", err))
			}
		}
		return
	}

	// DURABLE: is this task already dispatched? A committed marker means a prior pass
	// submitted successfully — reattach with NO physical call and NO second audit row.
	var existing string
	switch err := e.db.QueryRowContext(e.ctx,
		`SELECT a2a_task_id FROM coord.a2a_dispatch WHERE a2a_task_id = $1`,
		a2aTaskID).Scan(&existing); {
	case err == nil:
		return // reattach: the task is already in flight for this run/lap
	case !errors.Is(err, sql.ErrNoRows):
		e.fail(fmt.Errorf("coord.ProdEffects.Dispatch: lookup: %w", err))
		return
	}

	// First dispatch: submit to the shim (if wired), THEN record the marker. A submit
	// error returns with no marker written, so the re-drive re-submits (idempotent).
	if e.dispatcher != nil {
		if err := e.dispatcher.Submit(e.ctx, a2aTaskID, e.runID); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Dispatch: submit: %w", err))
			return
		}
	}
	// The ON CONFLICT DO NOTHING closes the race with a concurrent same-fence leader —
	// the loser's marker no-ops and, because Submit is idempotent on a2a_task_id, its
	// submit reattached rather than starting a second execution. RowsAffected==1 → we
	// recorded the first dispatch (audit it); 0 → a concurrent leader recorded it.
	res, err := e.db.ExecContext(e.ctx, `
		INSERT INTO coord.a2a_dispatch (a2a_task_id, work_item_id, run_id)
		     VALUES ($1, $2::uuid, $3::uuid)
		ON CONFLICT (a2a_task_id) DO NOTHING`,
		a2aTaskID, e.workItemID, e.runID)
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Dispatch: marker: %w", err))
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Dispatch: rows: %w", err))
		return
	}
	if n == 1 {
		e.audit("a2a_dispatched", reconcile.StepDispatching, nil)
	}
}

// Collect registers an artifact (collecting, §6.1). upsert=true is the DURABLE path:
// a content-addressed row keyed by UNIQUE(work_item_id, run_id, kind) — a re-entry
// republishes the same key idempotently (ON CONFLICT DO NOTHING), never a duplicate.
// The kind is the trailing path segment of the machine's key ("run-1/patch" → "patch");
// the content is content-addressed (uri = "sha256:<hex>", sha256 = hash(content)).
// upsert=false is the NAIVE model (append a fresh dupe under a uniquified kind);
// production always passes upsert=true.
func (e *ProdEffects) Collect(key, content string, upsert bool) {
	if e.err != nil {
		return
	}
	kind := artifactKind(key)
	sum := sha256.Sum256([]byte(content))
	sha := hex.EncodeToString(sum[:])
	uri := "sha256:" + sha

	if !upsert {
		// NAIVE: append a distinct row every pass (models World's key#N dupes). A
		// uniquified kind sidesteps the UNIQUE guard so the naive double-collect is
		// observable rather than an error.
		var n int
		if err := e.db.QueryRowContext(e.ctx,
			`SELECT count(*) FROM coord.artifact WHERE work_item_id=$1::uuid AND run_id=$2::uuid`,
			e.workItemID, e.runID).Scan(&n); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Collect: naive count: %w", err))
			return
		}
		if _, err := e.db.ExecContext(e.ctx, `
			INSERT INTO coord.artifact (work_item_id, run_id, kind, uri, sha256)
			     VALUES ($1::uuid, $2::uuid, $3, $4, $5)`,
			e.workItemID, e.runID, fmt.Sprintf("%s#%d", kind, n), uri, sha); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Collect: naive insert: %w", err))
		}
		return
	}

	// DURABLE: content-addressed upsert. DO NOTHING is pure idempotency — the key is
	// content-addressed, so a re-entry carries identical (uri, sha256) and nothing
	// needs updating. RowsAffected==1 → first publish (audit it); 0 → re-publish no-op.
	res, err := e.db.ExecContext(e.ctx, `
		INSERT INTO coord.artifact (work_item_id, run_id, kind, uri, sha256)
		     VALUES ($1::uuid, $2::uuid, $3, $4, $5)
		ON CONFLICT (work_item_id, run_id, kind) DO NOTHING`,
		e.workItemID, e.runID, kind, uri, sha)
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Collect: upsert: %w", err))
		return
	}
	n, err := res.RowsAffected()
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Collect: rows: %w", err))
		return
	}
	if n == 1 {
		e.audit("artifact_registered", reconcile.StepCollecting, nil)
	}

	// 8.7c: alongside the base patch artifact, capture the build-snapshot so a COMPLETED Run (pod
	// gone) still serves tree/diffs/code with live:false. Snapshot-off (nil snapshotter) is the
	// pre-8.7c behavior. A capture failure degrades legibly (audit row), never a run failure.
	e.collectBuildSnapshot()
}

// collectBuildSnapshot captures the 8.7c build-snapshot and upserts it as a fence-guarded,
// re-entry-idempotent kind="build-snapshot" coord.artifact row carrying the summary meta (0010).
//
// Failure legibility (§7, ISI-2273): a capture FAILURE is recorded as a `build_snapshot_unavailable`
// §6.5 audit row and returns — it is a "no build view" signal, NEVER a silent absence and never a run
// failure (e.err stays clear so the machine still advances past Collecting). Only an infrastructure
// error persisting the row (or its audit) is sticky.
func (e *ProdEffects) collectBuildSnapshot() {
	if e.err != nil || e.snapshotter == nil {
		return
	}
	snap, err := e.snapshotter.Snapshot(e.ctx)
	if err != nil {
		// Legible degradation: the run keeps going; the console shows "no build view".
		e.audit("build_snapshot_unavailable", reconcile.StepCollecting, nil)
		return
	}

	meta := snap.Meta
	if meta == nil {
		meta = map[string]any{}
	}
	metaJSON, merr := json.Marshal(meta)
	if merr != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.collectBuildSnapshot: marshal meta: %w", merr))
		return
	}

	// Content-addressed upsert on the UNIQUE (work_item_id, run_id, kind) key: a re-entry
	// republishes the same build-snapshot row idempotently (DO NOTHING). A truncated capture carries
	// empty uri/sha256 (no servable bytes) but still persists meta{truncated:true} — the read side
	// surfaces that as an explicit "unavailable" build view rather than a bare 404.
	res, xerr := e.db.ExecContext(e.ctx, `
		INSERT INTO coord.artifact (work_item_id, run_id, kind, uri, sha256, meta)
		     VALUES ($1::uuid, $2::uuid, 'build-snapshot', $3, $4, $5::jsonb)
		ON CONFLICT (work_item_id, run_id, kind) DO NOTHING`,
		e.workItemID, e.runID, snap.URI, snap.SHA256, string(metaJSON))
	if xerr != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.collectBuildSnapshot: upsert: %w", xerr))
		return
	}
	n, rerr := res.RowsAffected()
	if rerr != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.collectBuildSnapshot: rows: %w", rerr))
		return
	}
	if n == 1 {
		e.audit("build_snapshot_registered", reconcile.StepCollecting, nil)
	}
}

// Terminal records a terminal transition (succeeded/failed/cancelled) as a §6.5
// audit row — and RELEASES the §6.2 checkout (ISI-4183: claim_released on
// terminal) and SETTLES the board lane (ISI-4237: lane move + state_transition
// audit + change-summary comment via SettleTerminalLane, same transaction).
// The machine calls Terminal only when the step-advance INTO the
// terminal step committed (runPhase: `if s.Advance(...) && IsTerminal(next)`),
// and Advance is the exactly-once serialization point — so a plain append is
// at-most-once per committed terminal advance (no separate dedup marker
// needed). The release is the same §6.3 shape the rundrive re-entries use
// (ProdClaims.enter): fence bumped (fencing any zombie of the ended run),
// holder and lease cleared, guarded to THIS run's checkout
// (holder_principal/run_id match) so a terminal advance raced by a reclaim
// releases nothing and writes no claim_released row. The run_terminal audit,
// the release, the claim_released audit and the settle are ONE transaction: a
// terminal step with a live lease, or a settled run with an unsettled ticket,
// can never be observed.
func (e *ProdEffects) Terminal(s reconcile.Step) {
	if e.err != nil {
		return
	}
	tx, err := e.db.BeginTx(e.ctx, nil)
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: begin: %w", err))
		return
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	// §6.3 release-on-terminal: fence-first clear of OUR checkout row. The
	// holder_principal = $3 guard means any matched row WAS held (the
	// principal is non-empty), so a returned row implies a release happened.
	var fenceAfter int64
	released := false
	switch err := tx.QueryRowContext(e.ctx, `
		UPDATE coord.claim
		   SET fence_token       = fence_token + 1,
		       holder_principal  = NULL,
		       lease_expires_at  = NULL,
		       renewed_at        = NULL
		 WHERE work_item_id     = $1::uuid
		   AND run_id           = $2::uuid
		   AND holder_principal = $3
		 RETURNING fence_token`,
		e.workItemID, e.runID, e.principal).Scan(&fenceAfter); {
	case errors.Is(err, sql.ErrNoRows):
		// Not ours (already released / reclaimed): no release, no claim_released row.
	case err != nil:
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: release: %w", err))
		return
	default:
		released = true
	}

	// The terminal transition record (unchanged shape: one row per committed
	// terminal advance).
	if _, err := tx.ExecContext(e.ctx, `
		INSERT INTO coord.audit_log
		       (work_item_id, run_id, event_type, principal,
		        initiated_by_user_id, from_state, to_state)
		VALUES ($1::uuid, $2::uuid, 'run_terminal', $3, $4::uuid, NULL, $5)`,
		e.workItemID, e.runID, e.principal, e.initiator(), string(s)); err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: audit: %w", err))
		return
	}

	// §6.5 claim_released provenance — only when the release above matched
	// this run's held checkout.
	if released {
		if _, err := tx.ExecContext(e.ctx, `
			INSERT INTO coord.audit_log
			       (work_item_id, run_id, event_type, principal,
			        initiated_by_user_id, fence_token, to_state)
			VALUES ($1::uuid, $2::uuid, 'claim_released', $3,
			        $4::uuid, $5, $6)`,
			e.workItemID, e.runID, e.principal, e.initiator(), fenceAfter, string(s)); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Terminal: claim_released audit: %w", err))
			return
		}
	}

	// ISI-4237 terminal settle: the board reflects the engine — the ticket's
	// lane moves (failed → todo, cancelled → cancelled terminal per ISI-4489;
	// succeeded moves NO lane — the human owns the move to done) with a
	// state_transition audit row (lands in the board statusHistory) and the
	// one-line change summary comment on the thread, all in THIS transaction:
	// a settled run can never be observed with its ticket still zombie
	// in_progress. A human lane move raced ahead of the settle is respected.
	if _, _, err := SettleTerminalLane(e.ctx, tx, e.workItemID, e.runID, e.principal, string(s)); err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: settle: %w", err))
		return
	}

	// WS-C (ISI-7957): the manager's process engine rides the SAME terminal
	// transaction, ahead of the upward push: when the settling run is a
	// manager settling a WS-B hand-off wake, the engine advances the
	// manager's Process — the at-most-once stage marker and the
	// push-addressed next-stage work item — and the generic upward push
	// below is suppressed: the chain continues DOWN. On the last stage (the
	// whole-process result re-enters WS-B one level higher), a decision
	// hand-off, or any unarmed/ambiguous case the engine returns false and
	// the push stands.
	advanced, err := AdvanceManagerProcess(e.ctx, tx, e.workItemID, e.runID, e.principal, string(s), e.processPlan)
	if err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: process advance: %w", err))
		return
	}

	// WS-B (ISI-7956): the upward hand-off spine rides the SAME terminal
	// transaction — marker + audit + manager wake item settle atomically with
	// the board facts. An empty manager (root/unresolved) and a non-succeeded
	// terminal are silent no-ops inside the push.
	if !advanced {
		if err := PushUpwardHandoff(e.ctx, tx, e.workItemID, e.runID, e.principal, string(s), e.upwardManager); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Terminal: upward handoff: %w", err))
			return
		}
	}

	// WS-E (ISI-7958, ISI-7946 plan rev 3): the human termination. When the
	// upward push resolved NO manager (the settling agent is the team root —
	// the CEO — or the resolution failed closed), the chain terminates at the
	// HUMAN: the outcome is surfaced as a board artifact (digest-batched for
	// done/ticket/pr, a dedicated card for decisions) and the chain waits.
	if !advanced && e.upwardManager == "" && e.humanTermination {
		if err := TerminateAtHuman(e.ctx, tx, e.workItemID, e.runID, e.principal, string(s)); err != nil {
			e.fail(fmt.Errorf("coord.ProdEffects.Terminal: human termination: %w", err))
			return
		}
	}

	if err := tx.Commit(); err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.Terminal: commit: %w", err))
		return
	}

	// ISI-7096 summary-presence guard: now that the terminal settle (and its
	// agent-or-synthesized summary) is committed, re-query the committed
	// coord.comment state and emit the bounded summary-presence/length metric.
	// Best-effort and post-commit (phasespan discipline): the board move has
	// already landed, so observability can never fail it.
	EmitRunSummaryObservation(e.ctx, e.db, RunSummaryObservation{
		WorkItemID:      e.workItemID,
		RunID:           e.runID,
		TerminalStep:    string(s),
		EnginePrincipal: e.principal,
	})
}

// audit appends one §6.5 provenance row for an effect. to carries the effect's target
// step (the sandbox/dispatch/collect step, or the terminal step); from is optional.
func (e *ProdEffects) audit(eventType string, to reconcile.Step, from *reconcile.Step) {
	var fromArg any
	if from != nil {
		fromArg = string(*from)
	}
	if _, err := e.db.ExecContext(e.ctx, `
		INSERT INTO coord.audit_log
		       (work_item_id, run_id, event_type, principal,
		        initiated_by_user_id, from_state, to_state)
		VALUES ($1::uuid, $2::uuid, $3, $4, $5::uuid, $6, $7)`,
		e.workItemID, e.runID, eventType, e.principal, e.initiator(),
		fromArg, string(to)); err != nil {
		e.fail(fmt.Errorf("coord.ProdEffects.audit(%s): %w", eventType, err))
	}
}

// boundTaskID rewrites the machine's fixture task id (reconcile.RunID, optionally with
// a #lapN retry suffix) onto the bound Run: the run's real uuid carries the same lap
// shape, so a2a_task_id is unique per Run/lap in production instead of colliding on
// the shared fixture constant. A task id that does not carry the fixture prefix is
// namespaced under the run to stay collision-free.
func (e *ProdEffects) boundTaskID(taskID string) string {
	if taskID == reconcile.RunID {
		return e.runID
	}
	if suffix := strings.TrimPrefix(taskID, reconcile.RunID); suffix != taskID {
		return e.runID + suffix // e.g. run_uuid#lap2
	}
	return e.runID + "/" + taskID
}

// artifactKind derives the artifact kind from the machine's content-addressed key:
// the trailing path segment ("run-1/patch" → "patch"), or the whole key if unslashed.
func artifactKind(key string) string {
	if i := strings.LastIndex(key, "/"); i >= 0 && i+1 < len(key) {
		return key[i+1:]
	}
	return key
}

// Compile-time proof that ProdEffects satisfies the reconcile.Effects seam the machine
// drives — if the interface grows a method, this fails to build here, at the binding.
var _ reconcile.Effects = (*ProdEffects)(nil)

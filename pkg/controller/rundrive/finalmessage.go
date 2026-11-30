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

// finalmessage.go — the ISI-8036 crash-recovery final-message leg, closing the
// ADR-0020 gap surfaced by ISI-8024's root cause: an operator restart mid-run
// kills the a2a follow goroutine, and with it the ProgressMirror leg that
// writes the run's ONE kind='summary' comment from the deliverable message
// event (ISI-7099). When the crash->follow_error recovery path then settles
// the interrupted lap (dead sandbox, ISI-7543; TTL corpse, ISI-7540), that
// settle posts no comment by design — so a final message the agent already
// produced is lost and never lands on the ticket.
//
// FinalMessageRecoverer collects and replays it, read-only on the run: it
// never Submits (never re-acquires the BYO EndpointGate or AgentGate slots —
// the ISI-7543 invariant), never re-executes, and posts at most one comment.
// Collection order:
//
//  1. the durable record: a kind='summary' row already stamped with the run
//     id (the agent's own taskio post, or a pre-crash mirror write) means the
//     message already landed — recovered, nothing to write;
//  2. the supervisor's retained journal, over the read-only GET /task/state
//     (internal/a2a.HTTPTransport.FetchTaskState): a terminal task carrying
//     the deliverable message is replayed onto the ticket through the SAME
//     sanctioned write the mirror uses (coord.AppendSummary — agent-attributed,
//     run-id stamped), so the recovered comment is indistinguishable from the
//     live one and settle's exactly-one invariant counts it.
//
// A pod that is gone, a task that never finished, or a journal with no
// deliverable leaves the thread exactly as before (the settle's own surfaces
// carry the failure story) — the recovery leg only ever ADDS the agent's own
// words, never a machine narration.
package rundrive

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"

	"github.com/K8squad/K8squad/internal/a2a"
	"github.com/K8squad/K8squad/pkg/coord"
)

// FinalMessageRecoverer is the production finalMessageRecoverer seam
// (ReattachFollows.FinalMessage): one bounded, best-effort collect-and-replay
// per terminally-settled lap. Safe for concurrent use (stateless beyond the
// read-only seams).
type FinalMessageRecoverer struct {
	// DB is the coordination Postgres: the dispatch-marker lookup, the
	// existing-summary check, and the AppendSummary replay. Required.
	DB *sql.DB

	// SupervisorTaskURL resolves a lap's supervisor TASK endpoint URL
	// (http://<podIP>:8080/task) from its a2aTaskID — the same Run-CR →
	// sandboxRef → Ready-pod resolution dispatch performs, WITHOUT the
	// Builder gates: the fetch is read-only and must never touch the BYO
	// EndpointGate (ISI-7543). "" means "no bound sandbox"; an error carries
	// the resolution detail for the log. Production wiring:
	// NewFinalMessageRecoverer.
	SupervisorTaskURL func(ctx context.Context, a2aTaskID string) (string, error)

	// Transport performs the bounded read-only GET /task/state. Nil uses a
	// default transport; the caller's context deadline bounds the call.
	Transport *a2a.HTTPTransport

	// FetchTaskState overrides the whole wire-collection leg (URL resolution
	// + transport GET) — the test seam. When set, SupervisorTaskURL and
	// Transport are ignored.
	FetchTaskState func(ctx context.Context, a2aTaskID string) (a2a.TaskState, error)

	// Log records recovery outcomes. Optional; nil discards.
	Log func(format string, args ...any)
}

// Recover runs one collection/replay attempt for a lap the crash->follow_error
// path is about to terminally settle. It returns true when the agent's own
// final message is durable on the thread (it already landed, or this call just
// replayed it); false when nothing was recoverable — the settle then proceeds
// exactly as before. All failures are swallowed and logged: the recovery leg
// must never perturb the settle it precedes.
func (r *FinalMessageRecoverer) Recover(ctx context.Context, a2aTaskID, runID string) bool {
	if r == nil || r.DB == nil {
		return false
	}
	run := cleanRunID(runID)
	if run == "" {
		return false
	}

	// (1) The lap's work item, through the durable dispatch marker — the same
	// exact-keyed read the mirror performs (the marker's PK is the a2a task
	// id, #lapN retry suffix included).
	wi, err := r.workItem(ctx, a2aTaskID)
	if err != nil || wi == "" {
		r.logf("final message recovery: dispatch marker unresolved for task %s (run %s): %v — settling without replay", a2aTaskID, run, err)
		return false
	}

	// (2) The durable record first: THIS run already carrying its kind='summary'
	// comment means the agent's own final message landed before the crash (a
	// taskio post or a pre-crash mirror write) — recovered by definition, and
	// replaying would break the exactly-one invariant. A non-uuid run id
	// cannot match (or write) a summary row at all, so it short-circuits the
	// same way.
	if _, perr := uuid.Parse(run); perr != nil {
		r.logf("final message recovery: run id %q is not a uuid — no durable summary surface, settling without replay (task %s)", run, a2aTaskID)
		return false
	}
	has, serr := r.hasSummary(ctx, wi, run)
	if serr == nil && has {
		r.logf("final message recovery: run %s already carries its kind=summary comment — the agent final message landed pre-crash (task %s)", run, a2aTaskID)
		return true
	}
	if serr != nil {
		// Best-effort, same discipline as every settle read: a hiccup here
		// must not block the wire collection below — a duplicate summary is
		// impossible (AppendSummary only runs when the fetch found a
		// deliverable), and a missed pre-existing row would at worst let the
		// settle's own hasSummary guard see two summaries, which it treats as
		// "the agent already summarised".
		r.logf("final message recovery: summary-presence read failed for work item %s run %s: %v — continuing to wire collection", wi, run, serr)
	}

	// (3) The supervisor's retained journal — read-only, gate-free.
	state, ok := r.fetch(ctx, a2aTaskID)
	if !ok {
		return false
	}
	if state.DeliverableText == "" {
		r.logf("final message recovery: task %s (run %s) state=%s carries no deliverable message — nothing to replay", a2aTaskID, run, state.State)
		return false
	}

	// (4) Replay through the sanctioned mirror write: the run's ONE
	// kind='summary' comment, agent-attributed, run-id stamped, capped by the
	// same 8 KiB body bound the live mirror applies.
	author := "run/" + shortRunID(run)
	if name := r.agentName(ctx, wi); name != "" {
		author = "agent:" + name
	}
	if _, aerr := coord.AppendSummary(ctx, r.DB, wi, author, run, truncateRun(state.DeliverableText)); aerr != nil {
		r.logf("final message recovery: replay summary write failed for work item %s run %s: %v — settle synth backstops", wi, run, aerr)
		return false
	}
	r.logf("final message recovery: replayed the agent's final message for run %s (task %s, state=%s, seq=%d) onto work item %s", run, a2aTaskID, state.State, state.DeliverableSeq, wi)
	return true
}

// fetch resolves the supervisor endpoint and performs the read-only state
// fetch. False means "nothing collectable" (no bound sandbox, unreachable pod,
// transport error) — never a run perturbation.
func (r *FinalMessageRecoverer) fetch(ctx context.Context, a2aTaskID string) (a2a.TaskState, bool) {
	if r.FetchTaskState != nil {
		state, err := r.FetchTaskState(ctx, a2aTaskID)
		if err != nil {
			r.logf("final message recovery: supervisor state fetch failed for task %s: %v — settling without replay", a2aTaskID, err)
			return a2a.TaskState{}, false
		}
		return state, true
	}
	if r.SupervisorTaskURL == nil {
		return a2a.TaskState{}, false
	}
	taskURL, err := r.SupervisorTaskURL(ctx, a2aTaskID)
	if err != nil || taskURL == "" {
		r.logf("final message recovery: no supervisor endpoint for task %s (run unbound or pod unresolved: %v) — settling without replay", a2aTaskID, err)
		return a2a.TaskState{}, false
	}
	tr := r.Transport
	if tr == nil {
		tr = &a2a.HTTPTransport{}
	}
	state, err := tr.FetchTaskState(ctx, taskURL, a2aTaskID)
	if err != nil {
		r.logf("final message recovery: supervisor state fetch failed for task %s: %v — settling without replay", a2aTaskID, err)
		return a2a.TaskState{}, false
	}
	return state, true
}

// workItem resolves the lap's work item through the durable dispatch marker
// (the mirror's exact lookup: PK-keyed on a2a_task_id).
func (r *FinalMessageRecoverer) workItem(ctx context.Context, a2aTaskID string) (string, error) {
	var wi sql.NullString
	err := r.DB.QueryRowContext(ctx,
		"SELECT work_item_id::text FROM coord.a2a_dispatch WHERE a2a_task_id = $1", a2aTaskID).
		Scan(&wi)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil // not an error: nothing to resolve against
	}
	if err != nil {
		return "", fmt.Errorf("rundrive.FinalMessageRecoverer: lookup dispatch marker: %w", err)
	}
	return wi.String, nil
}

// hasSummary answers whether the run already owes its kind='summary' comment
// to the thread (settle's exactly-one check, read outside any transaction).
func (r *FinalMessageRecoverer) hasSummary(ctx context.Context, workItemID, run string) (bool, error) {
	var has bool
	err := r.DB.QueryRowContext(ctx,
		"SELECT EXISTS (SELECT 1 FROM coord.comment WHERE work_item_id = $1::uuid AND run_id = $2::uuid AND kind = 'summary')",
		workItemID, run).Scan(&has)
	return has, err
}

// agentName resolves the agent that owns the work item's checkout claim (the
// same attribution read the mirror and the settle use). "" on any miss — the
// caller falls back to run/<short id>, never a failure.
func (r *FinalMessageRecoverer) agentName(ctx context.Context, workItemID string) string {
	var agent sql.NullString
	if err := r.DB.QueryRowContext(ctx,
		"SELECT assignee_agent FROM coord.claim WHERE work_item_id = $1::uuid",
		workItemID).Scan(&agent); err != nil {
		return ""
	}
	return agent.String
}

// NewFinalMessageRecoverer wires the production recovery leg over the same
// sandbox pod resolution dispatch uses (Run CR → sandboxRef → Ready pod →
// supervisor task endpoint) but WITHOUT the Builder's gates: the GET
// /task/state fetch is read-only and must never touch the BYO EndpointGate or
// AgentGate (ISI-7543 — a recovering read cannot re-grant a corpse's slot).
// The HTTP client reuses the dispatch header-bounded client; the caller's
// context deadline (ReattachFollows.recoverFinalMessage) bounds the whole
// attempt.
func NewFinalMessageRecoverer(cfg OperatorDispatchConfig) *FinalMessageRecoverer {
	d := &operatorDispatch{
		cfg:    cfg,
		now:    time.Now,
		source: cfg.Source,
	}
	if d.source == nil {
		d.source = sqlDispatchSource{db: cfg.DB}
	}
	d.httpClient = newDispatchHTTPClient(cfg.DispatchHeaderTimeout)
	return &FinalMessageRecoverer{
		DB: cfg.DB,
		SupervisorTaskURL: func(ctx context.Context, a2aTaskID string) (string, error) {
			return d.supervisorURL(ctx, a2aTaskID)
		},
		Transport: &a2a.HTTPTransport{Client: d.httpClient},
	}
}

func (r *FinalMessageRecoverer) logf(format string, args ...any) {
	if r.Log != nil {
		r.Log(format, args...)
	}
}

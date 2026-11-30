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

package coord

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// procesengine.go — ISI-7957 (ISI-7946 WS-C): the manager's process engine.
//
// WS-B (ISI-7956) pushes a typed completion hand-off that WAKES the
// finishing agent's manager: a child work item in state 'todo' addressed to
// the manager, whose run the intake sweep mints. THIS engine is what the
// manager does with that wake — platform-side, deterministic, riding the
// manager run's terminal settle: consult the manager's WS-A Process
// (Role.Spec.Process, resolved controller-side into a ProcessPlan) and
// advance the chain —
//
//   - the finishing agent's role owns stage k, k is not the last: write the
//     at-most-once stage marker (coord.process_stage, migration 0048 — the
//     COMPLETED stage, keyed (chain root, manager, stage)) and dispatch the
//     next-stage work item PUSH-ADDRESSED to the seated composition agent
//     whose role owns stage k+1, authored through the DispatchNext
//     primitive's write half: the same todo-lane item shape, the same §6.4
//     coord.dispatch marker, parented to the completing item (§6.1
//     dependency lineage). The generic upward push is then SUPPRESSED — the
//     chain continues DOWN, not up (code done → dispatch review; review done
//     → dispatch test).
//   - k IS the last stage: the engine dispatches nothing and the terminal
//     seam's WS-B push fires as-is — the manager's whole-process brief
//     re-enters the spine ONE LEVEL HIGHER, waking the manager's own
//     manager, whose own process (the manager's role is ITS stage) advances
//     or completes the same way, recursing until a role with no manager (the
//     CEO; the human termination there is WS-E, ISI-7958).
//   - a decision hand-off (kind 'decision', reserved in the 0047 enum)
//     short-circuits the pipeline: no stage advance — the manager answers on
//     its own run (this settle), and if it cannot answer, the generic push
//     rolls the decision up one level.
//
// Guardrails (the plan's anti-loop / anti-fan-out pair): the stage marker is
// at-most-once per (chain root, manager, stage) — INSERT ... ON CONFLICT DO
// NOTHING + RETURNING, so a duplicate wake, a re-drive or a concurrent
// settle converges on the first writer and is a silent no-op — and a
// per-chain hop budget (MaxProcessHops stage dispatches per chain root)
// fails closed: at the budget the engine dispatches nothing, emits a
// 'process_hop_budget_exhausted' audit row and suppresses the push, so a
// runaway chain halts instead of fanning out.
//
// Everything lands in the CALLER's terminal settle transaction (the
// PushUpwardHandoff discipline): the marker, the dispatched item, the §6.4
// dispatch marker and the §6.5 audit row are atomic with the board facts, or
// none of them are. The settling item itself is never touched (the ISI-4298
// no-mutation-on-success pin holds).

// ProcessStagePlan is one stage of a manager's Process, resolved to the
// composition agent that executes it — the push-addressed target.
type ProcessStagePlan struct {
	// Stage is the stage's unique name in the manager's Process (the map key).
	Stage string
	// Agent is the seated composition agent holding the stage's Role.
	Agent string
}

// ProcessPlan is the manager's WS-A Process as the controller resolved it
// for one settle (rundrive.NewProcessPlanResolver): every stage's owner
// agent, fail-closed. A plan whose Manager does not match the settling
// principal disarms the engine for that settle — a wrong dispatch is worse
// than none.
type ProcessPlan struct {
	// Manager is the settling manager agent the plan was resolved for.
	Manager string
	// Stages is the manager Role's ordered process pipeline.
	Stages []ProcessStagePlan
}

// MaxProcessHops is the per-chain hop budget: the maximum number of stage
// dispatches one process chain (one chain root) may accumulate across every
// manager level before the engine fails closed and halts the chain.
const MaxProcessHops = 16

// maxChainDepth bounds the parent walk that derives the chain root — beyond
// it the lineage is corrupt (a cycle or a graft) and the engine errors loud
// rather than guessing.
const maxChainDepth = 64

// AdvanceManagerProcess runs the WS-C engine once, in the caller's terminal
// settle transaction. advanced is true when the engine consumed the hand-off
// wake — dispatched the next stage (or found it already dispatched, or
// halted the chain at the hop budget) — and the generic WS-B push on the
// same seam must then be SUPPRESSED so the chain does not also bubble up.
// advanced is false when the generic push stands: an unarmed engine, a
// non-succeeded terminal, a non-wake item, a decision short-circuit, an
// out-of-band completion, or the LAST stage — the whole-process result
// re-enters WS-B one level higher exactly through that push.
//
// Silent no-ops (return false, nil, nothing written): an unarmed or
// mismatched plan, a non-succeeded terminal, an item with no parent (a
// process entry or an ordinary item), a child item that is not a hand-off
// wake addressed to the settling manager, a decision hand-off, and a
// finishing agent whose role owns no stage of the process. Errors are loud:
// the caller fails the settle and the transaction rolls back — the engine
// never lands a partial advance.
func AdvanceManagerProcess(ctx context.Context, tx *sql.Tx, workItemID, runID, principal, terminalStep string, plan *ProcessPlan) (bool, error) {
	// The no-op gates come first: an unarmed engine must be free to call.
	if plan == nil {
		return false, nil
	}
	if terminalStep != "succeeded" {
		return false, nil
	}
	if plan.Manager == "" || plan.Manager != principal {
		return false, nil
	}
	if runID == "" || workItemID == "" || principal == "" {
		return false, nil
	}
	if tx == nil {
		return false, errors.New("coord.AdvanceManagerProcess: nil tx")
	}
	if len(plan.Stages) == 0 {
		return false, nil
	}

	// (1) Is the settling item a hand-off wake? The WS-B push mints the wake
	// as a CHILD of the completing item — no parent means a process entry
	// (intake) or an ordinary item, and the generic push stands.
	var parent sql.NullString
	switch err := tx.QueryRowContext(ctx,
		`SELECT parent_id::text FROM coord.work_item WHERE id = $1::uuid`,
		workItemID).Scan(&parent); {
	case errors.Is(err, sql.ErrNoRows):
		return false, fmt.Errorf("coord.AdvanceManagerProcess: no work item %s", workItemID)
	case err != nil:
		return false, fmt.Errorf("coord.AdvanceManagerProcess: read wake item: %w", err)
	}
	if !parent.Valid {
		return false, nil
	}

	// (2) The hand-off that minted this wake: the latest marker row on the
	// parent addressed to the settling manager. The wake is per
	// (item, run, kind); the latest row is the one that minted it, and the
	// stage marker below makes any ambiguity convergent regardless. No row
	// means the child is an ordinary subtask — the generic push stands.
	var fromAgent, kind, srcRun string
	switch err := tx.QueryRowContext(ctx, `
		SELECT from_agent, kind, run_id::text
		  FROM coord.upward_handoff
		 WHERE work_item_id = $1::uuid AND manager = $2
		 ORDER BY pushed_at DESC
		 LIMIT 1`, parent.String, principal).Scan(&fromAgent, &kind, &srcRun); {
	case errors.Is(err, sql.ErrNoRows):
		return false, nil
	case err != nil:
		return false, fmt.Errorf("coord.AdvanceManagerProcess: read hand-off: %w", err)
	}

	// (3) A decision hand-off short-circuits the pipeline: the manager
	// answers on its own run (this settle); if it cannot, the generic push
	// rolls the decision up one level. No stage advance either way.
	if kind == "decision" {
		return false, nil
	}

	// (4) The chain root — the parent walk from the completing item (the
	// wake's parent; the wake itself is a side branch) — keys both the
	// stage markers and the hop budget across every manager level the chain
	// passes through.
	root, err := processChainRoot(ctx, tx, parent.String)
	if err != nil {
		return false, err
	}

	// (5) The completed stage: the first UNMARKED stage the finishing
	// agent's role owns (a role may own several; each completes in order).
	marked, err := processStagesDone(ctx, tx, root, principal)
	if err != nil {
		return false, err
	}
	idx, owner := nextStageIndex(plan.Stages, fromAgent, marked)
	if !owner {
		// Out-of-band completion: the finishing agent's role is not a stage
		// of this manager's process — nothing to advance, the push stands.
		return false, nil
	}
	if idx < 0 {
		// Every stage the finishing agent owns is already advanced — a
		// duplicate wake or re-drive. Consumed: no dispatch, and no push
		// either (a second bubble would fan out).
		return true, nil
	}
	if idx == len(plan.Stages)-1 {
		// (6) The LAST stage just completed: the manager's process is DONE.
		// Dispatch nothing; the generic WS-B push on this settle re-enters
		// the spine one level higher with the manager's whole-process
		// brief, recursing to the CEO (the resolver's root no-op).
		return false, nil
	}
	completed, next := plan.Stages[idx], plan.Stages[idx+1]

	// (7) The per-chain hop budget, fail-closed: at the budget the chain
	// halts — no dispatch, no push, one audit row so the board sees why.
	if len(marked) >= MaxProcessHops {
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO coord.audit_log
			       (work_item_id, run_id, event_type, principal, to_state, payload)
			VALUES ($1::uuid, $2::uuid, 'process_hop_budget_exhausted', $3::text, $4::text,
			        jsonb_build_object('manager', $3::text, 'from_agent', $5::text,
			                           'chain_root', $6::text, 'stage', $4::text))`,
			workItemID, runID, principal, completed.Stage, fromAgent, root); err != nil {
			return false, fmt.Errorf("coord.AdvanceManagerProcess: budget audit: %w", err)
		}
		return true, nil
	}

	// (8) The at-most-once stage marker — the COMPLETED stage, keyed
	// (chain, manager, stage): first writer advances, everyone else is a
	// silent no-op (the 0047 INSERT ... ON CONFLICT DO NOTHING + RETURNING
	// discipline).
	var markerID string
	switch err := tx.QueryRowContext(ctx, `
		INSERT INTO coord.process_stage
		       (chain_root_id, manager, stage, work_item_id, run_id, dispatched_to)
		VALUES ($1::uuid, $2, $3, $4::uuid, $5::uuid, $6)
		ON CONFLICT (chain_root_id, manager, stage) DO NOTHING
		RETURNING id::text`,
		root, principal, completed.Stage, workItemID, runID, next.Agent).Scan(&markerID); {
	case errors.Is(err, sql.ErrNoRows):
		return true, nil // already advanced for this (chain, manager, stage): at-most-once, silent
	case err != nil:
		return false, fmt.Errorf("coord.AdvanceManagerProcess: mark: %w", err)
	}

	// (9) THE DISPATCH — the next-stage work item, push-addressed to the
	// stage owner. The DispatchNext (proddispatch.go) write half: a new
	// todo-lane row, project/team inherited from the completing item
	// (parented to it, §6.1), authored by the MANAGER of the finishing
	// agent. Intake's next sweep mints the owner's Run: that IS the push.
	// The settling item itself is never touched (ISI-4298).
	title := fmt.Sprintf("Process: %s done → stage %q for %s", completed.Stage, next.Stage, next.Agent)
	body := fmt.Sprintf("Stage %q of manager %s's process, advanced on the completion hand-off from %s (kind %q).\n\nCompleted: stage %q.\nNext: stage %q, owner %s.\n\nCarry the work forward from the hand-off on the parent item.",
		next.Stage, principal, fromAgent, kind, completed.Stage, next.Stage, next.Agent)
	var created string
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO coord.work_item
		       (project_id, team_id, parent_id, title, body, state, created_by, source, requested_agent)
		SELECT s.project_id, s.team_id, $2::uuid, $3, $4, 'todo', $5, 'board', $6
		  FROM coord.work_item s
		 WHERE s.id = $1::uuid
		 RETURNING id::text`,
		parent.String, parent.String, title, body, principal, next.Agent).Scan(&created); err != nil {
		return false, fmt.Errorf("coord.AdvanceManagerProcess: dispatch next item: %w", err)
	}

	// (10) The §6.4 dispatch marker — the primitive's provenance and twin
	// convergence, keyed on the completing (item, run) plus the stage. The
	// stage marker above already gated the write; this row records WHO
	// dispatched WHAT from WHICH completion.
	dedupe := fmt.Sprintf("%s:%s:stage:%s", parent.String, srcRun, next.Stage)
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO coord.dispatch
		       (dedupe_key, source_work_item_id, source_run_id, created_work_item_id, coordinator_principal)
		VALUES ($1, $2::uuid, $3::uuid, $4::uuid, $5)
		ON CONFLICT (dedupe_key) DO NOTHING`,
		dedupe, parent.String, srcRun, created, principal); err != nil {
		return false, fmt.Errorf("coord.AdvanceManagerProcess: dispatch marker: %w", err)
	}

	// (11) §6.5 provenance on the canonical coord.audit_log — emitted
	// exactly once, gated on the single stage marker row the INSERT above
	// returned. to_state carries the dispatched stage.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO coord.audit_log
		       (work_item_id, run_id, event_type, principal, to_state, payload)
		VALUES ($1::uuid, $2::uuid, 'process_stage_dispatched', $3::text, $4::text,
		        jsonb_build_object('manager', $3::text, 'from_agent', $5::text, 'completed_stage', $6::text,
		                           'dispatched_to', $7::text, 'chain_root', $8::text, 'created_item', $9::text))`,
		workItemID, runID, principal, next.Stage, fromAgent, completed.Stage, next.Agent, root, created); err != nil {
		return false, fmt.Errorf("coord.AdvanceManagerProcess: audit: %w", err)
	}
	return true, nil
}

// processChainRoot walks the parent links from one item to the chain's root
// — the item with no parent — bounded by maxChainDepth: a deeper lineage is
// corrupt, and the engine errors loud instead of looping.
func processChainRoot(ctx context.Context, tx *sql.Tx, itemID string) (string, error) {
	root := itemID
	for i := 0; i < maxChainDepth; i++ {
		var p sql.NullString
		switch err := tx.QueryRowContext(ctx,
			`SELECT parent_id::text FROM coord.work_item WHERE id = $1::uuid`,
			root).Scan(&p); {
		case errors.Is(err, sql.ErrNoRows):
			return "", fmt.Errorf("coord.processChainRoot: no work item %s", root)
		case err != nil:
			return "", fmt.Errorf("coord.processChainRoot: walk: %w", err)
		}
		if !p.Valid {
			return root, nil
		}
		root = p.String
	}
	return "", fmt.Errorf("coord.processChainRoot: chain from %s exceeds depth %d (cycle or graft)", itemID, maxChainDepth)
}

// processStagesDone reads the stage markers one manager has already written
// for one chain — both the completion ledger and the hop counter.
func processStagesDone(ctx context.Context, tx *sql.Tx, root, manager string) (map[string]bool, error) {
	rows, err := tx.QueryContext(ctx,
		`SELECT stage FROM coord.process_stage WHERE chain_root_id = $1::uuid AND manager = $2`,
		root, manager)
	if err != nil {
		return nil, fmt.Errorf("coord.processStagesDone: %w", err)
	}
	defer rows.Close()
	done := make(map[string]bool)
	for rows.Next() {
		var s string
		if err := rows.Scan(&s); err != nil {
			return nil, fmt.Errorf("coord.processStagesDone: scan: %w", err)
		}
		done[s] = true
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("coord.processStagesDone: %w", err)
	}
	return done, nil
}

// nextStageIndex picks the stage the finishing agent just completed: the
// first UNMARKED stage its role owns, in process order (a role may own
// several; they complete in order). owner is false when the agent owns no
// stage at all; idx is -1 when every stage it owns is already marked.
func nextStageIndex(stages []ProcessStagePlan, agent string, marked map[string]bool) (int, bool) {
	owner := false
	for i := range stages {
		if stages[i].Agent != agent {
			continue
		}
		owner = true
		if !marked[stages[i].Stage] {
			return i, true
		}
	}
	return -1, owner
}

// WithProcessPlan opts this instance into the WS-C process engine
// (ISI-7957): the terminal settle then advances the manager's Process on a
// completion hand-off wake. Nil (the default) leaves the instance on pure
// WS-B behavior.
func (e *ProdEffects) WithProcessPlan(plan *ProcessPlan) *ProdEffects {
	e.processPlan = plan
	return e
}

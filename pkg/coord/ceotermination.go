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

// ceotermination.go — the WS-E human-in-the-loop termination at the CEO
// (ISI-7958, ISI-7946 plan rev 3).
//
// The chain: an agent finishes its run and WS-B (ISI-7956) pushes the typed
// completion hand-off to its manager; the manager's WS-C process engine
// (ISI-7957) advances the chain and, on its last stage, re-enters WS-B one
// level higher; recursion — until the settling agent resolves NO manager:
// the team root, the CEO. There the spine used to silently drop the brief
// (PushUpwardHandoff no-ops on an empty manager). THIS file is what happens
// instead: the HUMAN is the top of the chain and its final decider — the
// terminator by design — so the CEO's outcome is surfaced to the human as a
// BOARD ARTIFACT and the chain WAITS:
//
//   - done/ticket/pr hand-offs batch into the project's OPEN CEO digest
//     card: one backlog work item that accumulates every outcome since the
//     human last closed one — the anti-flooding digest (a fresh card is
//     minted only after the human moves the open one to a terminal lane);
//   - a decision hand-off (the 0047 'decision' kind, reserved for the
//     mid-run decision requests that roll up the spine) mints a DEDICATED
//     decision card — genuine decisions never batch: each needs its own
//     human answer.
//
// Both artifacts are plain coord.work_item rows in 'backlog' with no
// requested_agent: the dispatchable 'todo' lane stays agent territory
// (intake never dispatches a human card); the human answers by MOVING the
// card (humanstate.go lanes — done/cancelled close the batch or settle the
// decision, a working lane reopens it). The chain waits by design.
//
// Guardrails (the 0047/0048 discipline): one escalation per
// (work item, run, kind) — INSERT ... ON CONFLICT DO NOTHING + RETURNING —
// and the digest find-or-create serialises on a transaction-scoped Postgres
// advisory lock keyed (project, 'ceo-digest') (the reviewitem.go
// create-if-absent discipline), so concurrent CEO settles converge on ONE
// open digest card. Everything lands in the CALLER's terminal settle
// transaction — marker, card, append and §6.5 audit are atomic with the
// board facts, or none of them are — and the settling item itself is never
// touched (the ISI-4298 no-mutation-on-success pin holds).
//
// Arming is controller-side (pkg/controller/rundrive/store.go): the effects
// builder opts into the human termination exactly when the WS-B resolver is
// armed and resolves NO manager — the team root, or a fail-closed read gap:
// either way the chain fails toward the human, never a fabricated recipient
// and never a silent drop.

package coord

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// TerminateAtHuman runs the WS-E termination once, in the caller's terminal
// settle transaction. It fires ONLY on the CEO seam — the settling agent
// resolved no manager — and mirrors the WS-B push's gates so an unarmed or
// ineligible call is a free no-op.
//
// Silent no-ops (return nil, nothing written): a non-succeeded terminal
// (failed/cancelled route via the settle's own lanes), a runless settle, no
// assignee on the checkout (no finishing agent to hand off from), a missing
// project (nowhere to anchor a digest card), a settling item that is gone,
// and an escalation that already exists for this (item, run, kind) — the
// at-most-once marker. Errors are loud: the caller fails the settle and the
// transaction rolls back; the termination never lands a partial surface.
func TerminateAtHuman(ctx context.Context, tx *sql.Tx, workItemID, runID, principal, terminalStep string) error {
	// The no-op gates come first: an unarmed termination must be free to call.
	if terminalStep != "succeeded" {
		return nil
	}
	if runID == "" {
		return nil
	}
	if tx == nil {
		return fmt.Errorf("coord.TerminateAtHuman: nil tx")
	}
	if workItemID == "" || principal == "" {
		return fmt.Errorf("coord.TerminateAtHuman: workItemID and principal are required (got workItemID=%q principal=%q)", workItemID, principal)
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// The finishing agent — the checkout's assignee, the same read the WS-B
	// push uses. No assignee: nothing to hand off FROM.
	var agent sql.NullString
	switch err := tx.QueryRowContext(ctx,
		"SELECT assignee_agent FROM coord.claim WHERE work_item_id = $1::uuid",
		workItemID).Scan(&agent); {
	case errors.Is(err, sql.ErrNoRows):
		return nil
	case err != nil:
		return fmt.Errorf("coord.TerminateAtHuman: read assignee: %w", err)
	}
	if !agent.Valid || agent.String == "" {
		return nil
	}

	// The settling item's own facts — the surface card copies project/team
	// from it and echoes its title; the parent lineage is §6.1.
	var projectID, teamID, title sql.NullString
	switch err := tx.QueryRowContext(ctx,
		"SELECT project_id::text, team_id::text, title FROM coord.work_item WHERE id = $1::uuid",
		workItemID).Scan(&projectID, &teamID, &title); {
	case errors.Is(err, sql.ErrNoRows):
		return nil // the settling item is gone: nowhere to hang the surface
	case err != nil:
		return fmt.Errorf("coord.TerminateAtHuman: read work item: %w", err)
	}
	if !projectID.Valid || projectID.String == "" {
		return nil // no project: nowhere to anchor the digest card
	}

	// The run's reported changes and artifacts (the same bounded reads the
	// WS-B brief performs): they carry the hand-off kind and the "what
	// changed" lines of the human-facing brief. Best-effort: a read gap
	// yields an empty block, never a failed settle.
	changes, changeKinds := ceoChangeFacts(ctx, tx, workItemID, runID)
	artifactRefs, artifactLines := ceoArtifactFacts(ctx, tx, workItemID, runID)

	kind := upwardKindFromChanges(changeKinds)
	brief := renderUpwardBrief(kind, agent.String, runID, workItemID, changes, artifactLines)
	doc := HandoffDoc{
		Did:                    []string{fmt.Sprintf("Run %s succeeded on work item %s (agent %s, no manager above — the CEO).", runID, workItemID, agent.String)},
		Next:                   []string{"You are the final decider: move the card to close the batch or answer the decision."},
		Findings:               brief,
		ArtifactsForDownstream: artifactRefs,
	}
	body, err := json.Marshal(doc)
	if err != nil {
		return fmt.Errorf("coord.TerminateAtHuman: marshal brief: %w", err)
	}

	// (1) The at-most-once escalation marker — the gate. Only the first
	// writer proceeds; a duplicate wake (re-drive, second terminal path) is
	// a silent no-op. digest_item_id is backfilled once the card exists.
	var markerID string
	switch err := tx.QueryRowContext(ctx, `
		INSERT INTO coord.ceo_escalation
		       (work_item_id, run_id, project_id, from_agent, kind, brief)
		VALUES ($1::uuid, $2::uuid, $3::uuid, $4, $5, $6::jsonb)
		ON CONFLICT (work_item_id, run_id, kind) DO NOTHING
		RETURNING id::text`,
		workItemID, runID, projectID.String, agent.String, kind, body).Scan(&markerID); {
	case errors.Is(err, sql.ErrNoRows):
		return nil // already surfaced for this (item, run, kind): at-most-once
	case err != nil:
		return fmt.Errorf("coord.TerminateAtHuman: mark: %w", err)
	}

	// (2) The surface. done/ticket/pr batch into the open digest card; a
	// decision mints its own dedicated card.
	var cardID string
	if kind == upwardKindDecision {
		cardID, err = ceoDecisionCard(ctx, tx, workItemID, projectID.String, teamID.String, title.String, principal, brief)
	} else {
		cardID, err = ceoDigestCard(ctx, tx, workItemID, projectID.String, teamID.String, principal, brief)
	}
	if err != nil {
		return err
	}

	// (3) Backfill the marker with the card it surfaced on.
	if _, err := tx.ExecContext(ctx,
		"UPDATE coord.ceo_escalation SET digest_item_id = $2::uuid WHERE id = $1::uuid",
		markerID, cardID); err != nil {
		return fmt.Errorf("coord.TerminateAtHuman: backfill marker: %w", err)
	}

	// (4) §6.5 provenance on the canonical coord.audit_log — emitted exactly
	// once, gated on the single marker row above. to_state carries the kind.
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO coord.audit_log
		       (work_item_id, run_id, event_type, principal, to_state, payload)
		VALUES ($1::uuid, $2::uuid, 'ceo_escalation_surfaced', $3::text, $4::text,
		        jsonb_build_object('from_agent', $5::text, 'kind', $4::text, 'card', $6::text))`,
		workItemID, runID, principal, kind, agent.String, cardID); err != nil {
		return fmt.Errorf("coord.TerminateAtHuman: audit: %w", err)
	}
	return nil
}

// ceoDigestCard finds the project's OPEN digest card and appends the brief,
// or mints the card with the brief as its first entry, and returns the
// card's id. The find-or-create runs under a transaction-scoped advisory
// lock keyed (project, 'ceo-digest') so concurrent CEO settles converge on
// ONE open card — the reviewitem.go create-if-absent discipline. "Open" =
// not in a terminal lane: once the human moves the card to done/cancelled
// the batch is closed and the next escalation mints a fresh card.
func ceoDigestCard(ctx context.Context, tx *sql.Tx, workItemID, projectID, teamID, principal, brief string) (string, error) {
	if _, err := tx.ExecContext(ctx,
		"SELECT pg_advisory_xact_lock(hashtext($1), hashtext('ceo-digest'))",
		projectID); err != nil {
		return "", fmt.Errorf("coord.ceoDigestCard: lock: %w", err)
	}

	// The open card: the newest escalation's card still in a non-terminal
	// lane. The marker rows are the anchor — no labels needed on the card.
	var cardID string
	found := true
	switch err := tx.QueryRowContext(ctx, `
		SELECT w.id::text
		  FROM coord.ceo_escalation e
		  JOIN coord.work_item w ON w.id = e.digest_item_id
		 WHERE e.project_id = $1::uuid
		   AND w.state NOT IN ('done','cancelled')
		 ORDER BY e.escalated_at DESC
		 LIMIT 1`,
		projectID).Scan(&cardID); {
	case errors.Is(err, sql.ErrNoRows):
		found = false
	case err != nil:
		return "", fmt.Errorf("coord.ceoDigestCard: find open card: %w", err)
	}

	if !found {
		// Mint the card: a backlog work item with NO requested_agent — the
		// human's lane, never intake's dispatchable todo. Parented to the
		// settling item (§6.1 lineage of the first entry of the batch).
		const header = "The chain reached the CEO — these outcomes wait for YOUR decision.\n" +
			"Move this card to done/cancelled to close the batch; the next escalation opens a fresh digest.\n\n"
		if err := tx.QueryRowContext(ctx, `
			INSERT INTO coord.work_item
			       (project_id, team_id, parent_id, title, body, state, created_by, source)
			VALUES ($1::uuid, NULLIF($2,'')::uuid, $3::uuid, $4, $5, 'backlog', $6, 'board')
			RETURNING id::text`,
			projectID, teamID, workItemID,
			"CEO digest — outcomes awaiting your decision",
			header+brief, principal).Scan(&cardID); err != nil {
			return "", fmt.Errorf("coord.ceoDigestCard: create digest card: %w", err)
		}
		return cardID, nil
	}

	// The card is open: APPEND — the batch grows, one card per open batch.
	// Under the advisory lock, so no concurrent settle can lose an entry.
	if _, err := tx.ExecContext(ctx,
		"UPDATE coord.work_item SET body = body || $2, updated_at = now() WHERE id = $1::uuid",
		cardID, "\n\n---\n\n"+brief); err != nil {
		return "", fmt.Errorf("coord.ceoDigestCard: append brief: %w", err)
	}
	return cardID, nil
}

// ceoDecisionCard mints the DEDICATED decision card for one CEO decision
// request: a backlog work item parented to the settling item, no
// requested_agent, carrying the decision brief. Genuine decisions never
// batch — each needs its own human answer, and the answer is the lane move
// (done = approved/answered, cancelled = rejected, a working lane keeps it
// open). The at-most-once marker in TerminateAtHuman already gated this
// insert, so the card is created exactly once per (item, run, kind).
func ceoDecisionCard(ctx context.Context, tx *sql.Tx, workItemID, projectID, teamID, title, principal, brief string) (string, error) {
	const preamble = "DECISION REQUIRED — the chain rolled a decision up to the CEO, and you are the final decider.\n" +
		"Answer by moving this card: done = approve/answer, cancelled = reject; a working lane keeps it open.\n\n"
	var cardID string
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO coord.work_item
		       (project_id, team_id, parent_id, title, body, state, created_by, source)
		VALUES ($1::uuid, NULLIF($2,'')::uuid, $3::uuid, $4, $5, 'backlog', $6, 'board')
		RETURNING id::text`,
		projectID, teamID, workItemID,
		"CEO decision — "+title,
		preamble+brief, principal).Scan(&cardID); err != nil {
		return "", fmt.Errorf("coord.ceoDecisionCard: create decision card: %w", err)
	}
	return cardID, nil
}

// ceoChangeFacts reads the run's reported change refs, bounded and
// best-effort (the same read the WS-B brief performs): they carry BOTH the
// hand-off kind and the "what changed" lines of the brief.
func ceoChangeFacts(ctx context.Context, tx *sql.Tx, workItemID, runID string) (lines, kinds []string) {
	rows, err := tx.QueryContext(ctx, `
		SELECT kind, ref, COALESCE(summary, '')
		  FROM coord.change_ref
		 WHERE work_item_id = $1::uuid AND run_id = $2::uuid
		 ORDER BY created_at ASC
		 LIMIT 20`,
		workItemID, runID)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	for rows.Next() {
		var k, ref, summary string
		if err := rows.Scan(&k, &ref, &summary); err != nil {
			return lines, kinds
		}
		kinds = append(kinds, k)
		line := "- " + k + " " + ref
		if summary != "" {
			line += " — " + summary
		}
		lines = append(lines, line)
	}
	return lines, kinds
}

// ceoArtifactFacts reads the run's registered artifacts, bounded and
// best-effort (the same read the WS-B brief performs): the brief's
// artifacts_for_downstream block.
func ceoArtifactFacts(ctx context.Context, tx *sql.Tx, workItemID, runID string) (refs []ArtifactRef, lines []string) {
	rows, err := tx.QueryContext(ctx, `
		SELECT kind, uri, COALESCE(sha256, '')
		  FROM coord.artifact
		 WHERE work_item_id = $1::uuid AND run_id = $2::uuid
		 ORDER BY created_at ASC
		 LIMIT 20`,
		workItemID, runID)
	if err != nil {
		return nil, nil
	}
	defer rows.Close()
	for rows.Next() {
		var k, uri, sum string
		if err := rows.Scan(&k, &uri, &sum); err != nil {
			return refs, lines
		}
		refs = append(refs, ArtifactRef{Kind: k, URI: uri, SHA256: sum})
		lines = append(lines, "- "+k+": "+uri)
	}
	return refs, lines
}

// WithHumanTermination opts this effects instance into the WS-E human
// termination (ISI-7958): a terminal settle whose upward push resolves no
// manager (the team root — the CEO — or a fail-closed gap) surfaces the
// outcome to the human as a board artifact instead of dropping it. The
// store.go builder arms it exactly when the WS-B resolver resolves no
// manager. Returns e for chaining.
func (e *ProdEffects) WithHumanTermination(on bool) *ProdEffects {
	e.humanTermination = on
	return e
}

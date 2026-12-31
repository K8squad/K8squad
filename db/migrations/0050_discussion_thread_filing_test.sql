package discussion

// ============================================================================
// Thread filing ledger + custodian read (ADR-0038 S1, ISI-8712, parent
// ISI-8708) — the D2 idempotency + D4 custodian seam the apiserver's agent
// filing lane rides.
// ============================================================================
//
// discussion.thread_filing (migration 0050) is the filing ledger: ONE row per
// (thread_id, message_id) — the triggering message — holding the minted
// work-item set and the filing provenance (agent + run + time). The UNIQUE key
// makes the agent mint idempotent: the first filing wins (the apiserver answers
// 201 with the minted set); any replay or racing second attempt reads the
// stored set instead (200) — N agents converge on one ticket set.
//
// The custodian read rides the EXISTING dispatch ledger (discussion.
// mention_dispatch, migration 0027): the triggering message's dispatched agent
// rows. S2 (ISI-8708 story 2) narrows this to the persisted single-custodian
// designation; S1 only needs the read seam so the RBAC wall is testable and
// fail-closed end-to-end.
//
// Style note: plain database/sql against the Store's pool, exactly like the
// mentiondispatch pgLedger — no new persistence abstraction.

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/google/uuid"
)

// IsThreadFilingCustodian reports whether agentName is the recorded custodian
// for the triggering message — i.e. the dispatch ledger holds a row for
// (message, agent). A missing row is a clean false (fail-closed 403 upstream),
// never an error.
func (s *Store) IsThreadFilingCustodian(ctx context.Context, messageID uuid.UUID, agentName string) (bool, error) {
	if s == nil || s.db == nil {
		return false, errors.New("discussion store unwired")
	}
	var one int
	err := s.db.QueryRowContext(ctx, `
		SELECT 1 FROM discussion.mention_dispatch
		WHERE message_id = $1 AND agent_name = $2
		LIMIT 1`, messageID, agentName).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("thread filing custodian lookup: %w", err)
	}
	return true, nil
}

// ClaimThreadFiling inserts the ledger row keyed (threadID, messageID).
// claimed=true: this call is the first filing — the caller mints and then
// stamps the set with RecordThreadFiling. claimed=false: a replay or a racing
// second attempt — existing carries the stored work-item set (empty means the
// winning claim's mint is still in flight). runID "" is stored as NULL (a
// session without a Run id still files, just unattributed to a run).
func (s *Store) ClaimThreadFiling(ctx context.Context, threadID, messageID uuid.UUID, agentName, runID string) (bool, []string, error) {
	if s == nil || s.db == nil {
		return false, nil, errors.New("discussion store unwired")
	}
	res, err := s.db.ExecContext(ctx, `
		INSERT INTO discussion.thread_filing (thread_id, message_id, filed_by_agent, filed_by_run)
		VALUES ($1, $2, $3, NULLIF($4, ''))
		ON CONFLICT (thread_id, message_id) DO NOTHING`, threadID, messageID, agentName, runID)
	if err != nil {
		return false, nil, fmt.Errorf("thread filing claim: %w", err)
	}
	n, err := res.RowsAffected()
	if err != nil {
		return false, nil, fmt.Errorf("thread filing claim: %w", err)
	}
	if n == 1 {
		return true, nil, nil
	}
	ids, rerr := s.storedThreadFilingIDs(ctx, threadID, messageID)
	if rerr != nil {
		return false, nil, rerr
	}
	return false, ids, nil
}

// RecordThreadFiling stamps the minted work-item ids onto the claimed row.
func (s *Store) RecordThreadFiling(ctx context.Context, threadID, messageID uuid.UUID, workItemIDs []string) error {
	if s == nil || s.db == nil {
		return errors.New("discussion store unwired")
	}
	raw, err := json.Marshal(workItemIDs)
	if err != nil {
		return fmt.Errorf("thread filing ids encode: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `
		UPDATE discussion.thread_filing SET work_item_ids = $3::jsonb
		WHERE thread_id = $1 AND message_id = $2`, threadID, messageID, string(raw)); err != nil {
		return fmt.Errorf("thread filing record: %w", err)
	}
	return nil
}

// storedThreadFilingIDs reads the stored set for a (thread, message) key.
func (s *Store) storedThreadFilingIDs(ctx context.Context, threadID, messageID uuid.UUID) ([]string, error) {
	var raw []byte
	err := s.db.QueryRowContext(ctx, `
		SELECT work_item_ids::text FROM discussion.thread_filing
		WHERE thread_id = $1 AND message_id = $2`, threadID, messageID).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		// Unreachable behind the UNIQUE claim that routed us here; fail soft
		// with an empty set rather than a 5xx on a ledger read race.
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("thread filing read: %w", err)
	}
	var ids []string
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &ids); err != nil {
			return nil, fmt.Errorf("thread filing ids decode: %w", err)
		}
	}
	return ids, nil
}

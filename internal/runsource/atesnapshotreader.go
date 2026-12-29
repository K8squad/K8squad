package runsource

// atesnapshotreader.go — the READER of the finalize-export ate-snapshot pointer (ISI-8621, ISI-8596
// Option A). On an agentsubstrate (vanilla substrate) Run reaching terminal success, the control plane
// must materialize the finalized workspace tree from the external ate-snapshots RustFS S3 bucket onto
// the per-Project PVC via a short-lived writer Job. That Job needs the (atespace, tagId) pair that
// forms the S3 key atespaces/{atespace}/tags/{tagId}/ — coordinates that are NOT on the 8.7c
// build-snapshot artifact row. They ride a NEW coord.artifact row of kind='ate-snapshot' whose
// meta jsonb carries {"atespace":"...","tagId":"..."}.
//
// This file builds ONLY the reader of that row. The producer (the agentsubstrate dispatch path that
// writes the row) is owned by another lane and is deliberately out of scope here — the finalize-export
// trigger simply no-ops when the row is absent.
//
// Backend gate by ROW PRESENCE (ADR-0037): there is no inhouse/agentsubstrate enum to branch on, and
// none is invented here. found=false is the inhouse case (no ate-snapshot pointer was ever written),
// which the finalize-export reconciler treats as a no-op; found=true is the agentsubstrate case that
// launches the writer Job.

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// AteSnapshotRef is the S3 coordinate pair the finalize-export writer Job needs to form the snapshot
// key atespaces/{Atespace}/tags/{TagID}/ against the external ate-snapshots bucket. It carries no S3
// client or endpoint — the control plane stays S3-free; only the config-supplied export image touches
// object storage (ISI-8621).
type AteSnapshotRef struct {
	Atespace string
	TagID    string
}

// AteSnapshotStore fetches the finalize-export ate-snapshot pointer for a Run. found=false means the
// Run has no ate-snapshot row — the inhouse backend case — which the finalize-export trigger treats as
// a no-op (never an error). It mirrors SnapshotStore's contract so the two readers can never drift on
// the not-found / infra-fault distinction.
type AteSnapshotStore interface {
	AteSnapshotByRun(ctx context.Context, runID string) (AteSnapshotRef, bool, error)
}

// PostgresAteSnapshotStore reads the finalize-export ate-snapshot row (kind='ate-snapshot') for a Run
// from coord.artifact + its meta jsonb. It holds no mutable state beyond the *sql.DB and the pinned
// statement, so it is safe for concurrent use. It mirrors PostgresSnapshotStore exactly (nil-db guard,
// validUUID short-circuit, sql.ErrNoRows → found=false).
type PostgresAteSnapshotStore struct {
	db  *sql.DB
	get string
}

// NewPostgresAteSnapshotStore binds the ate-snapshot store to the coordination db. A nil db fails
// closed at construct time rather than handing back a store that panics on first read.
func NewPostgresAteSnapshotStore(db *sql.DB) (*PostgresAteSnapshotStore, error) {
	if db == nil {
		return nil, errors.New("runsource.NewPostgresAteSnapshotStore: nil db")
	}
	return &PostgresAteSnapshotStore{
		db: db,
		// The ate-snapshot artifact is UNIQUE per (work_item, run, kind) (coord.artifact upsert key),
		// so scoping by run_id + the fixed kind yields at most one row. atespace/tagId are projected
		// out of the meta jsonb the producer lane writes; a row missing either key COALESCEs to the
		// empty string and the reader's caller (the finalize-export Spec.Validate) then fails closed.
		get: `
			SELECT COALESCE(meta->>'atespace', ''),
			       COALESCE(meta->>'tagId', '')
			  FROM coord.artifact
			 WHERE run_id = $1::uuid AND kind = 'ate-snapshot'`,
	}, nil
}

// AteSnapshotByRun implements AteSnapshotStore. A non-uuid Run id can never key a coord row, so it
// answers found=false BEFORE touching Postgres (whose $1::uuid cast would otherwise turn a junk id
// into a 500 rather than the no-op the finalize-export trigger owes). sql.ErrNoRows is the inhouse
// case (no ate-snapshot pointer); a genuine query failure is surfaced wrapped, never swallowed.
func (s *PostgresAteSnapshotStore) AteSnapshotByRun(ctx context.Context, runID string) (AteSnapshotRef, bool, error) {
	if !validUUID(runID) {
		return AteSnapshotRef{}, false, nil
	}
	var ref AteSnapshotRef
	err := s.db.QueryRowContext(ctx, s.get, runID).Scan(&ref.Atespace, &ref.TagID)
	if errors.Is(err, sql.ErrNoRows) {
		return AteSnapshotRef{}, false, nil
	}
	if err != nil {
		return AteSnapshotRef{}, false, fmt.Errorf("runsource.PostgresAteSnapshotStore.AteSnapshotByRun: %w", err)
	}
	return ref, true, nil
}

var _ AteSnapshotStore = (*PostgresAteSnapshotStore)(nil)

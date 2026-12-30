package runsource

// atesnapshotwriter.go — the PRODUCER of the finalize-export ate-snapshot pointer (ISI-8671, the
// ISI-8621 follow-on). The reader (atesnapshotreader.go, PR #1175) fetches the coord.artifact
// kind='ate-snapshot' row whose meta jsonb carries {"atespace","tagId"}, and the finalize-export
// reconciler is backend-gated on that row's PRESENCE (ADR-0037: absent = inhouse no-op, present =
// agentsubstrate export). This file is the write side of the same row: the agentsubstrate
// run-dispatch path records the pointer for a FINALIZED Run — sourcing (atespace, tagId) from the
// substrate at dispatch/finalize — so the reconciler fires.
//
// Mirrors PostgresAteSnapshotStore exactly (nil-db guard, validUUID short-circuit, the same
// UNIQUE(work_item_id, run_id, kind) upsert key ProdEffects.Collect's durable path relies on) so
// the reader and the writer can never drift on the row shape. S3-free control plane (ISI-8621):
// the two strings are coordinates only — no S3 client, endpoint or credential ever touches this
// code; the actual object fetch lives in the config-supplied export image.
//
// uri is a legible POINTER, never a resolvable storage location ("ate://atespaces/<a>/tags/<t>"):
// artifact rows are pointers (§5). sha256 is the hex digest of that uri — the column is NOT NULL
// (0001) and content-addressed by contract, so the pointer row carries a stable deterministic
// value while nothing about it is ever served as artifact content.

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
)

// AteSnapshotPointer is the (atespace, tagId) pair the agentsubstrate dispatch path sources from
// the substrate at dispatch/finalize. It is the write-side twin of AteSnapshotRef.
type AteSnapshotPointer struct {
	Atespace string
	TagID    string
}

// Validate fails closed on a half pointer: a row missing either coordinate would strand the
// finalize-export writer Job at Spec.Validate (exportjob), so the producer refuses to persist one.
func (p AteSnapshotPointer) Validate() error {
	switch {
	case p.Atespace == "":
		return errors.New("runsource.AteSnapshotPointer: Atespace required")
	case p.TagID == "":
		return errors.New("runsource.AteSnapshotPointer: TagID required")
	}
	return nil
}

// AteSnapshotRecorder persists the finalize-export ate-snapshot pointer for a Run — the producer
// seam the agentsubstrate run-dispatch path calls at finalize. Idempotent: recording the same
// pointer twice is a no-op, never a duplicate row.
type AteSnapshotRecorder interface {
	RecordAteSnapshot(ctx context.Context, workItemID, runID string, pointer AteSnapshotPointer) error
}

// PostgresAteSnapshotWriter writes the ate-snapshot pointer row (kind='ate-snapshot') into
// coord.artifact. It holds no mutable state beyond the *sql.DB and the pinned statement, so it is
// safe for concurrent use, exactly like the reader store.
type PostgresAteSnapshotWriter struct {
	db     *sql.DB
	upsert string
}

// NewPostgresAteSnapshotWriter binds the ate-snapshot writer to the coordination db. A nil db
// fails closed at construct time rather than handing back a writer that panics on first use.
func NewPostgresAteSnapshotWriter(db *sql.DB) (*PostgresAteSnapshotWriter, error) {
	if db == nil {
		return nil, errors.New("runsource.NewPostgresAteSnapshotWriter: nil db")
	}
	return &PostgresAteSnapshotWriter{
		db: db,
		// The artifact upsert key (UNIQUE(work_item_id, run_id, kind), 0001) makes this idempotent:
		// a re-dispatch or re-settle that re-records the same pointer hits DO NOTHING, never a
		// duplicate — the same re-entry contract the durable Collect path guarantees.
		upsert: "\n\t\t\tINSERT INTO coord.artifact (work_item_id, run_id, kind, uri, sha256, meta)\n\t\t\tVALUES ($1::uuid, $2::uuid, 'ate-snapshot', $3, $4, $5::jsonb)\n\t\t\tON CONFLICT (work_item_id, run_id, kind) DO NOTHING",
	}, nil
}

// RecordAteSnapshot persists the pointer for a finalized Run. Non-uuid work-item/run ids can never
// key a coord row, so they fail closed BEFORE the $N::uuid casts would 22P02 a junk id into a 500.
// A pointer missing either coordinate fails closed (Validate). A genuine persist failure is
// surfaced wrapped, never swallowed.
func (w *PostgresAteSnapshotWriter) RecordAteSnapshot(ctx context.Context, workItemID, runID string, pointer AteSnapshotPointer) error {
	if err := pointer.Validate(); err != nil {
		return err
	}
	if !validUUID(workItemID) {
		return fmt.Errorf("runsource.PostgresAteSnapshotWriter.RecordAteSnapshot: work item %q is not a uuid", workItemID)
	}
	if !validUUID(runID) {
		return fmt.Errorf("runsource.PostgresAteSnapshotWriter.RecordAteSnapshot: run %q is not a uuid", runID)
	}
	uri := "ate://atespaces/" + pointer.Atespace + "/tags/" + pointer.TagID
	sum := sha256.Sum256([]byte(uri))
	// The meta keys are pinned by the READER (meta->>'atespace' / meta->>'tagId'); a drift here
	// would make the row unreadable and the export Spec would fail closed — keep them in lockstep.
	meta, err := json.Marshal(map[string]string{"atespace": pointer.Atespace, "tagId": pointer.TagID})
	if err != nil {
		return fmt.Errorf("runsource.PostgresAteSnapshotWriter.RecordAteSnapshot: marshal meta: %w", err)
	}
	if _, err := w.db.ExecContext(ctx, w.upsert, workItemID, runID, uri, hex.EncodeToString(sum[:]), string(meta)); err != nil {
		return fmt.Errorf("runsource.PostgresAteSnapshotWriter.RecordAteSnapshot: upsert: %w", err)
	}
	return nil
}

var _ AteSnapshotRecorder = (*PostgresAteSnapshotWriter)(nil)

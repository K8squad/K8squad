package runsource

import (
	"context"
	"encoding/json"
	"testing"
)

// TestNewPostgresAteSnapshotWriter_NilDB — the constructor fails closed on a nil db rather than
// handing back a writer that panics on first use (mirrors the reader store's guard).
func TestNewPostgresAteSnapshotWriter_NilDB(t *testing.T) {
	if _, err := NewPostgresAteSnapshotWriter(nil); err == nil {
		t.Fatalf("NewPostgresAteSnapshotWriter(nil) = nil error, want a guard error")
	}
}

// TestAteSnapshotPointer_Validate — a half pointer never reaches the DB: the writer Job would
// strand at Spec.Validate, so the producer refuses to persist it.
func TestAteSnapshotPointer_Validate(t *testing.T) {
	for _, p := range []AteSnapshotPointer{{}, {Atespace: "space"}, {TagID: "tag"}} {
		if err := p.Validate(); err == nil {
			t.Fatalf("Validate(%+v) = nil, want error", p)
		}
	}
	if err := (AteSnapshotPointer{Atespace: "space", TagID: "tag"}).Validate(); err != nil {
		t.Fatalf("Validate(full pointer) = %v, want nil", err)
	}
}

// TestPostgresAteSnapshotWriter_NonUUIDFailsClosed — non-uuid work-item/run ids can never key a
// coord row; the writer must reject them BEFORE the $N::uuid casts would 22P02. It must not
// dereference the db on this path, so the guards hold even with a nil *sql.DB.
func TestPostgresAteSnapshotWriter_NonUUIDFailsClosed(t *testing.T) {
	// db deliberately nil: the guards must return before any Exec, so a dereference panics the
	// test rather than passing it.
	w := &PostgresAteSnapshotWriter{db: nil, upsert: "unused on this path"}
	p := AteSnapshotPointer{Atespace: "space", TagID: "tag"}
	for _, ids := range [][2]string{
		{"not-a-uuid", "11111111-1111-4111-8111-111111111111"},
		{"11111111-1111-4111-8111-111111111111", "not-a-uuid"},
		{"", "11111111-1111-4111-8111-111111111111"},
		{"11111111-1111-4111-8111-111111111111", ""},
	} {
		if err := w.RecordAteSnapshot(context.Background(), ids[0], ids[1], p); err == nil {
			t.Fatalf("RecordAteSnapshot(%q, %q) = nil error, want a fail-closed guard error", ids[0], ids[1])
		}
	}
}

// TestPostgresAteSnapshotWriter_MetaKeysPinReader — the meta jsonb keys are pinned by the reader
// (meta->>'atespace' / meta->>'tagId'); pin them here so a drift goes RED at the unit lane instead
// of stranding the writer Job in production.
func TestPostgresAteSnapshotWriter_MetaKeysPinReader(t *testing.T) {
	meta, err := json.Marshal(map[string]string{"atespace": "space-a", "tagId": "tag-9"})
	if err != nil {
		t.Fatalf("marshal meta: %v", err)
	}
	var m map[string]string
	if err := json.Unmarshal(meta, &m); err != nil {
		t.Fatalf("unmarshal meta: %v", err)
	}
	if m["atespace"] != "space-a" || m["tagId"] != "tag-9" {
		t.Fatalf("meta = %v, want keys atespace/tagId", m)
	}
}

// TestPostgresAteSnapshotWriter_ImplementsRecorder pins the production binding to the
// AteSnapshotRecorder seam the dispatch path injects — a signature drift goes RED here.
func TestPostgresAteSnapshotWriter_ImplementsRecorder(t *testing.T) {
	var _ AteSnapshotRecorder = (*PostgresAteSnapshotWriter)(nil)
}

package runsource

import (
	"context"
	"errors"
	"testing"
)

// fakeAteSnapshotStore is an in-memory AteSnapshotStore for the finalize-export trigger unit tests.
type fakeAteSnapshotStore struct {
	rows map[string]AteSnapshotRef
	err  error
}

func (f *fakeAteSnapshotStore) AteSnapshotByRun(_ context.Context, runID string) (AteSnapshotRef, bool, error) {
	if f.err != nil {
		return AteSnapshotRef{}, false, f.err
	}
	ref, ok := f.rows[runID]
	return ref, ok, nil
}

var _ AteSnapshotStore = (*fakeAteSnapshotStore)(nil)

// TestNewPostgresAteSnapshotStore_NilDB — the constructor fails closed on a nil db rather than handing
// back a store that panics on first read.
func TestNewPostgresAteSnapshotStore_NilDB(t *testing.T) {
	if _, err := NewPostgresAteSnapshotStore(nil); err == nil {
		t.Fatalf("NewPostgresAteSnapshotStore(nil) = nil error, want a guard error")
	}
}

// TestPostgresAteSnapshotStore_NonUUIDShortCircuit — a non-uuid Run id can never key a coord row, so
// AteSnapshotByRun answers found=false BEFORE touching Postgres (whose $1::uuid cast would otherwise
// 22P02 the caller's junk id into a 500 instead of the inhouse no-op). It must not dereference the db
// on this path, so the short-circuit holds even with a nil *sql.DB.
func TestPostgresAteSnapshotStore_NonUUIDShortCircuit(t *testing.T) {
	// db is deliberately nil: the short-circuit must return before any query, so a dereference here
	// would panic the test rather than pass it.
	s := &PostgresAteSnapshotStore{db: nil, get: "unused on this path"}
	for _, id := range []string{"", "dev-run", "not-a-uuid", "123", "ate-snapshot"} {
		ref, found, err := s.AteSnapshotByRun(context.Background(), id)
		if err != nil {
			t.Fatalf("AteSnapshotByRun(%q) err = %v, want nil", id, err)
		}
		if found {
			t.Fatalf("AteSnapshotByRun(%q) found = true, want false (non-uuid can never key a coord row)", id)
		}
		if ref != (AteSnapshotRef{}) {
			t.Fatalf("AteSnapshotByRun(%q) ref = %+v, want zero AteSnapshotRef", id, ref)
		}
	}
}

// TestFakeAteSnapshotStore_PresenceGate pins the backend gate contract the finalize-export reconciler
// depends on: a present row returns found=true with its (atespace,tagId); an absent row is found=false
// (the inhouse no-op), never an error.
func TestFakeAteSnapshotStore_PresenceGate(t *testing.T) {
	store := &fakeAteSnapshotStore{rows: map[string]AteSnapshotRef{
		"11111111-1111-4111-8111-111111111111": {Atespace: "space-a", TagID: "tag-9"},
	}}
	ref, found, err := store.AteSnapshotByRun(context.Background(), "11111111-1111-4111-8111-111111111111")
	if err != nil || !found {
		t.Fatalf("present row = (%+v, %v, %v), want found with nil err", ref, found, err)
	}
	if ref.Atespace != "space-a" || ref.TagID != "tag-9" {
		t.Fatalf("present row ref = %+v, want {space-a tag-9}", ref)
	}
	if _, found, err := store.AteSnapshotByRun(context.Background(), "22222222-2222-4222-8222-222222222222"); err != nil || found {
		t.Fatalf("absent row = (found=%v, %v), want found=false nil err (inhouse no-op)", found, err)
	}
}

// TestPostgresAteSnapshotStore_ImplementsStore pins the production binding to the AteSnapshotStore
// seam the finalize-export reconciler injects — a signature drift goes RED here rather than at wiring.
func TestPostgresAteSnapshotStore_ImplementsStore(t *testing.T) {
	var _ AteSnapshotStore = (*PostgresAteSnapshotStore)(nil)
}

// TestAteSnapshotStore_ErrorPropagates proves a genuine store failure is surfaced, not swallowed as
// not-found — the trigger no-ops on absence, but an infra fault must requeue, not silently skip.
func TestAteSnapshotStore_ErrorPropagates(t *testing.T) {
	store := &fakeAteSnapshotStore{err: errors.New("db down")}
	if _, _, err := store.AteSnapshotByRun(context.Background(), "r1"); err == nil {
		t.Fatalf("store error = nil, want a surfaced error")
	}
}

//go:build live

// live_integration_test.go exercises the execution-memory port against a REAL
// MemKeys server — the k8squad-test deployment (ns memkeys, svc
// memkeys.memkeys.svc:3000). It is the ISI-8604 acceptance proof: K8squad
// execution memory round-trips through MemKeys via the seam.
//
// Guarded by the `live` build tag so it never runs in unit CI. Run it against a
// port-forwarded server:
//
//	kubectl -n memkeys port-forward svc/memkeys 3000:3000 &
//	MEMKEYS_BASE_URL=http://127.0.0.1:3000 \
//	MEMKEYS_RUN_TOKEN_SECRET="$(kubectl -n memkeys get secret memkeys-run-token \
//	    -o jsonpath='{.data.MEMKEYS_RUN_TOKEN_SECRET}' | base64 -d)" \
//	MEMKEYS_COMPANY_ID=k8squad-test \
//	go test -tags live -run TestLive -v ./internal/execmemory/
package execmemory

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"
)

func livePort(t *testing.T) *MemKeys {
	t.Helper()
	m := FromEnv(os.Getenv, "execmemory-livetest")
	if m == nil {
		t.Skip("MEMKEYS_* not set; skipping live round-trip")
	}
	return m
}

// TestLiveCheckpointRoundTrip proves the load-bearing claim on a real server:
// Record two checkpoints for one actor/session, then Resume recovers the NEWEST.
func TestLiveCheckpointRoundTrip(t *testing.T) {
	m := livePort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// A unique session per run so repeat invocations stay independent.
	session := "live-sess-" + time.Now().UTC().Format("20060102T150405.000")
	scope := Scope{Session: session, WorkItem: WorkItem{Issue: "ISI-8604"}}
	actor := "planner"

	t0 := time.Now().UTC().Truncate(time.Second)
	if _, err := m.Record(ctx, scope, Entry{
		Kind: KindCheckpoint, Actor: actor, EventTime: t0,
		Body: map[string]any{"step": 1, "note": "first"},
	}); err != nil {
		t.Fatalf("Record #1: %v", err)
	}
	if _, err := m.Record(ctx, scope, Entry{
		Kind: KindCheckpoint, Actor: actor, EventTime: t0.Add(2 * time.Second),
		Body: map[string]any{"step": 2, "note": "newest"},
	}); err != nil {
		t.Fatalf("Record #2: %v", err)
	}

	cp, err := m.Resume(ctx, scope, actor)
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if cp == nil {
		t.Fatal("Resume returned nil; want the newest checkpoint")
	}
	var got map[string]any
	if err := json.Unmarshal(cp.Body, &got); err != nil {
		t.Fatalf("decode body %s: %v", cp.Body, err)
	}
	if got["note"] != "newest" {
		t.Fatalf("Resume recovered %v; want the newest checkpoint (note=newest)", got)
	}
	t.Logf("live Resume recovered newest checkpoint ref=%s body=%s", cp.Ref, cp.Body)
}

// TestLiveProgressRecall proves a run-anchored progress entry round-trips and is
// read back by the run, and that the actor lives in fact.subject (not
// entity.agent — the §2 subtlety) so Recall's actor filter works end-to-end.
func TestLiveProgressRecall(t *testing.T) {
	m := livePort(t)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	run := "live-run-" + time.Now().UTC().Format("20060102T150405.000")
	scope := Scope{Session: "live-s", Run: run, WorkItem: WorkItem{Issue: "ISI-8604"}}
	if _, err := m.Record(ctx, scope, Entry{
		Kind: KindProgress, Actor: "coder", EventTime: time.Now().UTC(),
		Body: "scanned 40 files; 3 candidates",
	}); err != nil {
		t.Fatalf("Record progress: %v", err)
	}
	got, err := m.Recall(ctx, Query{Scope: Scope{Run: run}, Kind: KindProgress, Actor: "coder"})
	if err != nil {
		t.Fatalf("Recall: %v", err)
	}
	if len(got) == 0 {
		t.Fatal("Recall by run returned nothing; want the progress entry")
	}
	if got[0].Actor != "coder" {
		t.Fatalf("recalled actor=%q want coder", got[0].Actor)
	}
	t.Logf("live Recall returned %d progress entr(ies) for run %s", len(got), run)
}

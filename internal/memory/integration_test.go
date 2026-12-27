//go:build integration

// Real-pgvector integration test for Story 6.1 (AC1/AC3/AC4). It runs against a live Postgres+pgvector
// (schema exists on start via the applied migration) and exercises the round trip: write embeddings,
// run the `<=>` ANN semantic search, assert results come back scoped and ranked, and assert
// soft-retract removes a row from the read path. Analogous to Story 2.7's real-PG arm for coord.
//
//	MEMORY_TEST_DATABASE_URL=postgres://postgres:password@localhost:5432/ksquad?sslmode=disable \
//	  go test -tags integration ./internal/memory/...
//
// Requires a pgvector-enabled image (e.g. pgvector/pgvector:pg16). The test creates the extension via
// the migration; the connecting role must be allowed to CREATE EXTENSION.
package memory

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/K8squad/K8squad/pkg/contextasm"
)

func testStore(t *testing.T) *PgVectorStore {
	t.Helper()
	dsn := os.Getenv("MEMORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MEMORY_TEST_DATABASE_URL to run the pgvector integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := Open(ctx, Config{DatabaseURL: dsn, EmbedderModel: "test"})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(store.Close)
	return store
}

// oneHot builds a unit-ish EmbeddingDim vector with a spike at index i, so cosine distance orders by
// which spike a query aligns with — deterministic nearest-neighbour without a real embedder.
func oneHot(i int) []float32 {
	v := make([]float32, EmbeddingDim)
	v[i%EmbeddingDim] = 1
	v[(i+1)%EmbeddingDim] = 0.1
	return v
}

func TestPgVector_WriteSearchRoundTrip(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squad := uuid.NewString()
	principal := uuid.NewString()

	near, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal, Kind: "fact",
		Content: "the near fact", Embedding: oneHot(3),
	})
	if err != nil {
		t.Fatalf("write near: %v", err)
	}
	if _, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal, Kind: "fact",
		Content: "the far fact", Embedding: oneHot(500),
	}); err != nil {
		t.Fatalf("write far: %v", err)
	}

	hits, err := store.Search(ctx, SearchQuery{SquadID: squad, Embedding: oneHot(3), Limit: 5})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	if len(hits) == 0 {
		t.Fatal("expected at least one hit")
	}
	if hits[0].Content != "the near fact" {
		t.Fatalf("nearest hit = %q, want %q", hits[0].Content, "the near fact")
	}
	if hits[0].ID != near.ID {
		t.Fatalf("nearest id = %s, want %s", hits[0].ID, near.ID)
	}
	// AC3: distance is computed by pgvector and returned ascending.
	for i := 1; i < len(hits); i++ {
		if hits[i].Distance < hits[i-1].Distance {
			t.Fatalf("hits not ordered by distance: %v", hits)
		}
	}
}

// TestPgVector_AcceptsNameShapedPrincipal is the ISI-5557 regression against real PG: the author
// principal may be a sentinel NAME, not a uuid. Intake-created Runs stamp PrincipalID = "ksquad-intake"
// (rundrive.IntakePrincipal), which before 0006 hit a uuid principal_id column → `22P02 invalid input
// syntax for type uuid: "ksquad-intake"` on every diary_append/memory_write. After the retype to text
// the write must succeed and read back the stored principal verbatim.
func TestPgVector_AcceptsNameShapedPrincipal(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squad := uuid.NewString()
	const intakePrincipal = "ksquad-intake" // == rundrive.IntakePrincipal (a name, not a uuid)

	rec, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: intakePrincipal, Kind: KindDiary,
		Content: "intake diary entry", Embedding: oneHot(42),
	})
	if err != nil {
		t.Fatalf("write with name-shaped principal must succeed after 0006 (ISI-5557), got: %v", err)
	}

	hits, err := store.Search(ctx, SearchQuery{SquadID: squad, Embedding: oneHot(42), Limit: 5})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	var found bool
	for _, h := range hits {
		if h.ID == rec.ID {
			found = true
			if h.PrincipalID != intakePrincipal {
				t.Fatalf("principal_id round-trip = %q, want %q", h.PrincipalID, intakePrincipal)
			}
		}
	}
	if !found {
		t.Fatalf("name-principal record %s did not surface on read", rec.ID)
	}
}

func TestPgVector_ScopedBySquad(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squadA, squadB := uuid.NewString(), uuid.NewString()
	principal := uuid.NewString()

	if _, err := store.Write(ctx, WriteRequest{
		SquadID: squadA, PrincipalID: principal, Kind: "fact",
		Content: "squad A secret", Embedding: oneHot(7),
	}); err != nil {
		t.Fatalf("write A: %v", err)
	}
	// Searching squad B must never see squad A's record (AC3 scope by squad_id).
	hits, err := store.Search(ctx, SearchQuery{SquadID: squadB, Embedding: oneHot(7), Limit: 10})
	if err != nil {
		t.Fatalf("search B: %v", err)
	}
	for _, h := range hits {
		if h.Content == "squad A secret" {
			t.Fatalf("cross-squad leak: squad B search returned squad A record")
		}
	}
}

func TestPgVector_SoftRetractHidesFromSearch(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squad := uuid.NewString()
	principal := uuid.NewString()

	rec, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal, Kind: "fact",
		Content: "retractable fact", Embedding: oneHot(11),
	})
	if err != nil {
		t.Fatalf("write: %v", err)
	}

	ok, err := store.Invalidate(ctx, rec.ID)
	if err != nil {
		t.Fatalf("invalidate: %v", err)
	}
	if !ok {
		t.Fatal("expected invalidate to retract a live record")
	}

	// AC4: soft-retracted rows must not resurface on the read path.
	hits, err := store.Search(ctx, SearchQuery{SquadID: squad, Embedding: oneHot(11), Limit: 10})
	if err != nil {
		t.Fatalf("search after retract: %v", err)
	}
	for _, h := range hits {
		if h.ID == rec.ID {
			t.Fatalf("soft-retracted record %s resurfaced in search", rec.ID)
		}
	}

	// Re-invalidating an already-retracted record is a no-op (idempotent, non-destructive).
	if ok, _ := store.Invalidate(ctx, rec.ID); ok {
		t.Fatal("second invalidate should report no live record retracted")
	}
}

func TestPgVector_RejectsDimMismatch(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	_, err := store.Write(ctx, WriteRequest{
		SquadID: uuid.NewString(), PrincipalID: uuid.NewString(), Kind: "fact",
		Content: "bad dim", Embedding: []float32{1, 2, 3},
	})
	if err == nil {
		t.Fatal("expected dimension-mismatch error, got nil")
	}
}

// TestPgVector_SupersedeHandoffMirrors is the Story 6.6 republish discipline against real PG: a
// REPUBLISHED handoff (new audit row ⇒ new mirror write) soft-retracts every EARLIER live
// handoff-mirror of the same (squad, work item, run) except the just-written one, so scoped recall
// surfaces exactly the newest publication — and the superseded mirrors stay in the table (audit),
// never DELETEd.
func TestPgVector_SupersedeHandoffMirrors(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squad, principal := uuid.NewString(), uuid.NewString()
	wi, run := uuid.NewString(), uuid.NewString()
	writeMirror := func(content string, embedding []float32) Record {
		t.Helper()
		runID := deriveUUIDForTest("run", run)
		rec, err := store.Write(ctx, WriteRequest{
			SquadID: squad, PrincipalID: principal, RunID: &runID,
			Kind: KindHandoffMirror, Content: content, Embedding: embedding,
			Provenance: NewHandoffProvenance("coord+audit://1", "sha", wi, run, 1, nil, "agent-a", nil, time.Now()),
		})
		if err != nil {
			t.Fatalf("write mirror: %v", err)
		}
		return rec
	}

	old1 := writeMirror(`{"did":["first"]}`, oneHot(21))
	old2 := writeMirror(`{"did":["second"]}`, oneHot(22))
	// A DIFFERENT run's mirror on the same work item — must NEVER be retracted by this pair's supersede.
	otherRec, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal,
		Kind: KindHandoffMirror, Content: `{"did":["different run"]}`, Embedding: oneHot(24),
		Provenance: NewHandoffProvenance("coord+audit://2", "sha2", wi, uuid.NewString(), 2, nil, "agent-a", nil, time.Now()),
	})
	if err != nil {
		t.Fatalf("write other-run mirror: %v", err)
	}

	newest := writeMirror(`{"did":["republished"]}`, oneHot(25))
	n, err := store.SupersedeHandoffMirrors(ctx, squad, wi, run, newest.ID)
	if err != nil {
		t.Fatalf("SupersedeHandoffMirrors: %v", err)
	}
	if n != 2 {
		t.Fatalf("superseded %d, want 2 (old1 + old2 of the same pair)", n)
	}

	// Scoped recall over the pair's squad surfaces ONLY the newest publication.
	hits, err := store.Search(ctx, SearchQuery{
		SquadID: squad, Kind: strPtr(KindHandoffMirror), Embedding: oneHot(21), Limit: 10,
	})
	if err != nil {
		t.Fatalf("search: %v", err)
	}
	live := map[string]bool{}
	for _, h := range hits {
		live[h.ID] = true
	}
	if live[old1.ID] || live[old2.ID] {
		t.Fatal("stale mirrors of the republished pair still live in search")
	}
	if !live[newest.ID] {
		t.Fatal("newest mirror missing from search")
	}
	if !live[otherRec.ID] {
		t.Fatal("a DIFFERENT run's mirror must never be retracted by this pair's supersede")
	}

	// Idempotent: re-running with the same keepID retracts nothing more.
	if n, _ := store.SupersedeHandoffMirrors(ctx, squad, wi, run, newest.ID); n != 0 {
		t.Fatalf("re-supersede retracted %d, want 0 (idempotent)", n)
	}
}

// TestPgVector_ReadChronological is the ISI-4077 diary read path against real PG: an agent's diary rows
// come back newest-first (created_at DESC), scoped to the caller squad + that agent + kind=diary, bounded
// by the limit, and soft-retracted rows never surface. Cross-squad, cross-agent, and non-diary rows are
// invisible to the read — the same scope/retraction discipline as Search, on the chronological ordering.
func TestPgVector_ReadChronological(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	squad, principal := uuid.NewString(), uuid.NewString()
	// ISI-5210: agent_id is a text NAME, not a uuid (0005). Use real agent names — the value the token
	// carries (run.Spec.Agents[0].Name) and the model passes to diary_read — so this arm proves a
	// name-based diary round-trips (the old uuid column/cast raised 22P02 on exactly these).
	agent := "john"
	otherAgent := "mary"

	// Write three diary rows for `agent` with strictly increasing created_at (explicit sleeps so the
	// server-stamped now() ordering is unambiguous), plus decoys the read must exclude.
	writeDiary := func(who, content string, emb []float32) Record {
		t.Helper()
		a := who
		rec, err := store.Write(ctx, WriteRequest{
			SquadID: squad, PrincipalID: principal, AgentID: &a,
			Kind: KindDiary, Content: content, Embedding: emb,
		})
		if err != nil {
			t.Fatalf("write diary: %v", err)
		}
		return rec
	}

	writeDiary(agent, "entry one", oneHot(30))
	time.Sleep(5 * time.Millisecond)
	writeDiary(agent, "entry two", oneHot(31))
	time.Sleep(5 * time.Millisecond)
	newest := writeDiary(agent, "entry three", oneHot(32))

	// Decoys: another agent's diary, and a non-diary row for the same agent.
	writeDiary(otherAgent, "other agent diary", oneHot(33))
	if _, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal, AgentID: &agent,
		Kind: KindNote, Content: "a note, not a diary entry", Embedding: oneHot(34),
	}); err != nil {
		t.Fatalf("write note decoy: %v", err)
	}

	hits, err := store.ReadChronological(ctx, squad, agent, KindDiary, 10)
	if err != nil {
		t.Fatalf("ReadChronological: %v", err)
	}
	if len(hits) != 3 {
		t.Fatalf("want 3 diary rows for the agent, got %d", len(hits))
	}
	// Newest first.
	if hits[0].Content != "entry three" || hits[2].Content != "entry one" {
		t.Fatalf("chronological order wrong: got %q..%q, want newest 'entry three' first", hits[0].Content, hits[2].Content)
	}
	for _, h := range hits {
		if h.Kind != KindDiary {
			t.Fatalf("non-diary row leaked: kind=%q", h.Kind)
		}
		if h.AgentID == nil || *h.AgentID != agent {
			t.Fatalf("cross-agent row leaked: agent=%v", h.AgentID)
		}
	}

	// The limit bounds the read (newest N).
	limited, err := store.ReadChronological(ctx, squad, agent, KindDiary, 2)
	if err != nil {
		t.Fatalf("ReadChronological limited: %v", err)
	}
	if len(limited) != 2 || limited[0].Content != "entry three" {
		t.Fatalf("limit=2 should return the 2 newest, got %d starting %q", len(limited), func() string {
			if len(limited) > 0 {
				return limited[0].Content
			}
			return ""
		}())
	}

	// Soft-retract removes a diary row from the chronological read (AC4 discipline on this path too).
	if ok, err := store.Invalidate(ctx, newest.ID); err != nil || !ok {
		t.Fatalf("invalidate newest: ok=%v err=%v", ok, err)
	}
	afterRetract, err := store.ReadChronological(ctx, squad, agent, KindDiary, 10)
	if err != nil {
		t.Fatalf("ReadChronological after retract: %v", err)
	}
	for _, h := range afterRetract {
		if h.ID == newest.ID {
			t.Fatalf("soft-retracted diary row %s resurfaced", newest.ID)
		}
	}
	if len(afterRetract) != 2 {
		t.Fatalf("want 2 live diary rows after retract, got %d", len(afterRetract))
	}

	// Cross-squad isolation: another squad sees none of this agent's diary.
	if cross, err := store.ReadChronological(ctx, uuid.NewString(), agent, KindDiary, 10); err != nil {
		t.Fatalf("cross-squad read: %v", err)
	} else if len(cross) != 0 {
		t.Fatalf("cross-squad diary leak: got %d rows", len(cross))
	}
}

// deriveUUIDForTest mirrors the bridges' deterministic text→uuid derivation so integration rows look
// exactly like the handoffmirror package's writes.
func deriveUUIDForTest(prefix, text string) string {
	return uuid.NewSHA1(uuid.MustParse("6b1e5b1e-2c9a-5e7d-9f3a-10b2c3d4e5f6"), []byte(prefix+":"+text)).String()
}

func strPtr(s string) *string { return &s }

// TestPgVector_SquadIDScopeUnderSimpleProtocol is the ISI-5114 regression (Defect A of ISI-4540). It
// STRUCTURALLY executes every squad_id-scoped read arm against real pgvector under the SIMPLE query
// protocol — the exec mode the production pool resolves to behind a transaction-pooling proxy, where
// pgx interpolates a Go string argument as a `$n::text` literal instead of leaning on the server-side
// parameter-type inference the default cache_statement mode enjoys. Under that protocol an uncast
// `WHERE squad_id = $1` predicate resolves to `text = uuid` and dies with SQLSTATE 42883 ("operator
// does not exist: text = uuid") on 100% of runs, before a single row is scanned — exactly the failure
// that zeroed out the dispatch pipeline. squad_id / principal_id / run_id are uuid columns; project_id
// (0004) and agent_id (0005, ISI-5210) are text, so the fix is a `::uuid` cast on every squad_id predicate
// and a `::text` cast on the diary agent_id predicate — this arm reads with a NAME-based agent so a
// regression back to `agent_id = $2::uuid` raises 22P02 under the simple protocol and fails the build.
//
// This is deliberately NOT a sqlmock regex assertion: a regex matcher passes a uuid/text mismatch
// silently (the 42883 / 42P18 lesson). Only a real engine in the reproducing protocol catches a
// regressed cast — so if any squad_id predicate loses its `::uuid`, this test fails the build.
func TestPgVector_SquadIDScopeUnderSimpleProtocol(t *testing.T) {
	dsn := os.Getenv("MEMORY_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set MEMORY_TEST_DATABASE_URL to run the pgvector integration test")
	}
	ctx := context.Background()

	// Apply migrations / assert readiness once via the normal store (default exec mode).
	_ = testStore(t)

	// A second pool pinned to the simple protocol — this is the mode that reproduces the 42883 that the
	// default extended-protocol pool masks via server-side parameter type inference.
	cfg, err := pgxpool.ParseConfig(dsn)
	if err != nil {
		t.Fatalf("parse dsn: %v", err)
	}
	cfg.ConnConfig.DefaultQueryExecMode = pgx.QueryExecModeSimpleProtocol
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatalf("pool (simple protocol): %v", err)
	}
	t.Cleanup(pool.Close)
	store := &PgVectorStore{pool: pool, dim: EmbeddingDim}

	squad, principal := uuid.NewString(), uuid.NewString()
	agent := "john" // ISI-5210: a name-based agent — the value the token carries; agent_id is text (0005)

	// Write itself uses squad_id in INSERT assignment context (text→uuid assignment cast is legal), so it
	// is not the defect — but we need a row to read back, and this proves the write path too.
	rec, err := store.Write(ctx, WriteRequest{
		SquadID: squad, PrincipalID: principal, AgentID: &agent,
		Kind: KindDiary, Content: "simple-protocol scope row", Embedding: oneHot(41),
	})
	if err != nil {
		t.Fatalf("write under simple protocol: %v", err)
	}

	// Search (store.go L180) — the proven ISI-4540 blocker. Uncast squad_id ⇒ 42883 here.
	if _, err := store.Search(ctx, SearchQuery{SquadID: squad, Embedding: oneHot(41), Limit: 5}); err != nil {
		t.Fatalf("Search under simple protocol (squad_id ::uuid cast regressed?): %v", err)
	}
	// SearchByIDs (store.go L238) — the sibling pinned-read arm.
	if _, err := store.SearchByIDs(ctx, SearchQuery{SquadID: squad}, []string{rec.ID}); err != nil {
		t.Fatalf("SearchByIDs under simple protocol (squad_id ::uuid cast regressed?): %v", err)
	}
	// ReadChronological (store.go L297) — the diary arm ISI-5110/5109 already cast; guarded here so it
	// can never regress silently.
	if _, err := store.ReadChronological(ctx, squad, agent, KindDiary, 10); err != nil {
		t.Fatalf("ReadChronological under simple protocol (squad_id ::uuid cast regressed?): %v", err)
	}
	// SupersedeHandoffMirrors (store.go L352) — the sibling writer-side arm (UPDATE ... WHERE squad_id).
	if _, err := store.SupersedeHandoffMirrors(ctx, squad, uuid.NewString(), uuid.NewString(), uuid.NewString()); err != nil {
		t.Fatalf("SupersedeHandoffMirrors under simple protocol (squad_id ::uuid cast regressed?): %v", err)
	}
}

// TestPgVector_SupersedeGoldenPathRules is the WS-B2 projection supersession against real PG (ISI-8438):
// it drives the full operator projection shape — write the ENABLED rules (each an idempotent
// GoldenPathRecordID write), then SupersedeGoldenPathRules the (squad, project) scope to the keep-set —
// across the three mutations the acceptance pins:
//
//	EDIT    → the rule's text changes, its id advances, the old revision is retired, the new is live.
//	DISABLE → the rule is not written, so its id leaves the keep-set and its live row is retired
//	          (the CR still carries it — retained-but-retired from the trusted tier).
//	REMOVE  → an empty keep-set retires the project's whole live ruleset.
//
// Throughout, a DIFFERENT project's rules in the same squad are never touched, superseded rows stay in
// the table (soft-retract, never DELETE), and a re-sweep with an unchanged keep-set retires nothing.
func TestPgVector_SupersedeGoldenPathRules(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	svc := NewWriteService(store, NewHashingEmbedder())
	squad := uuid.NewString()        // consuming team UID
	project := uuid.NewString()      // Project UID
	otherProject := uuid.NewString() // a different project in the SAME squad — never touched

	write := func(proj, ruleID, text string, enabled bool) Record {
		t.Helper()
		rec, err := svc.WriteGoldenPath(ctx, GoldenPathScope{TeamID: squad, ProjectID: proj, Principal: "alice@corp"}, ruleID, text, enabled)
		if err != nil {
			t.Fatalf("WriteGoldenPath %s/%s: %v", proj, ruleID, err)
		}
		return rec
	}
	// supersede runs the operator's keep-set retract for `project`.
	supersede := func(keep ...string) int64 {
		t.Helper()
		n, err := store.SupersedeGoldenPathRules(ctx, squad, project, keep)
		if err != nil {
			t.Fatalf("SupersedeGoldenPathRules: %v", err)
		}
		return n
	}
	liveIDs := func() map[string]bool {
		t.Helper()
		q, err := NewHashingEmbedder().Embed(ctx, "golden path query")
		if err != nil {
			t.Fatalf("embed query: %v", err)
		}
		hits, err := store.Search(ctx, SearchQuery{SquadID: squad, Kind: strPtr(KindGoldenPath), Embedding: q, Limit: 100})
		if err != nil {
			t.Fatalf("search: %v", err)
		}
		live := map[string]bool{}
		for _, h := range hits {
			live[h.ID] = true
		}
		return live
	}

	// A sentinel rule on a DIFFERENT project — must survive every supersede of `project`.
	other := write(otherProject, "o1", "other project rule", true)

	// Initial human save: two enabled rules.
	r1 := write(project, "r1", "deploy via Harbor", true)
	r2 := write(project, "r2", "no secrets in logs", true)
	if n := supersede(r1.ID, r2.ID); n != 0 {
		t.Fatalf("initial supersede retired %d, want 0 (first projection)", n)
	}
	live := liveIDs()
	if !live[r1.ID] || !live[r2.ID] || !live[other.ID] {
		t.Fatalf("after initial save, live=%v; want r1,r2,other all live", live)
	}

	// EDIT r1's text → a new id; the old revision must retire.
	r1b := write(project, "r1", "deploy ONLY via Harbor by digest", true)
	if r1b.ID == r1.ID {
		t.Fatal("editing rule text must advance the record id")
	}
	if n := supersede(r1b.ID, r2.ID); n != 1 {
		t.Fatalf("edit supersede retired %d, want 1 (old r1)", n)
	}
	live = liveIDs()
	if live[r1.ID] {
		t.Fatal("edited rule's OLD revision still live")
	}
	if !live[r1b.ID] || !live[r2.ID] {
		t.Fatal("edited rule's new revision or r2 missing after edit")
	}

	// DISABLE r2: it is not written, so the keep-set is just r1b — r2's live row retires.
	if n := supersede(r1b.ID); n != 1 {
		t.Fatalf("disable supersede retired %d, want 1 (r2)", n)
	}
	live = liveIDs()
	if live[r2.ID] {
		t.Fatal("disabled rule still live in the trusted scope")
	}
	if !live[r1b.ID] {
		t.Fatal("still-enabled r1 missing after disabling r2")
	}

	// REMOVE everything: empty keep-set clears the project's whole live ruleset.
	if n := supersede(); n != 1 {
		t.Fatalf("clear-all supersede retired %d, want 1 (r1b)", n)
	}
	live = liveIDs()
	if live[r1b.ID] {
		t.Fatal("cleared ruleset still has a live rule")
	}

	// The DIFFERENT project's rule survived every supersede of `project`.
	if !live[other.ID] {
		t.Fatal("a different project's golden-path rule was wrongly retired")
	}

	// Idempotent: re-running the clear-all retires nothing more.
	if n := supersede(); n != 0 {
		t.Fatalf("re-supersede retired %d, want 0 (idempotent)", n)
	}

	// Soft-retract, never DELETE: the retired rows stay in the table for audit.
	var total int
	if err := store.Pool().QueryRow(ctx,
		`SELECT count(*) FROM memory.memory_records WHERE squad_id = $1::uuid AND kind = $2 AND provenance->>'project_id' = $3`,
		squad, KindGoldenPath, project).Scan(&total); err != nil {
		t.Fatalf("count retired rows: %v", err)
	}
	if total != 3 {
		t.Fatalf("golden_path rows for project = %d, want 3 (r1, r1b, r2, all retired but never deleted)", total)
	}
}

// TestPgVector_GoldenPathReadService is the WS-C READ arm against real PG (ISI-8594): it drives the
// operator's projection shape (WriteGoldenPath the enabled rules + SupersedeGoldenPathRules the keep-set)
// and then asserts the concrete GoldenPathReadService resolves exactly the CURRENT trusted ruleset the
// assembler's project-rules tier consumes — the read sibling of TestPgVector_SupersedeGoldenPathRules.
// It pins the resolver's contract clauses:
//
//	MAPPING    → content/rule_id/author/written_at map onto contextasm.GoldenPathRule from provenance.
//	CURRENT    → an EDITED rule's old revision and a DISABLED/REMOVED rule (invalidated_at set) are NOT read.
//	PROJECT-KEY → a different project's rules in the SAME squad never leak; an empty scope reads nothing.
//	TRUST       → an agent-written row of kind golden_path (no projection provenance) is never returned.
func TestPgVector_GoldenPathReadService(t *testing.T) {
	store := testStore(t)
	ctx := context.Background()
	svc := NewWriteService(store, NewHashingEmbedder())
	resolver := NewGoldenPathReadService(store)
	squad := uuid.NewString()
	project := uuid.NewString()
	otherProject := uuid.NewString()

	write := func(proj, ruleID, text string) Record {
		t.Helper()
		rec, err := svc.WriteGoldenPath(ctx, GoldenPathScope{TeamID: squad, ProjectID: proj, Principal: "alice@corp"}, ruleID, text, true)
		if err != nil {
			t.Fatalf("WriteGoldenPath %s/%s: %v", proj, ruleID, err)
		}
		return rec
	}
	supersede := func(keep ...string) {
		t.Helper()
		if _, err := store.SupersedeGoldenPathRules(ctx, squad, project, keep); err != nil {
			t.Fatalf("SupersedeGoldenPathRules: %v", err)
		}
	}
	read := func(proj string) []contextasm.GoldenPathRule {
		t.Helper()
		rules, err := resolver.GoldenPathRules(ctx, squad, proj)
		if err != nil {
			t.Fatalf("GoldenPathRules %s: %v", proj, err)
		}
		return rules
	}
	contents := func(rules []contextasm.GoldenPathRule) map[string]contextasm.GoldenPathRule {
		m := map[string]contextasm.GoldenPathRule{}
		for _, r := range rules {
			m[r.Content] = r
		}
		return m
	}

	// A sentinel rule on a DIFFERENT project in the same squad — never read for `project`.
	write(otherProject, "o1", "other project rule")

	// Initial save: two enabled rules.
	r1 := write(project, "r1", "deploy via Harbor")
	r2 := write(project, "r2", "no secrets in logs")
	supersede(r1.ID, r2.ID)

	got := read(project)
	if len(got) != 2 {
		t.Fatalf("read after initial save = %d rules, want 2", len(got))
	}
	byContent := contents(got)
	harbor, ok := byContent["deploy via Harbor"]
	if !ok {
		t.Fatal("initial rule 'deploy via Harbor' not resolved")
	}
	// MAPPING: provenance -> contextasm.GoldenPathRule.
	if harbor.ID != "r1" {
		t.Fatalf("rule ID = %q, want the rule_id 'r1' (supersession grain), not the record id", harbor.ID)
	}
	if harbor.Author != "alice@corp" {
		t.Fatalf("rule Author = %q, want the server-stamped owner 'alice@corp'", harbor.Author)
	}
	if harbor.WrittenAt == "" {
		t.Fatal("rule WrittenAt empty, want the RFC3339 projection time from provenance")
	}

	// PROJECT-KEY: the other project's rule never appears in `project`'s read.
	if _, leaked := byContent["other project rule"]; leaked {
		t.Fatal("a different project's rule leaked into the project-keyed read")
	}
	// The other project resolves its OWN single rule.
	if o := read(otherProject); len(o) != 1 {
		t.Fatalf("other project read = %d rules, want 1", len(o))
	}

	// CURRENT: EDIT r1 (text -> new id), retire the old revision; the read follows the live set.
	r1b := write(project, "r1", "deploy ONLY via Harbor by digest")
	supersede(r1b.ID, r2.ID)
	got = read(project)
	byContent = contents(got)
	if _, stale := byContent["deploy via Harbor"]; stale {
		t.Fatal("edited rule's OLD revision still read (invalidated_at not honored)")
	}
	if _, fresh := byContent["deploy ONLY via Harbor by digest"]; !fresh {
		t.Fatal("edited rule's NEW revision not read")
	}
	if len(got) != 2 {
		t.Fatalf("read after edit = %d rules, want 2 (r1b, r2)", len(got))
	}

	// CURRENT: DISABLE r2 (keep-set drops it); the read drops it too.
	supersede(r1b.ID)
	got = read(project)
	if len(got) != 1 || got[0].Content != "deploy ONLY via Harbor by digest" {
		t.Fatalf("read after disabling r2 = %v, want only the live r1b", contents(got))
	}

	// CURRENT: REMOVE all (empty keep-set); the read is empty.
	supersede()
	if got = read(project); len(got) != 0 {
		t.Fatalf("read after clear-all = %d rules, want 0", len(got))
	}

	// PROJECT-KEY: an empty project scope resolves NOTHING (never a squad-wide read).
	if empty, err := resolver.GoldenPathRules(ctx, squad, ""); err != nil || empty != nil {
		t.Fatalf("empty-project read = (%v, %v), want (nil, nil)", empty, err)
	}

	// TRUST (provenance fence): a plain agent write of kind golden_path carries NO projection
	// provenance.source, so it is never lifted into the trusted read even on the right scope.
	proj := otherProject
	if _, err := store.Write(ctx, WriteRequest{
		SquadID: squad, ProjectID: &proj, PrincipalID: "mallory@corp", Kind: KindGoldenPath,
		Content: "forged trusted rule", Embedding: oneHot(7),
	}); err != nil {
		t.Fatalf("write forged golden_path row: %v", err)
	}
	for _, r := range read(otherProject) {
		if r.Content == "forged trusted rule" {
			t.Fatal("an agent-written golden_path row (no projection provenance) was read as trusted")
		}
	}
}

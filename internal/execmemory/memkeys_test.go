package execmemory

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"testing"
	"time"
)

// fakeBackend is an in-memory four-op MemKeys that reproduces the server
// behavior the port depends on: keyed ANDed Fetch, newest-first ordering
// (ORDER BY event_time DESC, id DESC), and a per-call feature toggle for the
// optional tiers. It is enough to prove the port's §3 wire binding, §2 keyset,
// and §5 resume protocol without a live server.
type fakeBackend struct {
	stored     []stored
	seq        int
	searchOff  bool // Search returns feature_disabled
	graphOff   bool // Traverse returns feature_disabled
	lastStored Envelope
}

type stored struct {
	id  string
	seq int
	env Envelope
}

func (f *fakeBackend) Store(_ context.Context, env Envelope) (*StoreResult, error) {
	f.seq++
	id := "fact-" + itoa(f.seq)
	f.stored = append(f.stored, stored{id: id, seq: f.seq, env: env})
	f.lastStored = env
	return &StoreResult{FactID: id, Keyed: true}, nil
}

func (f *fakeBackend) Fetch(_ context.Context, keys Keys) (*FetchResult, error) {
	if _, err := keys.query(); err != nil { // honor the ≥1-key guard
		return nil, err
	}
	var hits []stored
	for _, s := range f.stored {
		if matchKeys(s.env, keys) {
			hits = append(hits, s)
		}
	}
	// newest-first: event_time DESC, then seq DESC as the id tiebreak.
	sort.SliceStable(hits, func(i, j int) bool {
		ei, ej := eventTime(hits[i].env), eventTime(hits[j].env)
		if !ei.Equal(ej) {
			return ei.After(ej)
		}
		return hits[i].seq > hits[j].seq
	})
	if keys.Limit > 0 && len(hits) > keys.Limit {
		hits = hits[:keys.Limit]
	}
	res := &FetchResult{}
	for _, s := range hits {
		res.Facts = append(res.Facts, toStoredFact(s))
	}
	return res, nil
}

func (f *fakeBackend) Search(_ context.Context, q SearchQuery) (*SearchResult, error) {
	if f.searchOff {
		return nil, &APIError{Status: 501, Code: CodeFeatureDisabled, Detail: "semantic off"}
	}
	res := &SearchResult{}
	for _, s := range f.stored {
		if strings.Contains(bodyText(s.env), q.Query) {
			res.Hits = append(res.Hits, SearchHit{StoredFact: toStoredFact(s), Score: 1.0, Via: "fact"})
		}
	}
	return res, nil
}

func (f *fakeBackend) Traverse(_ context.Context, _ TraverseRequest) (*TraverseResult, error) {
	if f.graphOff {
		return nil, &APIError{Status: 501, Code: CodeFeatureDisabled, Detail: "graph off"}
	}
	return &TraverseResult{}, nil
}

func matchKeys(env Envelope, k Keys) bool {
	and := func(want, have string) bool { return want == "" || want == have }
	if !and(strings.TrimSpace(k.Service), env.Entity.Service) ||
		!and(strings.TrimSpace(k.Run), env.Entity.Run) ||
		!and(strings.TrimSpace(k.Project), env.Entity.Project) ||
		!and(strings.TrimSpace(k.Issue), env.Entity.Issue) ||
		!and(strings.TrimSpace(k.PR), env.Entity.PR) ||
		!and(strings.TrimSpace(k.Thread), env.Entity.Thread) {
		return false
	}
	if k.Type != "" && k.Type != env.Fact.Type {
		return false
	}
	return true
}

func eventTime(env Envelope) time.Time {
	if env.Fact.EventTime != nil {
		return *env.Fact.EventTime
	}
	return env.Source.EmittedAt
}

func toStoredFact(s stored) StoredFact {
	// Mimic the live server: body is returned as a JSON-ENCODED STRING (the
	// stored jsonb re-serialized), so the port's normalizeBody is exercised.
	inner, _ := json.Marshal(s.env.Fact.Body)
	bodyStr, _ := json.Marshal(string(inner))
	return StoredFact{
		ID:            s.id,
		FactType:      s.env.Fact.Type,
		Subject:       s.env.Fact.Subject,
		Body:          bodyStr,
		EventTime:     eventTime(s.env),
		Keyed:         true,
		EntityService: s.env.Entity.Service,
		EntityRun:     s.env.Entity.Run,
		EntityProject: s.env.Entity.Project,
		EntityIssue:   s.env.Entity.Issue,
		EntityPR:      s.env.Entity.PR,
		EntityThread:  s.env.Entity.Thread,
	}
}

func bodyText(env Envelope) string {
	b, _ := json.Marshal(env.Fact.Body)
	return string(b)
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var d []byte
	for n > 0 {
		d = append([]byte{byte('0' + n%10)}, d...)
		n /= 10
	}
	return string(d)
}

// --- the load-bearing test: Resume recovers the NEWEST checkpoint (ADR-0006 §5,
// the generalized freeze-guard the MemKeys repo guards as
// exec_checkpoint_resume_recovers_newest). ---

func TestResumeRecoversNewestCheckpoint(t *testing.T) {
	fb := &fakeBackend{}
	m := NewMemKeys(fb, "k8squad")
	base := time.Date(2026, 12, 28, 10, 0, 0, 0, time.UTC)
	m.now = func() time.Time { return base }
	ctx := context.Background()
	scope := Scope{Session: "sess-42", WorkItem: WorkItem{Issue: "ISI-8604"}}

	// Three checkpoints by planner, increasing event time; one by coder.
	write := func(actor string, at time.Time, body map[string]any) {
		if _, err := m.Record(ctx, scope, Entry{
			Kind: KindCheckpoint, Actor: actor, EventTime: at, Body: body,
		}); err != nil {
			t.Fatalf("Record(%s): %v", actor, err)
		}
	}
	write("planner", base.Add(1*time.Minute), map[string]any{"step": 1})
	write("coder", base.Add(2*time.Minute), map[string]any{"step": "c"})
	write("planner", base.Add(3*time.Minute), map[string]any{"step": 3})
	write("planner", base.Add(2*time.Minute), map[string]any{"step": 2})

	cp, err := m.Resume(ctx, scope, "planner")
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if cp == nil {
		t.Fatal("Resume returned nil; want the newest planner checkpoint")
	}
	var got map[string]any
	if err := json.Unmarshal(cp.Body, &got); err != nil {
		t.Fatalf("decode checkpoint body: %v", err)
	}
	if got["step"] != float64(3) {
		t.Fatalf("Resume recovered step=%v; want the newest (3)", got["step"])
	}
	if cp.Actor != "planner" {
		t.Fatalf("checkpoint actor=%q; want planner", cp.Actor)
	}
}

func TestResumeNoCheckpointReturnsNil(t *testing.T) {
	fb := &fakeBackend{}
	m := NewMemKeys(fb, "k8squad")
	cp, err := m.Resume(context.Background(), Scope{Session: "sess-empty"}, "planner")
	if err != nil {
		t.Fatalf("Resume: %v", err)
	}
	if cp != nil {
		t.Fatalf("Resume returned %+v; want (nil,nil) for an actor with no checkpoint", cp)
	}
}

func TestResumeHonorsLegacyTaskStateSubject(t *testing.T) {
	// A pre-ADR-0006 writer wrote the ADR-0003 spelling directly.
	fb := &fakeBackend{}
	_, _ = fb.Store(context.Background(), Envelope{
		Source: Source{Kind: SourceTelemetryLearning, EmittedAt: time.Now()},
		Entity: Entity{Service: "sess-legacy"},
		Fact:   Fact{Type: FactContext, Subject: "task_state:planner", Body: map[string]any{"legacy": true}},
	})
	m := NewMemKeys(fb, "k8squad")
	cp, err := m.Resume(context.Background(), Scope{Session: "sess-legacy"}, "planner")
	if err != nil || cp == nil {
		t.Fatalf("Resume legacy: cp=%v err=%v", cp, err)
	}
	if !strings.Contains(string(cp.Body), "legacy") {
		t.Fatalf("legacy checkpoint not recovered: %s", cp.Body)
	}
}

// --- §3 wire binding: each kind lands on the frozen (source, fact.type, anchor). ---

func TestWireBindingPerKind(t *testing.T) {
	ctx := context.Background()
	scope := Scope{
		Session: "sess-1", Run: "run-9",
		WorkItem: WorkItem{Project: "k8squad", Issue: "ISI-8604", PR: "1200"},
	}
	cases := []struct {
		kind         EntryKind
		wantSource   string
		wantType     string
		wantAnchorFn func(Entity) string
		anchorName   string
	}{
		{KindCheckpoint, SourceTelemetryLearning, FactContext, func(e Entity) string { return e.Service }, "service"},
		{KindLearning, SourceTelemetryLearning, FactLearning, func(e Entity) string { return e.Service }, "service"},
		{KindProgress, SourceGatewayFlush, FactContext, func(e Entity) string { return e.Run }, "run"},
		{KindSettle, SourceRunSettle, FactOutcome, func(e Entity) string { return e.Run }, "run"},
	}
	for _, c := range cases {
		fb := &fakeBackend{}
		m := NewMemKeys(fb, "k8squad")
		if _, err := m.Record(ctx, scope, Entry{Kind: c.kind, Actor: "planner", Body: "x"}); err != nil {
			t.Fatalf("%s Record: %v", c.kind, err)
		}
		got := fb.lastStored
		if got.Source.Kind != c.wantSource {
			t.Errorf("%s: source=%q want %q", c.kind, got.Source.Kind, c.wantSource)
		}
		if got.Fact.Type != c.wantType {
			t.Errorf("%s: fact.type=%q want %q", c.kind, got.Fact.Type, c.wantType)
		}
		if a := c.wantAnchorFn(got.Entity); strings.TrimSpace(a) == "" {
			t.Errorf("%s: anchor %s is empty; want set", c.kind, c.anchorName)
		}
		if !strings.HasPrefix(got.Fact.Subject, "exec:planner") {
			t.Errorf("%s: subject=%q want exec:planner prefix", c.kind, got.Fact.Subject)
		}
		// §2 subtlety: the actor NEVER goes on entity.agent.
		if got.Entity.Agent != "" {
			t.Errorf("%s: entity.agent=%q; actor must live only in fact.subject", c.kind, got.Entity.Agent)
		}
	}
}

func TestExchangeBindsThread(t *testing.T) {
	fb := &fakeBackend{}
	m := NewMemKeys(fb, "k8squad")
	if _, err := m.Record(context.Background(), Scope{Session: "s"}, Entry{
		Kind: KindExchange, Actor: "coder", Thread: "thr-1", Body: "hi",
	}); err != nil {
		t.Fatal(err)
	}
	if fb.lastStored.Entity.Thread != "thr-1" {
		t.Fatalf("exchange thread=%q want thr-1", fb.lastStored.Entity.Thread)
	}
	if fb.lastStored.Source.Kind != SourceA2AExchange {
		t.Fatalf("exchange source=%q want %q", fb.lastStored.Source.Kind, SourceA2AExchange)
	}
}

func TestCheckpointUsesFixedTopic(t *testing.T) {
	fb := &fakeBackend{}
	m := NewMemKeys(fb, "k8squad")
	// A caller-supplied Topic on a checkpoint is ignored — §4 fixes it.
	_, _ = m.Record(context.Background(), Scope{Session: "s"}, Entry{
		Kind: KindCheckpoint, Actor: "planner", Topic: "ignored", Body: "x",
	})
	if fb.lastStored.Fact.Subject != "exec:planner:checkpoint" {
		t.Fatalf("checkpoint subject=%q want exec:planner:checkpoint", fb.lastStored.Fact.Subject)
	}
}

// --- Recall: actor filter must not prefix-collide; kind maps to type. ---

func TestRecallActorFilterNoPrefixCollision(t *testing.T) {
	ctx := context.Background()
	fb := &fakeBackend{}
	m := NewMemKeys(fb, "k8squad")
	scope := Scope{Session: "s", Run: "r"}
	_, _ = m.Record(ctx, scope, Entry{Kind: KindProgress, Actor: "planner", Body: "a"})
	_, _ = m.Record(ctx, scope, Entry{Kind: KindProgress, Actor: "planner2", Body: "b"})

	// Progress is run-anchored (no entity.service), so it is read back by the
	// run (or work item), not the session — the §3 read-back axis.
	got, err := m.Recall(ctx, Query{Scope: Scope{Run: "r"}, Kind: KindProgress, Actor: "planner"})
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 {
		t.Fatalf("Recall actor=planner returned %d; want 1 (planner2 must not match)", len(got))
	}
	if got[0].Actor != "planner" {
		t.Fatalf("recalled actor=%q want planner", got[0].Actor)
	}
}

// --- Search / Trace fail CLOSED with ErrUnsupported, never empty success. ---

func TestSearchErrUnsupportedWhenTierOff(t *testing.T) {
	fb := &fakeBackend{searchOff: true}
	m := NewMemKeys(fb, "k8squad")
	_, err := m.Search(context.Background(), Scope{}, "anything", 5)
	if err != ErrUnsupported {
		t.Fatalf("Search err=%v want ErrUnsupported", err)
	}
}

func TestTraceErrUnsupportedWhenGraphOff(t *testing.T) {
	fb := &fakeBackend{graphOff: true}
	m := NewMemKeys(fb, "k8squad")
	_, err := m.Trace(context.Background(), NodeRef{Kind: "entity_project", ID: "k8squad"}, TraceSpec{})
	if err != ErrUnsupported {
		t.Fatalf("Trace err=%v want ErrUnsupported", err)
	}
}

// --- nil port is a valid no-op (unconfigured deployment). ---

func TestNilPortIsNoOp(t *testing.T) {
	var m *MemKeys // nil, as FromEnv returns when MEMKEYS_* is absent
	ctx := context.Background()
	if ref, err := m.Record(ctx, Scope{Session: "s"}, Entry{Kind: KindCheckpoint, Actor: "a", Body: "x"}); err != nil || ref != "" {
		t.Fatalf("nil Record: ref=%q err=%v; want (\"\",nil)", ref, err)
	}
	if cp, err := m.Resume(ctx, Scope{Session: "s"}, "a"); err != nil || cp != nil {
		t.Fatalf("nil Resume: cp=%v err=%v; want (nil,nil)", cp, err)
	}
	if got, err := m.Recall(ctx, Query{Scope: Scope{Session: "s"}}); err != nil || got != nil {
		t.Fatalf("nil Recall: got=%v err=%v; want (nil,nil)", got, err)
	}
	if _, err := m.Search(ctx, Scope{}, "q", 1); err != ErrUnsupported {
		t.Fatalf("nil Search err=%v want ErrUnsupported", err)
	}
}

func TestFromEnvUnconfiguredReturnsNil(t *testing.T) {
	empty := func(string) string { return "" }
	if m := FromEnv(empty, "rundrive"); m != nil {
		t.Fatalf("FromEnv with no env returned %v; want nil no-op", m)
	}
	full := map[string]string{
		EnvBaseURL:   "http://memkeys.memkeys.svc:3000",
		EnvSecret:    "s3cr3t",
		EnvCompanyID: "comp-1",
	}
	m := FromEnv(func(k string) string { return full[k] }, "rundrive")
	if m == nil {
		t.Fatal("FromEnv with full env returned nil; want a configured port")
	}
	if m.projectBase != DefaultProject {
		t.Fatalf("projectBase=%q want %q", m.projectBase, DefaultProject)
	}
}

package execmemory

import (
	"context"
	"encoding/json"
	"strings"
	"time"
)

// memkeys.go is the MemKeys implementation of the execution-memory port
// (ADR-0006 §3–§5). It translates the backend-neutral Entry/Scope/Query into
// the MemKeys four-op wire model (types.go) and back — no new MemKeys tool, no
// server change: every call is an existing op with a fixed envelope template.
//
//	Record  → Store    (POST /memory/facts)
//	Resume  → Fetch     (GET /memory/facts, newest-first, subject-filtered)
//	Recall  → Fetch     (GET /memory/facts)
//	Search  → Search    (POST /memory/search)  — ErrUnsupported when tier off
//	Trace   → Traverse  (POST /memory/graph/traverse)
//
// MemKeys is ONE backend behind the port; a swap means a new file like this one.

// fourOp is the subset of *Client the port needs, named so a test can
// substitute a fake four-op backend without a live server.
type fourOp interface {
	Store(ctx context.Context, env Envelope) (*StoreResult, error)
	Fetch(ctx context.Context, keys Keys) (*FetchResult, error)
	Search(ctx context.Context, query SearchQuery) (*SearchResult, error)
	Traverse(ctx context.Context, req TraverseRequest) (*TraverseResult, error)
}

// MemKeys implements ExecutionMemory over the MemKeys four-op surface. The zero
// value is unusable; build one with New or NewMemKeys. A nil *MemKeys is a valid
// no-op (see the method guards) so an unconfigured deployment needs no nil-check
// at the call site — Record/Recall/Resume/Search/Trace all degrade to
// nothing/ErrUnsupported, exactly the pre-wiring behavior.
type MemKeys struct {
	client fourOp
	// projectBase is the entity.project value used when a Scope.WorkItem
	// omits a project (the harness's default tenant project, e.g. "k8squad").
	projectBase string
	now         func() time.Time
}

// NewMemKeys builds the port over a four-op client. projectBase defaults the
// entity.project when a Scope omits it; it may be "".
func NewMemKeys(client fourOp, projectBase string) *MemKeys {
	return &MemKeys{client: client, projectBase: strings.TrimSpace(projectBase), now: time.Now}
}

// Compile-time proof MemKeys satisfies the frozen port.
var _ ExecutionMemory = (*MemKeys)(nil)

// ---------------------------------------------------------------------------
// §4 subject grammar: exec:<actor>[:<topic>]
// ---------------------------------------------------------------------------

// execSubjectPrefix is the reserved namespace so execution-memory subjects
// never collide with other subject conventions and are greppable as a set.
const execSubjectPrefix = "exec:"

// checkpointTopic is the fixed topic every checkpoint shares, so Resume recovers
// the right one by newest-first ordering, not supersession (ADR-0006 §4).
const checkpointTopic = "checkpoint"

// subject builds exec:<actor>[:<topic>]. An invalid actor still produces a
// stable subject (best-effort, never panics); the §4 charset
// (^[a-z][a-z0-9_-]{0,63}$) is advisory — the server is the authority.
func subject(actor, topic string) string {
	a := strings.TrimSpace(actor)
	if a == "" {
		a = "unknown"
	}
	s := execSubjectPrefix + a
	if t := strings.TrimSpace(topic); t != "" {
		s += ":" + t
	}
	return s
}

// checkpointSubject is the one subject every checkpoint for an actor shares.
func checkpointSubject(actor string) string { return subject(actor, checkpointTopic) }

// legacyTaskStateSubject is the ADR-0003 checkpoint spelling Resume also honors,
// so pre-ADR-0006 writers coexist with zero migration (ADR-0006 §4).
func legacyTaskStateSubject(actor string) string {
	return "task_state:" + strings.TrimSpace(actor)
}

// ---------------------------------------------------------------------------
// §3 EntryKind → wire binding
// ---------------------------------------------------------------------------

type wireBinding struct {
	source   string // source.kind
	factType string // fact.type
}

// bindingFor returns the frozen (source.kind, fact.type) for a kind (§3).
func bindingFor(k EntryKind) (wireBinding, bool) {
	switch k {
	case KindCheckpoint:
		return wireBinding{SourceTelemetryLearning, FactContext}, true
	case KindLearning:
		return wireBinding{SourceTelemetryLearning, FactLearning}, true
	case KindProgress:
		return wireBinding{SourceGatewayFlush, FactContext}, true
	case KindSettle:
		return wireBinding{SourceRunSettle, FactOutcome}, true
	case KindExchange:
		return wireBinding{SourceA2AExchange, FactObservation}, true
	default:
		return wireBinding{}, false
	}
}

// topicFor resolves the §4 topic for an entry: checkpoints use the fixed
// "checkpoint" topic; everything else uses the caller-supplied topic.
func topicFor(e Entry) string {
	if e.Kind == KindCheckpoint {
		return checkpointTopic
	}
	return e.Topic
}

// ---------------------------------------------------------------------------
// Record (→ Store)
// ---------------------------------------------------------------------------

// Record persists one entry per the §3 wire binding and §2 keyset. Best-effort:
// a nil *MemKeys or nil client is a no-op returning ("", nil). Errors from a
// configured backend ARE returned so a caller can log them, but the caller MUST
// treat memory as augmentation and never fail its run on a Record error.
func (m *MemKeys) Record(ctx context.Context, scope Scope, e Entry) (EntryRef, error) {
	if m == nil || m.client == nil {
		return "", nil // no-op: unconfigured deployment
	}
	b, ok := bindingFor(e.Kind)
	if !ok {
		return "", &InputError{"unknown entry kind: " + string(e.Kind)}
	}

	env := Envelope{
		Source: Source{Kind: b.source, EmittedAt: m.clock()},
		Entity: m.entityFor(scope, e),
		Fact: Fact{
			Type:    b.factType,
			Subject: subject(e.Actor, topicFor(e)),
			Body:    e.Body,
		},
	}
	if !e.EventTime.IsZero() {
		et := e.EventTime.UTC()
		env.Fact.EventTime = &et
	}
	if e.Kind == KindLearning && e.Confidence > 0 {
		c := e.Confidence
		env.Fact.Confidence = &c
	}
	if s := strings.TrimSpace(string(e.Supersedes)); s != "" {
		env.Fact.Supersedes = s
	}

	res, err := m.client.Store(ctx, env)
	if err != nil {
		return "", err
	}
	return EntryRef(res.FactID), nil
}

// entityFor applies the §2 keyset: the anchor dimension per kind, the work-item
// binding, and NEVER the actor on entity.agent (the server overwrites it with
// the principal, so the logical actor lives only in fact.subject — §2's
// load-bearing subtlety). entity.service carries the session for relaunch-stable
// kinds; entity.run carries the ephemeral run for progress/settle; entity.thread
// carries the exchange thread.
func (m *MemKeys) entityFor(scope Scope, e Entry) Entity {
	ent := Entity{
		Project: m.projectFor(scope.WorkItem.Project),
		Issue:   strings.TrimSpace(scope.WorkItem.Issue),
		PR:      strings.TrimSpace(scope.WorkItem.PR),
	}
	switch e.Kind {
	case KindCheckpoint, KindLearning:
		// Relaunch-stable anchor: the session (entity.service).
		ent.Service = strings.TrimSpace(scope.Session)
	case KindProgress, KindSettle:
		// Ephemeral run anchor; read back by the work item, not the dead run.
		ent.Run = strings.TrimSpace(scope.Run)
	case KindExchange:
		ent.Thread = strings.TrimSpace(e.Thread)
	}
	return ent
}

// ---------------------------------------------------------------------------
// §5 Resume (→ Fetch, newest-first, subject-filtered)
// ---------------------------------------------------------------------------

// resumeFetchLimit bounds the keyed read Resume performs before port-side
// subject filtering. Generous so a busy session's checkpoint is never past the
// window, finite so the read stays bounded.
const resumeFetchLimit = 32

// Resume returns the newest checkpoint actor wrote within scope, or (nil, nil)
// if it has none. It is a single keyed fetch on the relaunch-stable session
// anchor (entity.service), newest-first, port-side-filtered to the actor's
// checkpoint subject — no new query semantics, no supersession reliance
// (ADR-0006 §5). It honors both the ADR-0006 subject (exec:<actor>:checkpoint)
// and the ADR-0003 legacy spelling (task_state:<actor>).
//
// Best-effort: a nil *MemKeys/client returns (nil, nil); a backend error is
// returned so a caller can log it, but a relaunched actor MUST proceed cold on
// error, never block.
func (m *MemKeys) Resume(ctx context.Context, scope Scope, actor string) (*Checkpoint, error) {
	if m == nil || m.client == nil {
		return nil, nil // no-op: unconfigured deployment
	}
	session := strings.TrimSpace(scope.Session)
	if session == "" {
		return nil, &InputError{"resume needs scope.Session (the relaunch anchor)"}
	}
	res, err := m.client.Fetch(ctx, Keys{
		Service: session,
		Type:    FactContext, // checkpoints are telemetry_learning/context
		Valid:   "current",
		Limit:   resumeFetchLimit,
	})
	if err != nil {
		return nil, err
	}
	want := checkpointSubject(actor)
	legacy := legacyTaskStateSubject(actor)
	// The server returns context facts newest-first (ORDER BY event_time DESC,
	// id DESC); take the first whose subject is this actor's checkpoint.
	for _, sf := range res.Facts {
		s := strings.TrimSpace(sf.Subject)
		if s == want || s == legacy {
			return &Checkpoint{
				Actor:     actor,
				Body:      normalizeBody(sf.Body),
				EventTime: sf.EventTime,
				Ref:       EntryRef(sf.ID),
			}, nil
		}
	}
	return nil, nil // the actor has no checkpoint in this session
}

// ---------------------------------------------------------------------------
// Recall (→ Fetch)
// ---------------------------------------------------------------------------

// Recall returns keyed entries newest-first, deterministically (ADR-0006 §1).
// At least one of Scope.Session or a Scope.WorkItem field must be set. Kind maps
// to a fact.type filter; Actor filters port-side by subject prefix.
//
// Best-effort: a nil *MemKeys/client returns (nil, nil).
func (m *MemKeys) Recall(ctx context.Context, q Query) ([]Entry, error) {
	if m == nil || m.client == nil {
		return nil, nil // no-op: unconfigured deployment
	}
	keys := Keys{
		Service: strings.TrimSpace(q.Scope.Session),
		Run:     strings.TrimSpace(q.Scope.Run),
		Project: m.projectFor(q.Scope.WorkItem.Project),
		Issue:   strings.TrimSpace(q.Scope.WorkItem.Issue),
		PR:      strings.TrimSpace(q.Scope.WorkItem.PR),
		Valid:   "current",
		Limit:   q.Limit,
	}
	if b, ok := bindingFor(q.Kind); ok {
		keys.Type = b.factType
	}
	if !q.AsOf.IsZero() {
		as := q.AsOf.UTC()
		keys.AsOf = &as
	}
	res, err := m.client.Fetch(ctx, keys)
	if err != nil {
		return nil, err
	}
	wantPrefix := ""
	if a := strings.TrimSpace(q.Actor); a != "" {
		wantPrefix = execSubjectPrefix + a
	}
	out := make([]Entry, 0, len(res.Facts))
	for _, sf := range res.Facts {
		if wantPrefix != "" && !subjectMatchesActor(sf.Subject, wantPrefix) {
			continue
		}
		out = append(out, entryFromFact(sf))
	}
	return out, nil
}

// subjectMatchesActor reports whether subject belongs to the actor named by
// wantPrefix (exec:<actor>) — an exact actor match or an actor:topic subject,
// never a prefix-collision (exec:planner must not match exec:planner2).
func subjectMatchesActor(subject, wantPrefix string) bool {
	s := strings.TrimSpace(subject)
	return s == wantPrefix || strings.HasPrefix(s, wantPrefix+":")
}

// ---------------------------------------------------------------------------
// Search (→ Search; ErrUnsupported when the tier is off)
// ---------------------------------------------------------------------------

// Search is optional semantic recall. It returns ErrUnsupported — never an
// empty success — when the server's semantic module is off (feature_disabled),
// so a caller can degrade deliberately to Recall (ADR-0006 §1).
//
// A nil *MemKeys/client returns ErrUnsupported (there is no backend to ask).
func (m *MemKeys) Search(ctx context.Context, scope Scope, text string, k int) ([]Hit, error) {
	if m == nil || m.client == nil {
		return nil, ErrUnsupported
	}
	res, err := m.client.Search(ctx, SearchQuery{
		Query:   text,
		Project: m.projectFor(scope.WorkItem.Project),
		Issue:   strings.TrimSpace(scope.WorkItem.Issue),
		K:       k,
	})
	if err != nil {
		if isFeatureDisabled(err) {
			return nil, ErrUnsupported
		}
		return nil, err
	}
	out := make([]Hit, 0, len(res.Hits))
	for _, h := range res.Hits {
		out = append(out, Hit{
			Entry: entryFromFact(h.StoredFact),
			Score: h.Score,
			Ref:   EntryRef(h.ID),
		})
	}
	return out, nil
}

// ---------------------------------------------------------------------------
// Trace (→ Traverse; ErrUnsupported when the graph tier is off)
// ---------------------------------------------------------------------------

// Trace walks relationships from start. It returns ErrUnsupported when the
// server's graph tier is off (feature_disabled). A nil *MemKeys/client returns
// ErrUnsupported.
func (m *MemKeys) Trace(ctx context.Context, start NodeRef, spec TraceSpec) (Subgraph, error) {
	if m == nil || m.client == nil {
		return Subgraph{}, ErrUnsupported
	}
	res, err := m.client.Traverse(ctx, TraverseRequest{
		Start:     StartNode{Kind: strings.TrimSpace(start.Kind), ID: strings.TrimSpace(start.ID)},
		Edges:     spec.Edges,
		Direction: spec.Direction,
		Depth:     spec.Depth,
		Hydrate:   spec.Hydrate,
	})
	if err != nil {
		if isFeatureDisabled(err) {
			return Subgraph{}, ErrUnsupported
		}
		return Subgraph{}, err
	}
	edges := make([]Edge, 0, len(res.Edges))
	for _, e := range res.Edges {
		edges = append(edges, Edge(e)) // identical fields; tags ignored in conversion
	}
	return Subgraph{Nodes: res.Nodes, Edges: edges}, nil
}

// ---------------------------------------------------------------------------
// shared helpers
// ---------------------------------------------------------------------------

// entryFromFact projects a MemKeys StoredFact back onto the port's Entry, the
// inverse of the §3 wire binding. Kind is recovered from (source, fact.type);
// actor/topic from the exec:<actor>[:<topic>] subject.
func entryFromFact(sf StoredFact) Entry {
	actor, topic := parseSubject(sf.Subject)
	e := Entry{
		Kind:      kindFromFact(sf),
		Actor:     actor,
		Topic:     topic,
		Body:      normalizeBody(sf.Body),
		EventTime: sf.EventTime,
		Thread:    strings.TrimSpace(sf.EntityThread),
	}
	if sf.Confidence != nil {
		e.Confidence = *sf.Confidence
	}
	return e
}

// kindFromFact recovers the EntryKind from a read fact. fact.type is sufficient
// for the kinds whose type is unique (learning→learning, settle→outcome,
// exchange→observation); context is shared by checkpoint and progress, split by
// the presence of a run anchor (progress) vs. a service anchor (checkpoint).
func kindFromFact(sf StoredFact) EntryKind {
	switch sf.FactType {
	case FactLearning:
		return KindLearning
	case FactOutcome:
		return KindSettle
	case FactObservation, FactDecision:
		return KindExchange
	case FactContext:
		if strings.TrimSpace(sf.EntityRun) != "" {
			return KindProgress
		}
		return KindCheckpoint
	default:
		return ""
	}
}

// parseSubject splits exec:<actor>[:<topic>] into actor and topic. A subject
// outside the exec: namespace (e.g. the legacy task_state:<actor>) yields a
// best-effort actor and empty topic.
func parseSubject(s string) (actor, topic string) {
	s = strings.TrimSpace(s)
	if rest, ok := strings.CutPrefix(s, execSubjectPrefix); ok {
		if a, t, found := strings.Cut(rest, ":"); found {
			return a, t
		}
		return rest, ""
	}
	if a, ok := strings.CutPrefix(s, "task_state:"); ok {
		return a, ""
	}
	return s, ""
}

// projectFor returns the entity.project for a work item: the asserted project,
// else the harness's projectBase. Empty when neither is set (the server then
// enriches or leaves it unkeyed).
func (m *MemKeys) projectFor(workItemProject string) string {
	if p := strings.TrimSpace(workItemProject); p != "" {
		return p
	}
	return m.projectBase
}

func (m *MemKeys) clock() time.Time {
	if m != nil && m.now != nil {
		return m.now().UTC()
	}
	return time.Now().UTC()
}

// cloneRaw copies a json.RawMessage so a returned Entry never aliases the
// decode buffer.
func cloneRaw(b json.RawMessage) json.RawMessage {
	if len(b) == 0 {
		return nil
	}
	out := make(json.RawMessage, len(b))
	copy(out, b)
	return out
}

// normalizeBody recovers a fact body's inner value. The MemKeys HTTP server
// returns the stored jsonb re-serialized as a JSON-encoded STRING (verified on
// k8squad-test, ISI-8604): a body stored as {"step":2} comes back as the string
// "{\"step\":2}". When the outer value is a JSON string whose contents are
// themselves valid JSON, unwrap one level so a consumer decodes the structured
// body it wrote; otherwise return the raw as-is (a genuine string/scalar body,
// or an already-structured body from a future server, both pass through).
func normalizeBody(raw json.RawMessage) json.RawMessage {
	raw = cloneRaw(raw)
	if len(raw) == 0 || raw[0] != '"' {
		return raw
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil {
		return raw
	}
	if json.Valid([]byte(s)) {
		return json.RawMessage(s)
	}
	return raw
}

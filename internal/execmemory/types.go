package execmemory

import (
	"encoding/json"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// types.go is the MemKeys wire model — the raw fact envelope and the read
// shapes. It is backend-specific (MemKeys' four-op HTTP contract) and lives
// below the swappable port: memkeys.go translates the port's backend-neutral
// Entry/Scope/Query into these wire types. A different backend would supply its
// own translation and never touch this file.

// Source identifies what produced a fact. Kind and EmittedAt are required on a
// Store; Producer is advisory — the server verifies/overwrites it from the
// authenticated principal, so callers normally leave it empty.
type Source struct {
	Kind      string    `json:"kind"`
	Producer  string    `json:"producer,omitempty"`
	EmittedAt time.Time `json:"emitted_at"`
}

// Known source kinds (MemKeys architecture.md — the fact envelope).
const (
	SourceGatewayFlush      = "gateway_flush"
	SourceRunSettle         = "run_settle"
	SourceA2AExchange       = "a2a_exchange"
	SourceTelemetryLearning = "telemetry_learning"
)

// Fact is the producer-supplied payload. Body is the only always-required
// field; the server defaults Type per Source.Kind. Subject is required when
// Supersedes is set (it names the supersession grain).
type Fact struct {
	Type       string     `json:"type,omitempty"`
	Body       any        `json:"body"` // natural-language text OR a structured payload
	Subject    string     `json:"subject,omitempty"`
	EventTime  *time.Time `json:"event_time,omitempty"`
	Confidence *float64   `json:"confidence,omitempty"`
	Supersedes string     `json:"supersedes,omitempty"`
}

// Known fact types (MemKeys closed vocabulary).
const (
	FactDecision    = "decision"
	FactOutcome     = "outcome"
	FactObservation = "observation"
	FactLearning    = "learning"
	FactContext     = "context"
)

// Entity carries client-asserted key hints. The server validates and enriches
// them; custody-sensitive keys (e.g. agent) are overwritten from the verified
// principal. Empty fields are omitted from the wire envelope.
type Entity struct {
	Project          string `json:"project,omitempty"`
	Issue            string `json:"issue,omitempty"`
	PR               string `json:"pr,omitempty"`
	Agent            string `json:"agent,omitempty"`
	Run              string `json:"run,omitempty"`
	Thread           string `json:"thread,omitempty"`
	Service          string `json:"service,omitempty"`
	CounterpartAgent string `json:"counterpart_agent,omitempty"`
}

// Envelope is a raw fact push (POST /memory/facts). provenance is intentionally
// absent: the server stamps it from the verified principal and discards any
// client-supplied block whole, so the field is not modeled here.
type Envelope struct {
	Source Source `json:"source"`
	Entity Entity `json:"entity"`
	Fact   Fact   `json:"fact"`
}

// validate catches the guaranteed-reject programmer errors locally so a caller
// fails fast instead of paying a round-trip. The server is still the authority
// on keys, time, and the per-source anchor.
func (e Envelope) validate() error {
	switch {
	case strings.TrimSpace(e.Source.Kind) == "":
		return &InputError{"envelope needs source.kind"}
	case e.Source.EmittedAt.IsZero():
		return &InputError{"envelope needs source.emitted_at"}
	case e.Fact.Body == nil:
		return &InputError{"envelope needs fact.body"}
	case strings.TrimSpace(e.Fact.Supersedes) != "" && strings.TrimSpace(e.Fact.Subject) == "":
		return &InputError{"fact.subject required when fact.supersedes is set"}
	}
	return nil
}

// StoredFact is one hydrated fact as the MemKeys HTTP server returns it on a
// read — a FLAT object (verified against the k8squad-test deployment,
// ISI-8604): fact fields and entity_* keys are all top-level, not nested under
// "fact"/"entity". Body is kept as raw JSON; the server returns it as a
// JSON-encoded string (the stored jsonb re-serialized), so a consumer uses
// normalizeBody to recover the inner value. entity_* string fields tolerate a
// JSON null (it unmarshals to the zero value "").
type StoredFact struct {
	ID         string          `json:"id"`
	FactType   string          `json:"fact_type"`
	Subject    string          `json:"subject"`
	Body       json.RawMessage `json:"body"`
	Confidence *float64        `json:"confidence"`
	EventTime  time.Time       `json:"event_time"`
	Supersedes *string         `json:"supersedes"`
	Keyed      bool            `json:"keyed"`

	EntityAgent   string `json:"entity_agent"`
	EntityIssue   string `json:"entity_issue"`
	EntityPR      string `json:"entity_pr"`
	EntityProject string `json:"entity_project"`
	EntityRun     string `json:"entity_run"`
	EntityService string `json:"entity_service"`
	EntityThread  string `json:"entity_thread"`
}

// StoreResult is the response to Store. Duplicate is true when an idempotent
// repeat wrote nothing new.
type StoreResult struct {
	FactID             string            `json:"fact_id"`
	Keyed              bool              `json:"keyed"`
	EntityKeysResolved map[string]string `json:"entity_keys_resolved"`
	Duplicate          bool              `json:"duplicate"`
}

// FetchResult is the response to Fetch.
type FetchResult struct {
	Facts []StoredFact `json:"facts"`
}

// SearchHit is one semantic-search result. The hit's fact is the same flat
// StoredFact shape as a read, inlined at the hit's top level (json ",inline"
// via the embedded struct), plus the score and the tier it came from.
type SearchHit struct {
	StoredFact
	Score float64 `json:"score"`
	Via   string  `json:"via"`
}

// SearchResult is the response to Search.
type SearchResult struct {
	Hits []SearchHit `json:"hits"`
}

// Keys is a keyed-fetch request (GET /memory/facts). At least one entity key
// must be set; multiple keys are ANDed. Type/AsOf/Valid/Limit are optional.
type Keys struct {
	Project string
	Issue   string
	PR      string
	Agent   string
	Run     string
	Thread  string
	Service string

	Type  string     // decision|outcome|observation|learning|context
	AsOf  *time.Time // point-in-time replay
	Valid string     // "current" (server default) | "all"
	Limit int
}

func (k Keys) query() (url.Values, error) {
	q := url.Values{}
	set := func(name, v string) {
		if s := strings.TrimSpace(v); s != "" {
			q.Set(name, s)
		}
	}
	set("entity.project", k.Project)
	set("entity.issue", k.Issue)
	set("entity.pr", k.PR)
	set("entity.agent", k.Agent)
	set("entity.run", k.Run)
	set("entity.thread", k.Thread)
	set("entity.service", k.Service)
	if len(q) == 0 {
		return nil, &InputError{"fetch needs at least one entity key"}
	}
	set("type", k.Type)
	set("valid", k.Valid)
	if k.AsOf != nil {
		q.Set("as_of", k.AsOf.UTC().Format(time.RFC3339))
	}
	if k.Limit > 0 {
		q.Set("limit", strconv.Itoa(k.Limit))
	}
	return q, nil
}

// SearchQuery is a semantic-search request (POST /memory/search). The tenant
// floor is derived server-side from the token, never sent; Project/Issue/Agent/
// Type are finer scope filters ANDed within it.
type SearchQuery struct {
	Query   string
	Project string
	Issue   string
	Agent   string
	Type    string
	K       int
	AsOf    *time.Time
}

func (q SearchQuery) body() map[string]any {
	scope := map[string]string{}
	set := func(name, v string) {
		if s := strings.TrimSpace(v); s != "" {
			scope[name] = s
		}
	}
	set("entity.project", q.Project)
	set("entity.issue", q.Issue)
	set("entity.agent", q.Agent)
	set("fact.type", q.Type)

	body := map[string]any{"query": q.Query}
	if len(scope) > 0 {
		body["scope"] = scope
	}
	if q.K > 0 {
		body["k"] = q.K
	}
	if q.AsOf != nil {
		body["as_of"] = q.AsOf.UTC().Format(time.RFC3339)
	}
	return body
}

// StartNode is a traversal origin. ID is the composite node id
// "<tenant>|<dotted-kind>|<value>" (contract §3).
type StartNode struct {
	Kind string `json:"kind"`
	ID   string `json:"id"`
}

// TraverseRequest walks relationships from Start (POST /memory/graph/traverse).
type TraverseRequest struct {
	Start      StartNode `json:"start"`
	Edges      []string  `json:"edges,omitempty"`
	Direction  string    `json:"direction,omitempty"` // out|in|both
	Depth      int       `json:"depth,omitempty"`
	Hydrate    bool      `json:"hydrate,omitempty"`
	DeadlineMS int       `json:"deadline_ms,omitempty"`
}

// GraphEdge is one relationship returned by Traverse.
type GraphEdge struct {
	From     string `json:"from"`
	To       string `json:"to"`
	EdgeType string `json:"edge_type"`
}

// TraverseResult is the response to Traverse. Nodes are kept raw because their
// shape depends on the node kind and hydrate flag.
type TraverseResult struct {
	Nodes     []json.RawMessage `json:"nodes"`
	Edges     []GraphEdge       `json:"edges"`
	Cursor    string            `json:"cursor,omitempty"`
	Truncated bool              `json:"truncated"`
}

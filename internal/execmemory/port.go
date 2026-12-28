package execmemory

import (
	"context"
	"encoding/json"
	"errors"
	"time"
)

// port.go is the frozen execution-memory port — MemKeys ADR-0006 §1 (ISI-8603).
// It is the Agent Substrate's sibling to the Dispatcher port: a thin, swappable
// interface that actors and harnesses use to persist and recall their OWN
// execution memory. It names no MemKeys type, so a non-MemKeys backend can
// satisfy it unchanged (ADR-0006 §6). The MemKeys implementation lives in
// memkeys.go; this file is pure shape and carries zero backend dependency.

// ErrUnsupported is returned by the OPTIONAL verbs (Search, Trace) when the
// backend has no semantic/graph tier. It is NEVER an empty success, so a caller
// can degrade deliberately (ADR-0006 §1).
var ErrUnsupported = errors.New("execmemory: operation unsupported by backend")

// ExecutionMemory is the execution-memory seam. A conforming implementation
// exposes exactly these verbs — no more (ADR-0006 §1).
type ExecutionMemory interface {
	// Record persists one execution-memory entry and returns a stable ref.
	// Idempotent on (scope, entry.Actor, entry.Topic, entry.EventTime).
	Record(ctx context.Context, scope Scope, e Entry) (EntryRef, error)

	// Resume returns the newest checkpoint an actor wrote within a scope, or
	// (nil, nil) if it has none. The FIRST call a relaunched actor makes.
	Resume(ctx context.Context, scope Scope, actor string) (*Checkpoint, error)

	// Recall returns keyed execution-memory entries, newest-first.
	// Deterministic: same query → same set. No ranking, no embeddings.
	Recall(ctx context.Context, q Query) ([]Entry, error)

	// Search is OPTIONAL semantic recall. Returns ErrUnsupported when the
	// backend has no semantic tier — never an empty success. Always bounded by
	// the caller's tenant.
	Search(ctx context.Context, scope Scope, text string, k int) ([]Hit, error)

	// Trace is OPTIONAL relationship walking (supersession chains, work-item
	// links, producer attribution). Returns ErrUnsupported if unimplemented.
	Trace(ctx context.Context, start NodeRef, spec TraceSpec) (Subgraph, error)
}

// Scope IS the keyset: the Substrate identity under which memory is keyed
// (ADR-0006 §2).
type Scope struct {
	Session  string   // stable across suspend→relaunch; the RESUME anchor
	Run      string   // one dispatch; fresh every launch; empty for checkpoints
	WorkItem WorkItem // optional work binding; server-enriched when omitted
}

// WorkItem is the optional work binding (ADR-0006 §2: entity.project/issue/pr).
type WorkItem struct{ Project, Issue, PR string }

// EntryKind is the logical kind of an execution-memory entry. Each maps to
// exactly one (source.kind, fact.type, required anchor) over the MemKeys
// envelope (ADR-0006 §3).
type EntryKind string

const (
	// KindCheckpoint — resume state; telemetry_learning/context on
	// entity.service. SURVIVES relaunch; read by Resume.
	KindCheckpoint EntryKind = "checkpoint"
	// KindLearning — a durable learning; telemetry_learning/learning on
	// entity.service or entity.project. Survives relaunch.
	KindLearning EntryKind = "learning"
	// KindProgress — run progress; gateway_flush/context on entity.run.
	// Ephemeral (run dies); read back by work item.
	KindProgress EntryKind = "progress"
	// KindSettle — run outcome; run_settle/outcome on entity.run. Ephemeral.
	KindSettle EntryKind = "settle"
	// KindExchange — an A2A exchange; a2a_exchange/observation on
	// entity.thread. Reachable via thread.
	KindExchange EntryKind = "exchange"
)

// Entry is one execution-memory entry to Record (and the shape Recall returns).
type Entry struct {
	Kind       EntryKind // checkpoint | learning | progress | settle | exchange
	Actor      string    // logical actor/role → subject discriminator (§4)
	Topic      string    // optional supersession grain within an actor
	Body       any       // text OR structured payload (the only producer-only datum)
	EventTime  time.Time // optional; when it happened; defaults to now
	Confidence float64   // optional; SHOULD be set for Kind=learning
	Supersedes EntryRef  // optional; prior entry this versions
	Thread     string    // required only for Kind=exchange
}

// EntryRef is a stable handle to a recorded entry (the MemKeys fact id).
type EntryRef string

// Checkpoint is the newest resume state an actor wrote, recovered by Resume.
type Checkpoint struct {
	Actor     string
	Body      json.RawMessage // the resume state the actor wrote
	EventTime time.Time
	Ref       EntryRef
}

// Query is a deterministic keyed recall. At least one of Scope.Session or a
// Scope.WorkItem field must be set.
type Query struct {
	Scope Scope
	Kind  EntryKind // optional filter
	Actor string    // optional filter (subject-prefix, port-side)
	Limit int
	AsOf  time.Time // optional point-in-time replay
}

// Hit is one semantic-search result from Search.
type Hit struct {
	Entry Entry
	Score float64
	Ref   EntryRef
}

// NodeRef is a graph traversal origin (ADR-0006 §1 / Trace).
type NodeRef struct {
	Kind string // e.g. "entity_project", "entity_issue"
	ID   string
}

// TraceSpec bounds a Trace walk.
type TraceSpec struct {
	Edges     []string
	Direction string // out|in|both
	Depth     int
	Hydrate   bool
}

// Subgraph is the result of a Trace walk.
type Subgraph struct {
	Nodes []json.RawMessage
	Edges []Edge
}

// Edge is one relationship in a Subgraph.
type Edge struct {
	From     string
	To       string
	EdgeType string
}

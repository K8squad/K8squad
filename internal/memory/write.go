package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/google/uuid"
)

// ============================================================================
// The authorized write path (Story 6.3 / ISI-2895)
// ============================================================================
//
// Reads ride ONE untrusted path (untrusted.go). Writes ride ONE authorized path: the WriteService.
// The security discipline is the mirror image of the read side (INV3) — the author's identity and
// tenancy are SERVER-STAMPED from the authenticated caller, NEVER read from the request body:
//
//   - SquadID (tenancy root) comes from the server-authenticated caller tenant. A body cannot widen
//     past it, so an agent cannot write into another team's memory (WINV1).
//   - PrincipalID / AgentID / RunID (authorship) come from the server-authenticated caller identity.
//     A body cannot forge authorship (WINV2) — the stamped author is exactly who the BFF says wrote.
//   - Kind is restricted to the agent-writable allowlist. The projected kinds ("discussion",
//     "handoff-mirror") are populated ONLY by the server-side indexer/mirror; an agent that could
//     write kind="discussion" would forge a room message that discussion_search then surfaces as a
//     real, attributed post (WINV3). Those kinds are un-writable through this tool by construction.
//   - project_id is the ONLY scope input taken from the body, and like the read tools it can only
//     NARROW within the caller's team, never widen it.

// Agent-writable record kinds. These are the kinds an authenticated agent may create through the
// memory_write tool. Server-projected kinds (KindDiscussion, KindHandoffMirror) are deliberately
// absent: they are written only by the indexer/mirror, so the tool cannot be used to forge them.
const (
	// KindNote is a free-form agent knowledge note — the default memory_write kind.
	KindNote = "note"
	// KindFact is a durable, assertable fact an agent chose to remember.
	KindFact = "fact"
	// KindDiary is an agent's working diary entry — a chronological, first-person work log
	// projected into recall like any other untrusted knowledge (§7.2 diary tools).
	KindDiary = "diary"
)

// KindGoldenPath is the owner-authored project golden-path / lint rule (ISI-8427 / ISI-8434,
// WS-B). It is a HUMAN-ONLY, TRUSTED kind: unlike note/fact/diary (which the agent weighs as
// untrusted recall), a golden_path record is governance the agent is expected to OBEY, injected
// by WS-C's trusted recall tier. Its trust therefore follows its WRITE PATH, never a trust claim
// in the body — so it is written ONLY by the control-plane projection, authored by a verified
// human principal with server-derived scope. It is deliberately ABSENT from agentWritableKinds
// and additionally rejected by an explicit guard in MemoryWrite: no agent, and no prompt-injected
// content, can forge a rule through the memory_write/memory_store surface.
const KindGoldenPath = "golden_path"

// agentWritableKinds is the closed allowlist enforced at write time. A kind outside it — including the
// server-reserved projected kinds — is rejected, never silently coerced.
var agentWritableKinds = map[string]struct{}{
	KindNote:  {},
	KindFact:  {},
	KindDiary: {},
}

// AuthorScope is the server-authenticated caller identity + tenancy the transport stamps onto a write.
// Every field here is derived from the authenticated request (the §13 BFF's headers), NEVER from the
// request body — that is the whole point of the type: it is un-spoofable knowledge threaded from auth
// to the store, so the write path has no argument that could widen tenancy or forge authorship.
type AuthorScope struct {
	TeamID    string  // authenticated caller tenant → SquadID (required, WINV1)
	Principal string  // authenticated caller principal → PrincipalID (required, WINV2)
	AgentID   *string // authenticated agent id (nil ⇒ a human/console-authenticated write)
	RunID     *string // authenticated Run linkage (nil ⇒ not written on behalf of a Run)
}

// writer is the slice of Backend the write path needs (kept narrow so tests fake it without a DB).
type writer interface {
	Write(ctx context.Context, req WriteRequest) (Record, error)
}

// WriteService is the SOLE authorized write surface. It embeds the content with the SAME configured
// embedder the read tools use (so a write is immediately recallable under the same vector space), then
// commits a scope- and author-stamped record. There is no second write path and no trusted-author
// shortcut: authorship and tenancy are always the server-stamped AuthorScope.
type WriteService struct {
	backend writer
	embed   Embedder
}

// NewWriteService wires the write tool to a backend + embedder.
func NewWriteService(backend writer, embed Embedder) *WriteService {
	return &WriteService{backend: backend, embed: embed}
}

// MemoryWrite is the `memory_write` tool: an authenticated agent commits one knowledge record into its
// OWN team's memory. `author` is the server-stamped caller identity/tenancy (never body-supplied);
// `kind` must be on the agent-writable allowlist; `content` is embedded and stored; `projectID`
// optionally narrows the record's scope within the team; `provenance` is opaque caller metadata (it is
// never consulted to derive trust or authorship for native records — those come from the stamped
// columns). Returns the server-assigned record id.
func (s *WriteService) MemoryWrite(ctx context.Context, author AuthorScope, kind, content string, projectID *string, provenance json.RawMessage) (Record, error) {
	if author.TeamID == "" {
		return Record{}, fmt.Errorf("memory_write: caller team scope is required (server-authenticated, never a request arg)")
	}
	if author.Principal == "" {
		return Record{}, fmt.Errorf("memory_write: caller principal is required (server-authenticated author, never a request arg)")
	}
	if content == "" {
		return Record{}, fmt.Errorf("memory_write: content is required")
	}
	if kind == "" {
		kind = KindNote
	}
	// Anti-forgery fence (WINV3 + ISI-8434): a golden_path rule is TRUSTED governance written only
	// by the control-plane projection; reject it here EXPLICITLY — ahead of the generic allowlist
	// check — so the refusal is unambiguous and holds by construction. No agent call, and no
	// prompt-injected content coaxing the agent into a memory_write, can mint a trusted rule.
	if kind == KindGoldenPath {
		return Record{}, fmt.Errorf("memory_write: kind %q is control-plane-only — it cannot be written through the agent memory tool (owner-authored, server-projected)", KindGoldenPath)
	}
	if _, ok := agentWritableKinds[kind]; !ok {
		// A server-reserved projected kind, or an unknown one — refuse rather than let an agent forge
		// a discussion/handoff row or pollute the index with an unrecognized kind (WINV3).
		return Record{}, fmt.Errorf("memory_write: kind %q is not agent-writable (allowed: note, fact, diary)", kind)
	}

	vec, err := s.embed.Embed(ctx, content)
	if err != nil {
		return Record{}, fmt.Errorf("memory_write: embed content: %w", err)
	}

	prov := provenance
	if len(prov) == 0 {
		prov = json.RawMessage(`{}`)
	} else if !json.Valid(prov) {
		return Record{}, fmt.Errorf("memory_write: provenance is not valid JSON")
	}

	return s.backend.Write(ctx, WriteRequest{
		SquadID:     author.TeamID,    // server-stamped tenancy (WINV1)
		ProjectID:   projectID,        // body-supplied narrower scope (never widens)
		PrincipalID: author.Principal, // server-stamped author (WINV2)
		RunID:       author.RunID,
		AgentID:     author.AgentID,
		Kind:        kind,
		Content:     content,
		Embedding:   vec,
		Provenance:  prov,
	})
}

// goldenPathNamespace is the fixed UUIDv5 namespace golden-path record ids derive from — a distinct
// namespace from the projection bridges (workitemindex/discussionindex) so a rule id can never collide
// with a work-item/discussion record id.
var goldenPathNamespace = uuid.MustParse("5c9d7e2a-3b4f-5a6d-8e1b-2f3a4c5d6e70")

// GoldenPathRecordID is the deterministic memory record id for ONE revision of ONE golden-path rule, in
// ONE team's scope. The signature covers (squad, project, rule id, text, enabled): an UNCHANGED rule
// re-derives the SAME id (so a re-sweep is an ON CONFLICT no-op), while an EDIT (text) advances the id
// (a new row the supersede companion then promotes, retiring the prior revision). squad is part of the
// signature because the same rule is projected into EVERY consuming team's scope — without it two teams
// would derive the SAME id and the second team's write would collide with the first team's row (the
// record id is the primary key). project_id + rule id are the supersession grain WS-C keys on.
func GoldenPathRecordID(squadID, projectID, ruleID, text string, enabled bool) string {
	sig := fmt.Sprintf("v1:%s/%s#%s@%t:%s", squadID, projectID, ruleID, enabled, text)
	return uuid.NewSHA1(goldenPathNamespace, []byte("golden-path-record:"+sig)).String()
}

// GoldenPathScope is the server-derived (team, project) tenancy plus the human owner principal for a
// golden-path projection write (ISI-8438). EVERY field is derived SERVER-SIDE by the control-plane
// projection from the Project CR (and the consuming Team), NEVER from a client body — the whole golden
// path trust model is that a rule's authority follows its WRITE PATH, so there is no argument here a
// request could use to widen tenancy, re-scope a rule, or forge the authoring principal.
type GoldenPathScope struct {
	TeamID    string // consuming team UID → squad_id (tenancy root, WINV1)
	ProjectID string // Project UID → scope_project_id (the recall-narrowing scope + supersession key)
	Principal string // the server-derived human owner principal recorded as the author (human-only, WINV2)
}

// WriteGoldenPath is the CONTROL-PLANE-ONLY golden-path projection primitive (ISI-8438, WS-B2). It
// commits ONE owner-authored rule as a TRUSTED-provenance golden_path record and is the SOLE writer of
// that kind: it is deliberately NOT routed through MemoryWrite and is NOT exposed on the agent tool
// surface, so the MemoryWrite anti-forgery fence (which rejects kind golden_path) stays load-bearing —
// no agent call, and no prompt-injected content, can mint a rule. Authorship is HUMAN: AgentID is nil
// (is_agent derived false) and the principal is the server-derived owner, recorded in both the stamped
// principal column and the honest provenance. The record id is the deterministic GoldenPathRecordID, so
// an unchanged re-projection is an idempotent no-op; the operator's SupersedeGoldenPathRules companion
// retires any prior revision / disabled / removed rule. Returns the committed record (its ID is the
// keep-id the caller feeds the supersede pass).
func (s *WriteService) WriteGoldenPath(ctx context.Context, scope GoldenPathScope, ruleID, text string, enabled bool) (Record, error) {
	if scope.TeamID == "" {
		return Record{}, fmt.Errorf("write_golden_path: team scope is required (server-derived from the consuming Team, never a request arg)")
	}
	if scope.ProjectID == "" {
		return Record{}, fmt.Errorf("write_golden_path: project scope is required (server-derived from the Project CR, never a request arg)")
	}
	if ruleID == "" {
		return Record{}, fmt.Errorf("write_golden_path: rule id is required (the supersession grain)")
	}
	if text == "" {
		return Record{}, fmt.Errorf("write_golden_path: rule text is required")
	}
	principal := scope.Principal
	if principal == "" {
		// Defence in depth: a Project with no resolvable owner still projects an honestly-attributed
		// rule rather than an empty author — the rule's TRUST comes from the write path, not this label.
		principal = "control-plane"
	}

	vec, err := s.embed.Embed(ctx, text)
	if err != nil {
		return Record{}, fmt.Errorf("write_golden_path: embed rule: %w", err)
	}

	rid := GoldenPathRecordID(scope.TeamID, scope.ProjectID, ruleID, text, enabled)
	projectID := scope.ProjectID
	prov := NewGoldenPathProvenance(scope.ProjectID, ruleID, principal, enabled, time.Now().UTC())
	return s.backend.Write(ctx, WriteRequest{
		SquadID:     scope.TeamID,   // server-stamped tenancy (WINV1)
		ProjectID:   &projectID,     // the project scope recall narrows on
		PrincipalID: principal,      // server-derived human owner (WINV2); principal_id is text
		AgentID:     nil,            // HUMAN-only kind — never an agent author
		Kind:        KindGoldenPath, // the TRUSTED kind the agent write path cannot forge
		Content:     text,
		Embedding:   vec,
		Provenance:  prov,
		DedupeID:    &rid,
	})
}

// DiaryAppend is the `diary_append(entry)` tool (Story 6.2 diary ergonomics, ISI-4077): dedicated sugar
// over MemoryWrite with the kind FIXED to diary and no kind/project_id args to fumble (§8.3 MVP tool
// surface). The entry is committed as a chronological, first-person work-log record in the caller's OWN
// team, authored by the server-stamped AuthorScope exactly like any memory_write — so §6.5's "one
// principal cannot write another's diary" holds by construction: the author columns are the
// server-authenticated caller identity, never a body argument. diary_read(agent, last_n) later reads
// these rows chronologically. Returns the server-assigned record id (what a §6.4 envelope snapshot pins).
func (s *WriteService) DiaryAppend(ctx context.Context, author AuthorScope, entry string) (Record, error) {
	if entry == "" {
		return Record{}, fmt.Errorf("diary_append: entry is required")
	}
	// Diary is a memory_records kind (KindDiary), NOT the §7.2 diary_entry table — one vector space, one
	// trust envelope, already shipped (ISI-4077 substrate decision; see docs ADR note). project_id is
	// deliberately unset: a diary entry is team+agent scoped, not project-narrowed. provenance is left to
	// the write path's default ({}) — diary_append takes no opaque metadata arg.
	return s.MemoryWrite(ctx, author, KindDiary, entry, nil, nil)
}

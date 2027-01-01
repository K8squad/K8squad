package apiserver

// ============================================================================
// Thread → work-items mint (ISI-7708, parent ISI-7681 P1 board-approved plan)
// — POST /api/projects/{projectId}/discussion/threads/{threadId}/work-items.
// ============================================================================
//
// The discussion room lets a human turn a conversation into board tickets: the
// console "Create tickets from thread" sheet (ISI-7710) posts an array of ticket
// drafts here. This shell creates nothing new — it fans ONLY into the existing
// authoring seam (WorkItemWriter.CreateWorkItem, the same op POST
// /api/projects/{pid}/work-items rides), exactly like the proposal-confirm
// shell's create_ticket arm. The differences from the proposal path are
// deliberate (plan §5 invariants):
//
//   - HUMAN-INITIATED, not agent-proposed: the drafts come from a human's own
//     selection in the thread (an agent may still PROPOSE tickets via the
//     proposal card — it just cannot author them directly).
//   - PROVENANCE BACKLINK: every created item carries the source thread id and
//     the selected source message ids as labels (ksquad.discussion.thread=<id> /
//     ksquad.discussion.message=<id>), so the board item points back at the
//     conversation that spawned it.
//   - No auto-dispatch in the MVP: items land in the backlog entry lane and
//     nothing is dispatched (picking a lane / assigning stays a board verb).
//
// ADR-0038 S1 (ISI-8712, parent ISI-8708) adds the flag-gated AGENT filing
// lane on the SAME verb (board choice B, Phase-2): when the dark flag is on,
// a designated custodian agent may mint the same backlog set with an agent
// principal + run provenance, idempotent per triggering message via the
// discussion.thread_filing ledger. One mint path, identical semantics (D1).
//
//   - D5 flag (discussion.agentFiling.enabled, default false): flag off means
//     agent principals keep the EXACT human-only 403 below; the human path is
//     unaffected in both positions.
//   - D4 walls for agents: flag (requireThreadTicketer) → thread Team scope →
//     custodian designation from the dispatch ledger (handler, after the body
//     supplies the server-DERIVED triggering message). Non-custodian or
//     cross-team ⇒ 403.
//   - D2 idempotency: the ledger row UNIQUE(thread_id, message_id) is claimed
//     BEFORE the mint; the first filing wins (201), any replay or racing
//     second attempt returns the stored set (200).
//
// RBAC mirrors the authoring wall (workitemwrite.go) for humans: HUMAN-ONLY
// semantics, mounted behind the §13 BFF authz choke point + the project-role
// wall + sameOrigin-guarded like every other state-changing board verb.
// Run-identity bearers follow the thread-messages verb pattern instead
// (requireThreadTicketerRole splits the route guards): no cookie/CSRF or
// project-role wall applies to them at the route — the agent branch above IS
// their wall.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"

	"github.com/google/uuid"
	"github.com/gorilla/mux"

	"github.com/K8squad/K8squad/internal/discussion"
	"github.com/K8squad/K8squad/pkg/auth"
	"github.com/K8squad/K8squad/pkg/coord"
)

// DiscussionThreadReader is the thread-existence seam this verb rides (implemented
// by *discussion.Store; the interface keeps the room's persistence out of the
// unit-test lane, same rationale as ProposalLifecycle). GetThread fences on the
// room's team scope, so a thread outside the caller's tenancy is
// ErrThreadNotFound — 404 existence-hiding, indistinguishable from an absent
// thread.
type DiscussionThreadReader interface {
	GetThread(ctx context.Context, projectID string, teamID, threadID uuid.UUID) (*discussion.Thread, error)
}

// ThreadFilingStore is the ADR-0038 S1 agent-filing seam over the discussion
// persistence: the D4 custodian assertion (read side of the dispatch ledger
// designation S2 persists) and the D2 filing ledger (idempotency). Implemented
// by *discussion.Store; nil ⇒ the agent lane degrades CLOSED (the flag-off 403
// shape) while the human path is unaffected.
type ThreadFilingStore interface {
	// IsThreadFilingCustodian reports whether agentName is the recorded
	// custodian for the triggering message. agentName is the agent identity
	// the ledger keys designations on — the AuthorContext agent id when the
	// session carries one, else the principal (threadFilingAgentName).
	IsThreadFilingCustodian(ctx context.Context, messageID uuid.UUID, agentName string) (bool, error)
	// ClaimThreadFiling inserts the ledger row keyed UNIQUE(thread_id,
	// message_id). claimed=false means a replay or a racing second attempt:
	// existing then carries the STORED work-item set (empty ⇒ the winning
	// claim's mint is still in flight).
	ClaimThreadFiling(ctx context.Context, threadID, messageID uuid.UUID, agentName, runID string) (claimed bool, existing []string, err error)
	// RecordThreadFiling stamps the minted work-item ids onto the claimed row
	// so later replays converge on the complete set.
	RecordThreadFiling(ctx context.Context, threadID, messageID uuid.UUID, workItemIDs []string) error
}

// Thread-ticket batch + provenance bounds. A batch is bounded so one request
// cannot mint an unbounded row set; the per-draft message-ref cap keeps the
// provenance label set inside coord's maxLabels (20): one thread label plus at
// most 19 message labels.
const (
	maxThreadTickets           = 20
	maxThreadTicketMessageRefs = 19
	threadLabelPrefix          = "ksquad.discussion.thread="
	messageLabelPrefix         = "ksquad.discussion.message="
)

// threadPriorities mirrors coord's create-time priority enum (validPriorities,
// workitemwrite.go) so a bad draft fails as a clean 400 BEFORE any item is
// created — coord re-validates on the write path regardless.
var threadPriorities = map[string]bool{"low": true, "medium": true, "high": true, "urgent": true}

// threadTicketDraft is one authored ticket draft. Title is required; body
// and priority are optional pass-throughs (coord validates/normalises). No
// author_* fields (AC3): provenance is stamped from the authenticated context.
// sourceMessageIds optionally cites the thread messages the draft was distilled
// from — the provenance backlink (plan §5). For AGENT callers at least one
// cited id MUST exist: it is the server-DERIVED D2 ledger key (the triggering
// message), never a client-asserted "trigger" field.
type threadTicketDraft struct {
	Title            string   `json:"title"`
	Body             string   `json:"body,omitempty"`
	Priority         string   `json:"priority,omitempty"`
	SourceMessageIDs []string `json:"sourceMessageIds,omitempty"`
}

// threadWorkItemsRequest is the POST body: a non-empty batch of drafts.
type threadWorkItemsRequest struct {
	Tickets []threadTicketDraft `json:"tickets"`
}

// threadWorkItemRef is one created item in the response — the board id, the
// entry-lane state it landed in, and the deep link the console card opens (same
// shape as the proposal create_ticket result, ISI-7221 A2).
type threadWorkItemRef struct {
	ID       string   `json:"id"`
	Title    string   `json:"title"`
	State    string   `json:"state"`
	Priority *string  `json:"priority"`
	URL      string   `json:"url"`
	Labels   []string `json:"labels"`
}

// requireThreadTicketer is the entry gate. Human branch: byte-identical to
// ISI-7708's requireHumanThreadTicketer (an unauthenticated caller 401s; a
// human passes). Agent branch: the ADR-0038 D5 flag ONLY — flag off keeps the
// exact human-only 403; flag on admits the agent principal to the handler's
// remaining D4 walls (thread team scope + custodian), which need the request
// body's cited triggering message and therefore run AFTER validation.
func requireThreadTicketer(w http.ResponseWriter, r *http.Request, agentFilingEnabled bool) (discussion.AuthorContext, bool) {
	auth, ok := discussion.AuthFromContext(r.Context())
	if !ok || auth.Principal == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthenticated")
		return discussion.AuthorContext{}, false
	}
	if auth.AgentID != nil && !agentFilingEnabled {
		writeJSONError(w, http.StatusForbidden, "thread ticket creation is human-only; agents propose via the proposal card")
		return discussion.AuthorContext{}, false
	}
	return auth, true
}

// requireThreadTicketerRole splits the route guards (ADR-0038 S1): console
// (cookie-authenticated) callers keep the EXACT requireProjectRole(Contributor)
// wall — the middleware delegates to it verbatim, so the human path is
// byte-identical — while Run-identity bearers follow the thread-messages verb
// pattern: no project-role wall at the route, the handler's agent branch (flag
// → team scope → custodian → ledger) is their wall. Mounted only when
// opts.ProjectRoles != nil, exactly like the ISI-7708 wiring.
func requireThreadTicketerRole(resolver ProjectRoleResolver) mux.MiddlewareFunc {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if author, ok := discussion.AuthFromContext(r.Context()); ok && author.AgentID != nil {
				next.ServeHTTP(w, r)
				return
			}
			requireProjectRole(resolver, auth.ProjectRoleContributor)(next).ServeHTTP(w, r)
		})
	}
}

// threadFilingAgentName is the custodian-match key: the agent identity the
// dispatch ledger records designations on. AgentID when the session carries
// one (Run identities), else Principal. S2 (designation writer) and S3 (run
// identity end-to-end) must key on the same field.
func threadFilingAgentName(auth discussion.AuthorContext) string {
	if auth.AgentID != nil && *auth.AgentID != "" {
		return *auth.AgentID
	}
	return auth.Principal
}

// runIDString is the D2 filed_by_run provenance: the Run the custodian filed
// from, "" when the session carries none.
func runIDString(auth discussion.AuthorContext) string {
	if auth.RunID != nil {
		return *auth.RunID
	}
	return ""
}

// agentTriggerMessage derives the D2 ledger key from the batch: the FIRST
// cited sourceMessageId (server-derived, deterministic). The validation loop
// above has already proved every cited id parses as a uuid.
func agentTriggerMessage(tickets []threadTicketDraft) (uuid.UUID, bool) {
	for _, t := range tickets {
		if len(t.SourceMessageIDs) > 0 {
			if id, err := uuid.Parse(t.SourceMessageIDs[0]); err == nil {
				return id, true
			}
		}
	}
	return uuid.Nil, false
}

// threadWorkItemsHandler answers POST
// /api/projects/{projectId}/discussion/threads/{threadId}/work-items: it
// validates the addressed thread exists in the caller's scope, then mints each
// draft through the existing authoring seam with the provenance backlink. See
// the file header for the RBAC walls, the plan §5 invariants, and the ADR-0038
// S1 agent filing lane.
func threadWorkItemsHandler(threads DiscussionThreadReader, create WorkItemWriter, refs ProjectRefResolver, filing ThreadFilingStore, agentFilingEnabled bool) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth, ok := requireThreadTicketer(w, r, agentFilingEnabled)
		if !ok {
			return
		}
		projectRef, has := pathVar(r, "projectId")
		if !has || projectRef == "" {
			writeJSONError(w, http.StatusBadRequest, "project id required")
			return
		}
		threadID, err := uuid.Parse(pathVarOr(r, "threadId"))
		if err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid threadId")
			return
		}

		// Resolve the room's project key exactly like the board create handler
		// does (UIDs pass through): the coord board keys rows by the Project
		// CR UID, and the resolved owning Team is the tenancy the mint lands
		// in — the same team the console create path resolves for this
		// Project (and the same team the room's own scopedAuth fences on,
		// ISI-5198).
		projectID := projectRef
		teamScope := auth.TeamID
		if refs != nil {
			resolved, rerr := refs.ResolveProjectRef(r.Context(), projectRef)
			if mapProjectRefError(w, rerr) {
				return
			}
			projectID = resolved.UID
			if resolved.TeamUID != "" {
				if parsed, perr := uuid.Parse(resolved.TeamUID); perr == nil {
					teamScope = parsed
				}
			}
		}
		if teamScope == uuid.Nil {
			writeJSONError(w, http.StatusBadRequest, "thread ticket creation requires a team scope (ISI-3937)")
			return
		}

		// Thread existence in the caller's scope (404 existence-hiding — a
		// foreign squad's thread id is indistinguishable from an absent one).
		if _, err := threads.GetThread(r.Context(), projectRef, teamScope, threadID); err != nil {
			if errors.Is(err, discussion.ErrThreadNotFound) {
				writeJSONError(w, http.StatusNotFound, "thread not found")
				return
			}
			writeJSONError(w, http.StatusBadGateway, "thread read unavailable")
			return
		}

		var req threadWorkItemsRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			writeJSONError(w, http.StatusBadRequest, "invalid request body")
			return
		}
		if len(req.Tickets) == 0 {
			writeJSONError(w, http.StatusBadRequest, "at least one ticket draft required")
			return
		}
		if len(req.Tickets) > maxThreadTickets {
			writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("at most %d ticket drafts per request", maxThreadTickets))
			return
		}
		// Validate EVERY draft before creating ANY item so a bad draft cannot
		// leave a half-minted batch behind (coord re-validates on write).
		for i, t := range req.Tickets {
			if t.Title == "" {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("tickets[%d]: title required", i))
				return
			}
			if t.Priority != "" && !threadPriorities[t.Priority] {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("tickets[%d]: priority %q is not one of low|medium|high|urgent", i, t.Priority))
				return
			}
			if len(t.SourceMessageIDs) > maxThreadTicketMessageRefs {
				writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("tickets[%d]: at most %d sourceMessageIds", i, maxThreadTicketMessageRefs))
				return
			}
			for _, mid := range t.SourceMessageIDs {
				if _, err := uuid.Parse(mid); err != nil {
					writeJSONError(w, http.StatusBadRequest, fmt.Sprintf("tickets[%d]: invalid sourceMessageId %q", i, mid))
					return
				}
			}
		}

		// ── ADR-0038 S1 agent filing lane ────────────────────────────────
		// Human callers (auth.AgentID == nil) never enter this block — their
		// path stays byte-identical to ISI-7708. Agent callers passed the D5
		// flag in requireThreadTicketer and now face the remaining D4 walls
		// and the D2 ledger, in fail-closed order.
		agentFiling := auth.AgentID != nil
		triggerMessage := uuid.Nil
		if agentFiling {
			if filing == nil {
				// Degrade-closed: an unwired ledger seam keeps the agent lane
				// off — the refusal is the flag-off 403, never fail-open.
				writeJSONError(w, http.StatusForbidden, "thread ticket creation is human-only; agents propose via the proposal card")
				return
			}
			// D2: the ledger key is server-DERIVED from the cited triggering
			// message id(s), never a client-asserted "trigger" field.
			var hasTrigger bool
			triggerMessage, hasTrigger = agentTriggerMessage(req.Tickets)
			if !hasTrigger {
				writeJSONError(w, http.StatusBadRequest, "agent filing requires sourceMessageIds citing the triggering message")
				return
			}
			// D4 (2): the Run principal must carry the thread's Team scope —
			// the same tenancy fence the thread-messages verb applies.
			if auth.TeamID != teamScope {
				writeJSONError(w, http.StatusForbidden, "agent filing requires the thread's team scope")
				return
			}
			// D4 (3): custodian-only — the dispatch ledger must record this
			// agent as the designated filer for the triggering message.
			custodian, cerr := filing.IsThreadFilingCustodian(r.Context(), triggerMessage, threadFilingAgentName(auth))
			if cerr != nil {
				writeJSONError(w, http.StatusBadGateway, "filing authorization unavailable")
				return
			}
			if !custodian {
				writeJSONError(w, http.StatusForbidden, "thread filing is custodian-only")
				return
			}
			// D2 idempotency: claim the UNIQUE(thread_id, message_id) ledger
			// row BEFORE minting. First claim wins and mints (201); a replay
			// or racing second attempt returns the stored set (200).
			claimed, existing, lerr := filing.ClaimThreadFiling(r.Context(), threadID, triggerMessage, threadFilingAgentName(auth), runIDString(auth))
			if lerr != nil {
				writeJSONError(w, http.StatusBadGateway, "filing ledger unavailable")
				return
			}
			if !claimed {
				if len(existing) == 0 {
					// The winning claim's mint is still in flight: the set is
					// not complete yet — retry converges once it lands.
					writeJSONError(w, http.StatusConflict, "thread filing already in progress")
					return
				}
				writeJSON(w, http.StatusOK, map[string]any{
					"status":      "filed",
					"threadId":    threadID.String(),
					"count":       len(existing),
					"workItemIds": existing,
				})
				return
			}
		}

		// Mint each draft through the EXISTING authoring seam. Items land in
		// the backlog entry lane with NO state set at create (structural:
		// coord.CreateWorkItemInput carries no State field) and carry the
		// provenance backlink labels. Provenance is stamped from the
		// authenticated context — for the agent lane that IS the agent
		// principal (+ the ledger's filed_by_agent/filed_by_run columns).
		// The loop is sequential best-effort, not a batch transaction: an
		// infrastructure failure mid-batch reports 500 with the items that
		// DID land so the caller can retry the remainder.
		created := make([]threadWorkItemRef, 0, len(req.Tickets))
		for i, t := range req.Tickets {
			labels := make([]string, 0, 1+len(t.SourceMessageIDs))
			labels = append(labels, threadLabelPrefix+threadID.String())
			for _, mid := range t.SourceMessageIDs {
				labels = append(labels, messageLabelPrefix+mid)
			}
			rec, err := create.CreateWorkItem(r.Context(), coord.CreateWorkItemInput{
				ProjectID:         projectID,
				TeamID:            teamScope.String(),
				Title:             t.Title,
				Body:              t.Body,
				Priority:          t.Priority,
				Labels:            labels,
				Principal:         auth.Principal,
				InitiatedByUserID: auth.UserID,
			})
			if err != nil {
				if len(created) == 0 {
					mapWorkItemWriteError(w, err)
					return
				}
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error":   fmt.Sprintf("ticket %d of %d failed: %v", i+1, len(req.Tickets), err),
					"created": created,
				})
				return
			}
			recLabels := rec.Labels
			if recLabels == nil {
				recLabels = labels
			}
			created = append(created, threadWorkItemRef{
				ID:       rec.ID,
				Title:    rec.Title,
				State:    rec.State,
				Priority: rec.Priority,
				URL:      workItemURL(projectRef, rec.ID),
				Labels:   recLabels,
			})
		}
		// D2 completion: stamp the minted ids onto the claimed ledger row so
		// replays converge on the complete set (agent lane only).
		if agentFiling {
			ids := make([]string, 0, len(created))
			for _, ref := range created {
				ids = append(ids, ref.ID)
			}
			if rerr := filing.RecordThreadFiling(r.Context(), threadID, triggerMessage, ids); rerr != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]any{
					"error":   fmt.Sprintf("filing ledger record failed: %v", rerr),
					"created": created,
				})
				return
			}
		}
		writeJSON(w, http.StatusCreated, map[string]any{
			"status":   "created",
			"threadId": threadID.String(),
			"count":    len(created),
			"created":  created,
		})
	}
}

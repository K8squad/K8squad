package memory

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// PgVectorStore is the v1 Backend: it integrates pgvector as the source-of-truth store (AC5).
// Semantic search is pushed into Postgres via the `<=>` cosine operator over the hnsw ANN index — the
// service never pulls rows and cosines them in-process (OQ10/ADR-004). Compile-time seam check below.
type PgVectorStore struct {
	pool *pgxpool.Pool
	dim  int
}

var _ Backend = (*PgVectorStore)(nil)

// Open connects to Postgres, applies the embedded migrations, and fails closed unless pgvector is
// present and the schema is at the expected version (AC1). It never degrades to an app-side store.
func Open(ctx context.Context, cfg Config) (*PgVectorStore, error) {
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	pool, err := pgxpool.New(ctx, cfg.DatabaseURL)
	if err != nil {
		return nil, fmt.Errorf("connect postgres: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping postgres: %w", err)
	}
	if err := applyMigrations(ctx, pool); err != nil {
		pool.Close()
		return nil, fmt.Errorf("apply migrations: %w", err)
	}
	s := &PgVectorStore{pool: pool, dim: EmbeddingDim}
	if err := s.Ready(ctx); err != nil {
		pool.Close()
		return nil, err
	}
	return s, nil
}

// expectedColumnTypes pins the information_schema data_type this binary's SQL casts assume for the
// shared memory.memory_records scope columns. Ready asserts the live column types still match. When a
// migration retypes one of these columns, update its cast sites in this file AND this map in the same
// change — the map is the single source of truth for what schema this binary's code was written against.
// project_id is text (0004_project_id_text.sql, ISI-4919); agent_id is text (0005_agent_id_text.sql,
// ISI-5210 — the agent identity is a NAME, not a uuid); principal_id is text (0006_principal_id_text.sql,
// ISI-5557 — the author principal may be a sentinel NAME like "ksquad-intake", not a uuid); squad_id/
// run_id stay uuid; kind is text.
var expectedColumnTypes = map[string]string{
	"squad_id":     "uuid",
	"project_id":   "text",
	"principal_id": "text",
	"run_id":       "uuid",
	"agent_id":     "text",
	"kind":         "text",
}

// assertColumnTypes fails closed if any pinned shared column's live type diverges from what this
// binary's SQL casts assume (Guard #2, ISI-5112). This is the check that catches ISI-5109: an older
// reader whose code still casts ::uuid against a project_id column that a newer release already retyped
// to text — the ledger is AHEAD (so the HEAD floor passes) yet every query would raise SQLSTATE 42883
// per reconcile forever. A loud boot failure beats that silent per-reconcile storm. Pure over the
// column→type map so it is unit-testable without a live Postgres.
func assertColumnTypes(live map[string]string) error {
	for col, want := range expectedColumnTypes {
		got, ok := live[col]
		if !ok {
			return fmt.Errorf("memory.memory_records.%s missing — schema incompatible with this binary, refusing to start (ISI-5112)", col)
		}
		if got != want {
			return fmt.Errorf("memory.memory_records.%s is %q but this binary's SQL casts assume %q — shared-DB deploy skew, refusing to start (roll all memory co-consumers in lockstep; ISI-5109/ISI-5112)", col, got, want)
		}
	}
	return nil
}

// Ready is the AC1 readiness gate: it fails closed unless pgvector is present, the schema this binary
// embeds has landed, and the shared columns still have the types this binary's code expects. A schema
// skew is a hard boot error, never a silent fallback or a per-reconcile error storm (ISI-5112).
func (s *PgVectorStore) Ready(ctx context.Context) error {
	var hasVector bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM pg_extension WHERE extname = 'vector')`).Scan(&hasVector); err != nil {
		return fmt.Errorf("probe pgvector extension: %w", err)
	}
	if !hasVector {
		return fmt.Errorf("pgvector extension absent — refusing to start (integrate pgvector, do not invent a vector engine; OQ10/ADR-004)")
	}

	// (a) HEAD floor — the newest migration this binary embeds must be present in the shared ledger, so
	// a binary that embeds 0004 against a ledger still at 0003 fails closed instead of running blind.
	head, err := embeddedMigrationHead()
	if err != nil {
		return err
	}
	var hasHead bool
	if err := s.pool.QueryRow(ctx,
		`SELECT EXISTS(SELECT 1 FROM memory.schema_migrations WHERE version = $1)`, head).Scan(&hasHead); err != nil {
		return fmt.Errorf("probe schema version: %w", err)
	}
	if !hasHead {
		return fmt.Errorf("memory schema behind this binary: embedded migration %s not applied to the shared ledger — refusing to start (roll the migrating service first; ISI-5112)", head)
	}

	// (b) Type assertion — the live types of the shared scope columns must match this binary's casts.
	// Catches the ISI-5109 skew where the ledger is AHEAD of this reader (so (a) passes) but this
	// binary still casts the pre-migration type.
	rows, err := s.pool.Query(ctx,
		`SELECT column_name, data_type FROM information_schema.columns
		 WHERE table_schema = 'memory' AND table_name = 'memory_records'`)
	if err != nil {
		return fmt.Errorf("probe column types: %w", err)
	}
	defer rows.Close()
	live := make(map[string]string)
	for rows.Next() {
		var col, typ string
		if err := rows.Scan(&col, &typ); err != nil {
			return fmt.Errorf("scan column type: %w", err)
		}
		live[col] = typ
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("probe column types: %w", err)
	}
	return assertColumnTypes(live)
}

// Write server-stamps id + created_at (DB defaults) and durably commits the record. The embedding
// dimension is validated against the configured embedder so a mismatch is a legible error, not a
// silent write (§7.1). Scope/provenance NOT-NULL discipline is enforced by the schema itself.
func (s *PgVectorStore) Write(ctx context.Context, req WriteRequest) (Record, error) {
	if req.SquadID == "" {
		return Record{}, fmt.Errorf("squad_id is required (tenancy root, §7.3)")
	}
	if req.PrincipalID == "" {
		return Record{}, fmt.Errorf("principal_id is required (author, §7.3)")
	}
	if req.Kind == "" || req.Content == "" {
		return Record{}, fmt.Errorf("kind and content are required")
	}
	if len(req.Embedding) != s.dim {
		return Record{}, fmt.Errorf("embedding dimension %d != configured embedder dimension %d", len(req.Embedding), s.dim)
	}
	// Keep prov typed as json.RawMessage (never []byte) all the way to the insert: pgx maps
	// json.RawMessage to the json OID, but a bare []byte to bytea. Under the simple query protocol
	// (the transaction-pooling mode ISI-5114 pins) a []byte would interpolate as a bytea hex literal
	// the jsonb column rejects with SQLSTATE 22P02 (invalid input syntax for type json).
	prov := req.Provenance
	if len(prov) == 0 {
		prov = json.RawMessage(`{}`)
	}
	rec := Record{
		SquadID:     req.SquadID,
		ProjectID:   req.ProjectID,
		PrincipalID: req.PrincipalID,
		RunID:       req.RunID,
		AgentID:     req.AgentID,
		Kind:        req.Kind,
		Content:     req.Content,
		Embedding:   req.Embedding,
		Provenance:  prov,
	}

	// Idempotent path (Story J-C AC2): a caller-supplied deterministic id makes a re-projection an
	// ON CONFLICT no-op. On conflict the row already exists (a crash-replay re-scan), so we fetch its
	// server-stamped created_at and return the durable record — never a second row.
	if req.DedupeID != nil {
		rec.ID = *req.DedupeID
		const qi = `
			INSERT INTO memory.memory_records
				(id, squad_id, project_id, principal_id, run_id, agent_id, kind, content, embedding, provenance)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9::vector, $10)
			ON CONFLICT (id) DO NOTHING
			RETURNING id, created_at`
		err := s.pool.QueryRow(ctx, qi,
			*req.DedupeID, req.SquadID, req.ProjectID, req.PrincipalID, req.RunID, req.AgentID,
			req.Kind, req.Content, encodeVector(req.Embedding), prov,
		).Scan(&rec.ID, &rec.CreatedAt)
		if errors.Is(err, pgx.ErrNoRows) {
			if err := s.pool.QueryRow(ctx,
				`SELECT created_at FROM memory.memory_records WHERE id = $1`, *req.DedupeID,
			).Scan(&rec.CreatedAt); err != nil {
				return Record{}, fmt.Errorf("load existing idempotent memory_record: %w", err)
			}
			return rec, nil
		}
		if err != nil {
			return Record{}, fmt.Errorf("idempotent insert memory_record: %w", err)
		}
		return rec, nil
	}

	const q = `
		INSERT INTO memory.memory_records
			(squad_id, project_id, principal_id, run_id, agent_id, kind, content, embedding, provenance)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8::vector, $9)
		RETURNING id, created_at`
	if err := s.pool.QueryRow(ctx, q,
		req.SquadID, req.ProjectID, req.PrincipalID, req.RunID, req.AgentID,
		req.Kind, req.Content, encodeVector(req.Embedding), prov,
	).Scan(&rec.ID, &rec.CreatedAt); err != nil {
		return Record{}, fmt.Errorf("insert memory_record: %w", err)
	}
	return rec, nil
}

// Search runs the AC3 semantic search: an ANN order-by the pgvector cosine operator, scoped by
// squad_id and filtered on invalidated_at IS NULL — pushed entirely into Postgres. The query embedding
// is bound as a `vector` parameter; the distance is computed by pgvector, never in this process.
func (s *PgVectorStore) Search(ctx context.Context, query SearchQuery) ([]SearchHit, error) {
	if query.SquadID == "" {
		return nil, fmt.Errorf("squad_id is required — semantic search is scoped to the tenancy root (AC3)")
	}
	if len(query.Embedding) != s.dim {
		return nil, fmt.Errorf("query embedding dimension %d != configured embedder dimension %d", len(query.Embedding), s.dim)
	}
	limit := query.Limit
	if limit <= 0 {
		limit = 10
	}

	// $2 is bound as a text pgvector literal and cast `::vector`; the `<=>` cosine distance is then
	// computed by pgvector over the hnsw index. Both references cast the same param. The optional
	// project/kind narrowing predicates ($4/$5) are pushed INTO the query — a NULL param means "don't
	// narrow", so a discussion read (project + kind="discussion") and a plain memory read share this one
	// index-backed plan. The scope and retraction filters are never app-side afterthoughts (AC1/AC3/AC4).
	//
	// The R2 party-visibility predicate ($6/$7, ISI-4931) is likewise pushed into the plan — a post-ANN
	// app-side filter would silently shrink top-K. A discussion-projected row is visible unless its
	// provenance audience is a DIRECT audience addressed to someone else: `direct:{agentId}` surfaces
	// only for the recipient agent ($6) or the author ($6 agent / $7 principal). Non-discussion rows,
	// and discussion rows with no audience stamped (legacy pre-v2 projections, native memory), are
	// unaffected. NULL reader params ⇒ no direct row can match — deny-by-default, never a widening.
	const q = `
		SELECT id, squad_id, project_id, principal_id, run_id, agent_id, kind, content,
		       created_at, invalidated_at, provenance,
		       embedding <=> $2::vector AS distance
		FROM memory.memory_records
		WHERE squad_id = $1::uuid AND invalidated_at IS NULL
		  AND ($4::text IS NULL OR project_id = $4::text)
		  AND ($5::text IS NULL OR kind = $5::text)
		  AND (
		      kind IS DISTINCT FROM 'discussion'
		      OR provenance->>'audience' IS NULL
		      OR provenance->>'audience' = 'party'
		      OR ($6::text IS NOT NULL AND provenance->>'audience' = 'direct:' || $6::text)
		      OR ($6::text IS NOT NULL AND provenance->>'author_agent_id' = $6::text)
		      OR ($7::text IS NOT NULL AND provenance->>'author_principal' = $7::text)
		  )
		ORDER BY embedding <=> $2::vector
		LIMIT $3`
	rows, err := s.pool.Query(ctx, q, query.SquadID, encodeVector(query.Embedding), limit,
		query.ProjectID, query.Kind, query.ReaderAgentID, query.ReaderPrincipal)
	if err != nil {
		return nil, fmt.Errorf("semantic search: %w", err)
	}
	defer rows.Close()

	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		var prov []byte
		if err := rows.Scan(
			&h.ID, &h.SquadID, &h.ProjectID, &h.PrincipalID, &h.RunID, &h.AgentID,
			&h.Kind, &h.Content, &h.CreatedAt, &h.InvalidatedAt, &prov, &h.Distance,
		); err != nil {
			return nil, fmt.Errorf("scan search hit: %w", err)
		}
		h.Provenance = json.RawMessage(prov)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate search hits: %w", err)
	}
	return hits, nil
}

// SearchByIDs is the §6.6 pinned-snapshot read: fetch EXACTLY these live records by id —
// no ranking, no embedding — still scope-enforced (squad_id, optional project/kind narrowing)
// and retraction-filtered (invalidated rows never return), so a pinned doc id from a foreign
// tenant is un-returnable exactly as a foreign row is un-recallable (AC1 discipline applied to
// the exact-id path; the ids come from the Run's own §6.4 envelope snapshot, but the store
// trusts nothing). Rows come back in the ORDER REQUESTED when found (missing ids are simply
// absent — a soft-retracted pin drops out, which the assembler treats as snapshot decay).
// Not part of the Backend seam: this is the 6.6 recall-side store companion, like Pool().
func (s *PgVectorStore) SearchByIDs(ctx context.Context, q SearchQuery, ids []string) ([]SearchHit, error) {
	if q.SquadID == "" {
		return nil, fmt.Errorf("search by ids: squad_id is required — even the pinned path is tenancy-scoped (AC1)")
	}
	if len(ids) == 0 {
		return nil, nil
	}
	const q1 = `
		SELECT id, squad_id, project_id, principal_id, run_id, agent_id, kind, content,
		       created_at, invalidated_at, provenance
		FROM memory.memory_records
		WHERE squad_id = $1::uuid AND invalidated_at IS NULL
		  AND ($2::text IS NULL OR project_id = $2::text)
		  AND ($3::text IS NULL OR kind = $3::text)
		  AND id = ANY($4::uuid[])
		ORDER BY array_position($4::uuid[], id)`
	rows, err := s.pool.Query(ctx, q1, q.SquadID, q.ProjectID, q.Kind, ids)
	if err != nil {
		return nil, fmt.Errorf("search by ids: %w", err)
	}
	defer rows.Close()
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		var prov []byte
		if err := rows.Scan(
			&h.ID, &h.SquadID, &h.ProjectID, &h.PrincipalID, &h.RunID, &h.AgentID,
			&h.Kind, &h.Content, &h.CreatedAt, &h.InvalidatedAt, &prov,
		); err != nil {
			return nil, fmt.Errorf("scan by-ids hit: %w", err)
		}
		h.Provenance = json.RawMessage(prov)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate by-ids hits: %w", err)
	}
	return hits, nil
}

// ReadChronological is the chronological-by-agent read path (Story 6.2 diary ergonomics, ISI-4077).
// Unlike Search (ANN by embedding) and SearchByIDs (exact pinned ids), it returns a team+agent+kind
// scoped slice ordered by created_at DESC — the newest `limit` first — with NO embedding involved. It
// backs diary_read(agent, last_n): squad_id is the server-authenticated caller team, agent_id + kind
// narrow within it (§7.3.3), and soft-retracted rows never surface (§7.4). This is the one read the
// store did not have — Search only orders by `embedding <=>` and SearchByIDs only fetches exact ids, so
// there was no "an agent's last N diary rows in time order" path before this. Not part of the Backend
// seam: a recall-side store companion like SearchByIDs. The predicate is index-backed by the partial
// (squad_id, agent_id, created_at DESC) WHERE kind='diary' index (migration 0003).
func (s *PgVectorStore) ReadChronological(ctx context.Context, squadID, agentID, kind string, limit int) ([]SearchHit, error) {
	if squadID == "" {
		return nil, fmt.Errorf("read chronological: squad_id is required (tenancy root, §7.3.3)")
	}
	if agentID == "" {
		return nil, fmt.Errorf("read chronological: agent_id is required (the diary owner)")
	}
	if kind == "" {
		return nil, fmt.Errorf("read chronological: kind is required")
	}
	if limit <= 0 {
		limit = 10
	}
	// No distance column — this is a time-ordered read, not a ranked one. Scope + retraction discipline
	// is identical to Search/SearchByIDs: squad_id is the tenancy root, invalidated_at IS NULL excludes
	// soft-retracted rows. agent_id is text (0005, ISI-5210: the agent identity is a NAME) so the diary
	// owner arg — the name the model passes, matching what diary_append stamped — binds cleanly; kind is
	// text. squad_id stays a ::uuid cast (tenancy root is a real uuid).
	const q = `
		SELECT id, squad_id, project_id, principal_id, run_id, agent_id, kind, content,
		       created_at, invalidated_at, provenance
		FROM memory.memory_records
		WHERE squad_id = $1::uuid AND agent_id = $2::text AND kind = $3::text
		  AND invalidated_at IS NULL
		ORDER BY created_at DESC
		LIMIT $4`
	rows, err := s.pool.Query(ctx, q, squadID, agentID, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("read chronological: %w", err)
	}
	defer rows.Close()
	var hits []SearchHit
	for rows.Next() {
		var h SearchHit
		var prov []byte
		if err := rows.Scan(
			&h.ID, &h.SquadID, &h.ProjectID, &h.PrincipalID, &h.RunID, &h.AgentID,
			&h.Kind, &h.Content, &h.CreatedAt, &h.InvalidatedAt, &prov,
		); err != nil {
			return nil, fmt.Errorf("scan chronological hit: %w", err)
		}
		h.Provenance = json.RawMessage(prov)
		hits = append(hits, h)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chronological hits: %w", err)
	}
	return hits, nil
}

// Invalidate is the §7.4 soft-retract: it stamps invalidated_at on a live record, never DELETEs it.
func (s *PgVectorStore) Invalidate(ctx context.Context, id string) (bool, error) {
	tag, err := s.pool.Exec(ctx,
		`UPDATE memory.memory_records SET invalidated_at = now()
		 WHERE id = $1 AND invalidated_at IS NULL`, id)
	if err != nil {
		return false, fmt.Errorf("invalidate memory_record: %w", err)
	}
	return tag.RowsAffected() == 1, nil
}

// SupersedeHandoffMirrors is the §6.6 republish discipline: when a Run re-publishes its
// structured handoff (the coord artifact upserts in place — ONE live artifact per
// (work_item, run, kind)), the mirror soft-retracts every EARLIER live handoff-mirror record
// for the same (squad, work item, run) so recall surfaces exactly the newest mirror, never a
// stale duplicate. keepID (the just-written mirror of the new publication) is excluded; the
// retract is a §7.4 invalidated_at stamp, never a DELETE — the superseded mirrors stay
// queryable for audit. The (work_item, run) pair lives in the mirror's provenance jsonb
// (stamped by the handoffmirror writer), so the predicate is a jsonb filter — no schema
// change, and a handoff-mirror written without that provenance is simply never superseded.
// Not part of the Backend seam: this is the §6.6 writer-side store companion, like Pool().
func (s *PgVectorStore) SupersedeHandoffMirrors(ctx context.Context, squadID, workItemID, runID, keepID string) (int64, error) {
	if squadID == "" || workItemID == "" || runID == "" {
		return 0, fmt.Errorf("supersede handoff mirrors: squadID, workItemID and runID are required")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE memory.memory_records SET invalidated_at = now()
		 WHERE squad_id = $1::uuid
		   AND kind = $2
		   AND invalidated_at IS NULL
		   AND id <> $3
		   AND provenance->>'source' = $4
		   AND provenance->>'work_item_id' = $5
		   AND provenance->>'run_id' = $6`,
		squadID, KindHandoffMirror, keepID, ProvenanceSourceHandoff, workItemID, runID)
	if err != nil {
		return 0, fmt.Errorf("supersede handoff mirrors: %w", err)
	}
	return tag.RowsAffected(), nil
}

// SupersedeWorkItemRecords is the WS-C republish-retire companion (the work-item sibling of
// SupersedeHandoffMirrors). A work item is MUTABLE — its title/body change, comments append — so the
// indexer projects each distinct revision as a NEW immutable row (the record id is derived from the
// item id + a revision signature, so an unchanged re-sweep is an ON CONFLICT no-op, but a changed item
// yields a new id). This soft-retracts every EARLIER live work-item record for the same (squad, work
// item) so recall surfaces exactly the newest revision, never a stale title/body. keepID (the
// just-written revision) is excluded; the retract is a §7.4 invalidated_at stamp, never a DELETE — the
// superseded revisions stay queryable for audit. The work_item id lives in the record's provenance
// jsonb (stamped by the workitemindex writer), so the predicate is a jsonb filter — no schema change,
// and a work-item record written without that provenance is simply never superseded. Not part of the
// Backend seam: this is the WS-C writer-side store companion, like SupersedeHandoffMirrors / Pool().
func (s *PgVectorStore) SupersedeWorkItemRecords(ctx context.Context, squadID, workItemID, keepID string) (int64, error) {
	if squadID == "" || workItemID == "" {
		return 0, fmt.Errorf("supersede work item records: squadID and workItemID are required")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE memory.memory_records SET invalidated_at = now()
		 WHERE squad_id = $1::uuid
		   AND kind = $2
		   AND invalidated_at IS NULL
		   AND id <> $3
		   AND provenance->>'source' = $4
		   AND provenance->>'work_item_id' = $5`,
		squadID, KindWorkItem, keepID, ProvenanceSourceWorkItem, workItemID)
	if err != nil {
		return 0, fmt.Errorf("supersede work item records: %w", err)
	}
	return tag.RowsAffected(), nil
}

// SupersedeGoldenPathRules is the WS-B2 golden-path projection companion (ISI-8438, the golden-path
// sibling of SupersedeWorkItemRecords). Unlike that one — which keeps exactly ONE live record per work
// item — a project has MANY live golden_path records at once (one per ENABLED rule), so this is a
// keep-SET retract, not a keep-ONE: after the projection re-writes the project's currently-enabled rules
// (each an idempotent GoldenPathRecordID write), this soft-retracts every OTHER live golden_path record
// for the same (squad, project) scope — which collapses all three mutations through one pass: an EDITED
// rule's old revision (its id left the keep-set), a DISABLED rule (not projected, so absent from the
// keep-set — retained in the CR but retired from the trusted tier), and a REMOVED rule (gone from the
// CR). An empty keep-set (every rule removed/disabled) retires the whole project's ruleset. The retract
// is a §7.4 invalidated_at stamp, never a DELETE — superseded rules stay queryable for audit. Scope is
// keyed on the provenance source + project_id jsonb (stamped by NewGoldenPathProvenance), mirroring the
// work-item/discussion companions. Not part of the Backend seam: a writer-side store companion.
func (s *PgVectorStore) SupersedeGoldenPathRules(ctx context.Context, squadID, projectID string, keepIDs []string) (int64, error) {
	if squadID == "" || projectID == "" {
		return 0, fmt.Errorf("supersede golden path rules: squadID and projectID are required")
	}
	// keepIDs may be empty (a clear-all) — then NOT (id = ANY('{}')) is true for every row, retiring the
	// project's whole live ruleset. A nil slice is bound as an empty uuid[], not NULL.
	keep := keepIDs
	if keep == nil {
		keep = []string{}
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE memory.memory_records SET invalidated_at = now()
		 WHERE squad_id = $1::uuid
		   AND kind = $2
		   AND invalidated_at IS NULL
		   AND provenance->>'source' = $3
		   AND provenance->>'project_id' = $4
		   AND NOT (id = ANY($5::uuid[]))`,
		squadID, KindGoldenPath, ProvenanceSourceGoldenPath, projectID, keep)
	if err != nil {
		return 0, fmt.Errorf("supersede golden path rules: %w", err)
	}
	return tag.RowsAffected(), nil
}

// RetractDiscussionThreadRecords is the discussion-side reset companion (ISI-7228 GAP-3, the
// sibling of SupersedeWorkItemRecords): a thread reset (ADR-0030 reset-marker) hides the pre-marker
// transcript from the room, and this soft-retracts the indexer's projected records for that hidden
// window so recall stops surfacing cleared transcripts as duplicate knowledge. Soft-retract only — a
// §7.4 invalidated_at stamp, never a DELETE; the rows stay queryable for audit. The thread id and
// authored time live in the record's provenance jsonb (stamped by discussionindex), so the predicate
// is a jsonb filter — no schema change. Not part of the Backend seam: this is the writer-side store
// companion the discussionindex retractor binds to.
func (s *PgVectorStore) RetractDiscussionThreadRecords(ctx context.Context, squadID, threadID string, before time.Time) (int64, error) {
	if squadID == "" || threadID == "" {
		return 0, fmt.Errorf("retract discussion thread records: squadID and threadID are required")
	}
	tag, err := s.pool.Exec(ctx, `
		UPDATE memory.memory_records SET invalidated_at = now()
		 WHERE squad_id = $1::uuid
		   AND kind = $2
		   AND invalidated_at IS NULL
		   AND provenance->>'source' = $3
		   AND provenance->>'thread_id' = $4
		   AND (provenance->>'written_at')::timestamptz < $5`,
		squadID, KindDiscussion, ProvenanceSourceDiscussion, threadID, before)
	if err != nil {
		return 0, fmt.Errorf("retract discussion thread records: %w", err)
	}
	return tag.RowsAffected(), nil
}

// Close releases the connection pool.
func (s *PgVectorStore) Close() {
	if s.pool != nil {
		s.pool.Close()
	}
}

// Pool exposes the underlying pool for integration tests and future co-located schemas (discussion,
// §7.5). Not part of the Backend seam.
func (s *PgVectorStore) Pool() *pgxpool.Pool { return s.pool }

// encodeVector renders a float32 slice as a pgvector text literal ("[0.1,0.2,...]"). Bound as a text
// parameter and cast `::vector` in SQL, this keeps the wire representation exact and avoids an extra
// dependency — the distance math still runs in pgvector, not here.
func encodeVector(v []float32) string {
	var b strings.Builder
	b.Grow(len(v)*8 + 2)
	b.WriteByte('[')
	for i, f := range v {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(strconv.FormatFloat(float64(f), 'f', -1, 32))
	}
	b.WriteByte(']')
	return b.String()
}

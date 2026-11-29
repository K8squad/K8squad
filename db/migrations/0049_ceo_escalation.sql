-- 0049_ceo_escalation.sql — the WS-E CEO-to-human escalation marker table
-- (ISI-7958, ISI-7946 plan rev 3).
--
-- WHY: when the chain's upward hand-offs reach the team root — the CEO, an
-- agent with no manager above — the human is the final decider and the
-- chain's terminator by design: the outcome must be surfaced to the human
-- as a BOARD artifact (digest-batched for done/ticket/pr, a dedicated card
-- for decisions) exactly once per (work item, run, kind). The marker row is
-- the at-most-once gate AND the payload: from_agent (the CEO agent,
-- coord.claim.assignee_agent at settle time), the closed kind enum (the
-- 0047 set), the HandoffDoc brief, and digest_item_id — the human-facing
-- board card the escalation surfaced on (backfilled once the card exists).
--
-- At-most-once is STRUCTURAL (the 0047/0048 discipline): UNIQUE
-- (work_item_id, run_id, kind) + INSERT ... ON CONFLICT DO NOTHING +
-- RETURNING, so a re-entry (re-drive, duplicate settle, second terminal
-- path) matches nothing and nothing double-fires; the digest find-or-create
-- serialises on a transaction-scoped advisory lock (the reviewitem.go
-- create-if-absent discipline) so concurrent CEO settles converge on ONE
-- open digest card per project.
--
-- digest_item_id is NULL only between the marker insert and the card
-- backfill inside the same settle transaction; a committed row with NULL
-- digest_item_id never exists (the settle is atomic).
--
-- Forward-only (the 001 discipline): a new table touches no existing row;
-- there is no down migration, a mistake is corrected by a new file.
CREATE TABLE coord.ceo_escalation (
    id             uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    work_item_id   uuid        NOT NULL REFERENCES coord.work_item(id) ON DELETE RESTRICT,
    run_id         uuid        NOT NULL,
    project_id     uuid        NOT NULL,
    from_agent     text        NOT NULL,
    kind           text        NOT NULL CHECK (kind IN ('done','ticket','pr','decision')),
    brief          jsonb       NOT NULL,
    digest_item_id uuid        REFERENCES coord.work_item(id) ON DELETE SET NULL,
    escalated_at   timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT ceo_escalation_once UNIQUE (work_item_id, run_id, kind)
);

CREATE INDEX idx_ceo_escalation_project ON coord.ceo_escalation (project_id, escalated_at DESC);

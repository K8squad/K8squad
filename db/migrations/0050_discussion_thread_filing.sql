-- 0050_discussion_thread_filing.sql — ADR-0038 S1 (ISI-8712, parent ISI-8708):
-- the agent ticket-filing ledger. One row per (thread_id, message_id) — the
-- triggering message — holding the minted work-item set plus the filing
-- provenance (agent, run, time).
--
-- WHY A SEPARATE TABLE (ADR-0038 D2): the idempotency backstop for the
-- flag-gated agent mint on the thread work-items verb. The dispatcher
-- designates exactly ONE custodian agent per triggering human message, but
-- belts-and-braces the UNIQUE(thread_id, message_id) key makes the MINT itself
-- converge: the first filing claims the row and mints (the apiserver answers
-- 201 with the minted set); any replay or racing second attempt — by the same
-- or a different agent — reads the stored set instead (200). work_item_ids
-- starts at the empty array (the claim precedes the mint) and is stamped by
-- the same request once the batch lands, so an in-flight claim reads as an
-- empty set the apiserver surfaces as a retryable 409.
--
-- The work item ids are a jsonb ARRAY of board ids (coord.work_item.id
-- values), not FK rows: the mint is best-effort sequential (the ISI-7708
-- human contract), the ledger records the outcome, and coord owns work-item
-- custody — discussion never gains a FK into it (the 0004 fence).
--
-- FENCE (ADR-0019 / 0004 header, reasoned in ADR-0027 §4.2 and 0042): a NEW
-- side table in the discussion schema, facilitation/dispatch bookkeeping only
-- — never work-item custody, never message columns. The 0004 fence contract
-- test's forbidden-token list keys on COLUMN names of the core tables; this
-- adds none.
--
-- Forward-only, additive; applied once by the apiserver migration runner in
-- filename order. See [[discussion-schema-fence-column-denylist]].

CREATE TABLE IF NOT EXISTS discussion.thread_filing (
    thread_id     uuid        NOT NULL,                     -- the thread the tickets were filed from
    message_id    uuid        NOT NULL,                     -- the TRIGGERING message (server-derived from the cited sourceMessageIds)
    work_item_ids jsonb       NOT NULL DEFAULT '[]'::jsonb, -- the minted board ids; '[]' while the claim's mint is in flight
    filed_by_agent text       NOT NULL,                     -- the custodian agent identity (dispatch-ledger key form)
    filed_by_run  text,                                     -- the Run the custodian filed from; NULL when the session carried none
    filed_at      timestamptz NOT NULL DEFAULT now(),
    -- Idempotency (D2): one filing set per (thread, triggering message). The
    -- first INSERT wins; every later attempt replays the stored set.
    PRIMARY KEY (thread_id, message_id)
);

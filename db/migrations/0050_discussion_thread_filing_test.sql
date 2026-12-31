-- 0050_discussion_thread_filing_test.sql — runnable self-check for the
-- agent ticket-filing ledger (ADR-0038 S1, ISI-8712). Same discipline as the
-- 0047 companion: plain SQL, loud ASSERTs, wrapped in BEGIN/ROLLBACK so it
-- leaves no residue.
--
--     psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/0001_coord_schema.sql
--          ... -f db/migrations/0050_discussion_thread_filing.sql
--          -f db/migrations/0050_discussion_thread_filing_test.sql

BEGIN;

-- (1) The table exists with the closed shape: a jsonb id set defaulting to
-- the empty array and NOT NULL filing provenance.
DO $$
DECLARE k text; n text; d text;
BEGIN
    SELECT data_type INTO k FROM information_schema.columns
     WHERE table_schema='discussion' AND table_name='thread_filing' AND column_name='work_item_ids';
    ASSERT k = 'jsonb', format('expected discussion.thread_filing.work_item_ids jsonb, found %s', coalesce(k,'<absent>'));

    SELECT is_nullable INTO n FROM information_schema.columns
     WHERE table_schema='discussion' AND table_name='thread_filing' AND column_name='filed_by_agent';
    ASSERT n = 'NO', format('expected filed_by_agent NOT NULL (provenance is mandatory), found is_nullable=%s', coalesce(n,'<absent>'));

    SELECT column_default INTO d FROM information_schema.columns
     WHERE table_schema='discussion' AND table_name='thread_filing' AND column_name='work_item_ids';
    ASSERT d LIKE '''[]''%', format('expected work_item_ids to default to the empty jsonb array, found %s', coalesce(d,'<absent>'));
END $$;

-- (2) The D2 convergence backstop: the first (thread, message) claim wins; a
-- racing second claim by a DIFFERENT agent is admitted as a no-op and the
-- stored set (and the original filer) survive untouched.
DO $$
DECLARE cnt bigint; agent text; ids jsonb;
BEGIN
    INSERT INTO discussion.thread_filing (thread_id, message_id, filed_by_agent, filed_by_run)
    VALUES ('11111111-1111-1111-1111-111111111111', '22222222-2222-2222-2222-222222222222', 'ic-one', 'run-1');

    -- The racing claim replays the mint's own write: INSERT ... ON CONFLICT DO
    -- NOTHING (the convergence backstop the apiserver relies on). A bare INSERT
    -- would trip thread_filing_pkey; the no-op is the point.
    INSERT INTO discussion.thread_filing (thread_id, message_id, filed_by_agent, filed_by_run)
    VALUES ('11111111-1111-1111-1111-111111111111', '22222222-2222-2222-2222-222222222222', 'ic-two', 'run-2')
    ON CONFLICT (thread_id, message_id) DO NOTHING;

    SELECT count(*) INTO cnt FROM discussion.thread_filing
     WHERE thread_id = '11111111-1111-1111-1111-111111111111';
    ASSERT cnt = 1, format('expected exactly one filing row per (thread, message), found %s', cnt);

    SELECT filed_by_agent INTO agent FROM discussion.thread_filing
     WHERE thread_id = '11111111-1111-1111-1111-111111111111';
    ASSERT agent = 'ic-one', format('the FIRST claim wins; found filer %s', coalesce(agent,'<none>'));

    UPDATE discussion.thread_filing SET work_item_ids = '["wi-1","wi-2"]'::jsonb
     WHERE thread_id = '11111111-1111-1111-1111-111111111111';
    SELECT work_item_ids INTO ids FROM discussion.thread_filing
     WHERE thread_id = '11111111-1111-1111-1111-111111111111';
    ASSERT ids = '["wi-1","wi-2"]'::jsonb, format('the stored set must survive the racing claim, found %s', ids);
END $$;

-- (3) A different triggering message in the same thread files its own set —
-- the key is (thread, message), per-message uniqueness, not per-thread.
DO $$
DECLARE cnt bigint;
BEGIN
    INSERT INTO discussion.thread_filing (thread_id, message_id, filed_by_agent)
    VALUES ('11111111-1111-1111-1111-111111111111', '33333333-3333-3333-3333-333333333333', 'ic-two');
    SELECT count(*) INTO cnt FROM discussion.thread_filing
     WHERE thread_id = '11111111-1111-1111-1111-111111111111';
    ASSERT cnt = 2, format('per-MESSAGE uniqueness: expected 2 rows for 2 distinct trigger messages, found %s', cnt);
END $$;

ROLLBACK;

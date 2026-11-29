-- 0049_ceo_escalation_test.sql — runnable self-check for the WS-E
-- escalation marker table (ISI-7958). Same discipline as the 0047/0048
-- companions: plain SQL, loud ASSERTs, wrapped in BEGIN/ROLLBACK so it
-- leaves no residue.
--
--     psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/0001_coord_schema.sql
--          ... -f db/migrations/0049_ceo_escalation.sql
--          -f db/migrations/0049_ceo_escalation_test.sql

BEGIN;

-- (1) The table exists with the at-most-once constraint keys NOT NULL.
DO $$
DECLARE
    t text;
    n text;
BEGIN
    SELECT data_type INTO t FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='ceo_escalation' AND column_name='work_item_id';
    ASSERT t = 'uuid', format('expected coord.ceo_escalation.work_item_id uuid, found %s', coalesce(t,'<absent>'));

    SELECT is_nullable INTO n FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='ceo_escalation' AND column_name='kind';
    ASSERT n = 'NO', format('expected kind NOT NULL (the conflict guard keys on it), found is_nullable=%s', coalesce(n,'<absent>'));

    SELECT is_nullable INTO n FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='ceo_escalation' AND column_name='digest_item_id';
    ASSERT n = 'YES', format('expected digest_item_id nullable (backfilled inside the same settle), found is_nullable=%s', coalesce(n,'<absent>'));
END $$;

-- (2) An escalation round-trip: first writer gets the row back, the
-- re-entry conflicts on (work_item_id, run_id, kind) and writes nothing, a
-- different run of the same item escalates again, and the human board card
-- (backlog, no requested_agent) is insertable — the WS-E surface shape.
DO $$
DECLARE
    item  uuid;
    card  uuid;
    runid uuid := '44444444-4444-4444-4444-444444444444';
    first uuid;
    again uuid;
    rows  int;
BEGIN
    INSERT INTO coord.work_item (project_id, title, state, created_by)
    VALUES ('33333333-3333-3333-3333-333333333333', 'wse ceo selfcheck', 'todo', 'selfcheck')
    RETURNING id INTO item;

    -- The human digest card: 'backlog', no requested_agent — the WS-E shape.
    INSERT INTO coord.work_item (project_id, parent_id, title, body, state, created_by, source)
    VALUES ('33333333-3333-3333-3333-333333333333', item, 'CEO digest — outcomes awaiting your decision', 'wse selfcheck', 'backlog', 'selfcheck', 'board')
    RETURNING id INTO card;

    INSERT INTO coord.ceo_escalation
           (work_item_id, run_id, project_id, from_agent, kind, brief, digest_item_id)
    VALUES (item, runid, '33333333-3333-3333-3333-333333333333', 'ic-ceo', 'done', '{"did":["run succeeded"]}'::jsonb, card)
    RETURNING id INTO first;
    ASSERT first IS NOT NULL, 'first writer must get the marker row back';

    INSERT INTO coord.ceo_escalation
           (work_item_id, run_id, project_id, from_agent, kind, brief)
    VALUES (item, runid, '33333333-3333-3333-3333-333333333333', 'ic-ceo', 'done', '{"did":["run succeeded"]}'::jsonb)
    ON CONFLICT (work_item_id, run_id, kind) DO NOTHING
    RETURNING id INTO again;
    ASSERT again IS NULL, 'the re-entry must conflict and return no row (at-most-once)';

    -- A different run of the same item escalates again: the guard is per
    -- (item, run, kind), never per item.
    INSERT INTO coord.ceo_escalation
           (work_item_id, run_id, project_id, from_agent, kind, brief)
    VALUES (item, '55555555-5555-5555-5555-555555555555', '33333333-3333-3333-3333-333333333333', 'ic-ceo', 'pr', '{"did":["pr opened"]}'::jsonb);
    SELECT count(*) INTO rows FROM coord.ceo_escalation WHERE work_item_id = item;
    ASSERT rows = 2, format('expected 2 escalations (done + pr, the duplicate folded), found %s', rows);
END $$;

ROLLBACK;

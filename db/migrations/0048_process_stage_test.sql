-- 0048_process_stage_test.sql — runnable self-check for the WS-C stage
-- marker table (ISI-7957). Same discipline as the 0047 companion: plain SQL,
-- loud ASSERTs, wrapped in BEGIN/ROLLBACK so it leaves no residue.
--
--     psql "$DATABASE_URL" -v ON_ERROR_STOP=1 -f db/migrations/0001_coord_schema.sql
--          ... -f db/migrations/0047_upward_handoff.sql
--          ... -f db/migrations/0048_process_stage.sql
--          -f db/migrations/0048_process_stage_test.sql

BEGIN;

-- (1) The table exists with the at-most-once constraint keys NOT NULL.
DO $$
DECLARE
    t text;
    n text;
BEGIN
    SELECT data_type INTO t FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='process_stage' AND column_name='chain_root_id';
    ASSERT t = 'uuid', format('expected coord.process_stage.chain_root_id uuid, found %s', coalesce(t,'<absent>'));

    SELECT is_nullable INTO n FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='process_stage' AND column_name='stage';
    ASSERT n = 'NO', format('expected stage NOT NULL (the conflict guard keys on it), found is_nullable=%s', coalesce(n,'<absent>'));

    SELECT is_nullable INTO n FROM information_schema.columns
     WHERE table_schema='coord' AND table_name='process_stage' AND column_name='run_id';
    ASSERT n = 'NO', format('expected run_id NOT NULL (provenance), found is_nullable=%s', coalesce(n,'<absent>'));
END $$;

-- (2) An advance round-trip: first writer gets the row back, the re-entry
-- conflicts on (chain_root_id, manager, stage) and writes nothing.
DO $$
DECLARE
    item  uuid;
    wake  uuid;
    runid uuid := '44444444-4444-4444-4444-444444444444';
    first uuid;
    again uuid;
    rows  int;
BEGIN
    INSERT INTO coord.work_item (project_id, title, state, created_by)
    VALUES ('33333333-3333-3333-3333-333333333333', 'wsc root selfcheck', 'todo', 'selfcheck')
    RETURNING id INTO item;

    INSERT INTO coord.work_item (project_id, parent_id, title, state, created_by)
    VALUES ('33333333-3333-3333-3333-333333333333', item, 'wsc wake selfcheck', 'todo', 'selfcheck')
    RETURNING id INTO wake;

    INSERT INTO coord.process_stage
           (chain_root_id, manager, stage, work_item_id, run_id, dispatched_to)
    VALUES (item, 'ic-mgr', 'code', wake, runid, 'ic-rev')
    RETURNING id INTO first;
    ASSERT first IS NOT NULL, 'first writer must get the marker row back';

    INSERT INTO coord.process_stage
           (chain_root_id, manager, stage, work_item_id, run_id, dispatched_to)
    VALUES (item, 'ic-mgr', 'code', wake, runid, 'ic-rev')
    ON CONFLICT (chain_root_id, manager, stage) DO NOTHING
    RETURNING id INTO again;
    ASSERT again IS NULL, 'the re-entry must conflict and return no row (at-most-once)';

    -- A different stage of the same chain, and the same stage of a different
    -- manager, both advance: the guard is keyed per (chain, manager, stage).
    INSERT INTO coord.process_stage
           (chain_root_id, manager, stage, work_item_id, run_id, dispatched_to)
    VALUES (item, 'ic-mgr', 'review', wake, runid, 'ic-test');
    INSERT INTO coord.process_stage
           (chain_root_id, manager, stage, work_item_id, run_id, dispatched_to)
    VALUES (item, 'ic-big', 'code', wake, runid, 'ic-other');
    SELECT count(*) INTO rows FROM coord.process_stage WHERE chain_root_id = item;
    ASSERT rows = 3, format('expected 3 markers (code/review for ic-mgr, code for ic-big), found %s', rows);
END $$;

ROLLBACK;

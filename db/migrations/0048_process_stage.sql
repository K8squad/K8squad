-- 0048_process_stage.sql — the WS-C process engine's at-most-once stage
-- marker table (ISI-7957, plan rev 3).
--
-- WHY: when a manager's run settles a completion hand-off wake (WS-B, the
-- 0047 spine), the engine advances the manager's WS-A Process (Role.Spec.
-- Process) to the next stage and push-addresses the next-stage work item to
-- the report whose role owns it. Exactly one advance per (chain root,
-- manager, stage) may ever dispatch — duplicate wakes, re-drives and
-- concurrent settles must converge on the first writer and stay silent
-- no-ops, so nothing loops or fans out. The marker row IS the guard:
-- UNIQUE (chain_root_id, manager, stage), written by
-- INSERT ... ON CONFLICT DO NOTHING + RETURNING inside the SAME settle
-- transaction that mints the next-stage item (the 0047 at-most-once
-- discipline).
--
-- chain_root_id is the process chain's root work item (the parent walk);
-- manager is the advancing manager agent; stage is the COMPLETED stage's
-- name (unique in the Role's Process, the map key); work_item_id/run_id are
-- the wake item and the manager run that produced the advance (provenance);
-- dispatched_to is the next-stage owner the advance push-addressed. The row
-- count for one chain_root_id is also the per-chain hop budget's counter.
--
-- Forward-only (the 001 discipline): a new table touches no existing row;
-- there is no down migration, a mistake is corrected by a new file.
CREATE TABLE coord.process_stage (
    id            uuid        PRIMARY KEY DEFAULT gen_random_uuid(),
    chain_root_id uuid        NOT NULL REFERENCES coord.work_item(id) ON DELETE RESTRICT,
    manager       text        NOT NULL,
    stage         text        NOT NULL,
    work_item_id  uuid        NOT NULL REFERENCES coord.work_item(id) ON DELETE RESTRICT,
    run_id        uuid        NOT NULL,
    dispatched_to text        NOT NULL,
    marked_at     timestamptz NOT NULL DEFAULT now(),
    CONSTRAINT process_stage_once UNIQUE (chain_root_id, manager, stage)
);

CREATE INDEX idx_process_stage_root ON coord.process_stage (chain_root_id, marked_at DESC);

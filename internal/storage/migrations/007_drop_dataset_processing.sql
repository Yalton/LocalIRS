-- dataset_processing was the catch-up checkpoint for datasets received from
-- the external collector (migration 003). Since LocalIRS runs its own sweeps
-- (migration 006) no code reads or writes it, and the external collector is
-- being retired (operator, 2026-11-15), so the table goes.
--
-- Rolling back to a binary from before migration 006 no longer works on this
-- schema: that binary needs the table. To run one anyway, recreate the table
-- from 003_dataset_processing.sql first; its rows were only a checkpoint and
-- need no restore.
DROP TABLE IF EXISTS dataset_processing;

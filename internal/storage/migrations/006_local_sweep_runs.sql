-- LocalIRS now runs its own sweeps instead of receiving them from an external
-- collector. Everything here is additive, and every existing row is left as
-- it is.
--
-- dataset_id holds the external dataset id of rows written before this
-- change. It becomes nullable and is never written again; rows written from
-- now on carry run_id, the id of the local sweep run (sweep_runs.id) that
-- produced them. The read API reports COALESCE(dataset_id, run_id) under its
-- existing "dataset_id" name, so every row still answers with one id.
--
-- Rolling back to a binary from before this migration works on this schema
-- as it is: that binary writes dataset_id on every row it touches, which the
-- constraints below accept, and it reads a NULL dataset_id as the all-zero
-- UUID. To have it report the run id for those rows instead, run this once
-- before starting it (see README, "Rolling back"):
--
--   UPDATE findings            SET dataset_id = run_id WHERE dataset_id IS NULL;
--   UPDATE container_inventory SET dataset_id = run_id WHERE dataset_id IS NULL;

ALTER TABLE sweeps ALTER COLUMN dataset_id DROP NOT NULL;
ALTER TABLE sweeps ADD COLUMN run_id UUID UNIQUE;
ALTER TABLE sweeps ADD CONSTRAINT sweeps_origin_check
    CHECK (dataset_id IS NOT NULL OR run_id IS NOT NULL);

ALTER TABLE findings ALTER COLUMN dataset_id DROP NOT NULL;
ALTER TABLE findings ADD COLUMN run_id UUID;
ALTER TABLE findings ADD CONSTRAINT findings_origin_check
    CHECK (dataset_id IS NOT NULL OR run_id IS NOT NULL);

ALTER TABLE finding_events ADD COLUMN run_id UUID;

ALTER TABLE container_inventory ALTER COLUMN dataset_id DROP NOT NULL;
ALTER TABLE container_inventory ADD COLUMN run_id UUID;
ALTER TABLE container_inventory ADD CONSTRAINT container_inventory_origin_check
    CHECK (dataset_id IS NOT NULL OR run_id IS NOT NULL);

-- One row per finished run of a sweep command, whatever its result. A run
-- whose command failed or timed out has a row here and none in sweeps, which
-- is how a failed collection stays visible. status:
--   ok      the command exited 0 and its document was ingested
--   invalid the command exited 0 but its document did not parse (the sweeps
--           row with outcome 'invalid' has the same run_id)
--   failed  the command could not start, exited non-zero, printed more than
--           the output limit, or its document could not be stored
--   timeout the command ran past its timeout and was stopped
CREATE TABLE sweep_runs (
    id           UUID PRIMARY KEY,
    sweep        TEXT        NOT NULL,
    started_at   TIMESTAMPTZ NOT NULL,
    finished_at  TIMESTAMPTZ NOT NULL,
    status       TEXT        NOT NULL,
    exit_code    INTEGER,
    output_bytes BIGINT      NOT NULL DEFAULT 0,
    error        TEXT,
    CONSTRAINT sweep_runs_status_check CHECK (status IN ('ok', 'invalid', 'failed', 'timeout'))
);

CREATE INDEX sweep_runs_recent_idx ON sweep_runs (sweep, started_at DESC);

-- A marker is separate from sweeps because Phase 1a rows predate evaluation.
-- A dataset can therefore be present in sweeps while still needing the first
-- post-Phase-1a startup to process it. The unique dataset id makes replay
-- harmless, while the source and collection timestamp provide the ordered
-- checkpoint used when LocalIRS catches up from Paimon.
CREATE TABLE dataset_processing (
    source_id   UUID NOT NULL,
    dataset_id  UUID PRIMARY KEY,
    received_at TIMESTAMPTZ NOT NULL,
    processed_at TIMESTAMPTZ NOT NULL,
    CONSTRAINT dataset_processing_source_dataset_unique UNIQUE (source_id, dataset_id)
);

CREATE INDEX dataset_processing_checkpoint_idx
    ON dataset_processing (source_id, received_at DESC, dataset_id DESC);

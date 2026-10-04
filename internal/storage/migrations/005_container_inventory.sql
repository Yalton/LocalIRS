-- The latest container list per host, from the fast sweep's container_state
-- check: which image each container runs and which Compose project started
-- it. Ancilla reads it to say where an image runs and how to update it. A
-- host's rows are replaced on every sweep whose container_state check
-- succeeded; a blind or unreachable host keeps its last list, and
-- updated_at says how old it is.
CREATE TABLE container_inventory (
    host_id             UUID        NOT NULL REFERENCES hosts (id) ON DELETE CASCADE,
    name                TEXT        NOT NULL,
    state               TEXT        NOT NULL DEFAULT '',
    image               TEXT        NOT NULL DEFAULT '',
    image_id            TEXT        NOT NULL DEFAULT '',
    compose_project     TEXT        NOT NULL DEFAULT '',
    compose_working_dir TEXT        NOT NULL DEFAULT '',
    compose_service     TEXT        NOT NULL DEFAULT '',
    dataset_id          UUID        NOT NULL,
    updated_at          TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (host_id, name)
);

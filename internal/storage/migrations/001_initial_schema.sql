-- LocalIRS lives in its own schema so it can share a PostgreSQL instance with
-- Paimon without either service's migrations, table names, or backups
-- entangling the other. The search_path in LOCALIRS_DATABASE_URL selects it.
--
-- The schema itself is NOT created here. ApplyMigrations creates it before
-- this file runs, because the bookkeeping table it uses to decide whether
-- this file has already run has to live somewhere, and it cannot live in a
-- schema that does not exist yet. See ApplyMigrations's comment for why that
-- ordering is load-bearing.

-- A host is a thing that gets swept. It is seeded from the committed Ansible
-- inventory rather than the Proxmox API: the inventory IS the list of what
-- Ansible targets, so it cannot disagree with what actually gets swept, and
-- LocalIRS can start when Proxmox cannot be reached. Proxmox enrichment
-- arrives with the checks that need VMID and node placement.
CREATE TABLE hosts (
    id            UUID PRIMARY KEY,
    name          TEXT        NOT NULL UNIQUE,
    kind          TEXT        NOT NULL,
    enabled       BOOLEAN     NOT NULL DEFAULT TRUE,
    first_seen_at TIMESTAMPTZ NOT NULL,
    last_seen_at  TIMESTAMPTZ NOT NULL,
    CONSTRAINT hosts_kind_check CHECK (kind IN ('guest', 'node', 'standalone'))
);

-- One row per sweep payload LocalIRS ingested. dataset_id is unique because a
-- subscription delivers at least once: a redelivered notification must update
-- the existing row rather than record a second sweep that never happened.
CREATE TABLE sweeps (
    id          UUID PRIMARY KEY,
    sweep       TEXT        NOT NULL,
    dataset_id  UUID        NOT NULL UNIQUE,
    received_at TIMESTAMPTZ NOT NULL,
    host_count  INTEGER     NOT NULL,
    outcome     TEXT        NOT NULL,
    error       TEXT,
    CONSTRAINT sweeps_outcome_check CHECK (outcome IN ('ok', 'partial', 'invalid'))
);

CREATE INDEX sweeps_recent_idx ON sweeps (sweep, received_at DESC);

-- What one host reported in one sweep. Only a hash of the check block is
-- stored, not the block itself: Paimon already holds the payload byte-exactly
-- and every finding will cite its dataset_id, so duplicating the content here
-- would be a second copy free to drift from the one the audit trail points at.
-- The hash is enough for the per-host change detection the spec requires.
CREATE TABLE sweep_hosts (
    sweep_id      UUID    NOT NULL REFERENCES sweeps (id) ON DELETE CASCADE,
    host_id       UUID    NOT NULL REFERENCES hosts (id) ON DELETE CASCADE,
    reachable     BOOLEAN NOT NULL,
    checks_sha256 CHAR(64) NOT NULL,
    PRIMARY KEY (sweep_id, host_id)
);

CREATE INDEX sweep_hosts_host_idx ON sweep_hosts (host_id);

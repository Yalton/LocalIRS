CREATE TABLE findings (
    finding_id       TEXT PRIMARY KEY,
    host_id          UUID NOT NULL REFERENCES hosts(id),
    check_name       TEXT NOT NULL,
    subject          TEXT NOT NULL,
    severity         TEXT NOT NULL CHECK (severity IN ('critical', 'warning', 'info')),
    lifecycle_status TEXT NOT NULL CHECK (lifecycle_status IN ('new', 'ongoing', 'resolved')),
    disposition      TEXT NOT NULL DEFAULT 'active' CHECK (disposition IN ('active', 'acked', 'suppressed')),
    first_seen       TIMESTAMPTZ NOT NULL,
    last_seen        TIMESTAMPTZ NOT NULL,
    resolved_at      TIMESTAMPTZ,
    evidence         JSONB NOT NULL,
    dataset_id       UUID NOT NULL,
    ack_note         TEXT,
    suppress_until   TIMESTAMPTZ
);

CREATE INDEX findings_active_host_check_idx
    ON findings (host_id, check_name)
    WHERE lifecycle_status IN ('new', 'ongoing');

CREATE INDEX findings_listing_idx
    ON findings (severity, host_id, check_name, subject);

CREATE TABLE finding_events (
    id           BIGSERIAL PRIMARY KEY,
    finding_id   TEXT NOT NULL REFERENCES findings(finding_id) ON DELETE CASCADE,
    event_type   TEXT NOT NULL,
    from_status  TEXT,
    to_status    TEXT,
    occurred_at  TIMESTAMPTZ NOT NULL,
    dataset_id   UUID,
    note         TEXT
);

CREATE INDEX finding_events_flapping_idx
    ON finding_events (finding_id, event_type, occurred_at DESC);

CREATE TABLE finding_rule_state (
    host_id       UUID NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    check_name    TEXT NOT NULL,
    subject       TEXT NOT NULL,
    restart_count INTEGER NOT NULL CHECK (restart_count >= 0),
    updated_at    TIMESTAMPTZ NOT NULL,
    PRIMARY KEY (host_id, check_name, subject)
);

CREATE TABLE suppressions (
    id              UUID PRIMARY KEY,
    host_pattern    TEXT NOT NULL DEFAULT '*',
    check_pattern   TEXT NOT NULL DEFAULT '*',
    subject_pattern TEXT NOT NULL DEFAULT '*',
    expires_at      TIMESTAMPTZ,
    note            TEXT NOT NULL,
    created_at      TIMESTAMPTZ NOT NULL
);

-- The ntfy notifier's progress: the highest finding_events id it has
-- delivered, so a restart does not send the same alert again. One row per
-- notifier name; a missing row means nothing has been delivered yet.
CREATE TABLE notifier_watermarks (
    name          TEXT        PRIMARY KEY,
    last_event_id BIGINT      NOT NULL CHECK (last_event_id >= 0),
    updated_at    TIMESTAMPTZ NOT NULL
);

-- What the phone has been told, one row per finding: the problem's start, when
-- a message about it last went out, and when it was closed (the "it is over"
-- message went out, or none was due). The notifier compares these rows with
-- the open findings, so nothing is lost while a message is held back. This
-- replaces the watermark in notifier_watermarks; that table stays so the
-- previous version can still run after a rollback.
CREATE TABLE notifier_alerts (
    name         TEXT        NOT NULL,
    finding_id   TEXT        NOT NULL REFERENCES findings (finding_id) ON DELETE CASCADE,
    since        TIMESTAMPTZ NOT NULL,
    last_sent_at TIMESTAMPTZ NOT NULL,
    closed_at    TIMESTAMPTZ,
    PRIMARY KEY (name, finding_id)
);

CREATE INDEX notifier_alerts_open_idx ON notifier_alerts (name) WHERE closed_at IS NULL;

-- Everything the watermark had already passed counts as told, so the first
-- start of this version does not send it all again. A suppressed finding is
-- left out: it was never sent, and it is due when its suppression ends.
INSERT INTO notifier_alerts (name, finding_id, since, last_sent_at)
SELECT w.name, f.finding_id, ev.occurred_at, now()
FROM findings f
JOIN LATERAL (
    SELECT e.id, e.occurred_at FROM finding_events e
    WHERE e.finding_id = f.finding_id AND e.event_type IN ('new', 'reopened', 'severity_changed')
    ORDER BY e.id DESC LIMIT 1
) ev ON true
JOIN notifier_watermarks w ON ev.id <= w.last_event_id
WHERE f.severity = 'critical'
  AND f.lifecycle_status IN ('new', 'ongoing')
  AND f.disposition <> 'suppressed';

-- The checks proxmox_backup_stale and proxmox_storage are gone: a separate
-- backup checker covers both. No sweep reports on them any more, so nothing
-- would ever close the findings they left open. Close them here.
--
-- The phone is not told. "It is over" would be wrong: the check ended, not
-- necessarily the problem.
WITH retired AS (
    UPDATE findings f
    SET lifecycle_status = 'resolved', resolved_at = now()
    FROM (
        SELECT finding_id, lifecycle_status FROM findings
        WHERE check_name IN ('proxmox_backup_stale', 'proxmox_storage')
          AND lifecycle_status IN ('new', 'ongoing')
        FOR UPDATE
    ) before
    WHERE f.finding_id = before.finding_id
    RETURNING f.finding_id, before.lifecycle_status AS from_status
), told AS (
    UPDATE notifier_alerts SET closed_at = now()
    WHERE closed_at IS NULL AND finding_id IN (SELECT finding_id FROM retired)
)
INSERT INTO finding_events (finding_id, event_type, from_status, to_status, occurred_at, note)
SELECT finding_id, 'resolved', from_status, 'resolved', now(), 'LocalIRS no longer runs this check'
FROM retired;

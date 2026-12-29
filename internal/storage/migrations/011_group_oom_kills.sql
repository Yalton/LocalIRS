-- One oom_kill finding now covers every kill of a program on a host in the
-- last day; its subject is the program. Before, each kill was a finding of its
-- own, with the subject PROGRAM@TIME. The next sweep closes those by itself,
-- but it would also open the new finding for a kill the phone already knows
-- about, and send that again. So carry over the critical ones that were told.
-- Kills at a container's own limit are warnings, which are never sent.
CREATE TEMPORARY TABLE told_kills ON COMMIT DROP AS
SELECT DISTINCT ON (a.name, f.host_id, split_part(f.subject, '@', 1))
       a.name, a.since, a.last_sent_at,
       f.host_id, f.first_seen, f.last_seen, f.evidence, f.dataset_id, f.run_id,
       split_part(f.subject, '@', 1) AS process,
       -- The same as finding.IDFor.
       encode(sha256(uuid_send(f.host_id) || '\x00'::bytea || convert_to('oom_kill', 'UTF8') || '\x00'::bytea
           || convert_to(split_part(f.subject, '@', 1), 'UTF8')), 'hex') AS finding_id
FROM notifier_alerts a
JOIN findings f ON f.finding_id = a.finding_id
WHERE a.closed_at IS NULL
  AND f.check_name = 'oom_kill'
  AND f.subject LIKE '%@%'
  AND f.severity = 'critical'
  AND f.lifecycle_status IN ('new', 'ongoing')
ORDER BY a.name, f.host_id, split_part(f.subject, '@', 1), a.last_sent_at DESC;

INSERT INTO findings (finding_id, host_id, check_name, subject, severity, lifecycle_status, first_seen, last_seen, evidence, dataset_id, run_id)
SELECT DISTINCT ON (finding_id) finding_id, host_id, 'oom_kill', process, 'critical', 'ongoing', first_seen, last_seen, evidence, dataset_id, run_id
FROM told_kills
ON CONFLICT (finding_id) DO NOTHING;

INSERT INTO finding_events (finding_id, event_type, to_status, occurred_at, note)
SELECT DISTINCT ON (finding_id) finding_id, 'new', 'new', first_seen, 'Grouped: one finding per program instead of one per kill'
FROM told_kills;

INSERT INTO notifier_alerts (name, finding_id, since, last_sent_at)
SELECT name, finding_id, since, last_sent_at FROM told_kills
ON CONFLICT (name, finding_id) DO NOTHING;

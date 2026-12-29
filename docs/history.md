# History

- **2026-08-30** -- The first version. An external store, Paimon, ran the
  sweeps and called LocalIRS.
- **2026-11-15** -- LocalIRS runs the sweeps itself. `POST /webhooks/paimon` is
  gone, and rows from before carry that store's id as `dataset_id`.
- **2026-12-11** -- The Matrix Alerts room, which used to get the disk
  findings, was removed. LocalIRS sends its messages through ntfy.
- **2026-12-29** -- Messages for important services, with an "it is over"
  (`playbooks/alerts.yml`). The Proxmox backup and storage checks are gone; a
  separate checker covers them. Image findings moved to a report of their own.

`docs/superpowers/` holds the plans and designs from the time they were
written. They are not kept up to date.

## Rolling back past migration 009

A build from before migration 009 still runs on the migrated schema. It reads
`notifier_watermarks`, which newer builds leave as it was, so it sends again
every critical finding that started after the upgrade and is still open.

## Rolling back to a build that collected through Paimon

Migration 006 is additive, and the previous binary runs against the migrated
schema: every row it writes has a `dataset_id`, which the new constraints
accept, and its migration runner ignores a migration it does not know.

Migration 007 drops `dataset_processing`, the table that binary used as its
catch-up checkpoint, because Paimon is being retired (operator, 2026-11-15).
The previous binary does not run without it. To roll back anyway, recreate
the table first by running the statements in
`internal/storage/migrations/003_dataset_processing.sql`; its rows were only
a checkpoint, so an empty table is enough.

One thing differs. For a finding or container that a local run wrote, the
previous binary reads the empty `dataset_id` as the all-zero UUID
(`00000000-0000-0000-0000-000000000000`) until its own next sweep rewrites
the row. To have it report the run id instead, run this once before starting
it:

```sql
UPDATE findings            SET dataset_id = run_id WHERE dataset_id IS NULL;
UPDATE container_inventory SET dataset_id = run_id WHERE dataset_id IS NULL;
```

The previous binary also needs its `LOCALIRS_PAIMON_*` settings, a running
Paimon with the two sources enabled, and its unit's dependency on
`paimon.service` back. `TestMigration006KeepsExistingRowsAndRollsBack`
exercises the upgrade and this rollback on existing data.

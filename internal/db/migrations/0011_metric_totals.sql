-- Persistent metric counters (M7): /metrics exposes these from the database,
-- so they survive restarts and agree across instances. labels are the label
-- values joined with "|" (see internal/metrics).
CREATE TABLE metric_totals (
    name   text NOT NULL,
    labels text NOT NULL DEFAULT '',
    value  double precision NOT NULL DEFAULT 0,
    PRIMARY KEY (name, labels)
);

-- Start from what the database still knows (counts since installation,
-- minus purged or pruned history).
INSERT INTO metric_totals (name, labels, value)
SELECT 'archiver_sync_runs_total', status, count(*) FROM sync_runs WHERE status <> 'running' GROUP BY status
UNION ALL
SELECT 'archiver_restore_jobs_total', status, count(*) FROM restore_jobs WHERE status IN ('done','partial','failed','canceled') GROUP BY status
UNION ALL
SELECT 'archiver_restore_items_total', 'written', coalesce(sum(written), 0) FROM restore_jobs
UNION ALL
SELECT 'archiver_restore_items_total', 'failed', coalesce(sum(failed), 0) FROM restore_jobs
UNION ALL
SELECT 'archiver_exports_total', '', count(*) FROM audit_log WHERE action = 'export'
UNION ALL
SELECT 'archiver_notifications_total', c.kind || '|' || d.status, count(*)
    FROM notification_deliveries d JOIN notification_channels c ON c.id = d.channel_id WHERE d.status IN ('sent','failed') GROUP BY 2;

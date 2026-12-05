// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"time"

	"github.com/jackc/pgx/v5"
)

// AccountMetric is one account's archive counters for /metrics.
type AccountMetric struct {
	ID          int64
	Email       string
	Enabled     bool
	Failures    int
	LastSuccess *time.Time
	Items       int64
	Deleted     int64
	Versions    int64
}

// ArchiveMetrics returns per-account counters (aggregated in one pass each).
func (s *Store) ArchiveMetrics(ctx context.Context) ([]AccountMetric, error) {
	rows, err := s.Pool.Query(ctx, `SELECT a.id, a.email, a.enabled, a.consecutive_failures,
		(SELECT max(r.finished_at) FROM sync_runs r WHERE r.account_id = a.id AND r.status = 'success'),
		coalesce(x.items, 0), coalesce(x.deleted, 0), coalesce(y.versions, 0)
		FROM archive_accounts a
		LEFT JOIN (SELECT c.account_id, count(*) AS items, count(*) FILTER (WHERE i.deleted_at IS NOT NULL) AS deleted
			FROM items i JOIN collections c ON c.id = i.collection_id GROUP BY 1) x ON x.account_id = a.id
		LEFT JOIN (SELECT c.account_id, count(*) AS versions FROM item_versions v JOIN items i ON i.id = v.item_id
			JOIN collections c ON c.id = i.collection_id GROUP BY 1) y ON y.account_id = a.id
		ORDER BY a.id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AccountMetric, error) {
		var m AccountMetric
		return m, r.Scan(&m.ID, &m.Email, &m.Enabled, &m.Failures, &m.LastSuccess, &m.Items, &m.Deleted, &m.Versions)
	})
}

// OpsCounts are instance-wide health numbers (dashboard and /metrics).
type OpsCounts struct {
	Guards            int // collections with withheld deletions
	PendingDeliveries int
	FailedChannels    int // enabled channels whose latest finished delivery failed
	FailingAccounts   int // enabled accounts whose last run failed
}

// Ops returns the instance health numbers.
func (s *Store) Ops(ctx context.Context) (OpsCounts, error) {
	var o OpsCounts
	err := s.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM deletion_guards),
		(SELECT count(*) FROM notification_deliveries WHERE status = 'pending'),
		(SELECT count(*) FROM notification_channels c WHERE c.enabled AND (SELECT d.status FROM notification_deliveries d
			WHERE d.channel_id = c.id AND d.status <> 'pending' ORDER BY d.id DESC LIMIT 1) = 'failed'),
		(SELECT count(*) FROM archive_accounts WHERE enabled AND consecutive_failures > 0)`).
		Scan(&o.Guards, &o.PendingDeliveries, &o.FailedChannels, &o.FailingAccounts)
	return o, err
}

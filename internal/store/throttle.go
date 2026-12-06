// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"time"
)

// ThrottleFailures returns the database time and, per key, the latest
// failure times (ascending, at most limit) within window. Using the
// database clock keeps all instances consistent.
func (s *Store) ThrottleFailures(ctx context.Context, keys []string, window time.Duration, limit int) (time.Time, map[string][]time.Time, error) {
	rows, err := s.Pool.Query(ctx, `SELECT k, now(), coalesce((SELECT array_agg(at ORDER BY at) FROM (
			SELECT at FROM login_failures f WHERE f.key = k AND f.at > now() - make_interval(secs => $2::bigint)
			ORDER BY at DESC LIMIT $3) x), '{}')
		FROM unnest($1::text[]) k`, keys, int64(window/time.Second), limit)
	if err != nil {
		return time.Time{}, nil, err
	}
	defer rows.Close()
	var now time.Time
	out := map[string][]time.Time{}
	for rows.Next() {
		var k string
		var ts []time.Time
		if err := rows.Scan(&k, &now, &ts); err != nil {
			return now, nil, err
		}
		out[k] = ts
	}
	return now, out, rows.Err()
}

// ThrottleFail records one failure for each key.
func (s *Store) ThrottleFail(ctx context.Context, keys ...string) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO login_failures (key) SELECT unnest($1::text[])`, keys)
	return err
}

// ThrottleReset forgets the failures of key (after a success).
func (s *Store) ThrottleReset(ctx context.Context, key string) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM login_failures WHERE key = $1`, key)
	return err
}

// DeleteOldThrottle removes failures older than window.
func (s *Store) DeleteOldThrottle(ctx context.Context, window time.Duration) (int64, error) {
	tag, err := s.Pool.Exec(ctx, `DELETE FROM login_failures WHERE at <= now() - make_interval(secs => $1::bigint)`, int64(window/time.Second))
	return tag.RowsAffected(), err
}

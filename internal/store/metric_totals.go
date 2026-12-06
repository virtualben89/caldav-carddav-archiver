// SPDX-License-Identifier: AGPL-3.0-only

package store

import "context"

// AddMetricTotal adds v to a persistent metric counter (metrics.Sink).
func (s *Store) AddMetricTotal(ctx context.Context, name, labels string, v float64) error {
	_, err := s.Pool.Exec(ctx, `INSERT INTO metric_totals (name, labels, value) VALUES ($1, $2, $3)
		ON CONFLICT (name, labels) DO UPDATE SET value = metric_totals.value + excluded.value`, name, labels, v)
	return err
}

// MetricTotals returns all persistent counters: name -> labels -> value.
func (s *Store) MetricTotals(ctx context.Context) (map[string]map[string]float64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT name, labels, value FROM metric_totals`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]map[string]float64{}
	for rows.Next() {
		var n, l string
		var v float64
		if err := rows.Scan(&n, &l, &v); err != nil {
			return nil, err
		}
		if out[n] == nil {
			out[n] = map[string]float64{}
		}
		out[n][l] = v
	}
	return out, rows.Err()
}

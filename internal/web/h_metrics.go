// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"bytes"
	"context"
	"crypto/subtle"
	"net/http"
	"runtime"
	"strconv"
	"sync"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// metricsCache keeps the archive counters for a short while: they count
// rows of the whole archive, so frequent scrapes must not repeat that.
// shortcut: one shared 30 s cache; make it configurable if anyone scrapes faster.
type metricsCache struct {
	mu     sync.Mutex
	at     time.Time
	accs   []store.AccountMetric
	ops    store.OpsCounts
	totals map[string]map[string]float64 // persistent counters
}

func (s *Server) cachedMetrics(ctx context.Context) ([]store.AccountMetric, store.OpsCounts, map[string]map[string]float64, error) {
	c := &s.mcache
	c.mu.Lock()
	defer c.mu.Unlock()
	if time.Since(c.at) < 30*time.Second {
		return c.accs, c.ops, c.totals, nil
	}
	accs, err := s.st.ArchiveMetrics(ctx)
	if err != nil {
		return nil, c.ops, nil, err
	}
	ops, err := s.st.Ops(ctx)
	if err != nil {
		return nil, ops, nil, err
	}
	totals, err := s.st.MetricTotals(ctx)
	if err != nil {
		return nil, ops, nil, err
	}
	c.accs, c.ops, c.totals, c.at = accs, ops, totals, time.Now()
	return accs, ops, totals, nil
}

// MetricsHandler serves the Prometheus text exposition. With a token
// configured every request needs "Authorization: Bearer <token>".
func (s *Server) MetricsHandler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		if tok := s.opts.MetricsToken; tok != "" {
			got := r.Header.Get("Authorization")
			if subtle.ConstantTimeCompare([]byte(got), []byte("Bearer "+tok)) != 1 {
				w.Header().Set("WWW-Authenticate", `Bearer realm="metrics"`)
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
		}
		var b bytes.Buffer
		if err := s.writeMetrics(r.Context(), &b); err != nil {
			s.opts.Logger.Error("metrics failed", "err", err)
			http.Error(w, "metrics unavailable", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		_, _ = w.Write(b.Bytes())
	})
}

func (s *Server) writeMetrics(ctx context.Context, b *bytes.Buffer) error {
	metrics.Header(b, "archiver_build_info", "Build information.", "gauge")
	metrics.Sample(b, "archiver_build_info", [][2]string{{"version", s.opts.Version}, {"goversion", runtime.Version()}}, 1)
	metrics.Default.Write(b, true) // persistent counters come from the database below

	if s.opts.Scheduler != nil {
		metrics.Header(b, "archiver_scheduler_active", "Accounts queued or syncing in this process.", "gauge")
		metrics.Sample(b, "archiver_scheduler_active", nil, float64(len(s.opts.Scheduler.Status().Active)))
	}
	ps := s.st.Pool.Stat()
	for _, m := range []struct {
		name, help string
		v          float64
	}{
		{"archiver_db_pool_max_conns", "Maximum database connections.", float64(ps.MaxConns())},
		{"archiver_db_pool_total_conns", "Open database connections.", float64(ps.TotalConns())},
		{"archiver_db_pool_acquired_conns", "Database connections in use.", float64(ps.AcquiredConns())},
		{"archiver_db_pool_idle_conns", "Idle database connections.", float64(ps.IdleConns())},
	} {
		metrics.Header(b, m.name, m.help, "gauge")
		metrics.Sample(b, m.name, nil, m.v)
	}

	accs, ops, totals, err := s.cachedMetrics(ctx)
	if err != nil {
		return err
	}
	for _, c := range metrics.Default.Persistent() {
		c.WriteValues(b, totals[c.Name])
	}
	for _, m := range []struct {
		name, help string
		v          int
	}{
		{"archiver_withheld_deletion_collections", "Collections with deletions withheld by the safety guard.", ops.Guards},
		{"archiver_notifications_pending", "Queued notification deliveries.", ops.PendingDeliveries},
		{"archiver_notification_channels_failing", "Enabled channels whose latest delivery failed.", ops.FailedChannels},
	} {
		metrics.Header(b, m.name, m.help, "gauge")
		metrics.Sample(b, m.name, nil, float64(m.v))
	}
	jobs, err := s.st.RestoreJobCounts(ctx)
	if err != nil {
		return err
	}
	metrics.Header(b, "archiver_restore_jobs", "Restore jobs by status (all time).", "gauge")
	for _, st := range store.JobStatuses {
		metrics.Sample(b, "archiver_restore_jobs", [][2]string{{"status", st}}, float64(jobs[st]))
	}
	labels := func(a store.AccountMetric) [][2]string {
		l := [][2]string{{"account_id", strconv.FormatInt(a.ID, 10)}}
		if s.opts.MetricsAccountLabels == "email" {
			l = append(l, [2]string{"email", a.Email})
		}
		return l
	}
	per := []struct {
		name, help string
		v          func(store.AccountMetric) (float64, bool)
	}{
		{"archiver_account_items", "Archived items per account (including deleted).", func(a store.AccountMetric) (float64, bool) { return float64(a.Items), true }},
		{"archiver_account_deleted_items", "Items deleted on the server per account.", func(a store.AccountMetric) (float64, bool) { return float64(a.Deleted), true }},
		{"archiver_account_versions", "Archived versions per account.", func(a store.AccountMetric) (float64, bool) { return float64(a.Versions), true }},
		{"archiver_account_consecutive_failures", "Failed sync runs in a row per account.", func(a store.AccountMetric) (float64, bool) { return float64(a.Failures), true }},
		{"archiver_account_enabled", "1 if the account is synced.", func(a store.AccountMetric) (float64, bool) {
			if a.Enabled {
				return 1, true
			}
			return 0, true
		}},
		{"archiver_account_last_success_timestamp_seconds", "Unix time of the last successful sync per account.", func(a store.AccountMetric) (float64, bool) {
			if a.LastSuccess == nil {
				return 0, false
			}
			return float64(a.LastSuccess.Unix()), true
		}},
	}
	for _, m := range per {
		metrics.Header(b, m.name, m.help, "gauge")
		for _, a := range accs {
			if v, ok := m.v(a); ok {
				metrics.Sample(b, m.name, labels(a), v)
			}
		}
	}
	return nil
}

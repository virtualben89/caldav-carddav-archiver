// SPDX-License-Identifier: AGPL-3.0-only

// Package metrics is a minimal Prometheus text exposition (format 0.0.4)
// for the few counters and one histogram this program needs; gauges read
// from the database are written by the HTTP handler at scrape time. No
// client library: a few dozen lines instead of a dependency tree.
package metrics

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// CounterVec is a counter with labels. A persistent counter also sends
// every increment to Sink (the database, see store.AddMetricTotal) and is
// exposed from the database, so it survives restarts and is the same on
// every instance; the others count in this process only.
type CounterVec struct {
	Name, Help string
	Labels     []string
	Persistent bool

	mu   sync.Mutex
	vals map[string]float64
}

// NewCounterVec creates a counter (it is registered in Default).
func NewCounterVec(name, help string, labels ...string) *CounterVec {
	c := &CounterVec{Name: name, Help: help, Labels: labels, vals: map[string]float64{}}
	Default.add(c)
	return c
}

// Sink persists increments of persistent counters; labels are the label
// values joined with "|". Set by the program when a database is configured
// (nil: process-local only, e.g. in tests).
var Sink func(name, labels string, v float64)

// newPersistent creates a persistent counter.
func newPersistent(name, help string, labels ...string) *CounterVec {
	c := NewCounterVec(name, help, labels...)
	c.Persistent = true
	return c
}

// Add adds v for the label values (in Labels order).
func (c *CounterVec) Add(v float64, values ...string) {
	c.mu.Lock()
	c.vals[strings.Join(values, "\xff")] += v
	c.mu.Unlock()
	if s := Sink; c.Persistent && s != nil && v != 0 {
		s(c.Name, strings.Join(values, "|"), v)
	}
}

// WriteValues writes the counter with values from the database (labels
// joined with "|", as passed to Sink).
func (c *CounterVec) WriteValues(w io.Writer, vals map[string]float64) {
	Header(w, c.Name, c.Help, "counter")
	keys := make([]string, 0, len(vals))
	for k := range vals {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		var lv []string
		if len(c.Labels) > 0 {
			lv = strings.Split(k, "|")
		}
		Sample(w, c.Name, pairs(c.Labels, lv), vals[k])
	}
}

// Inc adds 1.
func (c *CounterVec) Inc(values ...string) { c.Add(1, values...) }

// Get returns the current value (tests).
func (c *CounterVec) Get(values ...string) float64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.vals[strings.Join(values, "\xff")]
}

func (c *CounterVec) write(w io.Writer) {
	Header(w, c.Name, c.Help, "counter")
	c.mu.Lock()
	keys := make([]string, 0, len(c.vals))
	for k := range c.vals {
		keys = append(keys, k)
	}
	slices.Sort(keys)
	for _, k := range keys {
		var lv []string
		if len(c.Labels) > 0 {
			lv = strings.Split(k, "\xff")
		}
		Sample(w, c.Name, pairs(c.Labels, lv), c.vals[k])
	}
	c.mu.Unlock()
}

// Histogram is a histogram without labels.
type Histogram struct {
	Name, Help string
	Buckets    []float64

	mu     sync.Mutex
	counts []uint64
	sum    float64
	count  uint64
}

// NewHistogram creates a histogram (registered in Default).
func NewHistogram(name, help string, buckets ...float64) *Histogram {
	h := &Histogram{Name: name, Help: help, Buckets: buckets, counts: make([]uint64, len(buckets))}
	Default.add(h)
	return h
}

// Observe records one value.
func (h *Histogram) Observe(v float64) {
	h.mu.Lock()
	for i, b := range h.Buckets {
		if v <= b {
			h.counts[i]++
		}
	}
	h.sum += v
	h.count++
	h.mu.Unlock()
}

func (h *Histogram) write(w io.Writer) {
	Header(w, h.Name, h.Help, "histogram")
	h.mu.Lock()
	for i, b := range h.Buckets {
		Sample(w, h.Name+"_bucket", [][2]string{{"le", formatFloat(b)}}, float64(h.counts[i]))
	}
	Sample(w, h.Name+"_bucket", [][2]string{{"le", "+Inf"}}, float64(h.count))
	Sample(w, h.Name+"_sum", nil, h.sum)
	Sample(w, h.Name+"_count", nil, float64(h.count))
	h.mu.Unlock()
}

type writer interface{ write(io.Writer) }

// Persistent lists the persistent counters (exposed from the database).
func (r *Registry) Persistent() []*CounterVec {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []*CounterVec
	for _, m := range r.ms {
		if c, ok := m.(*CounterVec); ok && c.Persistent {
			out = append(out, c)
		}
	}
	return out
}

// Registry holds the process metrics in registration order.
type Registry struct {
	mu sync.Mutex
	ms []writer
}

// Default is the process registry.
var Default = &Registry{}

func (r *Registry) add(m writer) {
	r.mu.Lock()
	r.ms = append(r.ms, m)
	r.mu.Unlock()
}

// Write writes all registered metrics; with fromDB the persistent counters
// are left out (the caller writes them with WriteValues).
func (r *Registry) Write(w io.Writer, fromDB ...bool) {
	r.mu.Lock()
	ms := slices.Clone(r.ms)
	r.mu.Unlock()
	for _, m := range ms {
		if c, ok := m.(*CounterVec); ok && c.Persistent && len(fromDB) > 0 && fromDB[0] {
			continue
		}
		m.write(w)
	}
}

// Metrics shared by the packages that update them. Persistent (database,
// all instances, survive restarts): sync runs, notifications, exports,
// retention, restore jobs and items. Process-local: login failures and the
// sync duration histogram.
var (
	SyncRuns      = newPersistent("archiver_sync_runs_total", "Finished account sync runs by status.", "status")
	SyncDuration  = NewHistogram("archiver_sync_duration_seconds", "Duration of account sync runs (this process).", 1, 5, 15, 30, 60, 120, 300, 600, 1800)
	Notifications = newPersistent("archiver_notifications_total", "Notification delivery attempts by channel type and result (sent, retry, failed).", "type", "result")
	LoginFailures = NewCounterVec("archiver_login_failures_total", "Failed web logins (password or second factor) in this process.")
	Exports       = newPersistent("archiver_exports_total", "ZIP exports started (web and CLI).")
	RetentionDel  = newPersistent("archiver_retention_deleted_total", "Rows removed by retention runs by kind (versions, items).", "kind")
	RestoreJobs   = newPersistent("archiver_restore_jobs_total", "Finished restore jobs by status (done, partial, failed, canceled).", "status")
	RestoreItems  = newPersistent("archiver_restore_items_total", "Restore item writes by result (written, failed).", "result")
)

// Header writes HELP and TYPE lines.
func Header(w io.Writer, name, help, typ string) {
	_, _ = fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", name, strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(help), name, typ)
}

// Sample writes one sample line with escaped label values.
func Sample(w io.Writer, name string, labels [][2]string, v float64) {
	var b strings.Builder
	b.WriteString(name)
	if len(labels) > 0 {
		b.WriteByte('{')
		for i, l := range labels {
			if i > 0 {
				b.WriteByte(',')
			}
			b.WriteString(l[0] + `="` + escape(l[1]) + `"`)
		}
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(formatFloat(v))
	b.WriteByte('\n')
	_, _ = io.WriteString(w, b.String())
}

var labelEscaper = strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)

func escape(s string) string { return labelEscaper.Replace(s) }

func pairs(names, values []string) [][2]string {
	out := make([][2]string, 0, len(names))
	for i, n := range names {
		v := ""
		if i < len(values) {
			v = values[i]
		}
		out = append(out, [2]string{n, v})
	}
	return out
}

func formatFloat(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

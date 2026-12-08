// SPDX-License-Identifier: AGPL-3.0-only

package metrics

import (
	"bufio"
	"bytes"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"testing"
)

// sampleRE matches a text-format sample line: name{labels} value.
var sampleRE = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{([a-zA-Z_][a-zA-Z0-9_]*="(\\.|[^"\\])*"(,[a-zA-Z_][a-zA-Z0-9_]*="(\\.|[^"\\])*")*)?\})? (\S+)$`)

// Parse checks the exposition format and returns sample values by line key.
func Parse(t *testing.T, text string) map[string]float64 {
	t.Helper()
	out := map[string]float64{}
	typed := map[string]string{}
	sc := bufio.NewScanner(strings.NewReader(text))
	for sc.Scan() {
		line := sc.Text()
		switch {
		case strings.HasPrefix(line, "# HELP "):
		case strings.HasPrefix(line, "# TYPE "):
			f := strings.Fields(line)
			if len(f) != 4 || typed[f[2]] != "" {
				t.Fatalf("bad or duplicate TYPE: %q", line)
			}
			typed[f[2]] = f[3]
		default:
			m := sampleRE.FindStringSubmatch(line)
			if m == nil {
				t.Fatalf("bad sample line: %q", line)
			}
			base := strings.TrimSuffix(strings.TrimSuffix(strings.TrimSuffix(m[1], "_bucket"), "_sum"), "_count")
			if typed[m[1]] == "" && typed[base] == "" {
				t.Fatalf("sample without TYPE: %q", line)
			}
			v, err := strconv.ParseFloat(m[len(m)-1], 64)
			if err != nil {
				t.Fatalf("bad value: %q", line)
			}
			out[m[1]+m[2]] = v
		}
	}
	return out
}

func TestExposition(t *testing.T) {
	r := &Registry{}
	c := &CounterVec{Name: "x_total", Help: "with \\ and\nnewline", Labels: []string{"a", "b"}, vals: map[string]float64{}}
	h := &Histogram{Name: "d_seconds", Help: "h", Buckets: []float64{1, 5}, counts: make([]uint64, 2)}
	r.add(c)
	r.add(h)
	c.Inc("1", `quo"te\back`+"\nnl")
	c.Add(2.5, "2", "")
	h.Observe(0.5)
	h.Observe(3)
	h.Observe(10)
	var b bytes.Buffer
	r.Write(&b)
	Sample(&b, "g", nil, 4)
	got := Parse(t, "# TYPE g gauge\n"+b.String())
	want := map[string]float64{
		`x_total{a="1",b="quo\"te\\back\nnl"}`: 1, `x_total{a="2",b=""}`: 2.5,
		`d_seconds_bucket{le="1"}`: 1, `d_seconds_bucket{le="5"}`: 2, `d_seconds_bucket{le="+Inf"}`: 3,
		`d_seconds_sum`: 13.5, `d_seconds_count`: 3, `g`: 4,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v\n%s", k, got[k], v, b.String())
		}
	}
	if !strings.Contains(b.String(), `# HELP x_total with \\ and\nnewline`) {
		t.Fatal("help not escaped")
	}
	// The process registry renders and parses too.
	var d bytes.Buffer
	SyncRuns.Inc("success")
	LoginFailures.Inc()
	Default.Write(&d)
	if got := Parse(t, d.String()); got[`archiver_sync_runs_total{status="success"}`] < 1 || got[`archiver_login_failures_total`] < 1 {
		t.Fatal(d.String())
	}
}

func TestPersistentCounters(t *testing.T) {
	var got []string
	Sink = func(name, labels string, v float64) { got = append(got, fmt.Sprintf("%s %s %g", name, labels, v)) }
	defer func() { Sink = nil }()
	Notifications.Inc("gotify", "sent")
	RestoreItems.Add(3, "written")
	LoginFailures.Inc() // process-local
	if strings.Join(got, ";") != "archiver_notifications_total gotify|sent 1;archiver_restore_items_total written 3" {
		t.Fatalf("sink: %q", got)
	}
	var b bytes.Buffer
	Default.Write(&b, true)
	if strings.Contains(b.String(), "archiver_notifications_total") || !strings.Contains(b.String(), "archiver_login_failures_total") {
		t.Fatal(b.String())
	}
	b.Reset()
	Notifications.WriteValues(&b, map[string]float64{"ntfy|failed": 2})
	if p := Parse(t, b.String()); p[`archiver_notifications_total{type="ntfy",result="failed"}`] != 2 {
		t.Fatal(b.String())
	}
	if len(Default.Persistent()) != 6 {
		t.Fatalf("%d persistent counters", len(Default.Persistent()))
	}
}

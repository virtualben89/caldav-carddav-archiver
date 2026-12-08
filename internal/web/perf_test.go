// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration && perf

package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// TestPerf seeds a large archive (default 20 accounts, 200k items, ~600k
// versions, 15k sync runs, 100k audit entries) into a throwaway database
// and measures the main pages through the real handler chain (p50/p95 over
// PERF_RUNS requests after warm-up). Run:
//
//	go test -tags 'integration perf' -run TestPerf -v -timeout 60m ./internal/web/
//
// PERF_ITEMS scales the archive, PERF_ONLY (regexp) selects measurements,
// PERF_EXPLAIN=1 logs plans of statements over 100 ms to the Postgres log. Results are documented in docs/performance.md.
func TestPerf(t *testing.T) {
	items := envInt("PERF_ITEMS", 200000)
	runs := envInt("PERF_RUNS", 20)
	e := newEnv(t)
	ctx := context.Background()
	_, adminSecret := e.createUser("admin", store.RoleAdmin, true)
	uid, _ := e.createUser("user", store.RoleUser, false)

	start := time.Now()
	seedLarge(t, e.st, items, uid)
	t.Logf("seeded in %s", time.Since(start).Round(time.Second))
	start = time.Now()
	cursor, done := int64(0), false
	for !done { // recurring events get their occurrences like after an upgrade
		var err error
		if cursor, _, done, err = e.st.ReextractBatch(ctx, cursor, 2000); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := e.st.Pool.Exec(ctx, "VACUUM ANALYZE"); err != nil {
		t.Fatal(err)
	}
	t.Logf("re-extracted + analyzed in %s", time.Since(start).Round(time.Second))
	var nItems, nVersions, nRuns, nAudit int
	_ = e.st.Pool.QueryRow(ctx, `SELECT (SELECT count(*) FROM items), (SELECT count(*) FROM item_versions),
		(SELECT count(*) FROM sync_runs), (SELECT count(*) FROM audit_log)`).Scan(&nItems, &nVersions, &nRuns, &nAudit)
	t.Logf("archive: %d items, %d versions, %d sync runs, %d audit entries", nItems, nVersions, nRuns, nAudit)

	if keep := os.Getenv("PERF_KEEP"); keep != "" { // copy the seeded archive for manual EXPLAIN (drop it afterwards!)
		var db string
		_ = e.st.Pool.QueryRow(ctx, "SELECT current_database()").Scan(&db)
		e.st.Pool.Close()
		admin, err := pgx.Connect(ctx, os.Getenv("ARCHIVER_TEST_DATABASE_URL"))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = admin.Close(ctx) }()
		// The test server and background goroutines still hold sessions; TEMPLATE needs none.
		if _, err := admin.Exec(ctx, "SELECT pg_terminate_backend(pid) FROM pg_stat_activity WHERE datname = $1 AND pid <> pg_backend_pid()", db); err != nil {
			t.Fatal(err)
		}
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+pgx.Identifier{keep}.Sanitize()+" TEMPLATE "+pgx.Identifier{db}.Sanitize()); err != nil {
			t.Fatal(err)
		}
		t.Skipf("seeded archive copied to database %s", keep)
	}
	if os.Getenv("PERF_EXPLAIN") != "" { // plans of statements > 100 ms go to the Postgres server log
		var db string
		_ = e.st.Pool.QueryRow(ctx, "SELECT current_database()").Scan(&db)
		for _, q := range []string{`ALTER DATABASE ` + db + ` SET session_preload_libraries = 'auto_explain'`,
			`ALTER DATABASE ` + db + ` SET auto_explain.log_min_duration = 100`, `ALTER DATABASE ` + db + ` SET auto_explain.log_analyze = on`} {
			if _, err := e.st.Pool.Exec(ctx, q); err != nil {
				t.Fatal(err)
			}
		}
		e.st.Pool.Reset()
	}
	only := regexp.MustCompile(os.Getenv("PERF_ONLY")) // "" matches all

	admin, user := e.client(), e.client()
	admin.loginTOTP("admin", adminSecret)
	if r := user.login("user"); r.path != "/" {
		t.Fatalf("user login: %s", r.path)
	}
	var bigCol, acc int64
	_ = e.st.Pool.QueryRow(ctx, `SELECT c.id, c.account_id FROM collections c JOIN items i ON i.collection_id = c.id
		WHERE c.kind = 'calendar' GROUP BY c.id ORDER BY count(*) DESC LIMIT 1`).Scan(&bigCol, &acc)
	csrf := csrfRE.FindStringSubmatch(admin.get("/profile").body)[1]

	type result struct {
		name     string
		p50, p95 time.Duration
		status   int
	}
	var results []result
	measure := func(name string, c *client, method, path string, form url.Values) {
		t.Helper()
		if !only.MatchString(name) {
			return
		}
		var ds []time.Duration
		status := 0
		for i := range runs + 3 {
			t0 := time.Now()
			r := c.do(method, path, form, nil)
			d := time.Since(t0)
			status = r.code
			if i >= 3 {
				ds = append(ds, d)
			}
		}
		slices.Sort(ds)
		res := result{name, ds[len(ds)/2], ds[min(len(ds)-1, (len(ds)*95+99)/100-1)], status}
		results = append(results, res)
		t.Logf("%-44s p50 %7.1f ms  p95 %7.1f ms  (HTTP %d)", name, ms(res.p50), ms(res.p95), status)
	}
	day := time.Now().AddDate(0, -3, 0).Format(time.DateOnly)
	measure("dashboard (admin)", admin, "GET", "/", nil)
	measure("dashboard (user, 5 accounts)", user, "GET", "/", nil)
	measure("archive accounts", admin, "GET", "/archive", nil)
	measure("admin accounts", admin, "GET", "/admin/accounts", nil)
	measure("archive account", admin, "GET", fmt.Sprintf("/archive/accounts/%d", acc), nil)
	measure("collection items, page 1", admin, "GET", fmt.Sprintf("/archive/collections/%d", bigCol), nil)
	measure("collection items, page 60", admin, "GET", fmt.Sprintf("/archive/collections/%d?page=60", bigCol), nil)
	measure("collection items, title filter", admin, "GET", fmt.Sprintf("/archive/collections/%d?q=Budget", bigCol), nil)
	measure("search common word (admin)", admin, "GET", "/search?q=Besprechung", nil)
	measure("search common word (user)", user, "GET", "/search?q=Termin", nil) // the user's accounts hold no "Besprechung"
	measure("search rare word", admin, "GET", "/search?q=Zahnarztpraxis", nil)
	measure("search prefix", admin, "GET", "/search?q=Bespr", nil)
	measure("search phrase", admin, "GET", "/search?q=%22Notizen+zu+Budget%22", nil)
	measure("search all versions", admin, "GET", "/search?q=Planung&scope=all", nil)
	measure("search trigram fallback", admin, "GET", "/search?q=Besprchung", nil)
	measure("search date range only (1 day)", admin, "GET", "/search?from="+day+"&to="+day, nil)
	measure("search word + date range (1 month)", admin, "GET", "/search?q=Termin&from="+day+"&to="+time.Now().AddDate(0, -2, 0).Format(time.DateOnly), nil)
	measure("audit log, first page", admin, "GET", "/admin/audit", nil)
	measure("audit log, action filter", admin, "GET", "/admin/audit?action=sync.run", nil)
	measure("audit log, text filter", admin, "GET", "/admin/audit?q=account-17", nil)
	measure("retention dry-run (30 days)", admin, "POST", fmt.Sprintf("/admin/accounts/%d/retention", acc),
		url.Values{"days": {"30"}, "csrf_token": {csrf}})

	// Point-in-time export of the largest collection: total streaming time.
	at := time.Now().AddDate(0, -6, 0).Format("2006-01-02T15:04")
	for i := range 3 {
		t0 := time.Now()
		req, _ := http.NewRequestWithContext(ctx, http.MethodPost, e.ts.URL+"/export",
			strings.NewReader(url.Values{"collection": {strconv.FormatInt(bigCol, 10)}, "at": {at}, "include_deleted": {"1"}, "csrf_token": {csrf}}.Encode()))
		req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
		resp, err := admin.c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		n, _ := io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		t.Logf("export collection %d at %s: %d bytes in %.0f ms (run %d, HTTP %d)", bigCol, at, n, ms(time.Since(t0)), i+1, resp.StatusCode)
	}
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func envInt(name string, def int) int {
	if n, err := strconv.Atoi(os.Getenv(name)); err == nil && n > 0 {
		return n
	}
	return def
}

// seedLarge builds the archive with SQL (fast) and realistic raw iCalendar:
// 20 accounts x (2 calendars + 1 address book), events in Europe/Berlin,
// every 10th event a weekly series (half of them open-ended), 1-5 versions
// per item, 5% deleted, 30 days of hourly sync runs and 100k audit entries.
func seedLarge(t *testing.T, st *store.Store, n int, userID int64) {
	t.Helper()
	ctx := context.Background()
	exec := func(q string, args ...any) {
		t.Helper()
		if _, err := st.Pool.Exec(ctx, q, args...); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
	exec(`INSERT INTO source_servers (kind, name, base_url) VALUES ('stalwart', 'perf', 'https://dav.example')`)
	exec(`INSERT INTO archive_accounts (server_id, email, auth_mode, username, secret_enc, secret_key_id, enabled, last_sync_at, last_status)
		SELECT s.id, 'account-' || g || '@example.com', 'app_password', 'account-' || g, '\x00'::bytea, 'k', true, now() - interval '20 minutes', 'success'
		FROM source_servers s, generate_series(1, 20) g`)
	exec(`INSERT INTO user_account_access (user_id, account_id) SELECT $1, id FROM archive_accounts ORDER BY id LIMIT 5`, userID)
	exec(`INSERT INTO collections (account_id, kind, href, display_name, components)
		SELECT a.id, k.kind, '/dav/' || a.id || '/' || k.name || '/', initcap(k.name), CASE WHEN k.kind = 'calendar' THEN '{VEVENT,VTODO}'::text[] ELSE '{}' END
		FROM archive_accounts a, (VALUES ('calendar','work'), ('calendar','private'), ('addressbook','contacts')) k(kind, name)`)
	exec(`CREATE TEMP TABLE w AS SELECT ARRAY['Besprechung','Termin','Projekt','Müller','Renée','Café','Budget','Planung','Arzt',
		'Geburtstag','Review','Sprint','Kunde','Angebot','Urlaub','Zahnarzt','Konferenz','Workshop','Abendessen','Telefonat','Jürgen',
		'Straßenfest','Übergabe','Öffnung'] AS w`)
	// items: every 5th a contact; calendars and address books by kind.
	exec(`INSERT INTO items (collection_id, href, uid, kind, first_seen_at)
		SELECT (SELECT c.id FROM collections c WHERE c.kind = CASE WHEN g % 5 = 0 THEN 'addressbook' ELSE 'calendar' END
				ORDER BY c.id OFFSET (g % CASE WHEN g % 5 = 0 THEN 20 ELSE 40 END) LIMIT 1),
			'/seed/' || g || CASE WHEN g % 5 = 0 THEN '.vcf' ELSE '.ics' END, 'seed-' || g,
			CASE WHEN g % 5 = 0 THEN 'contact' ELSE 'event' END, now() - interval '2 years'
		FROM generate_series(1, $1::int) g`, n)
	// versions: 1..5 per item (avg 3), fetched over the last two years.
	exec(`INSERT INTO item_versions (item_id, version_no, sha256, raw, fetched_at, summary, description, location, dtstart, dtend, rrule, fn, emails, org, occ)
		SELECT i.id, v, sha256(convert_to(i.id || '-' || v, 'UTF8')),
			CASE WHEN i.kind = 'contact' THEN
				E'BEGIN:VCARD\r\nVERSION:3.0\r\nUID:' || i.uid || E'\r\nFN:' || x.fn || E'\r\nEMAIL:person' || i.id || E'@example.com\r\nORG:' || x.w1 || E' GmbH\r\nEND:VCARD\r\n'
			ELSE
				E'BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//perf//EN\r\nBEGIN:VEVENT\r\nUID:' || i.uid || E'\r\nDTSTAMP:20260101T000000Z\r\n' ||
				'DTSTART;TZID=Europe/Berlin:' || to_char(x.st, 'YYYYMMDD"T"HH24MISS') || E'\r\nDTEND;TZID=Europe/Berlin:' ||
				to_char(x.st + interval '1 hour', 'YYYYMMDD"T"HH24MISS') || E'\r\nSUMMARY:' || x.summary || E'\r\nLOCATION:' || x.w2 || E'straße ' || (i.id % 200) ||
				E'\r\nDESCRIPTION:Notizen zu ' || x.w1 || ' und ' || x.w2 || '. ' || repeat('Lorem ipsum dolor sit amet. ', 12) || E'\r\n' ||
				CASE WHEN i.id % 10 = 1 THEN E'RRULE:FREQ=WEEKLY;BYDAY=MO\r\n' WHEN i.id % 10 = 2 THEN E'RRULE:FREQ=WEEKLY;COUNT=20\r\n' ELSE '' END ||
				E'END:VEVENT\r\nEND:VCALENDAR\r\n'
			END,
			now() - make_interval(days => (5 - v) * 120 + (i.id % 100)::int),
			CASE WHEN i.kind = 'event' THEN x.summary END,
			CASE WHEN i.kind = 'event' THEN 'Notizen zu ' || x.w1 || ' und ' || x.w2 || '. ' || repeat('Lorem ipsum dolor sit amet. ', 12) END,
			CASE WHEN i.kind = 'event' THEN x.w2 || 'straße ' || (i.id % 200) END,
			CASE WHEN i.kind = 'event' THEN (x.st AT TIME ZONE 'Europe/Berlin') END,
			CASE WHEN i.kind = 'event' THEN ((x.st + interval '1 hour') AT TIME ZONE 'Europe/Berlin') END,
			CASE WHEN i.id % 10 = 1 THEN 'FREQ=WEEKLY;BYDAY=MO' WHEN i.id % 10 = 2 THEN 'FREQ=WEEKLY;COUNT=20' END,
			CASE WHEN i.kind = 'contact' THEN x.fn END,
			CASE WHEN i.kind = 'contact' THEN ARRAY['person' || i.id || '@example.com'] ELSE '{}' END,
			CASE WHEN i.kind = 'contact' THEN x.w1 || ' GmbH' END,
			CASE WHEN i.kind = 'event' THEN tstzmultirange(tstzrange(x.st AT TIME ZONE 'Europe/Berlin', (x.st + interval '1 hour') AT TIME ZONE 'Europe/Berlin', '[]')) END
		FROM items i CROSS JOIN generate_series(1, 5) v, w,
		LATERAL (SELECT w.w[1 + (i.id * 7 + v) % 24] AS w1, w.w[1 + (i.id * 13 + v * 3) % 24] AS w2,
			w.w[1 + (i.id * 7 + v) % 24] || ' ' || w.w[1 + (i.id * 13 + v * 3) % 24] || ' ' || i.id AS summary,
			w.w[1 + (i.id * 5) % 24] || ' Person ' || i.id AS fn,
			timestamp '2024-06-03 08:00' + make_interval(days => (i.id % 1100)::int, hours => (i.id % 9)::int) AS st) x
		WHERE v <= 1 + i.id % 5`)
	exec(`UPDATE items SET current_version_id = m.id FROM (SELECT DISTINCT ON (item_id) item_id, id FROM item_versions
		ORDER BY item_id, version_no DESC) m WHERE m.item_id = items.id`)
	exec(`WITH d AS (UPDATE items SET deleted_at = now() - make_interval(days => (id % 300)::int) WHERE id % 20 = 0 RETURNING id, deleted_at)
		INSERT INTO item_deletions (item_id, deleted_at) SELECT id, deleted_at FROM d`)
	exec(`INSERT INTO sync_runs (account_id, started_at, finished_at, status, collections_seen, items_new, items_changed, items_deleted, items_unchanged)
		SELECT a.id, now() - make_interval(hours => h), now() - make_interval(hours => h) + interval '4 seconds',
			CASE WHEN h % 50 = 0 THEN 'failed' ELSE 'success' END, 3, h % 3, h % 2, 0, 3000
		FROM archive_accounts a, generate_series(1, 720) h`)
	exec(`INSERT INTO audit_log (ts, actor, action, target_type, target_id, details)
		SELECT now() - make_interval(mins => g), 'scheduler', CASE WHEN g % 10 = 0 THEN 'export' ELSE 'sync.run' END, 'account',
			((g % 20) + 1)::text, jsonb_build_object('account', 'account-' || ((g % 20) + 1), 'status', 'success', 'new', g % 3)
		FROM generate_series(1, 100000) g`)
}

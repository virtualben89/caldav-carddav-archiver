// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

func TestRestoreWebFlow(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	d := davtest.New("alice", "read-pw")
	defer d.Close()
	d.AddCollection(&davtest.Collection{Href: "/dav/cal/main/", Kind: "calendar", Name: "Main", Comps: []string{"VEVENT"}})
	d.Put("/dav/cal/main/", "a.ics", "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:a\r\nSUMMARY:Alpha\r\nORGANIZER:mailto:alice@x\r\nATTENDEE:mailto:bob@x\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	d.Put("/dav/cal/main/", "b.ics", "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:b\r\nSUMMARY:Beta\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	srv, _ := e.st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "fake", BaseURL: d.URL})
	acc, _ := e.st.CreateAccount(ctx, "test", e.box, store.Account{ServerID: srv, Email: "alice@example.com", AuthMode: "app_password", Username: "alice"}, "read-pw")
	log := slog.New(slog.DiscardHandler)
	sy := syncer.New(e.st, e.box, syncer.Options{Logger: log})
	if sum, err := sy.SyncAccount(ctx, acc, "test"); err != nil || sum.Status != "success" {
		t.Fatalf("sync %v %+v", err, sum)
	}
	eng := restore.New(e.st, e.box, sy.ServerSlot, restore.Options{Instance: "Test Archive", Logger: log})
	// A server with the engine (same store) for these routes.
	var err error
	e.srv, err = New(Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil)), Store: e.st, Box: e.box, Syncer: sy,
		Scheduler: &scheduler.Scheduler{Sync: func(context.Context, int64) error { return nil }}, Restore: eng,
		InstanceName: "Test Archive", SyncInterval: time.Hour, Location: time.UTC})
	if err != nil {
		t.Fatal(err)
	}
	e.srv.onMissing = func(lang, key string) { t.Errorf("missing translation %s:%s", lang, key) }
	e.ts.Close()
	e.ts = httptest.NewServer(e.srv.Handler())
	_, secret := e.createUser("admin", store.RoleAdmin, true)
	c := e.client()
	c.loginTOTP("admin", secret)

	cols, _ := e.st.VisibleCollections(ctx, adminView, acc)
	col := cols[0].ID
	items, _, _ := e.st.VisibleItems(ctx, adminView, col, store.ItemFilter{Limit: 10})
	accPage := fmt.Sprintf("/admin/accounts/%d", acc)

	// Form: default name, target select, strip scheduling on by default.
	r := c.get(fmt.Sprintf("/admin/restore/new?collection=%d", col))
	if r.code != 200 || !strings.Contains(r.body, `value="Restored-`) || !strings.Contains(r.body, `id="strip" name="strip" type="checkbox" value="1" checked`) {
		t.Fatalf("form %d", r.code)
	}
	// Selection from checkboxes (GET), unknown ids -> 404, no source -> 422.
	if r := c.get(fmt.Sprintf("/admin/restore/new?item=%d&item=%d", items[0].ID, items[1].ID)); r.code != 200 || !strings.Contains(r.body, `name="item" value=`) {
		t.Fatalf("selection form %d", r.code)
	}
	if r := c.get("/admin/restore/new?item=999999"); r.code != 404 {
		t.Fatalf("unknown item %d", r.code)
	}
	if r := c.get("/admin/restore/new"); r.code != 422 {
		t.Fatalf("no source %d", r.code)
	}

	// Preview without a restore credential: blocked with a link to the account.
	form := url.Values{"collection": {fmt.Sprint(col)}, "target": {fmt.Sprint(acc)}, "name": {"Restored <Main>"}, "strip": {"1"}}
	r = c.post(fmt.Sprintf("/admin/restore/new?collection=%d", col), "/admin/restore/preview", form)
	if r.code != 200 || !strings.Contains(r.body, "restore-h") || strings.Contains(r.body, `action="/admin/restore/start"`) {
		t.Fatalf("preview without credential %d", r.code)
	}
	// Starting anyway is refused.
	if r := c.post(accPage, "/admin/restore/start", form); r.code != 422 {
		t.Fatalf("start without credential %d", r.code)
	}

	// Set the restore credential (write-only) and test it.
	const writeSecret = "write-secret-Q7xZ" //nolint:gosec // test credential
	if r := c.post(accPage, fmt.Sprintf("/admin/accounts/%d/restore-credential", acc), url.Values{
		"restore_mode": {"app_password"}, "restore_username": {"alice"}, "restore_secret": {writeSecret}}); r.code != 200 || !strings.Contains(r.path, accPage) {
		t.Fatalf("credential %d %s", r.code, r.path)
	}
	// The fake server only accepts "read-pw": store that as write secret for the actual run.
	if err := e.st.SetRestoreCredential(ctx, "test", e.box, acc, "app_password", "alice", "read-pw"); err != nil {
		t.Fatal(err)
	}
	r = c.post(accPage, fmt.Sprintf("/admin/accounts/%d/restore-test", acc), url.Values{})
	if r.code != 200 || !strings.Contains(r.body, `class="flash ok"`) {
		t.Fatalf("restore test %d", r.code)
	}

	// Preview -> exact point in time in a hidden field -> start.
	r = c.post(fmt.Sprintf("/admin/restore/new?collection=%d", col), "/admin/restore/preview", form)
	m := regexp.MustCompile(`name="at_exact" value="([^"]+)"`).FindStringSubmatch(r.body)
	if r.code != 200 || m == nil || !strings.Contains(r.body, "Restored &lt;Main&gt;") || !strings.Contains(r.body, `action="/admin/restore/start"`) {
		t.Fatalf("preview %d", r.code)
	}
	if len(d.WriteLog()) != 0 {
		t.Fatal("preview wrote to the server")
	}
	start := url.Values{"collection": {fmt.Sprint(col)}, "target": {fmt.Sprint(acc)}, "name": {"Restored <Main>"}, "strip": {"1"}, "at_exact": {m[1]}}
	// Without CSRF token: refused, no job.
	if r := c.do("POST", "/admin/restore/start", start, nil); r.code != 403 {
		t.Fatalf("start without CSRF %d", r.code)
	}
	r = c.post(accPage, "/admin/restore/start", start)
	jm := regexp.MustCompile(`^/admin/restore/(\d+)$`).FindStringSubmatch(r.path)
	if r.code != 200 || jm == nil || !strings.Contains(r.body, "restore-progress") {
		t.Fatalf("start -> %d %s", r.code, r.path)
	}
	jobID, _ := strconv.ParseInt(jm[1], 10, 64)
	if err := eng.RunJob(ctx, jobID); err != nil {
		t.Fatal(err)
	}
	r = c.get(r.path)
	if !strings.Contains(r.body, "st-done") || strings.Contains(r.body, `hx-trigger="every 3s"`) || !strings.Contains(r.body, d.URL+"/dav/cal/") {
		t.Fatalf("job page: %s", r.body)
	}
	if r := c.get(fmt.Sprintf("/admin/restore/%d/progress", jobID)); r.code != 200 || strings.Contains(r.body, "<html") {
		t.Fatalf("progress fragment %d", r.code)
	}
	if r := c.get(fmt.Sprintf("/admin/restore/%d?failed=1", jobID)); !strings.Contains(r.body, "empty") {
		t.Fatal("failed filter")
	}
	if r := c.post(r.path, fmt.Sprintf("/admin/restore/%d/cancel", jobID), url.Values{}); !strings.Contains(r.body, "flash err") {
		t.Fatal("cancel of finished job not refused")
	}
	if r := c.get("/admin/restore?status=done"); !strings.Contains(r.body, fmt.Sprintf(`href="/admin/restore/%d"`, jobID)) {
		t.Fatal("jobs list")
	}
	if r := c.get("/admin/restore?status=failed"); strings.Contains(r.body, fmt.Sprintf(`href="/admin/restore/%d"`, jobID)) {
		t.Fatal("jobs filter")
	}
	if r := c.get("/admin/restore/999999"); r.code != 404 {
		t.Fatal("unknown job")
	}

	// Secrets: never rendered, logged in audit, or in the job.
	for _, p := range []string{accPage, "/admin/restore", fmt.Sprintf("/admin/restore/%d", jobID), "/admin/audit"} {
		if b := c.get(p).body; strings.Contains(b, writeSecret) || strings.Contains(b, "read-pw") {
			t.Fatalf("secret rendered on %s", p)
		}
	}
	var n int
	_ = e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE details::text LIKE '%write-secret%' OR details::text LIKE '%read-pw%'`).Scan(&n)
	if n != 0 {
		t.Fatal("secret in audit log")
	}
	_ = e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action IN ('restore.create','restore.start','restore.finish','account.restore_credential','account.restore_test')`).Scan(&n)
	if n != 6 { // credential set twice (web + test fixture)
		t.Fatalf("audit entries %d", n)
	}
	// The restored item carries SCHEDULE-AGENT=CLIENT; only safe requests were sent.
	for _, w := range d.WriteLog() {
		if (w.Method != "MKCALENDAR" && w.Method != "PUT") || (w.Method == "PUT" && w.Header.Get("If-None-Match") != "*") {
			t.Fatalf("unsafe request %s %s", w.Method, w.Path)
		}
		if w.Method == "PUT" && strings.Contains(w.Body, "UID:a") && !strings.Contains(w.Body, "ATTENDEE;SCHEDULE-AGENT=CLIENT:mailto:bob@x") {
			t.Fatalf("scheduling kept: %s", w.Body)
		}
	}
}

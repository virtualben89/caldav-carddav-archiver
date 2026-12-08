// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package web

import (
	"context"
	"encoding/csv"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func TestOpsRBACAndCSRF(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	ctx := context.Background()
	uid, _ := e.createUser("carol", store.RoleUser, false)
	_ = e.st.SetUserAccounts(ctx, "test", uid, []int64{s.acc[0]})
	_ = e.st.RecordGuard(ctx, s.col[0], "items", "safety guard", 3, 4, []string{"/cal/1.ics"})
	chID, err := e.st.CreateChannel(ctx, "test", e.box, store.Channel{Name: "g", Kind: "gotify", Enabled: true, MinSeverity: "info",
		Config: store.ChannelConfig{URL: "https://g.example"}}, store.ChannelSecrets{Token: "t"})
	if err != nil {
		t.Fatal(err)
	}
	c := e.client()
	c.login("carol")
	own := s.acc[0]
	for _, p := range []string{"/admin/guards", "/admin/notifications", "/admin/notifications/new?kind=smtp",
		fmt.Sprintf("/admin/notifications/%d", chID), "/admin/audit", "/admin/audit?action=login.success", "/admin/audit.csv"} {
		if r := c.get(p); r.code != 403 || strings.Contains(r.body, "safety guard") {
			t.Errorf("GET %s: %d", p, r.code)
		}
	}
	for _, p := range []string{"/admin/accounts/retest", fmt.Sprintf("/admin/accounts/%d/auth", own), fmt.Sprintf("/admin/accounts/%d/retention", own),
		fmt.Sprintf("/admin/accounts/%d/retention/run", own), fmt.Sprintf("/admin/accounts/%d/purge", own), "/admin/import/1/retest",
		fmt.Sprintf("/admin/guards/%d/apply", s.col[0]), fmt.Sprintf("/admin/guards/%d/keep", s.col[0]), "/admin/notifications/new",
		fmt.Sprintf("/admin/notifications/%d", chID), fmt.Sprintf("/admin/notifications/%d/delete", chID),
		fmt.Sprintf("/admin/notifications/%d/test", chID), "/admin/notifications/settings"} {
		form := url.Values{"confirm": {"alice@example.com"}, "days": {"1"}, "auth_mode": {"app_password"}, "username": {"x"},
			"secret": {"x"}, "name": {"x"}, "kind": {"gotify"}, "language": {"de"}, "threshold": {"1"}}
		if r := c.post("/profile", p, form); r.code != 403 {
			t.Errorf("POST %s: %d", p, r.code)
		}
	}
	if n := e.count(`SELECT count(*) FROM items`); n != 2 || e.count(`SELECT count(*) FROM notification_channels`) != 1 ||
		e.count(`SELECT count(*) FROM deletion_guards WHERE override IS NULL`) != 1 || e.count(`SELECT count(*) FROM notification_deliveries`) != 0 {
		t.Fatal("a user changed admin state")
	}
	// Users see their own security events only.
	admin := e.client()
	_, sec := e.createUser("root", store.RoleAdmin, true)
	admin.loginTOTP("root", sec)
	if r := c.get("/profile"); !strings.Contains(r.body, "Logged in") || strings.Count(r.body, "<td><time") > 4 {
		t.Fatal("own security events missing")
	}
	var rootID int64
	_ = e.st.Pool.QueryRow(ctx, `SELECT id FROM users WHERE username='root'`).Scan(&rootID)
	if evs, _ := e.st.SecurityEvents(ctx, uid, 50); len(evs) == 0 || slicesAny(evs, func(x store.AuditEntry) bool { return x.TargetID != fmt.Sprint(uid) }) {
		t.Fatalf("security events not scoped: %+v", evs)
	}

	// CSRF: admin POSTs without token or cross-origin are refused.
	for _, p := range []string{fmt.Sprintf("/admin/accounts/%d/purge", own), "/admin/notifications/new", fmt.Sprintf("/admin/guards/%d/apply", s.col[0])} {
		if r := admin.do(http.MethodPost, p, url.Values{"confirm": {"alice@example.com"}}, nil); r.code != 403 {
			t.Errorf("no token %s: %d", p, r.code)
		}
		if r := admin.do(http.MethodPost, p, url.Values{"confirm": {"alice@example.com"}}, map[string]string{"Origin": "https://evil.example"}); r.code != 403 {
			t.Errorf("cross-origin %s: %d", p, r.code)
		}
	}
	if e.count(`SELECT count(*) FROM items`) != 2 {
		t.Fatal("purged via CSRF")
	}
}

func slicesAny[T any](xs []T, f func(T) bool) bool {
	for _, x := range xs {
		if f(x) {
			return true
		}
	}
	return false
}

func (e *env) count(q string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.st.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func (e *env) admin() *client {
	e.t.Helper()
	_, sec := e.createUser("admin", store.RoleAdmin, true)
	c := e.client()
	c.loginTOTP("admin", sec)
	return c
}

func TestChannelFormSecrets(t *testing.T) {
	e := newEnv(t)
	c := e.admin()
	form := url.Values{"name": {"LAN Gotify"}, "kind": {"gotify"}, "enabled": {"1"}, "url": {"http://192.168.1.5:8080"},
		"token": {"gotify-secret-token-123"}, "priority": {"6"}, "min_severity": {"warning"}, "event": {"sync_failed", "guard_triggered", "bogus"}}
	r := c.post("/admin/notifications/new?kind=gotify", "/admin/notifications/new", form)
	if r.code != 200 || !strings.HasPrefix(r.path, "/admin/notifications/") || strings.Contains(r.body, "gotify-secret-token-123") ||
		!strings.Contains(r.body, "secrets stored") {
		t.Fatalf("create: %d %s", r.code, r.path)
	}
	page := r.path
	chs, _ := e.st.ListChannels(context.Background())
	if len(chs) != 1 || chs[0].Config.Priority != 6 || len(chs[0].Events) != 2 || chs[0].MinSeverity != "warning" {
		t.Fatalf("%+v", chs)
	}
	// Saving without a token keeps the stored one.
	form.Del("token")
	form.Set("name", "LAN Gotify 2")
	if r := c.post(page, page, form); r.code != 200 || r.path != page {
		t.Fatalf("update: %d", r.code)
	}
	ch, _ := e.st.GetChannel(context.Background(), chs[0].ID)
	if sec, _ := ch.Secrets(e.box); sec.Token != "gotify-secret-token-123" || ch.Name != "LAN Gotify 2" {
		t.Fatalf("token lost: %+v", sec)
	}
	// Validation errors never echo secrets back.
	bad := url.Values{"name": {"w"}, "kind": {"webhook"}, "url": {"ftp://x"}, "auth": {"bearer"}, "token": {"webhook-secret-999"}, "min_severity": {"info"}}
	if r := c.post("/admin/notifications/new", "/admin/notifications/new", bad); r.code != 422 || strings.Contains(r.body, "webhook-secret-999") {
		t.Fatalf("bad webhook: %d", r.code)
	}
	for _, f := range []url.Values{
		{"name": {"s"}, "kind": {"smtp"}, "host": {"mail.example"}, "port": {"587"}, "tls": {"starttls"}, "from": {"a@x"}, "to": {"b@x\nBcc: c@x"}, "min_severity": {"info"}},
		{"name": {"n"}, "kind": {"ntfy"}, "url": {"https://ntfy.sh"}, "topic": {"a b"}, "auth": {"none"}, "min_severity": {"info"}},
		{"name": {"h"}, "kind": {"webhook"}, "url": {"https://h.example"}, "auth": {"header"}, "header_name": {"Host"}, "header_value": {"x"}, "min_severity": {"info"}},
		{"name": {"h"}, "kind": {"webhook"}, "url": {"https://h.example"}, "auth": {"none"}, "sign": {"1"}, "min_severity": {"info"}},
	} {
		if r := c.post("/admin/notifications/new", "/admin/notifications/new", f); r.code != 422 {
			t.Errorf("accepted %v: %d", f, r.code)
		}
	}
	// Test notification: queued and audited; shows up in the delivery log.
	if r := c.post(page, page+"/test", nil); r.code != 200 || !strings.Contains(r.body, "Test notification queued") {
		t.Fatalf("test: %d", r.code)
	}
	if e.count(`SELECT count(*) FROM notification_deliveries`) != 1 || auditCount(t, e.st, "notify.test") != 1 {
		t.Fatal("test not queued")
	}
	var details string
	_ = e.st.Pool.QueryRow(context.Background(), `SELECT string_agg(details::text, ' ') FROM audit_log WHERE action LIKE 'notify.%'`).Scan(&details)
	if strings.Contains(details, "gotify-secret-token-123") {
		t.Fatal("secret in audit log")
	}
	// Notification settings.
	if r := c.post("/admin/notifications", "/admin/notifications/settings", url.Values{"language": {"de"}, "threshold": {"3"}}); r.code != 200 {
		t.Fatalf("settings: %d", r.code)
	}
	if l, _ := e.st.StringSetting(context.Background(), store.SettingNotifyLanguage, ""); l != "de" {
		t.Fatalf("language %q", l)
	}
	if r := c.post(page, page+"/delete", nil); r.code != 200 || e.count(`SELECT count(*) FROM notification_channels`) != 0 {
		t.Fatal("delete")
	}
}

func TestAuditPageAndCSV(t *testing.T) {
	e := newEnv(t)
	c := e.admin()
	ctx := context.Background()
	for i := range 60 {
		_ = store.Audit(ctx, e.st.Pool, "cli", "account.update", "account", fmt.Sprint(i), map[string]any{"n": i})
	}
	_ = store.Audit(ctx, e.st.Pool, "=HYPERLINK(\"http://evil\")", "+cmd", "@x", "-1", map[string]any{"note": "<script>alert(1)</script>"})
	r := c.get("/admin/audit")
	if r.code != 200 || strings.Contains(r.body, "<script>alert") || !strings.Contains(r.body, "&lt;script&gt;") || !strings.Contains(r.body, "Older") {
		t.Fatalf("audit page: %d", r.code)
	}
	r = c.get("/admin/audit?action=account.update&target_type=account&target_id=7")
	if strings.Count(r.body, "Account changed<div") != 1 {
		t.Fatalf("filter: %d", strings.Count(r.body, "Account changed<div"))
	}
	// Keyset paging: page 2 continues below the last id of page 1.
	p1, _, _ := e.st.AuditPage(ctx, store.AuditFilter{Action: "account.update"}, 50)
	p2, more, _ := e.st.AuditPage(ctx, store.AuditFilter{Action: "account.update", Before: p1[49].ID}, 50)
	if len(p2) != 10 || more || p2[0].ID >= p1[49].ID {
		t.Fatalf("paging: %d %v", len(p2), more)
	}
	if r := c.get("/admin/audit?from=2026-99-01"); r.code != 422 {
		t.Fatalf("bad date: %d", r.code)
	}
	if r := c.get("/admin/audit?from=2000-01-01&to=2000-01-02"); !strings.Contains(r.body, "No entries match") {
		t.Fatal("date range")
	}
	r = c.get("/admin/audit.csv?q=HYPERLINK")
	rows, err := csv.NewReader(strings.NewReader(r.body)).ReadAll()
	if err != nil || r.hdr.Get("Content-Type") != "text/csv; charset=utf-8" || !strings.HasPrefix(r.hdr.Get("Content-Disposition"), "attachment") {
		t.Fatalf("csv: %v %v", err, r.hdr)
	}
	if len(rows) != 2 || rows[1][2] != `'=HYPERLINK("http://evil")` || rows[1][3] != "'+cmd" || rows[1][4] != "'@x" || rows[1][5] != "'-1" {
		t.Fatalf("csv rows: %q", rows)
	}
	all := c.get("/admin/audit.csv")
	if n := strings.Count(all.body, "\n"); n < 62 {
		t.Fatalf("full csv: %d lines", n)
	}
	if auditCount(t, e.st, "audit.export") != 2 {
		t.Fatal("csv export not audited")
	}
}

func TestRetentionPurgeGuardUI(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	c := e.admin()
	ctx := context.Background()
	acc := s.acc[0]
	page := fmt.Sprintf("/admin/accounts/%d", acc)
	// Make version 1 old: a 1-day period would prune it.
	_, _ = e.st.Pool.Exec(ctx, `UPDATE item_versions SET fetched_at = now() - interval '10 days' WHERE item_id=$1`, s.item[0])
	r := c.post(page, page+"/retention", url.Values{"days": {"1"}})
	if r.code != 200 || !strings.Contains(r.body, "1 older version of existing items") || !strings.Contains(r.body, `name="confirm" value="1"`) {
		t.Fatalf("preview: %d", r.code)
	}
	if a, _ := e.st.GetAccount(ctx, acc); a.RetentionDays != 0 {
		t.Fatal("saved without confirmation")
	}
	if r := c.post(page, page+"/retention", url.Values{"days": {"1"}, "confirm": {"1"}}); r.code != 200 {
		t.Fatal(r.code)
	}
	if a, _ := e.st.GetAccount(ctx, acc); a.RetentionDays != 1 {
		t.Fatal("not saved")
	}
	if r := c.post(page, page+"/retention", url.Values{"days": {"0"}}); r.code != 422 {
		t.Fatalf("bad days: %d", r.code)
	}
	// Longer periods save without preview; run now prunes.
	if r := c.post(page, page+"/retention", url.Values{"days": {"5"}}); r.code != 200 || strings.Contains(r.body, "the next retention run deletes") {
		t.Fatal("longer period needed a preview")
	}
	if r := c.post(page, page+"/retention/run", nil); !strings.Contains(r.body, "Retention applied") {
		t.Fatal("run now")
	}
	if e.count(`SELECT count(*) FROM item_versions WHERE item_id=$1`, s.item[0]) != 1 {
		t.Fatal("old version not pruned")
	}
	if r := c.get("/export"); !strings.Contains(r.body, "exports before this point are no longer exact") {
		t.Fatal("export form misses the earliest point")
	}

	// Guard UI: list, approve.
	_ = e.st.RecordGuard(ctx, s.col[1], "items", "safety guard: 9 of 10", 9, 10, []string{"/cal/1.ics"})
	r = c.get("/admin/guards")
	if !strings.Contains(r.body, "safety guard: 9 of 10") || !strings.Contains(r.body, "Moved meeting bob@example.com") {
		t.Fatal("guard page")
	}
	if r := c.get("/"); !strings.Contains(r.body, "Deletions withheld in 1 collection") {
		t.Fatal("dashboard health")
	}
	if r := c.post("/admin/guards", fmt.Sprintf("/admin/guards/%d/apply", s.col[1]), nil); !strings.Contains(r.body, "the next sync applies") {
		t.Fatal("approve")
	}
	if _, ok, _ := e.st.GuardOverride(ctx, s.col[1]); !ok || auditCount(t, e.st, "guard.approve") != 1 {
		t.Fatal("override not stored")
	}
	if r := c.post("/admin/guards", "/admin/guards/999999/keep", nil); r.code != 404 {
		t.Fatalf("unknown guard: %d", r.code)
	}

	// Purge: confirmation must match.
	page2 := fmt.Sprintf("/admin/accounts/%d", s.acc[1])
	if r := c.post(page2, page2+"/purge", url.Values{"confirm": {"alice@example.com"}}); r.code != 422 {
		t.Fatalf("mismatch: %d", r.code)
	}
	if r := c.post(page2, page2+"/purge", url.Values{"confirm": {"BOB@example.com"}, "delete_account": {"1"}}); r.path != "/admin/accounts" {
		t.Fatalf("purge: %s", r.path)
	}
	if e.count(`SELECT count(*) FROM archive_accounts WHERE id=$1`, s.acc[1]) != 0 || e.count(`SELECT count(*) FROM items`) != 1 {
		t.Fatal("not purged")
	}
	// Settings: default and audit retention.
	if r := c.post("/admin/settings", "/admin/settings", url.Values{"retention_days": {"365"}, "audit_retention_days": {""}, "require_2fa": {"1"}}); r.code != 200 {
		t.Fatal(r.code)
	}
	if d, _ := e.st.IntSetting(ctx, store.SettingRetentionDays, 0); d != 365 {
		t.Fatalf("default retention %d", d)
	}
	if req, _ := e.st.BoolSetting(ctx, store.SettingRequire2FA); !req {
		t.Fatal("require 2fa lost")
	}
}

func TestAuthModeSwitch(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	c := e.admin()
	ctx := context.Background()
	page := fmt.Sprintf("/admin/accounts/%d", s.acc[0])
	// The seeded server has no service account: switching is refused.
	if r := c.post(page, page+"/auth", url.Values{"auth_mode": {"service_account"}, "username": {"alice@example.com"}}); r.code != 422 {
		t.Fatalf("no service account: %d", r.code)
	}
	acc, _ := e.st.GetAccount(ctx, s.acc[0])
	if err := e.st.SetServerServiceAccount(ctx, "test", e.box, acc.ServerID, "svc@example.com", "svc-pw"); err != nil {
		t.Fatal(err)
	}
	if r := c.post(page, page+"/auth", url.Values{"auth_mode": {"service_account"}, "username": {"alice@example.com"}, "secret": {"ignored"}}); r.code != 200 {
		t.Fatalf("to service: %d", r.code)
	}
	if acc, _ = e.st.GetAccount(ctx, s.acc[0]); !acc.UsesServerCredential() {
		t.Fatal("not using the service account")
	}
	if r := c.post(page, page+"/auth", url.Values{"auth_mode": {"app_password"}, "username": {"alice@example.com"}}); r.code != 422 {
		t.Fatal("app password without secret accepted")
	}
	if r := c.post(page, page+"/auth", url.Values{"auth_mode": {"app_password"}, "username": {"alice@example.com"}, "secret": {"new-app-pw"}}); r.code != 200 {
		t.Fatal("back to app password")
	}
	acc, _ = e.st.GetAccount(ctx, s.acc[0])
	if pw, err := acc.Secret(e.box); err != nil || pw != "new-app-pw" || acc.AuthMode != "app_password" {
		t.Fatal(err)
	}
	if auditCount(t, e.st, "account.auth_mode") != 2 {
		t.Fatal("not audited")
	}
	// Retest all failed: the stub syncer fails every DAV test.
	_, _ = e.st.Pool.Exec(ctx, `UPDATE archive_accounts SET last_status='failed', enabled=false`)
	r := c.post("/admin/accounts", "/admin/accounts/retest", url.Values{"enable": {"1"}})
	if r.code != 200 || !strings.Contains(r.body, "Retest results") || strings.Count(r.body, `badge st-failed">Test failed`) < 1 && !strings.Contains(r.body, "st-failed") {
		t.Fatalf("retest: %d", r.code)
	}
	if auditCount(t, e.st, "account.retest") != 1 || e.count(`SELECT count(*) FROM archive_accounts WHERE enabled`) != 0 {
		t.Fatal("retest audit / failed accounts enabled")
	}
}

func TestMetricsHTTP(t *testing.T) {
	e := newEnv(t)
	s := e.seed()
	ctx := context.Background()
	run, _ := e.st.StartRun(ctx, s.acc[0])
	_, _ = e.st.FinishRun(ctx, run, s.acc[0], "success", store.RunCounts{}, "")
	for _, mode := range []string{"id", "email"} {
		srv, err := New(Options{Logger: slog.New(slog.DiscardHandler), Store: e.st, Box: e.box, Syncer: stubSyncer{}, //nolint:gosec // test token
			Metrics: true, MetricsToken: "metrics-token-0123456789", MetricsAccountLabels: mode, Version: "1.2.3"})
		if err != nil {
			t.Fatal(err)
		}
		ts := httptest.NewServer(srv.Handler())
		get := func(tok string) (int, string) {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/metrics", nil)
			if tok != "" {
				req.Header.Set("Authorization", "Bearer "+tok)
			}
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = resp.Body.Close() }()
			b, _ := io.ReadAll(resp.Body)
			return resp.StatusCode, string(b)
		}
		if code, body := get(""); code != 401 || strings.Contains(body, "archiver_") {
			t.Fatalf("no token: %d", code)
		}
		if code, _ := get("wrong"); code != 401 {
			t.Fatalf("wrong token: %d", code)
		}
		code, body := get("metrics-token-0123456789")
		want := fmt.Sprintf(`archiver_account_versions{account_id="%d"} 2`, s.acc[0])
		if mode == "email" {
			want = fmt.Sprintf(`archiver_account_versions{account_id="%d",email="alice@example.com"} 2`, s.acc[0])
		}
		if code != 200 || !strings.Contains(body, want) || !strings.Contains(body, `archiver_build_info{version="1.2.3"`) ||
			!strings.Contains(body, "archiver_account_last_success_timestamp_seconds{") || !strings.Contains(body, "archiver_db_pool_max_conns ") ||
			!strings.Contains(body, "# TYPE archiver_sync_duration_seconds histogram") {
			t.Fatalf("%s: %d\n%s", mode, code, body)
		}
		if mode == "id" && strings.Contains(body, "alice@") {
			t.Fatal("e-mail label in id mode")
		}
		// Persistent counters come from the database: a fresh server (a
		// restarted process) reports what earlier processes counted.
		if mode == "id" {
			if err := e.st.AddMetricTotal(ctx, "archiver_notifications_total", "gotify|sent", 7); err != nil {
				t.Fatal(err)
			}
			if err := e.st.AddMetricTotal(ctx, "archiver_exports_total", "", 3); err != nil {
				t.Fatal(err)
			}
		} else {
			for _, w := range []string{`archiver_notifications_total{type="gotify",result="sent"} 7`, "archiver_exports_total 3",
				"# TYPE archiver_restore_items_total counter"} {
				if !strings.Contains(body, w) {
					t.Fatalf("persistent counter %q missing:\n%s", w, body)
				}
			}
		}
		ts.Close()
	}
	// Disabled by default: no /metrics route.
	if r := e.client().get("/metrics"); r.code != 404 {
		t.Fatalf("metrics enabled by default: %d", r.code)
	}
}

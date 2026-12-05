// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func scalar(t *testing.T, st *store.Store, q string, args ...any) int {
	t.Helper()
	var n int
	if err := st.Pool.QueryRow(context.Background(), q, args...).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

func ics(uid, summary string) []byte {
	return []byte("BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:" + uid + "\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
}

// snapshot returns href -> "summary-version" (or "-deleted") of the export state at T.
func snapshot(t *testing.T, st *store.Store, col int64, at time.Time) map[string]string {
	t.Helper()
	out := map[string]string{}
	err := st.ExportSnapshot(context.Background(), store.Viewer{Admin: true}, &at, func(sn *store.Snapshot) error {
		return sn.Items(context.Background(), col, true, func(it store.ExportItem) error {
			v := fmt.Sprint(it.VersionNo)
			if it.Deleted {
				v += "-deleted"
			}
			out[it.Href] = v
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	return out
}

// TestRetention builds a history with archive times in the past, then
// checks that retention keeps every current version, removes only what is
// not needed for points in time inside the window and that those points
// export exactly as before.
func TestRetention(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	box, _ := secrets.New(bytes.Repeat([]byte{3}, 32))
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "s", BaseURL: "https://dav.example"})
	acc, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: "r@example.com", AuthMode: "app_password", Username: "r"}, "pw")
	if err != nil {
		t.Fatal(err)
	}
	col, _ := st.UpsertCollection(ctx, acc, store.RemoteCollection{Kind: "calendar", Href: "/c/"})
	now := time.Now()
	day := func(n int) time.Time { return now.AddDate(0, 0, -n) }
	put := func(href, summary string, at time.Time) {
		t.Helper()
		if _, err := st.StoreBatch(ctx, col, []store.Fetched{{Href: href, ETag: summary, Data: ics(href, summary)}}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, st, `UPDATE item_versions SET fetched_at=$2 WHERE id=(SELECT current_version_id FROM items WHERE href=$1)`, href, at)
	}
	del := func(href string, at time.Time) {
		t.Helper()
		if _, err := st.MarkItemsDeleted(ctx, col, []string{href}); err != nil {
			t.Fatal(err)
		}
		mustExec(t, st, `UPDATE items SET deleted_at=$2 WHERE href=$1`, href, at)
		mustExec(t, st, `UPDATE item_deletions SET deleted_at=$2 WHERE item_id=(SELECT id FROM items WHERE href=$1) AND restored_at IS NULL`, href, at)
	}
	// a: v1 day 100, v2 day 60, v3 day 10 (current)  -> v1 prunable (superseded by v2 before cutoff 30), v2 needed at day 30..10
	put("a", "a1", day(100))
	put("a", "a2", day(60))
	put("a", "a3", day(10))
	// b: v1 day 90 only (current) -> kept
	put("b", "b1", day(90))
	// c: v1 day 80, deleted day 50 -> removed completely
	put("c", "c1", day(80))
	del("c", day(50))
	// d: v1 day 70, deleted day 5 -> kept (deleted inside the window)
	put("d", "d1", day(70))
	del("d", day(5))
	// e: v1 day 40, v2 day 35 (current, both before cutoff) -> v1 prunable
	put("e", "e1", day(40))
	put("e", "e2", day(35))

	points := []time.Time{day(30), day(20), day(7), day(1), now}
	before := map[time.Time]map[string]string{}
	for _, p := range points {
		before[p] = snapshot(t, st, col, p)
	}
	prev, err := st.RetentionPreview(ctx, acc, 30)
	if err != nil {
		t.Fatal(err)
	}
	if prev.Versions != 2 || prev.Items != 1 || prev.ItemVers != 1 {
		t.Fatalf("preview %+v", prev)
	}
	apply := func(days, batch int) (store.RetentionCounts, error) {
		for { // advisory locks are database-wide (parallel test packages)
			res, err := st.ApplyRetention(ctx, "scheduler", acc, days, batch)
			if !errors.Is(err, store.ErrBusy) {
				return res, err
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	res, err := apply(30, 1) // batch 1: exercises the loops
	if err != nil {
		t.Fatal(err)
	}
	if res != prev {
		t.Fatalf("applied %+v, preview %+v", res, prev)
	}
	// Present items are exact for every point in the window. Items deleted
	// before the cutoff are gone completely (documented: no longer in the
	// "include deleted" folder); later deletions stay visible.
	live := func(m map[string]string) string {
		maps.DeleteFunc(m, func(_, v string) bool { return strings.HasSuffix(v, "-deleted") })
		return fmt.Sprint(m)
	}
	for _, p := range points {
		got := snapshot(t, st, col, p)
		if got["c"] != "" || (p.After(day(5)) && got["d"] != "1-deleted") {
			t.Errorf("deleted items at %v: %v", p, got)
		}
		if live(got) != live(before[p]) {
			t.Errorf("state at %v changed: %v -> %v", p, before[p], got)
		}
	}
	// Every item still present has its current version.
	if n := scalar(t, st, `SELECT count(*) FROM items WHERE current_version_id IS NULL OR NOT EXISTS (SELECT 1 FROM item_versions v WHERE v.id=items.current_version_id)`); n != 0 {
		t.Fatalf("%d items lost their current version", n)
	}
	if n := scalar(t, st, `SELECT count(*) FROM items WHERE href='c'`); n != 0 {
		t.Fatal("long-deleted item kept")
	}
	if n := scalar(t, st, `SELECT count(*) FROM item_versions`); n != 5 { // a2, a3, b1, d1, e2
		t.Fatalf("versions left %d", n)
	}
	acct, _ := st.VisibleAccount(ctx, store.Viewer{Admin: true}, acc)
	if acct.RetentionCutoff == nil || acct.RetentionCutoff.Sub(day(30)).Abs() > time.Minute {
		t.Fatalf("cutoff %v", acct.RetentionCutoff)
	}
	if scalar(t, st, `SELECT count(*) FROM audit_log WHERE action='retention.apply' AND (details->>'versions')::int=2`) != 1 {
		t.Fatal("retention not audited")
	}
	// Idempotent.
	if res, _ := apply(30, 0); res.Versions+res.Items != 0 {
		t.Fatalf("second run %+v", res)
	}
	// Targets: own period, else the global default.
	if err := st.SetAccountRetention(ctx, "test", acc, 0); err != nil {
		t.Fatal(err)
	}
	if tg, _ := st.RetentionTargets(ctx, 0); len(tg) != 0 {
		t.Fatal("unlimited account targeted")
	}
	if tg, _ := st.RetentionTargets(ctx, 400); len(tg) != 1 || tg[0].Days != 400 {
		t.Fatalf("%+v", tg)
	}
}

func TestPurgeAccount(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	box, _ := secrets.New(bytes.Repeat([]byte{3}, 32))
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "s", BaseURL: "https://dav.example"})
	var accs []int64
	for _, email := range []string{"keep@example.com", "Gone@example.com"} {
		id, _ := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: email, AuthMode: "app_password", Username: email}, "pw")
		accs = append(accs, id)
		col, _ := st.UpsertCollection(ctx, id, store.RemoteCollection{Kind: "calendar", Href: "/c/"})
		for i := range 3 {
			_, _ = st.StoreBatch(ctx, col, []store.Fetched{{Href: fmt.Sprint(i), Data: ics(fmt.Sprint(i), "secret "+email)}})
		}
		_, _ = st.MarkItemsDeleted(ctx, col, []string{"0"})
		run, _ := st.StartRun(ctx, id)
		_, _ = st.FinishRun(ctx, run, id, "success", store.RunCounts{}, "")
	}
	if _, err := st.PurgeAccount(ctx, "user:1:admin", accs[1], "wrong@example.com", false); !errors.Is(err, store.ErrConfirm) {
		t.Fatal(err)
	}
	// The sync lock is respected.
	conn, _ := pool.Acquire(ctx)
	_, _ = conn.Exec(ctx, `SELECT pg_advisory_lock($1, $2::int)`, store.SyncLockNamespace, accs[1])
	if _, err := st.PurgeAccount(ctx, "user:1:admin", accs[1], "gone@EXAMPLE.com", false); !errors.Is(err, store.ErrBusy) {
		t.Fatal(err)
	}
	_, _ = conn.Exec(ctx, `SELECT pg_advisory_unlock($1, $2::int)`, store.SyncLockNamespace, accs[1])
	conn.Release()

	// Advisory locks are database-wide: parallel test packages (other schemas,
	// same account ids) may hold the key briefly.
	purge := func(id int64, confirm string, del bool) (store.PurgeCounts, error) {
		for {
			res, err := st.PurgeAccount(ctx, "user:1:admin", id, confirm, del)
			if !errors.Is(err, store.ErrBusy) {
				return res, err
			}
			time.Sleep(50 * time.Millisecond)
		}
	}
	res, err := purge(accs[1], " gone@EXAMPLE.com ", false)
	if err != nil || res.Collections != 1 || res.Items != 3 || res.Versions != 3 || res.Runs != 1 || res.AccountDeleted {
		t.Fatalf("%+v %v", res, err)
	}
	acc, _ := st.GetAccount(ctx, accs[1])
	if acc.Enabled || acc.LastSyncAt != nil {
		t.Fatal("purged account not disabled/reset")
	}
	if scalar(t, st, `SELECT count(*) FROM item_versions WHERE raw LIKE '%Gone@%'`) != 0 ||
		scalar(t, st, `SELECT count(*) FROM item_versions WHERE raw LIKE '%keep@%'`) != 3 {
		t.Fatal("wrong data purged")
	}
	var details string
	_ = pool.QueryRow(ctx, `SELECT details::text FROM audit_log WHERE action='account.purge'`).Scan(&details)
	if strings.Contains(details, "Gone@") || strings.Contains(details, "secret") || !strings.Contains(details, `"items": 3`) {
		t.Fatalf("audit details %s", details)
	}
	// With delete_account the row and its assignments go too.
	uid, _ := st.CreateUser(ctx, "test", store.User{Username: "u", Role: "user", PasswordHash: "x"})
	_ = st.SetUserAccounts(ctx, "test", uid, accs[:1])
	if res, err := purge(accs[0], "keep@example.com", true); err != nil || !res.AccountDeleted {
		t.Fatal(err)
	}
	if _, err := st.GetAccount(ctx, accs[0]); !errors.Is(err, store.ErrNotFound) || scalar(t, st, `SELECT count(*) FROM user_account_access`) != 0 {
		t.Fatal("account not deleted")
	}
	if scalar(t, st, `SELECT count(*) FROM audit_log WHERE action='account.purge'`) != 2 {
		t.Fatal("purges not audited")
	}
}

// TestMigration0005Upgrade: v0.5.0 data (schema 0001-0004) gains the
// collection deletion history and keeps working.
func TestMigration0005Upgrade(t *testing.T) {
	pool := dbtest.PoolAt(t, "0004_providers.sql")
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	mustExec(t, st, `INSERT INTO source_servers (kind, name, base_url) VALUES ('stalwart','old','https://mail.example')`)
	mustExec(t, st, `INSERT INTO archive_accounts (server_id, email, auth_mode, username, secret_enc, secret_key_id, last_status, last_sync_at)
		VALUES (1,'a@example.org','service_account','a@example.org',NULL,'','failed', now() - interval '2 hours')`)
	mustExec(t, st, `INSERT INTO collections (account_id, kind, href, deleted_at) VALUES (1,'calendar','/gone/', '2026-11-01T10:00:00Z'), (1,'calendar','/live/', NULL)`)
	sum := sha256.Sum256([]byte("x"))
	mustExec(t, st, `INSERT INTO items (collection_id, href, uid, kind) VALUES (1,'/gone/1.ics','u1','event')`)
	mustExec(t, st, `INSERT INTO item_versions (item_id, version_no, sha256, raw, fetched_at) VALUES (1,1,$1,'x','2026-10-01T10:00:00Z')`, sum[:])
	mustExec(t, st, `UPDATE items SET current_version_id=1`)
	mustExec(t, st, `INSERT INTO settings (key, value) VALUES ('require_2fa_all', 'true')`)

	applied, err := db.Migrate(ctx, pool)
	if err != nil || !slices.Equal(applied, []string{"0005_ops.sql"}) {
		t.Fatalf("migrate: %v %v", applied, err)
	}
	if scalar(t, st, `SELECT count(*) FROM collection_deletions WHERE collection_id=1 AND deleted_at='2026-11-01T10:00:00Z' AND restored_at IS NULL`) != 1 ||
		scalar(t, st, `SELECT count(*) FROM collection_deletions`) != 1 {
		t.Fatal("collection deletion history not backfilled")
	}
	acc, err := st.GetAccount(ctx, 1)
	if err != nil || acc.Failures != 0 || acc.RetentionDays != 0 || !acc.UsesServerCredential() {
		t.Fatalf("%+v %v", acc, err)
	}
	if req, _ := st.BoolSetting(ctx, store.SettingRequire2FA); !req {
		t.Fatal("settings lost")
	}
	// Point-in-time semantics now come from the backfilled interval.
	if got := snapshot(t, st, 1, time.Date(2026, 10, 15, 0, 0, 0, 0, time.UTC)); got["/gone/1.ics"] != "1" {
		t.Fatalf("before deletion: %v", got)
	}
	if got := snapshot(t, st, 1, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)); got["/gone/1.ics"] != "1-deleted" {
		t.Fatalf("after deletion: %v", got)
	}
	// The collection reappears: interval closed, later points show it again.
	if _, err := st.UpsertCollection(ctx, 1, store.RemoteCollection{Kind: "calendar", Href: "/gone/"}); err != nil {
		t.Fatal(err)
	}
	if got := snapshot(t, st, 1, time.Now().Add(time.Second)); got["/gone/1.ics"] != "1" {
		t.Fatalf("after reappearance: %v", got)
	}
	if got := snapshot(t, st, 1, time.Date(2026, 11, 2, 0, 0, 0, 0, time.UTC)); got["/gone/1.ics"] != "1-deleted" {
		t.Fatalf("history lost: %v", got)
	}
	if ids, _ := st.DueAccounts(ctx, time.Hour); len(ids) != 1 {
		t.Fatal("upgraded account not due")
	}
}

func TestEmitDedup(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	box, _ := secrets.New(bytes.Repeat([]byte{3}, 32))
	mk := func(name, sev string, events []string, enabled bool) int64 {
		id, err := st.CreateChannel(ctx, "test", box, store.Channel{Name: name, Kind: "gotify", Enabled: enabled, MinSeverity: sev, Events: events,
			Config: store.ChannelConfig{URL: "https://g.example"}}, store.ChannelSecrets{Token: "app-token-secret"})
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	all := mk("all", "info", store.EventKinds, true)
	errOnly := mk("errors", "error", store.EventKinds, true)
	mk("off", "info", store.EventKinds, false)
	mk("none", "info", []string{store.EvKeyRotated}, true)
	deliveries := func(ch int64) int {
		return scalar(t, st, `SELECT count(*) FROM notification_deliveries WHERE channel_id=$1`, ch)
	}

	ev := store.Event{Kind: store.EvSyncFailed, Severity: "error", Open: "sync_failed:acc:1", Params: map[string]any{"email": "a@x"}}
	for i, want := range []bool{true, false, false} {
		if ok, err := st.Emit(ctx, ev); err != nil || ok != want {
			t.Fatalf("emit %d: %v %v", i, ok, err)
		}
	}
	rec := store.Event{Kind: store.EvSyncRecovered, Severity: "info", Resolve: "sync_failed:acc:1"}
	if ok, _ := st.Emit(ctx, rec); !ok {
		t.Fatal("recovered not sent")
	}
	if ok, _ := st.Emit(ctx, rec); ok {
		t.Fatal("recovered sent twice")
	}
	if deliveries(all) != 2 || deliveries(errOnly) != 1 || scalar(t, st, `SELECT count(*) FROM notification_deliveries`) != 3 {
		t.Fatalf("deliveries all=%d err=%d", deliveries(all), deliveries(errOnly))
	}
	// Expiring conditions rate-limit (lockout): a second event after expiry passes.
	lock := store.Event{Kind: store.EvLoginLockout, Severity: "warning", Open: "lockout:user:1", OpenFor: time.Hour}
	if ok, _ := st.Emit(ctx, lock); !ok {
		t.Fatal("lockout")
	}
	if ok, _ := st.Emit(ctx, lock); ok {
		t.Fatal("lockout not rate limited")
	}
	mustExec(t, st, `UPDATE notification_conditions SET expires_at = now() - interval '1 second' WHERE key='lockout:user:1'`)
	if ok, _ := st.Emit(ctx, lock); !ok {
		t.Fatal("expired condition still blocks")
	}
	// Admin creation and key rotation emit inside their transactions.
	if _, err := st.CreateUser(ctx, "cli", store.User{Username: "boss", Role: "admin", PasswordHash: "x"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.RotateSecrets(ctx, "cli", box); err != nil {
		t.Fatal(err)
	}
	if scalar(t, st, `SELECT count(*) FROM notification_events WHERE kind IN ('admin_created','key_rotated')`) != 2 {
		t.Fatal("admin/key events missing")
	}
	// Secrets are encrypted at rest and bound to the row.
	if scalar(t, st, `SELECT count(*) FROM notification_channels WHERE position(convert_to('app-token-secret', 'UTF8') in secrets_enc) > 0
		OR config::text LIKE '%app-token-secret%'`) != 0 {
		t.Fatal("secret stored in plaintext")
	}
	ch, _ := st.GetChannel(ctx, all)
	if sec, err := ch.Secrets(box); err != nil || sec.Token != "app-token-secret" {
		t.Fatal(err)
	}
	mustExec(t, st, `UPDATE notification_channels SET secrets_enc=(SELECT secrets_enc FROM notification_channels WHERE id=$1) WHERE id=$2`, all, errOnly)
	ch2, _ := st.GetChannel(ctx, errOnly)
	if _, err := ch2.Secrets(box); err == nil {
		t.Fatal("ciphertext copied to another row decrypts")
	}
	// Queue bound.
	for range store.MaxPendingPerChannel + 5 {
		_, _ = st.Emit(ctx, store.Event{Kind: store.EvRetention, Severity: "info"})
	}
	if n := scalar(t, st, `SELECT count(*) FROM notification_deliveries WHERE channel_id=$1 AND status='pending'`, all); n != store.MaxPendingPerChannel {
		t.Fatalf("pending %d", n)
	}
	if n := scalar(t, st, `SELECT count(*) FROM notification_deliveries WHERE channel_id=$1 AND last_error='queue full'`, all); n < 5 {
		t.Fatalf("queue full not logged: %d", n)
	}
}

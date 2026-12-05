// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package syncer_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

const (
	calHref  = "/dav/cal/main/"
	cardHref = "/dav/card/contacts/"
)

func event(uid, summary string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTART:20261210T090000Z\r\nSUMMARY:" + summary + "\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

func todo(uid, summary string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTODO\r\nUID:" + uid + "\r\nSUMMARY:" + summary + "\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
}

func card(uid, fn string) string {
	return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + fn + "\r\nEMAIL:" + uid + "@example.com\r\nEND:VCARD\r\n"
}

type env struct {
	t    *testing.T
	pool *pgxpool.Pool
	st   *store.Store
	box  *secrets.Box
	sy   *syncer.Syncer
	dav  *davtest.Server
	acc  int64
}

func setup(t *testing.T) *env {
	t.Helper()
	pool := dbtest.Pool(t)
	box, err := secrets.New(bytes.Repeat([]byte{7}, 32))
	if err != nil {
		t.Fatal(err)
	}
	st := &store.Store{Pool: pool}
	d := davtest.New("alice", "s3cret-pw")
	t.Cleanup(d.Close)
	d.AddCollection(&davtest.Collection{Href: calHref, Kind: "calendar", Name: "Main", Comps: []string{"VEVENT", "VTODO"}})
	d.AddCollection(&davtest.Collection{Href: cardHref, Kind: "addressbook", Name: "Contacts"})
	ctx := context.Background()
	srvID, err := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "fake", BaseURL: d.URL})
	if err != nil {
		t.Fatal(err)
	}
	acc, err := st.CreateAccount(ctx, "test", box, store.Account{
		ServerID: srvID, Email: "alice@example.com", AuthMode: "app_password", Username: "alice",
	}, "s3cret-pw")
	if err != nil {
		t.Fatal(err)
	}
	return &env{t: t, pool: pool, st: st, box: box, dav: d, acc: acc,
		sy: syncer.New(st, box, syncer.Options{DeleteGuardPercent: 50, DeleteGuardMin: 10, Logger: slog.New(slog.DiscardHandler)})}
}

func (e *env) sync(wantStatus string) *syncer.Summary {
	e.t.Helper()
	sum, err := e.sy.SyncAccount(context.Background(), e.acc, "test")
	if err != nil {
		e.t.Fatal(err)
	}
	if sum.Status != wantStatus {
		e.t.Fatalf("status %s (errors %v), want %s", sum.Status, sum.Errors, wantStatus)
	}
	return sum
}

func (e *env) counts(sum *syncer.Summary, n, c, d, u int) {
	e.t.Helper()
	if sum.New != n || sum.Changed != c || sum.Deleted != d || sum.Unchanged != u {
		e.t.Fatalf("counts new=%d changed=%d deleted=%d unchanged=%d, want %d/%d/%d/%d",
			sum.New, sum.Changed, sum.Deleted, sum.Unchanged, n, c, d, u)
	}
}

func (e *env) scalar(sql string, args ...any) int {
	e.t.Helper()
	var n int
	if err := e.pool.QueryRow(context.Background(), sql, args...).Scan(&n); err != nil {
		e.t.Fatal(err)
	}
	return n
}

func TestSyncLifecycle(t *testing.T) {
	e := setup(t)
	e.dav.Put(calHref, "e1.ics", event("e1", "Planning"))
	e.dav.Put(calHref, "e2.ics", event("e2", "Review"))
	e.dav.Put(calHref, "t1.ics", todo("t1", "Buy milk"))
	e.dav.Put(cardHref, "c1.vcf", card("c1", "Jörg Müller"))

	sum := e.sync("success")
	e.counts(sum, 4, 0, 0, 0)
	if sum.CollectionsSeen != 2 {
		t.Fatalf("collections %d", sum.CollectionsSeen)
	}
	if n := e.scalar(`SELECT count(*) FROM item_versions`); n != 4 {
		t.Fatalf("versions %d", n)
	}
	if n := e.scalar(`SELECT count(*) FROM items WHERE kind='todo' AND uid='t1'`); n != 1 {
		t.Fatal("todo kind/uid not extracted")
	}
	// Full-text search incl. accent folding (unaccent) works on extracted fields.
	if n := e.scalar(`SELECT count(*) FROM item_versions WHERE search @@ plainto_tsquery('simple', archive_fold('muller'))`); n != 1 {
		t.Fatalf("search hits %d", n)
	}
	// Raw data is stored byte-exact.
	var raw string
	_ = e.pool.QueryRow(context.Background(), `SELECT raw FROM item_versions v JOIN items i ON i.id=v.item_id WHERE i.uid='e1'`).Scan(&raw)
	if raw != event("e1", "Planning") {
		t.Fatalf("raw differs: %q", raw)
	}

	// Unchanged: token equal -> no REPORT, no new versions.
	e.dav.ResetRequests()
	e.counts(e.sync("success"), 0, 0, 0, 0)
	if e.dav.CountRequests("REPORT") != 0 {
		t.Fatal("unchanged collection must be skipped")
	}

	// Modify -> version 2, version 1 kept.
	e.dav.Put(calHref, "e1.ics", event("e1", "Planning (moved)"))
	e.counts(e.sync("success"), 0, 1, 0, 0)
	if n := e.scalar(`SELECT max(version_no) FROM item_versions v JOIN items i ON i.id=v.item_id WHERE i.uid='e1'`); n != 2 {
		t.Fatalf("version_no %d", n)
	}
	if n := e.scalar(`SELECT count(*) FROM items i JOIN item_versions v ON v.id=i.current_version_id WHERE i.uid='e1' AND v.summary='Planning (moved)'`); n != 1 {
		t.Fatal("current version not updated")
	}

	// Same content re-uploaded with a new ETag -> no new version.
	e.dav.Put(calHref, "e2.ics", event("e2", "Review"))
	e.counts(e.sync("success"), 0, 0, 0, 1)

	// Delete -> deleted_at set, versions kept.
	e.dav.Delete(calHref, "e2.ics")
	e.counts(e.sync("success"), 0, 0, 1, 0)
	if n := e.scalar(`SELECT count(*) FROM items WHERE uid='e2' AND deleted_at IS NOT NULL`); n != 1 {
		t.Fatal("e2 not marked deleted")
	}
	if n := e.scalar(`SELECT count(*) FROM item_versions`); n != 5 {
		t.Fatalf("versions must be kept, have %d", n)
	}

	// Reappears unchanged -> deleted_at cleared, no new version.
	e.dav.Put(calHref, "e2.ics", event("e2", "Review"))
	e.counts(e.sync("success"), 0, 0, 0, 1)
	if n := e.scalar(`SELECT count(*) FROM items WHERE uid='e2' AND deleted_at IS NULL`); n != 1 {
		t.Fatal("e2 not restored")
	}
	// Reappears changed after deletion -> new version.
	e.dav.Delete(calHref, "e2.ics")
	e.sync("success")
	e.dav.Put(calHref, "e2.ics", event("e2", "Review v2"))
	e.counts(e.sync("success"), 0, 1, 0, 0)
	if n := e.scalar(`SELECT count(*) FROM item_versions`); n != 6 {
		t.Fatalf("versions %d", n)
	}

	// Run bookkeeping and audit.
	if n := e.scalar(`SELECT count(*) FROM sync_runs WHERE account_id=$1 AND status='success' AND finished_at IS NOT NULL`, e.acc); n != 8 {
		t.Fatalf("runs %d", n)
	}
	if n := e.scalar(`SELECT count(*) FROM audit_log WHERE action='sync.run'`); n != 8 {
		t.Fatalf("audit %d", n)
	}
	if n := e.scalar(`SELECT count(*) FROM archive_accounts WHERE id=$1 AND last_status='success' AND last_sync_at IS NOT NULL`, e.acc); n != 1 {
		t.Fatal("account last_* not updated")
	}
}

func TestInvalidTokenFallback(t *testing.T) {
	e := setup(t)
	e.dav.Put(calHref, "a.ics", event("a", "A"))
	e.dav.Put(calHref, "b.ics", event("b", "B"))
	e.sync("success")

	e.dav.InvalidateTokens()
	e.dav.Put(calHref, "a.ics", event("a", "A2"))
	e.dav.Delete(calHref, "b.ics")
	e.dav.ResetRequests()
	sum := e.sync("success")
	e.counts(sum, 0, 1, 1, 0)
	if e.dav.CountRequests("PROPFIND "+calHref) != 1 {
		t.Fatal("expected a full listing after the token was rejected")
	}
	// The new token works incrementally again.
	e.dav.Put(calHref, "c.ics", event("c", "C"))
	e.dav.ResetRequests()
	e.counts(e.sync("success"), 1, 0, 0, 0)
	if e.dav.CountRequests("PROPFIND "+calHref) != 0 {
		t.Fatal("expected incremental sync")
	}
}

func TestCTagPathMultigetFallbackAndTruncation(t *testing.T) {
	e := setup(t)
	e.dav.NoSyncToken = true
	for i := range 5 {
		e.dav.Put(calHref, fmt.Sprintf("%d.ics", i), event(fmt.Sprint(i), "x"))
	}
	e.dav.FailMulti = true
	e.counts(e.sync("success"), 5, 0, 0, 0)
	if e.dav.CountRequests("GET "+calHref) != 5 {
		t.Fatal("expected GET fallback")
	}
	e.dav.FailMulti = false

	// ctag unchanged -> no listing.
	e.dav.ResetRequests()
	e.sync("success")
	if e.dav.CountRequests("PROPFIND "+calHref) != 0 {
		t.Fatal("ctag unchanged must skip the listing")
	}

	// Sync-token mode with truncated reports.
	e.dav.NoSyncToken = false
	e.dav.SyncPage = 2
	e.sync("success") // stores a token (full listing, nothing changed)
	for i := range 5 {
		e.dav.Put(calHref, fmt.Sprintf("%d.ics", i), event(fmt.Sprint(i), "y"))
	}
	e.dav.ResetRequests()
	e.counts(e.sync("success"), 0, 5, 0, 0)
	if e.dav.CountRequests("REPORT "+calHref) < 3 {
		t.Fatal("expected multiple truncated sync rounds")
	}
}

func TestSafetyGuard(t *testing.T) {
	e := setup(t)
	e.dav.NoSyncToken = true
	for i := range 20 {
		e.dav.Put(calHref, fmt.Sprintf("%d.ics", i), event(fmt.Sprint(i), "x"))
	}
	e.sync("success")

	// 15 of 20 vanish (> 50% and > 10) -> nothing deleted, partial.
	for i := range 15 {
		e.dav.Delete(calHref, fmt.Sprintf("%d.ics", i))
	}
	sum := e.sync("partial")
	e.counts(sum, 0, 0, 0, 5)
	if !strings.Contains(strings.Join(sum.Errors, " "), "safety guard") {
		t.Fatalf("errors %v", sum.Errors)
	}
	if n := e.scalar(`SELECT count(*) FROM items WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d items deleted despite guard", n)
	}
	// The guarded collection keeps its old state, so the check repeats.
	e.sync("partial")

	// Empty listing with archived items -> guarded even below the minimum.
	for i := 15; i < 20; i++ {
		e.dav.Delete(calHref, fmt.Sprintf("%d.ics", i))
	}
	sum = e.sync("partial")
	if !strings.Contains(strings.Join(sum.Errors, " "), "listed 0 items") {
		t.Fatalf("errors %v", sum.Errors)
	}

	// All collections of a kind vanish -> not marked deleted.
	e.dav.RemoveCollection(calHref)
	e.dav.RemoveCollection(cardHref)
	sum = e.sync("partial")
	if n := e.scalar(`SELECT count(*) FROM collections WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d collections deleted despite guard", n)
	}
	if !strings.Contains(strings.Join(sum.Errors, " "), "vanished") {
		t.Fatalf("errors %v", sum.Errors)
	}
}

func TestCollectionDeletedWhenOthersRemain(t *testing.T) {
	e := setup(t)
	e.dav.AddCollection(&davtest.Collection{Href: "/dav/cal/other/", Kind: "calendar", Comps: []string{"VEVENT"}})
	e.dav.Put(calHref, "a.ics", event("a", "A"))
	e.sync("success")
	e.dav.RemoveCollection("/dav/cal/other/")
	e.sync("success")
	if n := e.scalar(`SELECT count(*) FROM collections WHERE href='/dav/cal/other/' AND deleted_at IS NOT NULL`); n != 1 {
		t.Fatal("removed collection not marked deleted")
	}
	// It comes back -> deletion mark cleared.
	e.dav.AddCollection(&davtest.Collection{Href: "/dav/cal/other/", Kind: "calendar", Comps: []string{"VEVENT"}})
	e.sync("success")
	if n := e.scalar(`SELECT count(*) FROM collections WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatal("reappeared collection still marked deleted")
	}
}

func TestLockAndFailures(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	conn, err := e.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(ctx, "SELECT pg_advisory_lock($1, $2::int)", 0x73796e63, e.acc); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sy.SyncAccount(ctx, e.acc, "test"); !errors.Is(err, syncer.ErrBusy) {
		t.Fatalf("want ErrBusy, got %v", err)
	}
	_, _ = conn.Exec(ctx, "SELECT pg_advisory_unlock($1, $2::int)", 0x73796e63, e.acc)
	conn.Release()

	// Wrong password -> failed run, error recorded without the secret.
	e.dav.Pass = "changed"
	sum := e.sync("failed")
	if len(sum.Errors) == 0 || strings.Contains(sum.Errors[0], "s3cret") {
		t.Fatalf("errors %v", sum.Errors)
	}
	var lastErr string
	_ = e.pool.QueryRow(ctx, `SELECT last_error FROM archive_accounts WHERE id=$1`, e.acc).Scan(&lastErr)
	if !strings.Contains(lastErr, "401") || strings.Contains(lastErr, "s3cret") {
		t.Fatalf("last_error %q", lastErr)
	}

	// Disabled accounts are refused.
	if err := e.st.SetAccountEnabled(ctx, "test", e.acc, false); err != nil {
		t.Fatal(err)
	}
	if _, err := e.sy.SyncAccount(ctx, e.acc, "test"); err == nil {
		t.Fatal("disabled account synced")
	}
}

func TestPeriodicFullResync(t *testing.T) {
	e := setup(t)
	e.sy = syncer.New(e.st, e.box, syncer.Options{FullResyncInterval: time.Hour, Logger: slog.New(slog.DiscardHandler)})
	e.dav.Put(calHref, "a.ics", event("a", "A"))
	e.sync("success")
	if n := e.scalar(`SELECT count(*) FROM collections WHERE last_full_sync_at IS NOT NULL`); n != 2 {
		t.Fatalf("first pass must record last_full_sync_at, got %d", n)
	}

	e.dav.ResetRequests()
	e.sync("success")
	if e.dav.CountRequests("PROPFIND "+calHref) != 0 {
		t.Fatal("reconciliation not due: unchanged collection must be skipped")
	}

	// Due again: full listing even though the sync token is unchanged.
	if _, err := e.pool.Exec(context.Background(), `UPDATE collections SET last_full_sync_at = now() - interval '2 hours'`); err != nil {
		t.Fatal(err)
	}
	e.dav.ResetRequests()
	e.sync("success")
	if e.dav.CountRequests("PROPFIND "+calHref) != 1 {
		t.Fatal("expected a full listing when reconciliation is due")
	}
	if n := e.scalar(`SELECT count(*) FROM collections WHERE last_full_sync_at > now() - interval '1 minute'`); n != 2 {
		t.Fatalf("last_full_sync_at not advanced, got %d", n)
	}
}

func TestWaitingSyncHoldsNoConnection(t *testing.T) {
	e := setup(t)
	e.sy = syncer.New(e.st, e.box, syncer.Options{PerServerConcurrency: 1, Logger: slog.New(slog.DiscardHandler)})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	acc, err := e.st.GetAccount(ctx, e.acc)
	if err != nil {
		t.Fatal(err)
	}
	// Occupy the only slot of the server, then queue a sync behind it.
	release := e.sy.HoldServerSlotForTest(acc.ServerID)
	done := make(chan error, 1)
	go func() { _, err := e.sy.SyncAccount(ctx, e.acc, "test"); done <- err }()
	time.Sleep(300 * time.Millisecond)
	if n := e.pool.Stat().AcquiredConns(); n != 0 {
		t.Fatalf("waiting sync holds %d pooled connections", n)
	}
	release()
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

func TestSecretsAtRestAndRotation(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	var enc []byte
	_ = e.pool.QueryRow(ctx, `SELECT secret_enc FROM archive_accounts WHERE id=$1`, e.acc).Scan(&enc)
	if bytes.Contains(enc, []byte("s3cret-pw")) || len(enc) < 28 {
		t.Fatal("secret not encrypted")
	}

	// A second account; swapping ciphertexts between rows must fail (AAD).
	a1, _ := e.st.GetAccount(ctx, e.acc)
	acc2, err := e.st.CreateAccount(ctx, "test", e.box, store.Account{ServerID: a1.ServerID, Email: "b@example.com", AuthMode: "app_password", Username: "b"}, "other")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.pool.Exec(ctx, `UPDATE archive_accounts SET secret_enc=(SELECT secret_enc FROM archive_accounts WHERE id=$1) WHERE id=$2`, e.acc, acc2); err != nil {
		t.Fatal(err)
	}
	a2, _ := e.st.GetAccount(ctx, acc2)
	if _, err := a2.Secret(e.box); !errors.Is(err, secrets.ErrDecrypt) {
		t.Fatalf("swapped ciphertext must not decrypt: %v", err)
	}
	// Remove the deliberately corrupted row; rotation would (correctly) abort on it.
	if _, err := e.pool.Exec(ctx, `DELETE FROM archive_accounts WHERE id=$1`, acc2); err != nil {
		t.Fatal(err)
	}

	// A web user with a TOTP secret (AAD users:<id>:totp) is rotated too.
	uid, err := e.st.CreateUser(ctx, "test", store.User{Username: "u", Role: store.RoleAdmin, PasswordHash: "x"})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetPendingTOTP(ctx, e.box, uid, []byte("totp-secret-bytes-20")); err != nil {
		t.Fatal(err)
	}

	// Rotation: new key + old key -> all rows re-encrypted, old key no longer needed.
	newKey := bytes.Repeat([]byte{9}, 32)
	rot, _ := secrets.New(newKey, bytes.Repeat([]byte{7}, 32))
	n, err := e.st.RotateSecrets(ctx, "test", rot)
	if err != nil || n != 2 {
		t.Fatalf("rotated %d, %v", n, err)
	}
	onlyNew, _ := secrets.New(newKey)
	a, _ := e.st.GetAccount(ctx, e.acc)
	if s, err := a.Secret(onlyNew); err != nil || s != "s3cret-pw" {
		t.Fatalf("after rotation: %q %v", s, err)
	}
	u, _ := e.st.GetUser(ctx, uid)
	if s, err := u.TOTPSecret(onlyNew); err != nil || string(s) != "totp-secret-bytes-20" {
		t.Fatalf("TOTP after rotation: %q %v", s, err)
	}
	if n, _ := e.st.RotateSecrets(ctx, "test", rot); n != 0 {
		t.Fatal("second rotation must be a no-op")
	}
	if n := e.scalar(`SELECT count(*) FROM audit_log WHERE action='key.rotate'`); n != 2 {
		t.Fatalf("audit %d", n)
	}
}

// TestDeletionHistory: delete / re-create (same href, same and changed
// content) through real syncs leaves one closed interval per deletion.
func TestDeletionHistory(t *testing.T) {
	e := setup(t)
	e.dav.Put(calHref, "e1.ics", event("e1", "Planning"))
	e.dav.Put(calHref, "e2.ics", event("e2", "Review"))
	e.dav.Put(calHref, "e3.ics", event("e3", "Retro"))
	e.sync("success")
	e.dav.Delete(calHref, "e1.ics")
	e.counts(e.sync("success"), 0, 0, 1, 0)
	e.dav.Put(calHref, "e1.ics", event("e1", "Planning")) // same content
	e.sync("success")
	e.dav.Delete(calHref, "e1.ics")
	e.sync("success")
	e.dav.Put(calHref, "e1.ics", event("e1", "Planning v2")) // changed content
	e.sync("success")
	q := `SELECT count(*) FROM item_deletions d JOIN items i ON i.id = d.item_id WHERE i.href LIKE '%e1.ics'`
	if n, open := e.scalar(q), e.scalar(q+` AND d.restored_at IS NULL`); n != 2 || open != 0 {
		t.Fatalf("intervals %d, open %d", n, open)
	}
	if e.scalar(`SELECT count(*) FROM items WHERE deleted_at IS NOT NULL`) != 0 {
		t.Fatal("items still marked deleted")
	}
	// The changed re-creation's version has exactly the restore timestamp.
	if e.scalar(`SELECT count(*) FROM item_deletions d JOIN item_versions v ON v.item_id = d.item_id AND v.fetched_at = d.restored_at`) != 1 {
		t.Fatal("changed re-creation not aligned with its version")
	}
	e.dav.Delete(calHref, "e1.ics")
	e.sync("success")
	if e.scalar(q+` AND d.restored_at IS NULL`) != 1 {
		t.Fatal("open interval missing after deletion")
	}
}

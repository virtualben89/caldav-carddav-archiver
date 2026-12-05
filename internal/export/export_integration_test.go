// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package export

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"runtime"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

type fixture struct {
	st         *store.Store
	acc, other int64
	cal, card  int64
	user       store.Viewer
}

func newFixture(t *testing.T) fixture {
	t.Helper()
	ctx := context.Background()
	st := &store.Store{Pool: dbtest.Pool(t)}
	box, err := secrets.New(make([]byte, 32))
	must(t, err)
	f := fixture{st: st}
	srv, err := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "s", BaseURL: "https://dav.example"})
	must(t, err)
	f.acc, err = st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: "jürgen@example.com", AuthMode: "app_password", Username: "j"}, "pw")
	must(t, err)
	f.other, err = st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: "other@example.com", AuthMode: "app_password", Username: "o"}, "pw")
	must(t, err)
	f.cal, err = st.UpsertCollection(ctx, f.acc, store.RemoteCollection{Kind: "calendar", Href: "/dav/cal/work/", DisplayName: "Arbeit/Büro"})
	must(t, err)
	f.card, err = st.UpsertCollection(ctx, f.acc, store.RemoteCollection{Kind: "addressbook", Href: "/dav/card/default/"})
	must(t, err)
	uid, err := st.CreateUser(ctx, "test", store.User{Username: "u", Role: store.RoleUser, PasswordHash: "x"})
	must(t, err)
	must(t, st.SetUserAccounts(ctx, "test", uid, []int64{f.other}))
	f.user = store.Viewer{UserID: uid}
	return f
}

func (f fixture) put(t *testing.T, col int64, href, raw string) {
	t.Helper()
	_, err := f.st.StoreBatch(context.Background(), col, []store.Fetched{{Href: href, ETag: "e", Data: []byte(raw)}})
	must(t, err)
}

func (f fixture) del(t *testing.T, col int64, href string) {
	t.Helper()
	n, err := f.st.MarkItemsDeleted(context.Background(), col, []string{href})
	must(t, err)
	if n != 1 {
		t.Fatalf("delete %s: %d", href, n)
	}
}

func (f fixture) now(t *testing.T) time.Time {
	t.Helper()
	var ts time.Time
	must(t, f.st.Pool.QueryRow(context.Background(), `SELECT clock_timestamp()`).Scan(&ts))
	return ts
}

func event(uid, summary string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//test//EN\r\n" + tzBerlin +
		"BEGIN:VEVENT\r\nUID:" + uid + "\r\nSUMMARY:" + summary + "\r\nDTSTART;TZID=Europe/Berlin:20261205T100000\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
}

type unpacked struct {
	files    map[string]string
	manifest Manifest
}

func export(t *testing.T, f fixture, v store.Viewer, o Options) (unpacked, Result) {
	t.Helper()
	var buf bytes.Buffer
	res, err := Write(context.Background(), f.st, v, &buf, o)
	must(t, err)
	zr, err := zip.NewReader(bytes.NewReader(buf.Bytes()), int64(buf.Len()))
	must(t, err)
	u := unpacked{files: map[string]string{}}
	for _, zf := range zr.File {
		for _, seg := range strings.Split(zf.Name, "/") {
			if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, "\\:") {
				t.Fatalf("unsafe path %q", zf.Name)
			}
		}
		rc, err := zf.Open()
		must(t, err)
		b, err := io.ReadAll(rc)
		must(t, err)
		u.files[zf.Name] = string(b)
	}
	must(t, json.Unmarshal([]byte(u.files["manifest.json"]), &u.manifest))
	// Every manifest hash matches the file content.
	for _, mf := range u.manifest.Files {
		sum := sha256.Sum256([]byte(u.files[mf.Path]))
		if hex.EncodeToString(sum[:]) != mf.SHA256 {
			t.Fatalf("%s: hash mismatch", mf.Path)
		}
	}
	for _, mc := range u.manifest.Collections {
		if mc.Combined != "" {
			sum := sha256.Sum256([]byte(u.files[mc.Combined]))
			if hex.EncodeToString(sum[:]) != mc.CombinedSHA {
				t.Fatalf("%s: combined hash mismatch", mc.Combined)
			}
		}
	}
	return u, res
}

func (u unpacked) paths() string {
	var p []string
	for k := range u.files {
		p = append(p, k)
	}
	sort.Strings(p)
	return strings.Join(p, "\n")
}

func (u unpacked) summary(path string) string {
	for _, l := range strings.Split(u.files[path], "\r\n") {
		if s, ok := strings.CutPrefix(l, "SUMMARY:"); ok {
			return s
		}
	}
	return ""
}

func TestPointInTimeAndLayout(t *testing.T) {
	f := newFixture(t)
	admin := store.Viewer{Admin: true}

	f.put(t, f.cal, "/dav/cal/work/a.ics", event("a@x", "A v1"))
	f.put(t, f.cal, "/dav/cal/work/b.ics", event("b@x", "B v1"))
	f.put(t, f.card, "/dav/card/default/c.vcf", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c\r\nFN:Renée\r\nEND:VCARD\r\n")
	t1 := f.now(t)
	f.put(t, f.cal, "/dav/cal/work/a.ics", event("a@x", "A v2"))
	f.del(t, f.cal, "/dav/cal/work/b.ics")
	t2 := f.now(t)
	f.put(t, f.cal, "/dav/cal/work/b.ics", event("b@x", "B v1")) // re-created unchanged: no new version
	f.put(t, f.cal, "/dav/cal/work/new.ics", event("../../evil", "New"))
	t3 := f.now(t)
	f.del(t, f.cal, "/dav/cal/work/new.ics")

	dir := "jürgen@example.com/Arbeit_Büro/"
	// t1: A v1 and B v1, both live.
	u, res := export(t, f, admin, Options{AccountID: f.acc, At: &t1, Instance: "inst", AppVersion: "1.2.3"})
	if u.summary(dir+"a@x.ics") != "A v1" || u.summary(dir+"b@x.ics") != "B v1" || res.Items != 3 {
		t.Fatalf("t1:\n%s", u.paths())
	}
	if m := u.manifest; !m.Historical || !m.PointInTime.Equal(t1) || m.Instance != "inst" || m.AppVersion != "1.2.3" || m.Account != "jürgen@example.com" {
		t.Fatalf("manifest: %+v", m)
	}
	// t2: A v2, B deleted (excluded; with include_deleted in deleted/).
	u, _ = export(t, f, admin, Options{AccountID: f.acc, At: &t2})
	if u.summary(dir+"a@x.ics") != "A v2" || u.files[dir+"b@x.ics"] != "" || u.files[dir+"deleted/b@x.ics"] != "" {
		t.Fatalf("t2:\n%s", u.paths())
	}
	u, _ = export(t, f, admin, Options{AccountID: f.acc, At: &t2, IncludeDeleted: true})
	if u.summary(dir+"deleted/b@x.ics") != "B v1" || strings.Contains(u.files["jürgen@example.com/Arbeit_Büro.ics"], "B v1") {
		t.Fatalf("t2 include deleted:\n%s", u.paths())
	}
	// t3: B re-created (same version 1), new item with a hostile UID present.
	u, _ = export(t, f, admin, Options{AccountID: f.acc, At: &t3})
	if u.summary(dir+"b@x.ics") != "B v1" || u.summary(dir+"_.._evil.ics") != "New" {
		t.Fatalf("t3:\n%s", u.paths())
	}
	// Now: "new" deleted again; default export excludes it.
	u, _ = export(t, f, admin, Options{AccountID: f.acc})
	want := strings.Join([]string{
		"jürgen@example.com/Arbeit_Büro.ics",
		dir + "a@x.ics",
		dir + "b@x.ics",
		"jürgen@example.com/default.vcf",
		"jürgen@example.com/default/c.vcf",
		"manifest.json",
	}, "\n")
	if got := u.paths(); got != want {
		t.Fatalf("layout now:\n%s\nwant:\n%s", got, want)
	}
	if u.manifest.Historical {
		t.Fatal("no point in time requested")
	}
	// Combined calendar: one VCALENDAR, VTIMEZONE once, both events.
	comb := u.files["jürgen@example.com/Arbeit_Büro.ics"]
	if strings.Count(comb, "BEGIN:VCALENDAR") != 1 || strings.Count(comb, "BEGIN:VTIMEZONE") != 1 ||
		strings.Count(comb, "BEGIN:VEVENT") != 2 || !strings.Contains(comb, "SUMMARY:A v2") {
		t.Fatalf("combined:\n%s", comb)
	}
	if !strings.Contains(u.files["jürgen@example.com/default.vcf"], "FN:Renée") {
		t.Fatal("combined vcf")
	}
	// Version numbers and deleted flags in the manifest.
	for _, mf := range u.manifest.Files {
		if mf.UID == "a@x" && (mf.Version != 2 || mf.Deleted) {
			t.Fatalf("manifest a: %+v", mf)
		}
	}
	u, _ = export(t, f, admin, Options{AccountID: f.acc, IncludeDeleted: true})
	if u.summary(dir+"deleted/_.._evil.ics") != "New" {
		t.Fatalf("deleted now:\n%s", u.paths())
	}

	// Before anything existed: empty folders are not created, manifest only.
	before := t1.Add(-time.Hour)
	u, res = export(t, f, admin, Options{AccountID: f.acc, At: &before})
	if u.paths() != "manifest.json" || res.Items != 0 {
		t.Fatalf("before:\n%s", u.paths())
	}
	// Single collection.
	u, _ = export(t, f, admin, Options{AccountID: f.acc, CollectionID: f.card})
	if len(u.manifest.Collections) != 1 || u.files["jürgen@example.com/default/c.vcf"] == "" {
		t.Fatalf("collection:\n%s", u.paths())
	}
}

func TestExportRBACAndNames(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	f.put(t, f.cal, "/dav/cal/work/1.ics", event("a/b", "one"))
	f.put(t, f.cal, "/dav/cal/work/2.ics", event("a_b", "two"))
	f.put(t, f.cal, "/dav/cal/work/3.ics", event("", "no uid"))
	// Unassigned account, or a collection of it under an assigned account: not found.
	for _, o := range []Options{{AccountID: f.acc}, {AccountID: f.other, CollectionID: f.cal}, {AccountID: 999999}} {
		var buf bytes.Buffer
		if _, err := Write(ctx, f.st, f.user, &buf, o); !errors.Is(err, store.ErrNotFound) || buf.Len() != 0 {
			t.Fatalf("%+v: %v (%d bytes)", o, err, buf.Len())
		}
	}
	u, _ := export(t, f, store.Viewer{Admin: true}, Options{AccountID: f.acc})
	dir := "jürgen@example.com/Arbeit_Büro/"
	if u.summary(dir+"a_b.ics") != "one" || u.summary(dir+"a_b-2.ics") != "two" || u.summary(dir+"3.ics") != "no uid" {
		t.Fatalf("names:\n%s", u.paths())
	}
}

// TestExportStreaming exports ~64 MiB of items and checks the heap stays
// far below that (nothing is buffered beyond one item).
func TestExportStreaming(t *testing.T) {
	f := newFixture(t)
	ctx := context.Background()
	const n, size = 1000, 64 << 10
	_, err := f.st.Pool.Exec(ctx, `
		WITH i AS (INSERT INTO items (collection_id, href, uid, kind)
			SELECT $1, '/dav/cal/work/' || g || '.ics', 'big' || g, 'event' FROM generate_series(1, $2::int) g RETURNING id, uid)
		INSERT INTO item_versions (item_id, version_no, sha256, raw)
			SELECT id, 1, sha256(convert_to(r, 'UTF8')), r FROM (SELECT id,
				'BEGIN:VCALENDAR' || chr(13) || chr(10) || 'BEGIN:VEVENT' || chr(13) || chr(10) || 'UID:' || uid || chr(13) || chr(10) ||
				'DESCRIPTION:' || encode(sha512(uid::bytea), 'hex') || repeat('x', $3::int) || chr(13) || chr(10) ||
				'END:VEVENT' || chr(13) || chr(10) || 'END:VCALENDAR' || chr(13) || chr(10) AS r FROM i) s`, f.cal, n, size)
	must(t, err)
	_, err = f.st.Pool.Exec(ctx, `UPDATE items SET current_version_id = v.id FROM item_versions v WHERE v.item_id = items.id`)
	must(t, err)

	runtime.GC()
	var base runtime.MemStats
	runtime.ReadMemStats(&base)
	var peak atomic.Uint64
	stop := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		var m runtime.MemStats
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
			}
			runtime.ReadMemStats(&m)
			if m.HeapInuse > peak.Load() {
				peak.Store(m.HeapInuse)
			}
		}
	}()
	cw := &countWriter{}
	res, err := Write(ctx, f.st, store.Viewer{Admin: true}, cw, Options{AccountID: f.acc})
	close(stop)
	<-done
	must(t, err)
	if res.Items != n {
		t.Fatalf("items %d", res.Items)
	}
	grew := peak.Load() - min(peak.Load(), base.HeapInuse)
	t.Logf("exported %d items (%d MiB raw, %d KiB zipped), heap growth peak %d MiB", n, n*size>>20, cw.n>>10, grew>>20)
	if grew > 40<<20 {
		t.Fatalf("heap grew by %d MiB: export is buffering", grew>>20)
	}
}

type countWriter struct{ n int64 }

func (c *countWriter) Write(p []byte) (int, error) { c.n += int64(len(p)); return len(p), nil }

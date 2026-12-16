// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package restore_test

import (
	"bytes"
	"context"
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/stalwarttest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

var hrefRE = regexp.MustCompile(`<D:href>([^<]+)</D:href>`)

// listing returns href -> ETag-less member list of a collection (PROPFIND Depth 1).
func listing(t *testing.T, sa *stalwarttest.Admin, user, pw, col string) []string {
	t.Helper()
	code, b := sa.Do("PROPFIND", col, user, pw, "", "")
	if code != 207 {
		t.Fatalf("PROPFIND %s: %d", col, code)
	}
	var out []string
	self, _ := url.PathUnescape(col)
	for _, m := range hrefRE.FindAllStringSubmatch(string(b), -1) {
		if h, _ := url.PathUnescape(m[1]); h != self {
			out = append(out, m[1])
		}
	}
	slices.Sort(out)
	return out
}

// normalize unfolds lines and removes what the restore adds (SCHEDULE-AGENT=CLIENT).
func normalize(s string) string {
	s = strings.ReplaceAll(strings.ReplaceAll(s, "\r\n ", ""), ";SCHEDULE-AGENT=CLIENT", "")
	return strings.TrimSpace(strings.ReplaceAll(s, "\r\n", "\n"))
}

func TestStalwartRestore(t *testing.T) {
	sa := stalwarttest.New(t)
	pool := dbtest.Pool(t)
	ctx := context.Background()
	dom := sa.NewDomain()
	pw := "Restore-Walrus-" + stalwarttest.Rand(6)
	alice, bob, carol, ro, svc := "alice@"+dom.Name, "bob@"+dom.Name, "carol@"+dom.Name, "ro@"+dom.Name, "archiver@"+dom.Name
	sa.CreateUsers(dom, stalwarttest.User{Name: "alice", Password: pw}, stalwarttest.User{Name: "bob", Password: pw},
		stalwarttest.User{Name: "carol", Password: pw},
		stalwarttest.User{Name: "ro", Password: pw, Permissions: stalwarttest.Replace("authenticate", "davCalPropFind", "davCardPropFind",
			"davCalGet", "davCardGet", "davSyncCollection", "davCalMultiGet", "davCardMultiGet")},
		stalwarttest.User{Name: "archiver", Password: pw, Permissions: stalwarttest.Replace("authenticate", "impersonate")})
	home := func(kind, u string) string { return "/dav/" + kind + "/" + url.PathEscape(u) + "/" }
	for _, u := range []string{alice, bob, carol, ro} {
		sa.Do("PROPFIND", home("cal", u), u, pw, "", "")
		sa.Do("PROPFIND", home("card", u), u, pw, "", "")
	}
	cal, book := home("cal", alice)+"default/", home("card", alice)+"default/"
	sfx := stalwarttest.Rand(4)
	// The meeting must lie in the future: Stalwart sends no invitations for past events,
	// so a fixed date broke the scheduling assertion once it had passed.
	day := time.Now().UTC().AddDate(0, 1, 0).Format("20060102")
	ev := func(uid, summary, extra string) string {
		return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid + "-" + sfx +
			"\r\nDTSTAMP:20261201T100000Z\r\nDTSTART:" + day + "T100000Z\r\nDTEND:" + day + "T110000Z\r\nSUMMARY:" + summary + "\r\n" + extra +
			"END:VEVENT\r\nEND:VCALENDAR\r\n"
	}
	meeting := "ORGANIZER:mailto:" + alice + "\r\nATTENDEE:mailto:" + bob + "\r\nATTENDEE:mailto:ext-" + sfx + "@example.com\r\n"
	sa.Put(alice, pw, cal+"e1.ics", "text/calendar", ev("e1", "Planning", ""))
	sa.Put(alice, pw, cal+"e2.ics", "text/calendar", ev("e2", "Retro", ""))
	sa.Put(alice, pw, cal+"t1.ics", "text/calendar",
		"BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VTODO\r\nUID:t1-"+sfx+"\r\nDTSTAMP:20261201T100000Z\r\nSUMMARY:Taxes\r\nEND:VTODO\r\nEND:VCALENDAR\r\n")
	sa.Put(alice, pw, book+"c1.vcf", "text/vcard", "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:c1-"+sfx+"\r\nFN:Zoë\r\nN:Zoë;;;;\r\nEND:VCARD\r\n")
	bobBefore := listing(t, sa, bob, pw, home("cal", bob)+"default/")

	box, _ := secrets.New(bytes.Repeat([]byte{9}, 32))
	st := &store.Store{Pool: pool}
	log := slog.New(slog.DiscardHandler)
	sy := syncer.New(st, box, syncer.Options{Logger: log})
	eng := restore.New(st, box, sy.ServerSlot, restore.Options{Instance: "it", RetryBase: 10 * time.Millisecond, Logger: log})
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "sw", BaseURL: sa.URL})
	if err := st.SetServerServiceAccount(ctx, "test", box, srv, svc, pw); err != nil {
		t.Fatal(err)
	}
	mk := func(email string) int64 {
		id, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: email, AuthMode: "app_password", Username: email}, pw)
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	accA, accC, accR := mk(alice), mk(carol), mk(ro)
	_ = st.SetRestoreCredential(ctx, "test", box, accA, "app_password", alice, pw)
	_ = st.SetRestoreCredential(ctx, "test", box, accC, "service_account", carol, "") // impersonation via archiver%...
	_ = st.SetRestoreCredential(ctx, "test", box, accR, "app_password", ro, pw)
	e := &env{t: t, st: st, box: box, sy: sy, eng: eng, acc: accA}
	e.sync()
	time.Sleep(1100 * time.Millisecond) // archive timestamps: T strictly between the syncs
	at := time.Now()
	time.Sleep(1100 * time.Millisecond)
	sa.Put(alice, pw, cal+"e1.ics", "text/calendar", ev("e1", "Planning (moved)", ""))
	sa.Put(alice, pw, cal+"m1.ics", "text/calendar", ev("m1", "Meeting with attendees", meeting))
	if code, _ := sa.Do(http.MethodDelete, cal+"e2.ics", alice, pw, "", ""); code != 204 {
		t.Fatalf("DELETE %d", code)
	}
	e.sync()
	// bob received the live invitation for m1 (server-side scheduling works here).
	// Delivery is asynchronous: wait for it, or a late invite looks like a restore side effect.
	bobInvited := listing(t, sa, bob, pw, home("cal", bob)+"default/")
	for i := 0; i < 50 && len(bobInvited) <= len(bobBefore); i++ {
		time.Sleep(200 * time.Millisecond)
		bobInvited = listing(t, sa, bob, pw, home("cal", bob)+"default/")
	}
	origBefore := listing(t, sa, alice, pw, cal)
	_, origRaw := sa.Do("PROPFIND", cal, alice, pw, "", "")

	// 1. Calendar at T (before the change): e1 v1, e2 (deleted since), t1.
	colID := e.collection(cal)
	j := e.run(restore.Request{CollectionID: colID, At: &at, StripScheduling: true})
	if j.Status != store.JobDone || j.Written != 3 {
		t.Fatalf("calendar job %+v", j)
	}
	got := listing(t, sa, alice, pw, j.CollectionHref)
	if len(got) != 3 {
		t.Fatalf("restored members %v", got)
	}
	err := st.ExportSnapshot(ctx, admin, &at, func(sn *store.Snapshot) error {
		return sn.Items(ctx, colID, false, func(it store.ExportItem) error {
			code, b := sa.Do(http.MethodGet, j.CollectionHref+url.PathEscape(it.UID)+".ics", alice, pw, "", "")
			if code != 200 || normalize(string(b)) != normalize(it.Raw) {
				t.Errorf("read-back of %s: %d\n%s\nwant\n%s", it.UID, code, b, it.Raw)
			}
			return nil
		})
	})
	if err != nil {
		t.Fatal(err)
	}
	// The original collection is untouched (same members, same ETags).
	if after := listing(t, sa, alice, pw, cal); !slices.Equal(origBefore, after) {
		t.Fatal("original members changed")
	}
	if _, raw := sa.Do("PROPFIND", cal, alice, pw, "", ""); !bytes.Equal(raw, origRaw) {
		t.Fatal("original collection properties/ETags changed")
	}

	// 2. Current state incl. the meeting: no invitation is delivered to bob.
	j2 := e.run(restore.Request{CollectionID: colID, StripScheduling: true})
	if j2.Status != store.JobDone || j2.Written != 3 { // e1 v2, m1, t1
		t.Fatalf("second calendar job %+v", j2)
	}
	time.Sleep(2 * time.Second)
	if bobNow := listing(t, sa, bob, pw, home("cal", bob)+"default/"); !slices.Equal(bobNow, bobInvited) || len(bobInvited) != len(bobBefore)+1 {
		t.Fatalf("scheduling side effect: bob before %v, after live invite %v, after restore %v", bobBefore, bobInvited, bobNow)
	}
	// Restoring the same data twice works (Stalwart enforces UID uniqueness per collection only).
	if j2.CollectionHref == j.CollectionHref {
		t.Fatal("collection reused")
	}

	// 3. Address book + selection with a duplicate UID (fallback to a new UID).
	bookID := e.collection(book)
	m1 := e.item(colID, "m1-"+sfx)
	j3 := e.run(restore.Request{CollectionID: bookID, StripScheduling: true})
	if j3.Status != store.JobDone || j3.Written != 1 || !strings.HasPrefix(j3.CollectionHref, home("card", alice)) {
		t.Fatalf("address book job %+v", j3)
	}
	vers, _ := st.VisibleVersions(ctx, admin, e.item(colID, "e1-"+sfx))
	jv := e.run(restore.Request{VersionID: vers[len(vers)-1].ID, StripScheduling: true}) // e1 v1 ("restore this version")
	if jv.Status != store.JobDone || len(listing(t, sa, alice, pw, jv.CollectionHref)) != 1 {
		t.Fatalf("version job %+v", jv)
	}
	e.sync() // archives the restored collections: e1 now exists twice with the same UID
	dup := e.run(restore.Request{ItemIDs: []int64{m1, e.item(e.collection(j.CollectionHref), "e1-"+sfx), e.item(colID, "e1-"+sfx)}, StripScheduling: true})
	items, _, _ := st.RestoreJobItems(ctx, dup.ID, false, 0, 10)
	renamed := 0
	for _, it := range items {
		if it.NewUID != "" {
			renamed++
		}
	}
	if dup.Status != store.JobDone || dup.Written != 3 || renamed != 1 {
		t.Fatalf("duplicate UID fallback: %+v, %d renamed", dup, renamed)
	}

	// 4. Into another account (carol) with the server's service account.
	jc := e.run(restore.Request{CollectionID: colID, At: &at, TargetAccountID: accC, StripScheduling: true})
	if jc.Status != store.JobDone || !strings.HasPrefix(jc.CollectionHref, home("cal", carol)) || len(listing(t, sa, carol, pw, jc.CollectionHref)) != 3 {
		t.Fatalf("other account job %+v", jc)
	}

	// 5. Insufficient permissions: clear error, nothing created.
	roBefore := listing(t, sa, ro, pw, home("cal", ro))
	jr := e.run(restore.Request{CollectionID: colID, TargetAccountID: accR, StripScheduling: true})
	if jr.Status != store.JobFailed || !strings.Contains(jr.Error, "403") || jr.Written != 0 {
		t.Fatalf("read-only job %+v", jr)
	}
	if after := listing(t, sa, ro, pw, home("cal", ro)); !slices.Equal(roBefore, after) {
		t.Fatal("something was created for the read-only login")
	}

	// 6. The next sync archives the restored collections with the badge.
	e.sync()
	if c, err := st.VisibleCollection(ctx, admin, e.collection(j.CollectionHref)); err != nil || c.RestoredBy != j.ID {
		t.Fatalf("badge %+v %v", c, err)
	}
}

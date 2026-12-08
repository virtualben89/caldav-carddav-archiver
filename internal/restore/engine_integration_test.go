// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package restore_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

const (
	calHref  = "/dav/cal/main/"
	cardHref = "/dav/card/contacts/"
)

func event(uid, summary, extra string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//t//EN\r\nBEGIN:VEVENT\r\nUID:" + uid +
		"\r\nDTSTART:20261210T090000Z\r\nSUMMARY:" + summary + "\r\n" + extra + "END:VEVENT\r\nEND:VCALENDAR\r\n"
}

func todo(uid string) string {
	return "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nBEGIN:VTODO\r\nUID:" + uid + "\r\nSUMMARY:Task\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
}

func card(uid, fn string) string {
	return "BEGIN:VCARD\r\nVERSION:3.0\r\nUID:" + uid + "\r\nFN:" + fn + "\r\nEND:VCARD\r\n"
}

type env struct {
	t   *testing.T
	st  *store.Store
	box *secrets.Box
	sy  *syncer.Syncer
	eng *restore.Engine
	dav *davtest.Server
	acc int64
}

var admin = store.Viewer{Admin: true}

func setup(t *testing.T, principal string) *env {
	t.Helper()
	pool := dbtest.Pool(t)
	box, _ := secrets.New(bytes.Repeat([]byte{7}, 32))
	st := &store.Store{Pool: pool}
	d := davtest.New("alice", "pw-alice")
	t.Cleanup(d.Close)
	d.AddCollection(&davtest.Collection{Href: calHref, Kind: "calendar", Name: "Main", Comps: []string{"VEVENT", "VTODO"}})
	d.AddCollection(&davtest.Collection{Href: cardHref, Kind: "addressbook", Name: "Contacts"})
	ctx := context.Background()
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "fake", BaseURL: d.URL})
	acc, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: "alice@example.com", AuthMode: "app_password",
		Username: "alice", PrincipalURL: principal}, "pw-alice")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetRestoreCredential(ctx, "test", box, acc, "app_password", "alice", "pw-alice"); err != nil {
		t.Fatal(err)
	}
	log := slog.New(slog.DiscardHandler)
	sy := syncer.New(st, box, syncer.Options{Logger: log})
	eng := restore.New(st, box, sy.ServerSlot, restore.Options{Instance: "test", RetryBase: time.Millisecond, Tick: 20 * time.Millisecond, Logger: log})
	return &env{t: t, st: st, box: box, sy: sy, eng: eng, dav: d, acc: acc}
}

func (e *env) sync() {
	e.t.Helper()
	for range 50 {
		sum, err := e.sy.SyncAccount(context.Background(), e.acc, "test")
		if errors.Is(err, syncer.ErrBusy) {
			time.Sleep(50 * time.Millisecond)
			continue
		}
		if err != nil || sum.Status != "success" {
			e.t.Fatalf("sync: %v %+v", err, sum)
		}
		return
	}
	e.t.Fatal("sync busy")
}

func (e *env) collection(href string) int64 {
	e.t.Helper()
	cols, err := e.st.VisibleCollections(context.Background(), admin, e.acc)
	if err != nil {
		e.t.Fatal(err)
	}
	for _, c := range cols {
		if c.Href == href {
			return c.ID
		}
	}
	e.t.Fatalf("collection %s not archived", href)
	return 0
}

func (e *env) item(colID int64, uid string) int64 {
	e.t.Helper()
	items, _, err := e.st.VisibleItems(context.Background(), admin, colID, store.ItemFilter{IncludeDeleted: true, Limit: 500})
	if err != nil {
		e.t.Fatal(err)
	}
	for _, it := range items {
		if it.UID == uid {
			return it.ID
		}
	}
	e.t.Fatalf("item %s not archived", uid)
	return 0
}

// run creates and runs a job, returning it after completion.
func (e *env) run(r restore.Request) store.RestoreJob {
	e.t.Helper()
	ctx := context.Background()
	id, _, err := e.eng.Create(ctx, "admin", r)
	if err != nil {
		e.t.Fatal(err)
	}
	if err := e.eng.RunJob(ctx, id); err != nil {
		e.t.Fatal(err)
	}
	j, err := e.st.RestoreJob(ctx, id)
	if err != nil {
		e.t.Fatal(err)
	}
	return j
}

// onlySafeWrites asserts the server only saw MKCALENDAR/MKCOL and conditional PUTs.
func (e *env) onlySafeWrites() {
	e.t.Helper()
	for _, w := range e.dav.WriteLog() {
		switch w.Method {
		case "MKCALENDAR", "MKCOL":
		case "PUT":
			if w.Header.Get("If-None-Match") != "*" {
				e.t.Fatalf("PUT without If-None-Match: %s", w.Path)
			}
		default:
			e.t.Fatalf("forbidden request %s %s", w.Method, w.Path)
		}
	}
}

func members(d *davtest.Server, col string) map[string]string {
	out := map[string]string{}
	for _, h := range d.Members(col) {
		out[strings.TrimPrefix(h, col)] = d.Get(col, strings.TrimPrefix(h, col))
	}
	return out
}

func TestRestoreCollectionAtPointInTime(t *testing.T) {
	e := setup(t, "")
	ctx := context.Background()
	att := "ORGANIZER:mailto:alice@example.com\r\nATTENDEE;CN=Bob:mailto:bob@example.com\r\n"
	e.dav.Put(calHref, "e1.ics", event("e1", "Original", att))
	e.dav.Put(calHref, "e2.ics", event("e2", "Deleted later", ""))
	e.dav.Put(calHref, "t1.ics", todo("t1"))
	e.sync()
	time.Sleep(20 * time.Millisecond)
	at := time.Now()
	time.Sleep(20 * time.Millisecond)
	e.dav.Put(calHref, "e1.ics", event("e1", "Modified", att))
	e.dav.Delete(calHref, "e2.ics")
	e.sync()
	before := members(e.dav, calHref)
	col := e.collection(calHref)
	e.dav.ResetRequests()

	plan, err := e.eng.Plan(ctx, restore.Request{CollectionID: col, At: &at, StripScheduling: true})
	if err != nil || len(plan.Items) != 3 || plan.Scheduling != 1 || plan.Kinds["event"] != 2 || plan.Kinds["todo"] != 1 {
		t.Fatalf("plan: %+v %v", plan, err)
	}
	if len(e.dav.WriteLog()) != 0 {
		t.Fatal("dry run wrote something")
	}
	j := e.run(restore.Request{CollectionID: col, At: &at, StripScheduling: true})
	if j.Status != store.JobDone || j.Written != 3 || j.Failed != 0 || j.CollectionHref == "" {
		t.Fatalf("job %+v", j)
	}
	e.onlySafeWrites()
	nc := e.dav.Collection(j.CollectionHref)
	if nc == nil || !strings.HasPrefix(nc.Name, "Restored-") || !strings.HasSuffix(nc.Name, " Main") ||
		!strings.Contains(nc.Desc, "alice@example.com/Main") || !strings.Contains(nc.Desc, "(job #") || !slices.Equal(nc.Comps, []string{"VEVENT", "VTODO"}) {
		t.Fatalf("new collection %+v", nc)
	}
	got := members(e.dav, j.CollectionHref)
	if len(got) != 3 || !strings.Contains(got["e1.ics"], "SUMMARY:Original") || !strings.Contains(got["e2.ics"], "Deleted later") || got["t1.ics"] != todo("t1") {
		t.Fatalf("restored state %v", got)
	}
	if !strings.Contains(got["e1.ics"], "ORGANIZER;SCHEDULE-AGENT=CLIENT:mailto:alice@example.com") ||
		!strings.Contains(got["e1.ics"], "ATTENDEE;CN=Bob;SCHEDULE-AGENT=CLIENT:mailto:bob@example.com") {
		t.Fatalf("scheduling not stripped: %q", got["e1.ics"])
	}
	if after := members(e.dav, calHref); !mapsEqual(before, after) {
		t.Fatal("original collection changed")
	}

	// The next sync archives the restored collection, linked to the job.
	e.sync()
	c, err := e.st.VisibleCollection(ctx, admin, e.collection(j.CollectionHref))
	if err != nil || c.RestoredBy != j.ID {
		t.Fatalf("restored badge: %+v %v", c, err)
	}
	if jj, _ := e.st.RestoreJob(ctx, j.ID); jj.ArchivedID != c.ID {
		t.Fatal("job not linked to archived collection")
	}

	// Current state without deleted items: e1 (modified) and t1 only; with them: e2 too.
	if p, _ := e.eng.Plan(ctx, restore.Request{CollectionID: col}); len(p.Items) != 2 {
		t.Fatalf("now: %d", len(p.Items))
	}
	if p, _ := e.eng.Plan(ctx, restore.Request{CollectionID: col, IncludeDeleted: true}); len(p.Items) != 3 || p.Deleted != 1 {
		t.Fatalf("now incl. deleted: %d", len(p.Items))
	}
	// Audit + notification.
	for _, a := range []string{"restore.create", "restore.start", "restore.finish"} {
		var n int
		_ = e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action=$1 AND target_id=$2`, a, itoa(j.ID)).Scan(&n)
		if n != 1 {
			t.Fatalf("audit %s: %d", a, n)
		}
	}
	var ev int
	_ = e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE kind='restore_finished'`).Scan(&ev)
	if ev != 1 {
		t.Fatal("no restore_finished event")
	}
}

func mapsEqual(a, b map[string]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

// davProps mimics the description the engine sends (with the job marker).
func davProps(j store.RestoreJob) dav.CollectionProps {
	return dav.CollectionProps{DisplayName: j.CollectionName, Description: fmt.Sprintf("Restored (job #%d, test)", j.ID), Components: j.Components}
}

func TestRestoreAddressBookSelectionAndUIDFallback(t *testing.T) {
	for _, sogo := range []bool{false, true} {
		principal := ""
		if sogo {
			principal = "/SOGo/dav/alice@example.com/" // Mailcow principal hint; the fake answers duplicate UIDs like SOGo (409)
		}
		e := setup(t, principal)
		e.dav.SOGo = sogo
		e.dav.AddCollection(&davtest.Collection{Href: "/dav/card/other/", Kind: "addressbook", Name: "Other"})
		e.dav.Put(cardHref, "c1.vcf", card("c1", "Ann"))
		e.dav.Put(cardHref, "c2.vcf", card("c2", "Ben"))
		e.dav.Put("/dav/card/other/", "dup.vcf", card("c1", "Ann (copy)")) // same UID in another book
		e.sync()
		a, b := e.collection(cardHref), e.collection("/dav/card/other/")
		ids := []int64{e.item(a, "c1"), e.item(a, "c2"), e.item(b, "c1")}
		plan, err := e.eng.Plan(context.Background(), restore.Request{ItemIDs: ids})
		if err != nil || plan.DupUIDs != 1 || plan.Job.CollectionKind != "addressbook" {
			t.Fatalf("plan %+v %v", plan, err)
		}
		j := e.run(restore.Request{ItemIDs: ids, StripScheduling: true})
		if j.Status != store.JobDone || j.Written != 3 {
			t.Fatalf("sogo=%v job %+v", sogo, j)
		}
		e.onlySafeWrites()
		got := members(e.dav, j.CollectionHref)
		uids := map[string]bool{}
		for _, v := range got {
			for _, l := range strings.Split(v, "\r\n") {
				if strings.HasPrefix(l, "UID:") {
					uids[l] = true
				}
			}
		}
		if len(got) != 3 || len(uids) != 3 || !strings.HasPrefix(j.CollectionHref, "/dav/card/") {
			t.Fatalf("sogo=%v members %v", sogo, got)
		}
		items, _, _ := e.st.RestoreJobItems(context.Background(), j.ID, false, 0, 10)
		renamed := 0
		for _, it := range items {
			if it.NewUID != "" {
				renamed++
			}
		}
		if renamed != 1 {
			t.Fatalf("sogo=%v: %d items with new UID", sogo, renamed)
		}
		// Mixed kinds are refused.
		e.dav.Put(calHref, "x.ics", event("x", "X", ""))
		e.sync()
		if _, err := e.eng.Plan(context.Background(), restore.Request{ItemIDs: []int64{ids[0], e.item(e.collection(calHref), "x")}}); !errors.Is(err, restore.ErrMixed) {
			t.Fatalf("mixed: %v", err)
		}
	}
}

func TestRestoreResumeAfterCrash(t *testing.T) {
	e := setup(t, "")
	ctx := context.Background()
	for _, u := range []string{"a", "b", "c", "d"} {
		e.dav.Put(calHref, u+".ics", event(u, "S-"+u, ""))
	}
	e.sync()
	id, plan, err := e.eng.Create(ctx, "admin", restore.Request{CollectionID: e.collection(calHref), StripScheduling: true})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash: the collection was created and item "a" was PUT, but
	// neither result was recorded (job running, create attempted, item attempted).
	j, _ := e.st.RestoreJob(ctx, id)
	c, _ := e.eng.Client(mustAccount(t, e), mustServer(t, e))
	w, _ := c.NewWriter(ctx, "")
	href, err := w.CreateCollection(ctx, "calendar", j.CollectionSegment, davProps(j))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Put(ctx, href, plan.Items[0].Name, []byte(event("a", "S-a", ""))); err != nil {
		t.Fatal(err)
	}
	_ = e.st.MarkCreateAttempted(ctx, id)
	_ = e.st.StartRestoreJob(ctx, id)
	open, _ := e.st.OpenRestoreItems(ctx, id)
	open[0].Status = store.ItemAttempted
	_ = e.st.UpdateRestoreItem(ctx, open[0])
	e.dav.ResetRequests()
	before := len(e.dav.WriteLog())

	// The worker resumes it: adopts the collection, accepts the 412 for "a", writes the rest once.
	wctx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() { e.eng.Worker(wctx); close(done) }()
	deadline := time.Now().Add(10 * time.Second)
	for {
		j, _ = e.st.RestoreJob(ctx, id)
		if j.Finished() || time.Now().After(deadline) {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	cancel()
	<-done
	if j.Status != store.JobDone || j.Written != 4 || j.CollectionHref != href {
		t.Fatalf("resumed job %+v", j)
	}
	writes := e.dav.WriteLog()[before:]
	puts := 0
	for _, x := range writes {
		if x.Method == "MKCALENDAR" {
			t.Fatal("collection created twice")
		}
		if x.Method == "PUT" {
			puts++
		}
	}
	if puts != 4 { // 1 refused (412) re-send of "a" + 3 new
		t.Fatalf("PUTs after resume: %d", puts)
	}
	if len(e.dav.Members(href)) != 4 {
		t.Fatal("members")
	}
	e.onlySafeWrites()
}

// SOGo drops the description of an extended MKCOL, so a resumed address
// book job must not depend on finding its marker there.
func TestRestoreResumeAddressBookSOGo(t *testing.T) {
	e := setup(t, "")
	e.dav.SOGo = true
	ctx := context.Background()
	e.dav.Put(cardHref, "c1.vcf", card("c1", "Zoë"))
	e.dav.Put(cardHref, "c2.vcf", card("c2", "Max"))
	e.sync()
	id, plan, err := e.eng.Create(ctx, "admin", restore.Request{CollectionID: e.collection(cardHref)})
	if err != nil {
		t.Fatal(err)
	}
	// Interrupted after the collection was recorded and c1 was written.
	j, _ := e.st.RestoreJob(ctx, id)
	c, _ := e.eng.Client(mustAccount(t, e), mustServer(t, e))
	w, _ := c.NewWriter(ctx, "")
	href, err := w.CreateCollection(ctx, "addressbook", j.CollectionSegment, davProps(j))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Put(ctx, href, plan.Items[0].Name, []byte(card("c1", "Zoë"))); err != nil {
		t.Fatal(err)
	}
	_ = e.st.MarkCreateAttempted(ctx, id)
	_ = e.st.SetRestoreCollection(ctx, id, href)
	_ = e.st.StartRestoreJob(ctx, id)
	open, _ := e.st.OpenRestoreItems(ctx, id)
	open[0].Status = store.ItemAttempted
	_ = e.st.UpdateRestoreItem(ctx, open[0])

	if err := e.eng.RunJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	if j, _ = e.st.RestoreJob(ctx, id); j.Status != store.JobDone || j.Written != 2 || j.CollectionHref != href || len(e.dav.Members(href)) != 2 {
		t.Fatalf("resumed job %+v", j)
	}
	e.onlySafeWrites()
}

func TestRestoreCancelAndFailures(t *testing.T) {
	e := setup(t, "")
	ctx := context.Background()
	e.dav.Put(calHref, "a.ics", event("a", "A", ""))
	e.dav.Put(calHref, "b.ics", event("b", "B", ""))
	e.sync()
	col := e.collection(calHref)

	// Canceled before it ran: nothing is created.
	id, _, _ := e.eng.Create(ctx, "admin", restore.Request{CollectionID: col})
	if err := e.eng.Cancel(ctx, "admin", id); err != nil {
		t.Fatal(err)
	}
	if err := e.eng.RunJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	// Cancel requested while running (simulated before the first item).
	id2, _, _ := e.eng.Create(ctx, "admin", restore.Request{CollectionID: col})
	_ = e.st.StartRestoreJob(ctx, id2)
	if _, err := e.st.CancelRestoreJob(ctx, "admin", id2); err != nil {
		t.Fatal(err)
	}
	_ = e.eng.RunJob(ctx, id2)
	for _, id := range []int64{id, id2} {
		if j, _ := e.st.RestoreJob(ctx, id); j.Status != store.JobCanceled || j.Skipped != 2 || j.Written != 0 {
			t.Fatalf("canceled job %+v", j)
		}
	}
	if len(e.dav.WriteLog()) != 0 {
		t.Fatal("canceled jobs wrote")
	}

	// Transient 5xx are retried; new UIDs for all; single version source.
	e.dav.PutFailures = 2
	vid := mustVersion(t, e, e.item(col, "a"))
	j := e.run(restore.Request{VersionID: vid, NewUIDs: true, Name: "Only A"})
	if j.Status != store.JobDone || j.Written != 1 || j.CollectionName != "Only A" {
		t.Fatalf("version job %+v", j)
	}
	if got := members(e.dav, j.CollectionHref); len(got) != 1 || strings.Contains(got["a.ics"], "UID:a\r\n") {
		t.Fatalf("new UID missing: %v", got)
	}

	// Read-only target: the job fails clearly and creates nothing.
	e.dav.ReadOnly = true
	n := len(e.dav.WriteLog())
	if homes, err := e.eng.TestWrite(ctx, e.acc); err == nil || len(homes) == 0 || homes[0].CanCreate {
		t.Fatalf("test write: %v %v", homes, err)
	}
	if a, _ := e.st.VisibleAccount(ctx, admin, e.acc); a.RestoreTestedAt == nil || a.RestoreTestError == "" {
		t.Fatal("test result not stored")
	}
	j = e.run(restore.Request{CollectionID: col})
	if j.Status != store.JobFailed || !strings.Contains(j.Error, "missing permission") || j.Written != 0 || j.CollectionHref != "" {
		t.Fatalf("read-only job %+v", j)
	}
	for _, w := range e.dav.WriteLog()[n:] {
		if w.Method == "PUT" {
			t.Fatal("PUT after failed creation")
		}
	}
	var ev int
	_ = e.st.Pool.QueryRow(ctx, `SELECT count(*) FROM notification_events WHERE kind='restore_failed'`).Scan(&ev)
	if ev != 1 {
		t.Fatal("no restore_failed event")
	}
	e.dav.ReadOnly = false
	if homes, err := e.eng.TestWrite(ctx, e.acc); err != nil || !homes[0].CanCreate {
		t.Fatalf("test write ok: %v", err)
	}
}

func TestRestoreIntoOtherAccount(t *testing.T) {
	e := setup(t, "")
	ctx := context.Background()
	e.dav.Put(calHref, "a.ics", event("a", "A", ""))
	e.sync()
	bob := davtest.New("bob", "pw-bob")
	defer bob.Close()
	srv2, _ := e.st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "bob-srv", BaseURL: bob.URL})
	acc2, _ := e.st.CreateAccount(ctx, "test", e.box, store.Account{ServerID: srv2, Email: "bob@example.com", AuthMode: "app_password", Username: "bob"}, "pw-bob")
	req := restore.Request{CollectionID: e.collection(calHref), TargetAccountID: acc2, StripScheduling: true}
	if _, _, err := e.eng.Create(ctx, "admin", req); !errors.Is(err, restore.ErrNoCred) {
		t.Fatalf("target without credential: %v", err)
	}
	_ = e.st.SetRestoreCredential(ctx, "admin", e.box, acc2, "app_password", "bob", "pw-bob")
	j := e.run(req)
	if j.Status != store.JobDone || j.TargetAccountID != acc2 || len(bob.Members(j.CollectionHref)) != 1 {
		t.Fatalf("job %+v", j)
	}
	if len(e.dav.WriteLog()) != 0 {
		t.Fatal("source server written")
	}
}

func mustAccount(t *testing.T, e *env) store.Account {
	a, err := e.st.GetAccount(context.Background(), e.acc)
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func mustServer(t *testing.T, e *env) store.Server {
	s, err := e.st.GetServer(context.Background(), mustAccount(t, e).ServerID)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func mustVersion(t *testing.T, e *env, item int64) int64 {
	it, err := e.st.VisibleItem(context.Background(), admin, item)
	if err != nil {
		t.Fatal(err)
	}
	return it.CurrentVersionID
}

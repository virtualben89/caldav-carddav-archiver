// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package restore_test

import (
	"context"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/restore"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// TestRestoreSplitComponents: a server that takes only one component per
// calendar gets the tasks in a second new calendar "<name> (Tasks)",
// whether it refuses the mixed MKCALENDAR or only the VTODO PUTs.
func TestRestoreSplitComponents(t *testing.T) {
	for _, mode := range []string{"refuse-mkcalendar", "refuse-put"} {
		t.Run(mode, func(t *testing.T) {
			e := setup(t, "")
			ctx := context.Background()
			e.dav.Put(calHref, "e1.ics", event("e1", "Meeting", ""))
			e.dav.Put(calHref, "e2.ics", event("e2", "Lunch", ""))
			e.dav.Put(calHref, "t1.ics", todo("t1"))
			e.dav.Put(calHref, "t2.ics", todo("t2"))
			e.sync()
			if mode == "refuse-mkcalendar" {
				e.dav.OneComponent = true
			} else {
				e.dav.FirstComponentOnly = true
			}
			if err := e.st.SetSettings(ctx, "test", map[string]any{store.SettingNotifyLanguage: "de"}); err != nil {
				t.Fatal(err)
			}
			j := e.run(restore.Request{CollectionID: e.collection(calHref), Name: "Arbeit", StripScheduling: true})
			if j.Status != store.JobDone || j.Written != 4 || j.Failed != 0 {
				t.Fatalf("job %+v", j)
			}
			if len(j.Splits) != 1 || j.Splits[0].Component != "VTODO" || j.Splits[0].Name != "Arbeit (Aufgaben)" || j.Splits[0].Href == "" {
				t.Fatalf("splits %+v", j.Splits)
			}
			main, tasks := members(e.dav, j.CollectionHref), members(e.dav, j.Splits[0].Href)
			if len(main) != 2 || len(tasks) != 2 {
				t.Fatalf("main %d, tasks %d", len(main), len(tasks))
			}
			for _, data := range main {
				if !strings.Contains(data, "BEGIN:VEVENT") {
					t.Fatalf("non-event in the main calendar: %s", data)
				}
			}
			for _, data := range tasks {
				if !strings.Contains(data, "BEGIN:VTODO") {
					t.Fatalf("non-task in the tasks calendar: %s", data)
				}
			}
			e.onlySafeWrites()
			// After the next sync both new calendars show "restored by job #N".
			e.sync()
			for _, href := range []string{j.CollectionHref, j.Splits[0].Href} {
				c, err := e.st.VisibleCollection(ctx, admin, e.collection(href))
				if err != nil || c.RestoredBy != j.ID {
					t.Fatalf("%s: restored by %d (%v)", href, c.RestoredBy, err)
				}
			}
		})
	}
}

// TestRestoreSplitResume: a job interrupted after its tasks calendar was
// created routes the remaining tasks there again (adopted, not re-created).
func TestRestoreSplitResume(t *testing.T) {
	e := setup(t, "")
	ctx := context.Background()
	e.dav.Put(calHref, "e1.ics", event("e1", "Meeting", ""))
	e.dav.Put(calHref, "t1.ics", todo("t1"))
	e.dav.Put(calHref, "t2.ics", todo("t2"))
	e.sync()
	e.dav.OneComponent = true
	id, _, err := e.eng.Create(ctx, "admin", restore.Request{CollectionID: e.collection(calHref), StripScheduling: true})
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a crash: the first run fails every PUT with 503 until it gives up,
	// so the job ends partial with both calendars created; then reopen the items.
	e.dav.PutFailures = 1000
	if err := e.eng.RunJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	j, _ := e.st.RestoreJob(ctx, id)
	if len(j.Splits) != 1 || j.Splits[0].Href == "" {
		t.Fatalf("splits after first run: %+v (%s)", j.Splits, j.Error)
	}
	e.dav.PutFailures = 0
	for _, q := range []string{`UPDATE restore_job_items SET status='pending', error=NULL, http_status=NULL WHERE job_id=$1`,
		`UPDATE restore_jobs SET status='running', finished_at=NULL WHERE id=$1`} {
		if _, err := e.st.Pool.Exec(ctx, q, id); err != nil {
			t.Fatal(err)
		}
	}
	mk := 0
	for _, w := range e.dav.WriteLog() {
		if w.Method == "MKCALENDAR" {
			mk++
		}
	}
	if err := e.eng.RunJob(ctx, id); err != nil {
		t.Fatal(err)
	}
	j, _ = e.st.RestoreJob(ctx, id)
	if j.Status != store.JobDone || j.Written != 3 {
		t.Fatalf("resumed job %+v", j)
	}
	if n := len(members(e.dav, j.Splits[0].Href)); n != 2 {
		t.Fatalf("tasks calendar has %d members", n)
	}
	for _, w := range e.dav.WriteLog() {
		if w.Method == "MKCALENDAR" {
			mk--
		}
	}
	if mk != 0 {
		t.Fatalf("resume created %d more calendars", -mk)
	}
}

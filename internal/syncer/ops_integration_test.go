// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package syncer_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// channel creates a channel subscribed to every event (so deliveries count events).
func (e *env) channel() {
	e.t.Helper()
	if _, err := e.st.CreateChannel(context.Background(), "test", e.box, store.Channel{Name: "all", Kind: "webhook", Enabled: true,
		MinSeverity: "info", Events: store.EventKinds, Config: store.ChannelConfig{URL: "https://hook.example/x", Auth: "none"}},
		store.ChannelSecrets{}); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) events(kind string) int {
	e.t.Helper()
	return e.scalar(`SELECT count(*) FROM notification_events e JOIN notification_deliveries d ON d.event_id=e.id WHERE e.kind=$1`, kind)
}

func TestGuardOverrideApply(t *testing.T) {
	e := setup(t)
	e.channel()
	ctx := context.Background()
	e.dav.NoSyncToken = true // the "server without sync token" case
	for i := range 20 {
		e.dav.Put(calHref, fmt.Sprintf("%d.ics", i), event(fmt.Sprint(i), "x"))
	}
	e.sync("success")
	for i := range 15 {
		e.dav.Delete(calHref, fmt.Sprintf("%d.ics", i))
	}
	e.sync("partial")
	e.sync("partial")
	guards, err := e.st.Guards(ctx)
	if err != nil || len(guards) != 1 || guards[0].Withheld != 15 || guards[0].Active != 20 || len(guards[0].Hrefs) != 15 || guards[0].Scope != "items" {
		t.Fatalf("guards %+v %v", guards, err)
	}
	col := guards[0].CollectionID
	if items, _ := e.st.GuardItems(ctx, col, 100); len(items) != 15 {
		t.Fatalf("guard items %d", len(items))
	}
	if n := e.events(store.EvGuard); n != 1 {
		t.Fatalf("guard notified %d times, want once per open condition", n)
	}

	// Approve: the next sync applies the deletions once and audits them.
	if err := e.st.ApproveGuard(ctx, "user:1:admin", col); err != nil {
		t.Fatal(err)
	}
	sum := e.sync("success")
	if sum.Deleted != 15 || e.scalar(`SELECT count(*) FROM items WHERE deleted_at IS NOT NULL`) != 15 ||
		e.scalar(`SELECT count(*) FROM deletion_guards`) != 0 ||
		e.scalar(`SELECT count(*) FROM audit_log WHERE action='guard.applied' AND details->>'approved_by'='user:1:admin'`) != 1 {
		t.Fatalf("override not applied: deleted %d", sum.Deleted)
	}
	// The remaining items are emptied on the server: "listed 0" guard, then approve.
	for i := 15; i < 20; i++ {
		e.dav.Delete(calHref, fmt.Sprintf("%d.ics", i))
	}
	e.sync("partial")
	if err := e.st.ApproveGuard(ctx, "user:1:admin", col); err != nil {
		t.Fatal(err)
	}
	e.sync("success")
	e.sync("success") // no longer partial forever
	if n := e.scalar(`SELECT count(*) FROM items WHERE deleted_at IS NULL`); n != 0 {
		t.Fatalf("%d items still active", n)
	}
	if n := e.events(store.EvGuard); n != 2 {
		t.Fatalf("guard events %d, want 2 (one per guard episode)", n)
	}
}

func TestGuardKeep(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.dav.NoSyncToken = true
	for i := range 20 {
		e.dav.Put(calHref, fmt.Sprintf("%d.ics", i), event(fmt.Sprint(i), "x"))
	}
	e.sync("success")
	for i := range 12 {
		e.dav.Delete(calHref, fmt.Sprintf("%d.ics", i))
	}
	e.sync("partial")
	guards, _ := e.st.Guards(ctx)
	if len(guards) != 1 {
		t.Fatal("no guard")
	}
	col := guards[0].CollectionID
	if err := e.st.KeepGuard(ctx, "user:1:admin", col); err != nil {
		t.Fatal(err)
	}
	e.sync("success")
	if n := e.scalar(`SELECT count(*) FROM items WHERE deleted_at IS NOT NULL`); n != 0 {
		t.Fatalf("%d kept items deleted", n)
	}
	if n := e.scalar(`SELECT cardinality(guard_kept) FROM collections WHERE id=$1`, col); n != 12 {
		t.Fatalf("kept %d", n)
	}
	// A kept item that comes back leaves the kept set; deleting it later is a normal deletion.
	e.dav.Put(calHref, "0.ics", event("0", "back"))
	e.sync("success")
	if n := e.scalar(`SELECT cardinality(guard_kept) FROM collections WHERE id=$1`, col); n != 11 {
		t.Fatalf("kept after reappearance %d", n)
	}
	e.dav.Delete(calHref, "0.ics")
	if sum := e.sync("success"); sum.Deleted != 1 {
		t.Fatalf("deleted %d", sum.Deleted)
	}
	if e.scalar(`SELECT count(*) FROM audit_log WHERE action='guard.keep'`) != 1 {
		t.Fatal("keep not audited")
	}
}

func TestVanishedCollectionsGuard(t *testing.T) {
	e := setup(t)
	ctx := context.Background()
	e.dav.Put(calHref, "a.ics", event("a", "A"))
	e.sync("success")
	e.dav.RemoveCollection(calHref)
	e.sync("partial")
	guards, _ := e.st.Guards(ctx)
	if len(guards) != 1 || guards[0].Scope != "collection" {
		t.Fatalf("%+v", guards)
	}
	if err := e.st.ApproveGuard(ctx, "admin", guards[0].CollectionID); err != nil {
		t.Fatal(err)
	}
	e.sync("success")
	if e.scalar(`SELECT count(*) FROM collections WHERE href=$1 AND deleted_at IS NOT NULL`, calHref) != 1 ||
		e.scalar(`SELECT count(*) FROM collection_deletions d JOIN collections c ON c.id=d.collection_id WHERE c.href=$1 AND d.restored_at IS NULL`, calHref) != 1 {
		t.Fatal("approved collection deletion not applied / not in history")
	}
	// Reappears: the deletion interval is closed (history kept), the mark cleared.
	e.dav.AddCollection(&davtest.Collection{Href: calHref, Kind: "calendar", Comps: []string{"VEVENT"}})
	e.sync("success")
	if e.scalar(`SELECT count(*) FROM collection_deletions WHERE restored_at IS NOT NULL`) != 1 ||
		e.scalar(`SELECT count(*) FROM collections WHERE deleted_at IS NOT NULL`) != 0 {
		t.Fatal("collection history not closed")
	}
}

func TestFailureNotificationsAndBackoff(t *testing.T) {
	e := setup(t)
	e.channel()
	ctx := context.Background()
	e.dav.Put(calHref, "a.ics", event("a", "A"))
	e.sync("success")
	if e.events(store.EvSyncRecovered) != 0 {
		t.Fatal("recovered without a failure")
	}
	if err := e.st.SetAccountSecret(ctx, "test", e.box, e.acc, "wrong-password"); err != nil {
		t.Fatal(err)
	}
	e.sync("failed")
	if e.events(store.EvSyncFailed) != 0 {
		t.Fatal("notified below the threshold (default 2)")
	}
	e.sync("failed")
	e.sync("failed")
	if n := e.events(store.EvSyncFailed); n != 1 {
		t.Fatalf("sync_failed events %d, want 1", n)
	}
	var params string
	_ = e.pool.QueryRow(ctx, `SELECT params::text FROM notification_events WHERE kind='sync_failed'`).Scan(&params)
	if want := `"failures": 2`; !strings.Contains(params, want) || strings.Contains(params, "wrong-password") || strings.Contains(params, "s3cret") {
		t.Fatalf("params %s", params)
	}
	// Backoff: 3 failures with the 1h default -> next attempt 4h after the last run.
	states, _ := e.st.ScheduleStates(ctx)
	if len(states) != 1 || states[0].Failures != 3 {
		t.Fatalf("%+v", states)
	}
	if d := states[0].Due(time.Hour).Sub(*states[0].Last); d != 4*time.Hour {
		t.Fatalf("backoff %v", d)
	}
	if ids, _ := e.st.DueAccounts(ctx, time.Hour); len(ids) != 0 {
		t.Fatal("failing account due again immediately")
	}
	if err := e.st.SetAccountSecret(ctx, "test", e.box, e.acc, "s3cret-pw"); err != nil {
		t.Fatal(err)
	}
	e.sync("success")
	e.sync("success")
	if n := e.events(store.EvSyncRecovered); n != 1 {
		t.Fatalf("recovered events %d, want 1", n)
	}
	if acc, _ := e.st.GetAccount(ctx, e.acc); acc.Failures != 0 {
		t.Fatal("failure counter not reset")
	}
	// A new failure streak notifies again (threshold 1 via setting).
	if err := e.st.SetSettings(ctx, "test", map[string]any{store.SettingFailureThreshold: 1}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.SetAccountSecret(ctx, "test", e.box, e.acc, "wrong-password"); err != nil {
		t.Fatal(err)
	}
	e.sync("failed")
	if n := e.events(store.EvSyncFailed); n != 2 {
		t.Fatalf("second streak: %d", n)
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package importer_test

import (
	"bytes"
	"context"
	"log/slog"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/importer"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

func fake(user, pass string) *davtest.Server {
	d := davtest.New(user, pass)
	d.AddCollection(&davtest.Collection{Href: "/dav/cal/x/default/", Kind: "calendar", Comps: []string{"VEVENT"}})
	d.AddCollection(&davtest.Collection{Href: "/dav/card/x/default/", Kind: "addressbook"})
	return d
}

func TestImport(t *testing.T) {
	pool := dbtest.Pool(t)
	ctx := context.Background()
	st := &store.Store{Pool: pool}
	box, _ := secrets.New(bytes.Repeat([]byte{5}, 32))
	sy := syncer.New(st, box, syncer.Options{Logger: slog.New(slog.DiscardHandler)})
	d := fake("a@x.test", "a-pw")
	defer d.Close()
	srvID, _ := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "s", BaseURL: d.URL})
	srv, _ := st.GetServer(ctx, srvID)
	if _, err := pool.Exec(ctx, `INSERT INTO users (username, role, password_hash) VALUES ('bob','user','x')`); err != nil {
		t.Fatal(err)
	}

	remote := []provider.RemoteAccount{{ID: "1", Email: "a@x.test", Name: "A"}, {ID: "2", Email: "b@x.test"}, {ID: "3", Email: "c@x.test"}}
	req := importer.Request{Server: srv, Accounts: remote, Mode: importer.ModeAppPassword, DisableFailed: true, Actor: "test",
		Passwords: map[string]string{"a@x.test": "a-pw", "b@x.test": "wrong"}, UserIDs: []int64{1}}
	res, err := importer.Run(ctx, st, box, sy.Client, req)
	if err != nil {
		t.Fatal(err)
	}
	if r := res[0]; r.Status != "ok" || !r.Enabled || r.Calendars != 1 || r.AddressBooks != 1 {
		t.Fatalf("a: %+v", r)
	}
	if r := res[1]; r.Status != "failed" || r.Enabled || r.ErrKind != "auth" || r.AccountID == 0 {
		t.Fatalf("b: %+v", r)
	}
	if r := res[2]; r.Status != "skipped" || r.AccountID != 0 {
		t.Fatalf("c: %+v", r)
	}
	acc, _ := st.GetAccount(ctx, res[1].AccountID)
	if acc.Enabled || acc.ImportSource != "provider" || acc.RemoteID != "2" {
		t.Fatalf("%+v", acc)
	}
	if ids, _ := st.AccountUserIDs(ctx, res[0].AccountID); len(ids) != 1 {
		t.Fatal("user not assigned")
	}
	// Idempotent: a second run leaves existing accounts alone.
	res, err = importer.Run(ctx, st, box, sy.Client, req)
	if err != nil || res[0].Status != "exists" || res[1].Status != "exists" {
		t.Fatalf("%+v %v", res, err)
	}
	// Failed accounts may also be kept enabled.
	req.Accounts, req.DisableFailed, req.Passwords = remote[2:], false, map[string]string{"c@x.test": "nope"}
	res, _ = importer.Run(ctx, st, box, sy.Client, req)
	if res[0].Status != "failed" || !res[0].Enabled {
		t.Fatalf("%+v", res[0])
	}

	// Service account: the DAV login is "<user>%<service>" with the server's secret.
	ds := fake("a@x.test%svc@x.test", "svc-pw")
	defer ds.Close()
	sid, _ := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "svc", BaseURL: ds.URL})
	if err := st.SetServerServiceAccount(ctx, "test", box, sid, "svc@x.test", "svc-pw"); err != nil {
		t.Fatal(err)
	}
	ssrv, _ := st.GetServer(ctx, sid)
	res, err = importer.Run(ctx, st, box, sy.Client, importer.Request{Server: ssrv, Accounts: remote[:1], Mode: importer.ModeServiceAccount, Actor: "test"})
	if err != nil || res[0].Status != "ok" {
		t.Fatalf("%+v %v", res, err)
	}
	sum, err := sy.SyncAccount(ctx, res[0].AccountID, "test")
	if err != nil || sum.Status != "success" || sum.CollectionsSeen != 2 {
		t.Fatalf("%+v %v", sum, err)
	}
	// Mailcow has no service-account mode.
	mid, _ := st.CreateServer(ctx, "test", store.Server{Kind: "mailcow", Name: "mc", BaseURL: ds.URL})
	_ = st.SetServerServiceAccount(ctx, "test", box, mid, "svc@x.test", "svc-pw")
	msrv, _ := st.GetServer(ctx, mid)
	if _, err := importer.Run(ctx, st, box, sy.Client, importer.Request{Server: msrv, Accounts: remote[:1], Mode: importer.ModeServiceAccount}); err == nil {
		t.Fatal("mailcow service-account import accepted")
	}
}

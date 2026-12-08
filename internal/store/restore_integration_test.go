// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"slices"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// TestMigration0006Upgrade: v0.6.0 data (schema 0001-0005) gains restore
// credentials and jobs and keeps working.
func TestMigration0006Upgrade(t *testing.T) {
	pool := dbtest.PoolAt(t, "0005_ops.sql")
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	box, _ := secrets.New(bytes.Repeat([]byte{3}, 32))
	mustExec(t, st, `INSERT INTO source_servers (kind, name, base_url) VALUES ('stalwart','old','https://mail.example')`)
	ct, kid, _ := box.Encrypt([]byte("sync-pw"), secrets.AccountAAD(1, "secret"))
	mustExec(t, st, `INSERT INTO archive_accounts (server_id, email, auth_mode, username, secret_enc, secret_key_id, retention_days)
		VALUES (1,'a@example.org','app_password','a@example.org',$1,$2,30)`, ct, kid)
	mustExec(t, st, `INSERT INTO collections (account_id, kind, href, display_name) VALUES (1,'calendar','/dav/cal/a/work/','Work')`)
	sum := sha256.Sum256([]byte("x"))
	mustExec(t, st, `INSERT INTO items (collection_id, href, uid, kind) VALUES (1,'/dav/cal/a/work/1.ics','u1','event')`)
	mustExec(t, st, `INSERT INTO item_versions (item_id, version_no, sha256, raw) VALUES (1,1,$1,'x')`, sum[:])
	mustExec(t, st, `UPDATE items SET current_version_id=1`)
	mustExec(t, st, `INSERT INTO notification_channels (name, kind, events) VALUES ('c','gotify','{sync_failed}')`)

	applied, err := db.Migrate(ctx, pool)
	if err != nil || len(applied) == 0 || applied[0] != "0006_restore.sql" {
		t.Fatalf("migrate: %v %v", applied, err)
	}
	acc, err := st.GetAccount(ctx, 1)
	if err != nil || acc.RestoreMode != "" || acc.RetentionDays != 30 {
		t.Fatalf("%+v %v", acc, err)
	}
	if s, err := acc.Secret(box); err != nil || s != "sync-pw" {
		t.Fatal("sync secret lost")
	}
	if v, err := st.VisibleAccount(ctx, store.Viewer{Admin: true}, 1); err != nil || v.RestoreMode != "" {
		t.Fatal(err)
	}
	if c, err := st.VisibleCollection(ctx, store.Viewer{Admin: true}, 1); err != nil || c.RestoredBy != 0 {
		t.Fatal(err)
	}
	// Inconsistent restore credentials are refused by the schema.
	for _, q := range []string{
		`UPDATE archive_accounts SET restore_mode='app_password' WHERE id=1`,
		`UPDATE archive_accounts SET restore_username='x' WHERE id=1`,
		`UPDATE archive_accounts SET restore_mode='service_account', restore_username='x', restore_secret_enc='\x01', restore_secret_key_id='k' WHERE id=1`,
	} {
		if _, err := pool.Exec(ctx, q); err == nil {
			t.Fatalf("accepted: %s", q)
		}
	}
}

func TestRestoreCredentialAndJobs(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	old, _ := secrets.New(bytes.Repeat([]byte{4}, 32))
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "s", BaseURL: "https://mail.example"})
	a1, _ := st.CreateAccount(ctx, "test", old, store.Account{ServerID: srv, Email: "a@x", AuthMode: "app_password", Username: "a@x"}, "pw-a")
	a2, _ := st.CreateAccount(ctx, "test", old, store.Account{ServerID: srv, Email: "b@x", AuthMode: "app_password", Username: "b@x"}, "pw-b")

	if err := st.SetRestoreCredential(ctx, "admin", old, a1, "app_password", "a-write", ""); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("app_password without secret: %v", err)
	}
	if err := st.SetRestoreCredential(ctx, "admin", old, a1, "service_account", "a@x", ""); !errors.Is(err, store.ErrInvalid) {
		t.Fatalf("service_account without server service account: %v", err)
	}
	if err := st.SetRestoreCredential(ctx, "admin", old, a1, "app_password", "a-write", "write-secret-1"); err != nil {
		t.Fatal(err)
	}
	acc, _ := st.GetAccount(ctx, a1)
	if s, err := acc.RestoreSecret(old); err != nil || s != "write-secret-1" || acc.RestoreMode != "app_password" || acc.RestoreUsername != "a-write" {
		t.Fatalf("%v %q %+v", err, s, acc.RestoreMode)
	}
	// AAD binding: the ciphertext copied to another account does not decrypt.
	mustExec(t, st, `UPDATE archive_accounts SET restore_mode='app_password', restore_username='x', restore_secret_enc=(SELECT restore_secret_enc FROM archive_accounts WHERE id=$1),
		restore_secret_key_id=(SELECT restore_secret_key_id FROM archive_accounts WHERE id=$1) WHERE id=$2`, a1, a2)
	if b, _ := st.GetAccount(ctx, a2); func() bool { _, err := b.RestoreSecret(old); return err == nil }() {
		t.Fatal("restore secret not bound to its row")
	}
	if err := st.SetRestoreCredential(ctx, "admin", old, a2, "", "", ""); err != nil {
		t.Fatal(err)
	}
	// rotate-key re-encrypts the restore secret.
	cur, _ := secrets.New(bytes.Repeat([]byte{5}, 32), bytes.Repeat([]byte{4}, 32))
	if _, err := st.RotateSecrets(ctx, "cli", cur); err != nil {
		t.Fatal(err)
	}
	acc, _ = st.GetAccount(ctx, a1)
	newOnly, _ := secrets.New(bytes.Repeat([]byte{5}, 32))
	if s, err := acc.RestoreSecret(newOnly); err != nil || s != "write-secret-1" {
		t.Fatalf("not rotated: %v", err)
	}
	// Audit entries never hold the secret.
	if n := scalar(t, st, `SELECT count(*) FROM audit_log WHERE details::text LIKE '%write-secret%'`); n != 0 {
		t.Fatal("secret in audit log")
	}
	if scalar(t, st, `SELECT count(*) FROM audit_log WHERE action='account.restore_credential'`) != 2 {
		t.Fatal("credential changes not audited")
	}

	// Jobs: create, cancel while queued, finish counters, purge removes them.
	mustExec(t, st, `INSERT INTO collections (account_id, kind, href) VALUES ($1,'calendar','/c/')`, a1)
	sum := sha256.Sum256([]byte("x"))
	mustExec(t, st, `INSERT INTO items (collection_id, href, uid, kind) VALUES (1,'/c/1.ics','u1','event'), (1,'/c/2.ics','u2','event')`)
	mustExec(t, st, `INSERT INTO item_versions (item_id, version_no, sha256, raw) VALUES (1,1,$1,'x'), (2,1,$1,'y')`, sum[:])
	job := store.RestoreJob{SourceKind: "collection", SourceAccountID: a1, SourceCollectionID: 1, SourceLabel: "a@x/c",
		TargetAccountID: a1, CollectionKind: "calendar", CollectionName: "Restored", CollectionSegment: "restored-1", StripScheduling: true}
	items := []store.RestoreJobItem{{ItemID: 1, VersionID: 1, Kind: "event", UID: "u1", Title: "Secret meeting", Name: "u1.ics"},
		{ItemID: 2, VersionID: 2, Kind: "event", UID: "u2", Name: "u2.ics"}}
	if _, err := st.CreateRestoreJob(ctx, "admin", job, nil); !errors.Is(err, store.ErrInvalid) {
		t.Fatal("empty job accepted")
	}
	id1, err := st.CreateRestoreJob(ctx, "admin", job, items)
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := st.CreateRestoreJob(ctx, "admin", job, items)
	if now, err := st.CancelRestoreJob(ctx, "admin", id1); err != nil || !now {
		t.Fatalf("cancel queued: %v %v", now, err)
	}
	j1, _ := st.RestoreJob(ctx, id1)
	if j1.Status != store.JobCanceled || j1.Skipped != 2 || !j1.Finished() {
		t.Fatalf("%+v", j1)
	}
	if _, err := st.CancelRestoreJob(ctx, "admin", id1); !errors.Is(err, store.ErrInvalid) {
		t.Fatal("finished job canceled twice")
	}
	if ids, _ := st.RunnableRestoreJobs(ctx); !slices.Equal(ids, []int64{id2}) {
		t.Fatalf("runnable %v", ids)
	}
	open, _ := st.OpenRestoreItems(ctx, id2)
	open[0].Status = store.ItemWritten
	_ = st.UpdateRestoreItem(ctx, open[0])
	open[1].Status, open[1].HTTPStatus, open[1].Error = store.ItemFailed, 403, "PUT: 403"
	_ = st.UpdateRestoreItem(ctx, open[1])
	j2, err := st.FinishRestoreJob(ctx, id2, store.JobPartial, "")
	if err != nil || j2.Written != 1 || j2.Failed != 1 || j2.Status != store.JobPartial || j2.FinishedAt == nil {
		t.Fatalf("%+v %v", j2, err)
	}
	if f, n, _ := st.RestoreJobItems(ctx, id2, true, 0, 10); n != 1 || f[0].HTTPStatus != 403 {
		t.Fatalf("failed filter %v", f)
	}
	if js, n, _ := st.RestoreJobs(ctx, store.JobFilter{Status: store.JobPartial}); n != 1 || js[0].ID != id2 || js[0].TargetEmail != "a@x" {
		t.Fatalf("filter %v", js)
	}
	// Restored badge: the archived collection with the job's href.
	_ = st.SetRestoreCollection(ctx, id2, "/c/")
	if c, _ := st.VisibleCollection(ctx, store.Viewer{Admin: true}, 1); c.RestoredBy != id2 {
		t.Fatalf("badge %d", c.RestoredBy)
	}
	if j, _ := st.RestoreJob(ctx, id2); j.ArchivedID != 1 {
		t.Fatal("archived collection not linked")
	}
	// Purge removes plans holding titles of the purged archive.
	if _, err := st.PurgeAccount(ctx, "admin", a1, "a@x", false); err != nil {
		t.Fatal(err)
	}
	if scalar(t, st, `SELECT count(*) FROM restore_jobs`) != 0 || scalar(t, st, `SELECT count(*) FROM restore_job_items`) != 0 {
		t.Fatal("restore plans survived the purge")
	}
	if n := scalar(t, st, `SELECT count(*) FROM audit_log WHERE details::text LIKE '%Secret meeting%'`); n != 0 {
		t.Fatal("item title in audit")
	}
}

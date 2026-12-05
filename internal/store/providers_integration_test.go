// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func mustExec(t *testing.T, st *store.Store, q string, args ...any) {
	t.Helper()
	if _, err := st.Pool.Exec(context.Background(), q, args...); err != nil {
		t.Fatal(err)
	}
}

// TestMigration0004Upgrade: data written by v0.4.0 (schema 0001-0003)
// survives 0004 unchanged and stays usable.
func TestMigration0004Upgrade(t *testing.T) {
	pool := dbtest.PoolAt(t, "0003_search_export.sql")
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	box, _ := secrets.New(bytes.Repeat([]byte{7}, 32))

	// Rows as v0.4.0 wrote them (its store code, reproduced in SQL).
	mustExec(t, st, `INSERT INTO source_servers (kind, name, base_url) VALUES ('stalwart','old','https://mail.example')`)
	mustExec(t, st, `INSERT INTO archive_accounts (server_id, email, auth_mode, username, secret_enc, secret_key_id)
		VALUES (1,'Alice@example.org','app_password','alice@example.org','\x',''),
		       (1,'alice@EXAMPLE.org','service_account','alice@example.org%svc','\x','')`) // case-only duplicate
	for id, sec := range map[int64]string{1: "app-pw", 2: "svc-pw"} {
		ct, kid, _ := box.Encrypt([]byte(sec), secrets.AccountAAD(id, "secret"))
		mustExec(t, st, `UPDATE archive_accounts SET secret_enc=$2, secret_key_id=$3 WHERE id=$1`, id, ct, kid)
	}
	mustExec(t, st, `INSERT INTO collections (account_id, kind, href) VALUES (1,'calendar','/c/')`)
	mustExec(t, st, `INSERT INTO items (collection_id, href, uid, kind) VALUES (1,'/c/1.ics','u1','event')`)
	sum := sha256.Sum256([]byte("BEGIN:VCALENDAR"))
	mustExec(t, st, `INSERT INTO item_versions (item_id, version_no, sha256, raw, summary) VALUES (1,1,$1,'BEGIN:VCALENDAR','Kickoff')`, sum[:])
	mustExec(t, st, `UPDATE items SET current_version_id=1`)

	applied, err := db.Migrate(ctx, pool) // 0004 and later (the store code needs the current schema)
	if err != nil || len(applied) < 1 || applied[0] != "0004_providers.sql" {
		t.Fatalf("migrate: %v %v", applied, err)
	}
	for id, want := range map[int64]string{1: "app-pw", 2: "svc-pw"} {
		acc, err := st.GetAccount(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if got, err := acc.Secret(box); err != nil || got != want || acc.ImportSource != "manual" || acc.RemoteID != "" || acc.UsesServerCredential() {
			t.Fatalf("account %d after upgrade: %q %v %+v", id, got, err, acc)
		}
	}
	sv, err := st.GetServer(ctx, 1)
	if err != nil || sv.HasAPIKey() || sv.HasServiceAccount() || sv.APIURL != "" {
		t.Fatalf("%+v %v", sv, err)
	}
	var summary string
	if err := pool.QueryRow(ctx, `SELECT v.summary FROM items i JOIN item_versions v ON v.id=i.current_version_id`).Scan(&summary); err != nil || summary != "Kickoff" {
		t.Fatal(summary, err)
	}
	// The case-insensitive index was skipped because of the duplicate; the
	// store still refuses a third spelling.
	_, err = st.CreateAccount(ctx, "test", box, store.Account{ServerID: 1, Email: "ALICE@example.org", AuthMode: "app_password", Username: "a"}, "x")
	if !errors.Is(err, store.ErrConflict) {
		t.Fatal(err)
	}
}

func TestServerCredentialsAndRotation(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	oldKey, newKey := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	box, _ := secrets.New(oldKey)

	id, err := st.CreateServer(ctx, "test", store.Server{Kind: "stalwart", Name: "s", BaseURL: "https://m.example", APIURL: "https://api.example"})
	if err != nil {
		t.Fatal(err)
	}
	id2, _ := st.CreateServer(ctx, "test", store.Server{Kind: "mailcow", Name: "m", BaseURL: "https://m2.example"})
	if err := st.SetServerAPIKey(ctx, "test", box, id, "API_secret_key"); err != nil {
		t.Fatal(err)
	}
	// Service mode without a server credential is refused.
	_, err = st.CreateAccount(ctx, "test", box, store.Account{ServerID: id, Email: "a@x", AuthMode: "service_account", Username: "a@x"}, "")
	if !errors.Is(err, store.ErrInvalid) {
		t.Fatal(err)
	}
	if err := st.SetServerServiceAccount(ctx, "test", box, id, "svc@x", "svc-secret"); err != nil {
		t.Fatal(err)
	}
	accID, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: id, Email: "a@x", AuthMode: "service_account", Username: "a@x",
		RemoteID: "r1", ImportSource: "provider"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: id, Email: "A@X", AuthMode: "app_password", Username: "a"}, "pw"); !errors.Is(err, store.ErrConflict) {
		t.Fatal("case-insensitive duplicate:", err)
	}
	if _, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: id, Email: "b@x", AuthMode: "app_password", Username: "b@x"}, ""); !errors.Is(err, store.ErrInvalid) {
		t.Fatal("app password without secret:", err)
	}
	// Switching a server-credential account to app_password violates the CHECK.
	acc, _ := st.GetAccount(ctx, accID)
	acc.AuthMode = "app_password"
	if err := st.UpdateAccount(ctx, "test", acc); !errors.Is(err, store.ErrInvalid) {
		t.Fatal(err)
	}
	if err := st.SetServerServiceAccount(ctx, "test", box, id, "", ""); !errors.Is(err, store.ErrInUse) {
		t.Fatal("clearing a used service account:", err)
	}
	acc, _ = st.GetAccount(ctx, accID)
	if !acc.UsesServerCredential() || acc.RemoteID != "r1" || acc.ImportSource != "provider" {
		t.Fatalf("%+v", acc)
	}
	if _, err := acc.Secret(box); err == nil {
		t.Fatal("server-credential account has no own secret")
	}
	appID, _ := st.CreateAccount(ctx, "test", box, store.Account{ServerID: id2, Email: "c@x", AuthMode: "app_password", Username: "c@x"}, "c-pw")

	// AAD binding: a ciphertext copied to another server fails.
	mustExec(t, st, `UPDATE source_servers SET api_key_enc=(SELECT api_key_enc FROM source_servers WHERE id=$1),
		api_key_key_id=(SELECT api_key_key_id FROM source_servers WHERE id=$1) WHERE id=$2`, id, id2)
	s2, _ := st.GetServer(ctx, id2)
	if _, err := s2.APIKey(box); err == nil {
		t.Fatal("copied API key decrypted")
	}
	if err := st.SetServerAPIKey(ctx, "test", box, id2, ""); err != nil {
		t.Fatal(err)
	}

	// Rotation covers API key, service secret and account secrets.
	rot, _ := secrets.New(newKey, oldKey)
	n, err := st.RotateSecrets(ctx, "test", rot)
	if err != nil || n != 3 {
		t.Fatalf("rotated %d: %v", n, err)
	}
	onlyNew, _ := secrets.New(newKey)
	sv, _ := st.GetServer(ctx, id)
	if k, err := sv.APIKey(onlyNew); err != nil || k != "API_secret_key" {
		t.Fatal(k, err)
	}
	if s, err := sv.ServiceSecret(onlyNew); err != nil || s != "svc-secret" || sv.ServiceUsername != "svc@x" || sv.APIURL != "https://api.example" {
		t.Fatal(s, err)
	}
	if _, err := sv.APIKey(box); err == nil {
		t.Fatal("old key still decrypts")
	}
	a2, _ := st.GetAccount(ctx, appID)
	if s, err := a2.Secret(onlyNew); err != nil || s != "c-pw" {
		t.Fatal(s, err)
	}
	if n, _ := st.RotateSecrets(ctx, "test", rot); n != 0 {
		t.Fatalf("second rotation re-encrypted %d", n)
	}
	var audits int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE action IN ('server.api_key_set','server.api_key_clear','server.service_account_set')`).Scan(&audits)
	if audits != 3 {
		t.Fatalf("audits %d", audits)
	}
}

func TestWizardState(t *testing.T) {
	pool := dbtest.Pool(t)
	st := &store.Store{Pool: pool}
	ctx := context.Background()
	mustExec(t, st, `INSERT INTO users (username, role, password_hash) VALUES ('admin','admin','x')`)
	s1, s2 := bytes.Repeat([]byte{1}, 32), bytes.Repeat([]byte{2}, 32)
	mustExec(t, st, `INSERT INTO sessions (id, user_id, state, csrf_token, expires_at) VALUES ($1,1,'active','t',now()+interval '1h'),
		($2,1,'active','t',now()+interval '1h')`, s1, s2)
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "mailcow", Name: "m", BaseURL: "https://m.example"})
	id, err := st.CreateWizard(ctx, s1, srv, []provider.RemoteAccount{{ID: "a@x", Email: "a@x", Active: true}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := st.GetWizard(ctx, s2, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("other session sees wizard:", err)
	}
	if err := st.SetWizardSelection(ctx, s2, id, []string{"a@x"}); !errors.Is(err, store.ErrNotFound) {
		t.Fatal(err)
	}
	if err := st.SetWizardSelection(ctx, s1, id, []string{"a@x"}); err != nil {
		t.Fatal(err)
	}
	w, err := st.GetWizard(ctx, s1, id)
	if err != nil || len(w.Remote) != 1 || w.Remote[0].Email != "a@x" || len(w.Selected) != 1 || w.ServerID != srv {
		t.Fatalf("%+v %v", w, err)
	}
	mustExec(t, st, `UPDATE import_wizards SET expires_at=now()-interval '1s'`)
	if _, err := st.GetWizard(ctx, s1, id); !errors.Is(err, store.ErrNotFound) {
		t.Fatal("expired wizard still usable")
	}
	if n, err := st.DeleteExpiredWizards(ctx); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	// Logging out (session deleted) removes the wizard.
	id, _ = st.CreateWizard(ctx, s1, srv, nil)
	mustExec(t, st, `DELETE FROM sessions WHERE id=$1`, s1)
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM import_wizards WHERE id=$1`, id).Scan(&n)
	if n != 0 {
		t.Fatal("wizard survived its session")
	}
}

// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav/davtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func TestRestoreCredentialCLI(t *testing.T) {
	ctx := context.Background()
	pool := dbtest.Pool(t)
	key := bytes.Repeat([]byte{9}, 32)
	box, _ := secrets.New(key)
	st := &store.Store{Pool: pool}
	d := davtest.New("alice", "pw-alice")
	defer d.Close()
	d.AddCollection(&davtest.Collection{Href: "/dav/calendars/alice/main/", Kind: "calendar", Name: "Main"})
	srv, _ := st.CreateServer(ctx, "test", store.Server{Kind: "generic", Name: "fake", BaseURL: d.URL})
	acc, err := st.CreateAccount(ctx, "test", box, store.Account{ServerID: srv, Email: "alice@example.com", AuthMode: "app_password",
		Username: "alice"}, "pw-alice")
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARCHIVER_DATABASE_URL", pool.Config().ConnString())
	t.Setenv("ARCHIVER_MASTER_KEY", base64.StdEncoding.EncodeToString(key))
	id := strconv.FormatInt(acc, 10)
	secretFile := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(secretFile, []byte("pw-alice\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli := func(args ...string) error {
		return run(ctx, "account", append([]string{"restore-credential"}, args...))
	}

	// The secret is never a flag value.
	if err := cli("set", "--id", id, "--secret", "x"); err == nil {
		t.Fatal("--secret accepted")
	}
	if err := cli("test", "--id", id); err == nil || !strings.Contains(err.Error(), "no restore credential") {
		t.Fatalf("test without credential: %v", err)
	}
	if err := cli("set", "--id", id, "--username", "alice", "--secret-file", secretFile); err != nil {
		t.Fatal(err)
	}
	a, _ := st.GetAccount(ctx, acc)
	if sec, err := a.RestoreSecret(box); a.RestoreMode != "app_password" || a.RestoreUsername != "alice" || err != nil || sec != "pw-alice" {
		t.Fatalf("stored: %+v %v", a, err)
	}
	if err := cli("set", "--id", id, "--mode", "service_account"); err == nil {
		t.Fatal("service_account without a server service account accepted")
	}
	if err := cli("test", "--id", id); err != nil {
		t.Fatalf("test: %v", err)
	}
	if v, _ := st.VisibleAccount(ctx, store.Viewer{Admin: true}, acc); v.RestoreTestedAt == nil || v.RestoreTestError != "" {
		t.Fatalf("test result not recorded: %+v", v)
	}
	if err := cli("clear", "--id", id); err != nil {
		t.Fatal(err)
	}
	if a, _ = st.GetAccount(ctx, acc); a.RestoreMode != "" {
		t.Fatal("not cleared")
	}
	var n int
	_ = pool.QueryRow(ctx, `SELECT count(*) FROM audit_log WHERE actor='cli' AND action IN ('account.restore_credential','account.restore_test')`).Scan(&n)
	if n != 4 { // set, test (failed: no credential), test, clear
		t.Fatalf("%d audit entries", n)
	}
	var details string
	_ = pool.QueryRow(ctx, `SELECT string_agg(details::text, ' ') FROM audit_log`).Scan(&details)
	if strings.Contains(details, "pw-alice") {
		t.Fatal("secret in audit log")
	}
}

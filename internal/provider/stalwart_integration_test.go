// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package provider_test

import (
	"context"
	"fmt"
	"os"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/stalwarttest"
)

// TestStalwartListing lists 60+ accounts of a throwaway domain through a
// least-privilege API key (authenticate, sysAccountQuery, sysAccountGet),
// in pages of 25.
func TestStalwartListing(t *testing.T) {
	sw := stalwarttest.New(t)
	d := sw.NewDomain()
	listerPW := "Lister-" + stalwarttest.Rand(8)
	users := []stalwarttest.User{{Name: "lister", Password: listerPW,
		Permissions: stalwarttest.Replace("authenticate", "sysAccountGet", "sysAccountQuery", "sysApiKeyCreate")}}
	for i := range 60 {
		users = append(users, stalwarttest.User{Name: fmt.Sprintf("u%02d", i), Password: "Pw-" + stalwarttest.Rand(8)})
	}
	users[5].Permissions = map[string]any{"@type": "Merge", "enabledPermissions": map[string]any{}, "disabledPermissions": map[string]any{"authenticate": true}}
	ids := sw.CreateUsers(d, users...)
	key := sw.APIKey("lister@"+d.Name, listerPW, "authenticate", "sysAccountGet", "sysAccountQuery")
	ctx := context.Background()

	p, err := provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: sw.URL, APIKey: key, PageSize: 25})
	if err != nil {
		t.Fatal(err)
	}
	accs, err := p.ListAccounts(ctx)
	if err != nil {
		t.Fatal(err)
	}
	found := map[string]provider.RemoteAccount{}
	for _, a := range accs {
		if a.Domain == d.Name {
			found[a.Email] = a
		}
	}
	if len(found) != 61 {
		t.Fatalf("found %d of 61 accounts in %s (total listed %d)", len(found), d.Name, len(accs))
	}
	u := found["u07@"+d.Name]
	if u.ID != ids["u07"] || !u.Active || u.Kind != "user" {
		t.Fatalf("%+v", u)
	}
	if found["u04@"+d.Name].Active || !found["u05@"+d.Name].Active { // users[5] is u04 (index 0 is lister): authenticate disabled
		t.Fatalf("active flags: %+v %+v", found["u04@"+d.Name], found["u05@"+d.Name])
	}

	// A key without the listing permissions is "forbidden", a wrong key "unauthorized".
	weak := sw.APIKey("lister@"+d.Name, listerPW, "authenticate")
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: sw.URL, APIKey: weak})
	if _, err := p.ListAccounts(ctx); provider.KindOf(err) != provider.ErrForbidden {
		t.Fatalf("weak key: %v", err)
	}
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: sw.URL, APIKey: "API_AAAAnotavalidkey"})
	if _, err := p.ListAccounts(ctx); provider.KindOf(err) != provider.ErrUnauthorized {
		t.Fatalf("bad key: %v", err)
	}
	// Basic auth "user:password" (e.g. the admin) works as well.
	p, _ = provider.New(provider.Config{Kind: provider.KindStalwart, BaseURL: sw.URL, APIKey: os.Getenv("ARCHIVER_TEST_STALWART_ADMIN")})
	if n, err := p.Test(ctx); err != nil || n < 61 {
		t.Fatalf("admin basic auth: %d %v", n, err)
	}
}

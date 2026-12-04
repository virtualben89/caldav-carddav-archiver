// SPDX-License-Identifier: AGPL-3.0-only

// Package dbtest gives integration tests an isolated, migrated schema in the
// database named by ARCHIVER_TEST_DATABASE_URL.
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
)

// Pool returns a pool whose search_path is a fresh schema (dropped at the
// end of the test). The test is skipped if no database is configured.
func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	raw := os.Getenv("ARCHIVER_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("ARCHIVER_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := db.Open(ctx, raw, 0)
	if err != nil {
		t.Fatal(err)
	}
	// Extensions belong in public, not in the throwaway schema. Parallel test
	// packages may race here; a duplicate error is harmless.
	_, _ = admin.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm; CREATE EXTENSION IF NOT EXISTS unaccent")
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	schema := "test_" + hex.EncodeToString(b)
	if _, err := admin.Exec(ctx, "CREATE SCHEMA "+schema); err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("bad ARCHIVER_TEST_DATABASE_URL")
	}
	q := u.Query()
	q.Set("search_path", schema+",public") // extensions live in public
	u.RawQuery = q.Encode()
	pool, err := db.Open(ctx, u.String(), 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		pool.Close()
		_, _ = admin.Exec(context.Background(), "DROP SCHEMA "+schema+" CASCADE")
		admin.Close()
	})
	if _, err := db.Migrate(ctx, pool); err != nil {
		t.Fatal(err)
	}
	return pool
}

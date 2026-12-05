// SPDX-License-Identifier: AGPL-3.0-only

// Package dbtest gives integration tests an isolated, migrated database.
// Advisory locks and tables are database-wide, so every test gets its own
// database, cloned from a migrated template, on the server named by
// ARCHIVER_TEST_DATABASE_URL (the user needs CREATEDB).
package dbtest

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"net/url"
	"os"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/virtualben89/caldav-carddav-archiver/internal/db"
)

const (
	templateDB = "archiver_tpl"
	// templateLock serializes template (re)creation and cloning across
	// test packages running in parallel; it is taken in the maintenance DB.
	templateLock = 0x74706c64
)

// Pool returns a pool on a fresh database (dropped at the end of the test).
// The test is skipped if no database is configured.
func Pool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	return PoolAt(t, "")
}

// PoolAt is Pool with migrations applied only up to and including last
// ("" = all), for upgrade tests.
func PoolAt(t *testing.T, last string) *pgxpool.Pool {
	t.Helper()
	raw := os.Getenv("ARCHIVER_TEST_DATABASE_URL")
	if raw == "" {
		t.Skip("ARCHIVER_TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	admin, err := pgx.Connect(ctx, raw)
	if err != nil {
		t.Fatal(err)
	}
	b := make([]byte, 6)
	_, _ = rand.Read(b)
	name := "test_" + hex.EncodeToString(b)
	create := func(tpl string) error {
		if _, err := admin.Exec(ctx, "SELECT pg_advisory_lock($1)", templateLock); err != nil {
			return err
		}
		defer func() { _, _ = admin.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1)", templateLock) }()
		if tpl == "" {
			_, err := admin.Exec(ctx, "CREATE DATABASE "+name)
			return err
		}
		if err := ensureTemplate(ctx, admin, raw); err != nil {
			return err
		}
		_, err := admin.Exec(ctx, "CREATE DATABASE "+name+" TEMPLATE "+tpl)
		return err
	}
	tpl := templateDB
	if last != "" {
		tpl = ""
	}
	if err := create(tpl); err != nil {
		_ = admin.Close(ctx)
		t.Fatal(err)
	}
	pool, err := db.Open(ctx, withDB(t, raw, name), 0)
	t.Cleanup(func() {
		if pool != nil {
			pool.Close()
		}
		_, _ = admin.Exec(context.Background(), "DROP DATABASE IF EXISTS "+name+" WITH (FORCE)")
		_ = admin.Close(context.Background())
	})
	if err != nil {
		t.Fatal(err)
	}
	if tpl == "" {
		if _, err := pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm; CREATE EXTENSION IF NOT EXISTS unaccent"); err != nil {
			t.Fatal(err)
		}
		if _, err := db.MigrateTo(ctx, pool, last); err != nil {
			t.Fatal(err)
		}
	}
	return pool
}

// ensureTemplate creates the fully migrated template database if missing and
// applies migrations added since (idempotent). Caller holds templateLock.
func ensureTemplate(ctx context.Context, admin *pgx.Conn, raw string) error {
	var exists bool
	if err := admin.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM pg_database WHERE datname = $1)", templateDB).Scan(&exists); err != nil {
		return err
	}
	if !exists {
		if _, err := admin.Exec(ctx, "CREATE DATABASE "+templateDB); err != nil {
			return err
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return err
	}
	u.Path = "/" + templateDB
	pool, err := db.Open(ctx, u.String(), 0)
	if err != nil {
		return err
	}
	defer pool.Close() // must be closed: CREATE DATABASE ... TEMPLATE needs no sessions on it
	if _, err := pool.Exec(ctx, "CREATE EXTENSION IF NOT EXISTS pg_trgm; CREATE EXTENSION IF NOT EXISTS unaccent"); err != nil {
		return err
	}
	_, err = db.MigrateTo(ctx, pool, "")
	return err
}

func withDB(t *testing.T, raw, name string) string {
	t.Helper()
	u, err := url.Parse(raw)
	if err != nil {
		t.Fatal("bad ARCHIVER_TEST_DATABASE_URL")
	}
	u.Path = "/" + name
	return u.String()
}

// Seed spreads randomly over the given collections n synthetic items
// (every 5th a contact, the rest events) having 1..maxVersions versions each
// (about n*(maxVersions+1)/2 versions), with German/accented words in the
// text fields. For performance checks only; it bypasses the store.
func Seed(t *testing.T, pool *pgxpool.Pool, collections []int64, n, maxVersions int) {
	t.Helper()
	ctx := context.Background()
	exec := func(q string, args ...any) {
		if _, err := pool.Exec(ctx, q, args...); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO items (collection_id, href, uid, kind)
			SELECT ($1::bigint[])[1 + floor(random() * cardinality($1::bigint[]))::int], '/seed/' || g || '.ics', 'seed-' || g,
				CASE WHEN g % 5 = 0 THEN 'contact' ELSE 'event' END
			FROM generate_series(1, $2::int) g`, collections, n)
	exec(`INSERT INTO item_versions (item_id, version_no, sha256, raw, fetched_at, summary, description, location, dtstart, dtend,
				fn, emails, org)
			SELECT i.id, v, sha256(convert_to(i.id || '-' || v, 'UTF8')), 'BEGIN:VCALENDAR', now() - make_interval(days => $1 - v),
				CASE WHEN i.kind = 'event' THEN w[1 + floor(random() * 24)::int] || ' ' || w[1 + floor(random() * 24)::int] || ' ' || i.id END,
				CASE WHEN i.kind = 'event' THEN 'Notizen zu ' || w[1 + floor(random() * 24)::int] || ' und ' || w[1 + floor(random() * 24)::int] END,
				CASE WHEN i.kind = 'event' THEN w[1 + floor(random() * 24)::int] || 'straße ' || (i.id % 200) END,
				CASE WHEN i.kind = 'event' THEN timestamptz '2024-01-01' + make_interval(days => (i.id % 1100)::int) END,
				CASE WHEN i.kind = 'event' THEN timestamptz '2024-01-01' + make_interval(days => (i.id % 1100)::int, hours => 1) END,
				CASE WHEN i.kind = 'contact' THEN w[1 + floor(random() * 24)::int] || ' Person ' || i.id END,
				CASE WHEN i.kind = 'contact' THEN ARRAY['person' || i.id || '@example.com'] ELSE '{}' END,
				CASE WHEN i.kind = 'contact' THEN w[1 + floor(random() * 24)::int] || ' GmbH' END
			FROM items i CROSS JOIN generate_series(1, $1::int) v
			CROSS JOIN (SELECT ARRAY['Besprechung', 'Termin', 'Projekt', 'Müller', 'Renée', 'Café', 'Budget', 'Planung', 'Arzt',
				'Geburtstag', 'Review', 'Sprint', 'Kunde', 'Angebot', 'Urlaub', 'Zahnarzt', 'Konferenz', 'Workshop', 'Abendessen',
				'Telefonat', 'Jürgen', 'Straßenfest', 'Übergabe', 'Öffnung'] AS w) words
			WHERE i.href LIKE '/seed/%' AND v <= 1 + i.id % $1`, maxVersions)
	exec(`UPDATE items SET current_version_id = m.id FROM (SELECT DISTINCT ON (item_id) item_id, id FROM item_versions
			ORDER BY item_id, version_no DESC) m WHERE m.item_id = items.id AND items.href LIKE '/seed/%'`)
	exec(`ANALYZE`)
}

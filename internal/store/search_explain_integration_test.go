// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
)

// TestSearchExplain seeds ~50k item versions and prints EXPLAIN ANALYZE plans
// and timings of the main search and export queries, checking that the
// selective queries use the indexes (for common words a sequential scan is
// the planner's correct choice). Opt-in (slow): ARCHIVER_TEST_EXPLAIN=1.
func TestSearchExplain(t *testing.T) {
	if os.Getenv("ARCHIVER_TEST_EXPLAIN") == "" {
		t.Skip("set ARCHIVER_TEST_EXPLAIN=1")
	}
	f := newSearchFixture(t)
	ctx := context.Background()
	start := time.Now()
	dbtest.Seed(t, f.st.Pool, []int64{f.calA, f.cardA, f.calB}, 20000, 4)
	var versions int
	must(t, f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM item_versions`).Scan(&versions))
	t.Logf("seeded %d item versions in %s", versions, time.Since(start).Round(time.Millisecond))
	var visibleToUser int
	must(t, f.st.Pool.QueryRow(ctx, `SELECT count(*) FROM items i JOIN collections c ON c.id = i.collection_id
		JOIN user_account_access x ON x.account_id = c.account_id WHERE x.user_id = $1`, f.user.UserID).Scan(&visibleToUser))
	t.Logf("items visible to the user: %d", visibleToUser)

	explain := func(name, sql string, args []any, wantIndex string) {
		t.Helper()
		rows, err := f.st.Pool.Query(ctx, "EXPLAIN (ANALYZE, COSTS OFF) "+sql, args...)
		must(t, err)
		lines, err := pgx.CollectRows(rows, pgx.RowTo[string])
		must(t, err)
		plan := strings.Join(lines, "\n")
		t.Logf("=== %s\n%s", name, plan)
		if wantIndex != "" && !strings.Contains(plan, wantIndex) {
			t.Errorf("%s: %s not used", name, wantIndex)
		}
	}
	day := func(s string) *time.Time { d, _ := time.Parse(time.DateOnly, s); return &d }
	for _, c := range []struct {
		name  string
		v     Viewer
		q     SearchQuery
		mode  string
		index string
	}{
		{"fts common word (~10% of rows), admin", f.admin, SearchQuery{Text: "Besprechung"}, ModeFTS, ""},
		{"fts prefix, user", f.user, SearchQuery{Text: "Bespr"}, ModeFTS, ""},
		{"fts rare word, user", f.user, SearchQuery{Text: "Renee 4711"}, ModeFTS, "item_versions_search_idx"},
		{"fts phrase all versions, rare", f.admin, SearchQuery{Text: `"Old title Zebra"`, AllVersions: true}, ModeFTS, "item_versions_search_idx"},
		{"fts phrase all versions, common", f.admin, SearchQuery{Text: `"Notizen zu Budget"`, AllVersions: true}, ModeFTS, ""},
		{"fts + date range + kind", f.user, SearchQuery{Text: "Termin", Kind: "event", From: day("2025-01-01"), To: day("2025-02-01")}, ModeFTS, ""},
		{"trigram substring, rare", f.user, SearchQuery{Text: "itle zebr"}, ModeTrgm, "item_versions_trgm_idx"},
		{"trigram substring, common", f.user, SearchQuery{Text: "sprechun"}, ModeTrgm, ""},
		{"trigram typo", f.admin, SearchQuery{Text: "Zahnartz"}, ModeTrgm, "item_versions_trgm_idx"},
	} {
		cte, _, _, args := buildSearch(c.v, c.q, c.mode)
		explain(c.name+" (count)", cte+`SELECT count(*) FROM (SELECT 1 FROM hits LIMIT 1001) t`, args, c.index)
		c.q.Trgm = true
		t0 := time.Now()
		res, err := f.st.Search(ctx, c.v, c.q)
		must(t, err)
		t.Logf("Search(%s): %d hits (capped %v, mode %s) in %s", c.name, res.Total, res.Capped, res.Mode, time.Since(t0).Round(time.Microsecond))
	}
	// Export point-in-time item query for one collection.
	at := time.Now().Add(-48 * time.Hour)
	explain("export items at T", `SELECT i.id, v.version_no FROM items i JOIN LATERAL (SELECT x.version_no FROM item_versions x
		WHERE x.item_id = i.id AND x.fetched_at <= $2 ORDER BY x.version_no DESC LIMIT 1) v ON true
		WHERE i.collection_id = $1 AND NOT EXISTS (SELECT 1 FROM item_deletions d WHERE d.item_id = i.id AND d.deleted_at <= $2
		AND (d.restored_at IS NULL OR d.restored_at > $2))`, []any{f.calA, at}, "item_versions_item_id_version_no_key")
}

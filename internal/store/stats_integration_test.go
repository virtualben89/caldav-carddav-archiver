// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store

import (
	"context"
	"fmt"
	"testing"
)

// checkStats compares the maintained counters with real counts.
func checkStats(t *testing.T, st *Store, step string) {
	t.Helper()
	var bad []string
	rows, err := st.Pool.Query(context.Background(), `SELECT c.id, coalesce(s.items, 0), coalesce(s.deleted, 0), coalesce(s.versions, 0),
		(SELECT count(*) FROM items i WHERE i.collection_id = c.id),
		(SELECT count(*) FROM items i WHERE i.collection_id = c.id AND i.deleted_at IS NOT NULL),
		(SELECT count(*) FROM item_versions v JOIN items i ON i.id = v.item_id WHERE i.collection_id = c.id)
		FROM collections c LEFT JOIN collection_stats s ON s.collection_id = c.id`)
	must(t, err)
	for rows.Next() {
		var id, si, sd, sv, ri, rd, rv int64
		must(t, rows.Scan(&id, &si, &sd, &sv, &ri, &rd, &rv))
		if si != ri || sd != rd || sv != rv {
			bad = append(bad, fmt.Sprintf("collection %d: stats %d/%d/%d, real %d/%d/%d", id, si, sd, sv, ri, rd, rv))
		}
	}
	must(t, rows.Err())
	var orphans int
	must(t, st.Pool.QueryRow(context.Background(), `SELECT count(*) FROM collection_stats s WHERE NOT EXISTS (SELECT 1 FROM collections c WHERE c.id = s.collection_id)`).Scan(&orphans))
	if len(bad) > 0 || orphans > 0 {
		t.Fatalf("%s: %v (orphans %d)", step, bad, orphans)
	}
}

// TestCollectionStats: the maintained counters stay exact through new and
// changed versions, deletion and reappearance, retention and purge.
func TestCollectionStats(t *testing.T) {
	f := newSearchFixture(t) // stores items in 3 collections, incl. a second version and a deletion
	ctx := context.Background()
	checkStats(t, f.st, "fixture")
	store := func(href, data string) {
		_, err := f.st.StoreBatch(ctx, f.calA, []Fetched{{Href: href, ETag: "x", Data: []byte(data)}})
		must(t, err)
	}
	store("/a/cal/9.ics", string(vevent("9", "New", "20270101T090000Z", "")))
	store("/a/cal/9.ics", string(vevent("9", "Changed", "20270101T090000Z", "")))
	store("/a/cal/9.ics", string(vevent("9", "Changed", "20270101T090000Z", ""))) // unchanged content
	checkStats(t, f.st, "new + changed")
	_, err := f.st.MarkItemsDeleted(ctx, f.calA, []string{"/a/cal/9.ics", "/a/cal/1.ics"})
	must(t, err)
	checkStats(t, f.st, "deleted")
	store("/a/cal/9.ics", string(vevent("9", "Back", "20270101T090000Z", ""))) // reappears with new content
	checkStats(t, f.st, "reappeared")
	bulk(t, f.st, f.calB, 500)
	checkStats(t, f.st, "bulk insert")
	// Retention removes old versions and items deleted before the cutoff.
	_, err = f.st.Pool.Exec(ctx, `UPDATE item_versions SET fetched_at = fetched_at - interval '400 days'`)
	must(t, err)
	_, err = f.st.Pool.Exec(ctx, `UPDATE items SET deleted_at = deleted_at - interval '400 days' WHERE deleted_at IS NOT NULL`)
	must(t, err)
	_, err = f.st.Pool.Exec(ctx, `UPDATE item_deletions SET deleted_at = deleted_at - interval '400 days'`)
	must(t, err)
	res, err := f.st.ApplyRetention(ctx, "test", f.accA, 30, 2)
	must(t, err)
	if res.Items == 0 {
		t.Fatalf("retention removed nothing: %+v", res)
	}
	checkStats(t, f.st, "retention")
	_, err = f.st.PurgeAccount(ctx, "test", f.accB, "b@example.com", true)
	must(t, err)
	checkStats(t, f.st, "purge")
}

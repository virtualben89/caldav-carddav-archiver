// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package store

import (
	"context"
	"testing"
	"time"
)

// TestReextract: versions stored by an older extraction (Windows TZID read
// as UTC, series as one range) are corrected in batches; unchanged rows are
// not written; the run is recorded and not repeated.
func TestReextract(t *testing.T) {
	f := newSearchFixture(t)
	ctx := context.Background()
	raw := "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nUID:old\r\nSUMMARY:Old weekly\r\nDTSTART;TZID=W. Europe Standard Time:20260105T090000\r\n" +
		"RRULE:FREQ=WEEKLY;COUNT=10\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	var id int64
	must(t, f.st.Pool.QueryRow(ctx, `WITH i AS (INSERT INTO items (collection_id, href, uid, kind) VALUES ($1, '/a/cal/old.ics', 'old', 'event') RETURNING id)
		INSERT INTO item_versions (item_id, version_no, sha256, raw, summary, dtstart, occ)
		SELECT id, 1, sha256('x'), $2, 'Old weekly', '2026-01-05 09:00:00Z',
			tstzmultirange(tstzrange('2026-01-05 09:00:00Z', '2026-01-05 09:00:00Z', '[]')) FROM i RETURNING id`, f.calA, raw).Scan(&id))
	_, err := f.st.Pool.Exec(ctx, `UPDATE items SET current_version_id = $1 WHERE uid = 'old'`, id)
	must(t, err)
	// The fixture's other versions were stored by the current extraction.
	_, err = f.st.Pool.Exec(ctx, `DELETE FROM settings WHERE key = 'extract_version'`)
	must(t, err)

	cursor, done, err := f.st.ReextractState(ctx)
	if err != nil || done || cursor != 0 {
		t.Fatalf("state %d %v %v", cursor, done, err)
	}
	changed := 0
	for i := 0; !done; i++ {
		var n int
		cursor, n, done, err = f.st.ReextractBatch(ctx, cursor, 2)
		must(t, err)
		changed += n
		if i > 20 {
			t.Fatal("no progress")
		}
	}
	if changed != 1 {
		t.Fatalf("%d rows changed, want only the old one", changed)
	}
	var start time.Time
	var hit bool
	must(t, f.st.Pool.QueryRow(ctx, `SELECT dtstart, occ && tstzrange('2026-02-02 07:00:00Z', '2026-02-02 09:00:00Z') FROM item_versions WHERE id = $1`, id).
		Scan(&start, &hit))
	if !start.Equal(time.Date(2026, 1, 5, 8, 0, 0, 0, time.UTC)) || !hit {
		t.Fatalf("after re-extraction: start %v, 5th occurrence matched %v", start, hit)
	}
	// The date filter reads item_occ, which the occ update trigger refreshed.
	from, to := time.Date(2026, 2, 2, 7, 0, 0, 0, time.UTC), time.Date(2026, 2, 2, 9, 0, 0, 0, time.UTC)
	res, err := f.st.Search(ctx, Viewer{Admin: true}, SearchQuery{Kind: "event", From: &from, To: &to})
	must(t, err)
	if len(res.Hits) != 1 || res.Hits[0].Title != "Old weekly" {
		t.Fatalf("date filter after re-extraction: %+v", res.Hits)
	}
	if _, done, _ := f.st.ReextractState(ctx); !done {
		t.Fatal("not recorded as done")
	}
}

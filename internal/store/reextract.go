// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/extract"
)

// ExtractVersion is raised whenever field extraction changes in a way that
// existing versions must be read again (2: occurrences, VTIMEZONE and
// Windows zone names, M7). serve then re-extracts in the background.
const ExtractVersion = 2

const (
	settingExtractVersion = "extract_version"
	settingExtractCursor  = "extract_cursor" // last item_versions.id done
)

// ReextractState returns the cursor of a pending re-extraction, or done.
func (s *Store) ReextractState(ctx context.Context) (cursor int64, done bool, err error) {
	v, err := s.IntSetting(ctx, settingExtractVersion, 1)
	if err != nil || v >= ExtractVersion {
		return 0, err == nil, err
	}
	c, err := s.IntSetting(ctx, settingExtractCursor, 0)
	return int64(c), false, err
}

// ReextractBatch re-reads the dates and occurrences of up to limit
// event/task versions after cursor and updates the rows whose values
// changed. It returns the new cursor, the number of changed rows and
// whether the archive is complete (then the version is recorded).
func (s *Store) ReextractBatch(ctx context.Context, cursor int64, limit int) (int64, int, bool, error) {
	rows, err := s.Pool.Query(ctx, `SELECT v.id, v.raw FROM item_versions v JOIN items i ON i.id = v.item_id
		WHERE v.id > $1 AND i.kind IN ('event','todo') ORDER BY v.id LIMIT $2`, cursor, limit)
	if err != nil {
		return cursor, 0, false, err
	}
	type row struct {
		id  int64
		raw string
	}
	list, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
		var x row
		return x, r.Scan(&x.id, &x.raw)
	})
	if err != nil {
		return cursor, 0, false, err
	}
	changed := 0
	err = pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		b := &pgx.Batch{}
		for _, x := range list {
			f := extract.Parse([]byte(x.raw))
			st, en := OccurArgs(f.Occur)
			b.Queue(`UPDATE item_versions v SET dtstart = $2, dtend = $3, due = $4, occ = n.occ FROM (SELECT `+occSQL("$5", "$6")+` AS occ) n
				WHERE v.id = $1 AND (v.dtstart, v.dtend, v.due, v.occ) IS DISTINCT FROM ($2::timestamptz, $3::timestamptz, $4::timestamptz, n.occ)`,
				x.id, f.Start, f.End, f.Due, st, en)
		}
		br := tx.SendBatch(ctx, b)
		for range list {
			tag, err := br.Exec()
			if err != nil {
				_ = br.Close()
				return err
			}
			changed += int(tag.RowsAffected())
		}
		if err := br.Close(); err != nil {
			return err
		}
		if len(list) > 0 {
			cursor = list[len(list)-1].id
		}
		done := len(list) < limit
		key, val := settingExtractCursor, any(cursor)
		if done {
			if _, err := tx.Exec(ctx, `DELETE FROM settings WHERE key = $1`, settingExtractCursor); err != nil {
				return err
			}
			key, val = settingExtractVersion, ExtractVersion
		}
		_, err := tx.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, to_jsonb($2::bigint))
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, key, val)
		return err
	})
	if err != nil {
		return cursor, 0, false, err
	}
	return cursor, changed, len(list) < limit, nil
}

// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Snapshot is a consistent, read-only, RBAC-scoped view of the archive as of
// At, used by the exporter.
type Snapshot struct {
	At time.Time
	tx pgx.Tx
	v  Viewer
}

// ExportSnapshot runs fn in one read-only REPEATABLE READ transaction, so a
// sync running in parallel cannot make the files of one export inconsistent.
// at nil means "now" (the transaction start).
func (s *Store) ExportSnapshot(ctx context.Context, v Viewer, at *time.Time, fn func(*Snapshot) error) error {
	return pgx.BeginTxFunc(ctx, s.Pool, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly}, func(tx pgx.Tx) error {
		sn := &Snapshot{tx: tx, v: v}
		if at != nil {
			sn.At = *at
		} else if err := tx.QueryRow(ctx, `SELECT now()`).Scan(&sn.At); err != nil {
			return err
		}
		return fn(sn)
	})
}

// Account returns id and e-mail of an account the viewer may see.
func (sn *Snapshot) Account(ctx context.Context, id int64) (int64, string, error) {
	var email string
	err := sn.tx.QueryRow(ctx, `SELECT a.email FROM archive_accounts a WHERE `+visible+` AND a.id = $3`, sn.v.Admin, sn.v.UserID, id).Scan(&email)
	if errors.Is(err, pgx.ErrNoRows) {
		return 0, "", ErrNotFound
	}
	return id, email, err
}

// ExportCollection is a collection to export.
type ExportCollection struct {
	ID          int64
	Kind        string
	Href        string
	DisplayName string
}

// Collections lists an account's collections (collectionID > 0: only that one).
func (sn *Snapshot) Collections(ctx context.Context, accountID, collectionID int64) ([]ExportCollection, error) {
	rows, err := sn.tx.Query(ctx, `SELECT c.id, c.kind, c.href, c.display_name
		FROM collections c JOIN archive_accounts a ON a.id = c.account_id
		WHERE `+visible+` AND c.account_id = $3 AND ($4 = 0 OR c.id = $4) ORDER BY c.id`, sn.v.Admin, sn.v.UserID, accountID, collectionID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (ExportCollection, error) {
		var c ExportCollection
		return c, r.Scan(&c.ID, &c.Kind, &c.Href, &c.DisplayName)
	})
}

// ExportItem is an item in the version that was current at the snapshot time.
type ExportItem struct {
	ItemID    int64
	VersionID int64
	Href      string
	UID       string
	Kind      string
	ColKind   string // kind of the item's collection (calendar, addressbook)
	ColID     int64
	Title     string // summary or FN of that version
	VersionNo int
	SHA256    []byte
	FetchedAt time.Time
	Raw       string
	Deleted   bool // deleted at the snapshot time
}

// Items streams a collection's items as of At to fn (ordered by item id).
// An item exists at At if it has a version fetched at or before At; it is
// deleted at At if a deletion interval [deleted_at, restored_at) of the item
// or of its collection contains At. Deleted items are skipped unless includeDeleted.
func (sn *Snapshot) Items(ctx context.Context, collectionID int64, includeDeleted bool, fn func(ExportItem) error) error {
	return sn.items(ctx, `i.collection_id = $3`, collectionID, includeDeleted, fn)
}

// ItemsByID is Items for a selection of item ids (any collections), e.g. a
// restore of selected items. Items without a version at At are left out.
func (sn *Snapshot) ItemsByID(ctx context.Context, ids []int64, includeDeleted bool, fn func(ExportItem) error) error {
	return sn.items(ctx, `i.id = ANY($3)`, ids, includeDeleted, fn)
}

// items runs the point-in-time query; pred is a constant using $3 = arg.
func (sn *Snapshot) items(ctx context.Context, pred string, arg any, includeDeleted bool, fn func(ExportItem) error) error {
	rows, err := sn.tx.Query(ctx, `SELECT * FROM (
		SELECT i.id, v.id AS version_id, i.href, i.uid, i.kind, c.kind AS col_kind, c.id AS col_id, v.title, v.version_no, v.sha256, v.fetched_at, v.raw,
			EXISTS (SELECT 1 FROM collection_deletions cd
				WHERE cd.collection_id = c.id AND cd.deleted_at <= $4 AND (cd.restored_at IS NULL OR cd.restored_at > $4)) OR EXISTS (SELECT 1 FROM item_deletions d
				WHERE d.item_id = i.id AND d.deleted_at <= $4 AND (d.restored_at IS NULL OR d.restored_at > $4)) AS deleted
		FROM items i JOIN collections c ON c.id = i.collection_id JOIN archive_accounts a ON a.id = c.account_id
		JOIN LATERAL (SELECT x.id, coalesce(x.summary, x.fn, '') AS title, x.version_no, x.sha256, x.fetched_at, x.raw FROM item_versions x
			WHERE x.item_id = i.id AND x.fetched_at <= $4 ORDER BY x.version_no DESC LIMIT 1) v ON true
		WHERE `+visible+` AND `+pred+`) t
		WHERE $5 OR NOT deleted ORDER BY id`, sn.v.Admin, sn.v.UserID, arg, sn.At, includeDeleted)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var it ExportItem
		if err := rows.Scan(&it.ItemID, &it.VersionID, &it.Href, &it.UID, &it.Kind, &it.ColKind, &it.ColID, &it.Title, &it.VersionNo, &it.SHA256, &it.FetchedAt, &it.Raw, &it.Deleted); err != nil {
			return err
		}
		if err := fn(it); err != nil {
			return err
		}
	}
	return rows.Err()
}

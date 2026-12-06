// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

// Retention semantics (cutoff = now - N days):
//   - a non-current version is pruned once a newer version was archived at or
//     before the cutoff: for any time T >= cutoff that newer one (or a later
//     one) is the state at T, so point-in-time results inside the window stay
//     exact; the current version of an item is never pruned;
//   - an item deleted at or before the cutoff (or whose collection was) is
//     removed completely with its versions and deletion intervals;
//   - deletion intervals closed before the cutoff and emptied deleted
//     collections are removed.
// States before the cutoff are no longer reconstructible; the cutoff is
// stored as archive_accounts.retention_cutoff.

const pruneVersionsWhere = `FROM item_versions v JOIN items i ON i.id = v.item_id JOIN collections c ON c.id = i.collection_id
	WHERE c.account_id = $1 AND v.id <> i.current_version_id
		AND EXISTS (SELECT 1 FROM item_versions n WHERE n.item_id = v.item_id AND n.version_no > v.version_no AND n.fetched_at <= $2)`

const pruneItemsWhere = `FROM items i JOIN collections c ON c.id = i.collection_id
	WHERE c.account_id = $1 AND ((i.deleted_at IS NOT NULL AND i.deleted_at <= $2) OR EXISTS (SELECT 1 FROM collection_deletions d
		WHERE d.collection_id = c.id AND d.restored_at IS NULL AND d.deleted_at <= $2))`

// RetentionCounts is what a retention run deletes (or would delete).
type RetentionCounts struct {
	Versions int64 // old versions of kept items
	Items    int64 // deleted items removed completely
	ItemVers int64 // versions of those items
}

// RetentionPreview counts what retention with days would delete now (dry run).
func (s *Store) RetentionPreview(ctx context.Context, accountID int64, days int) (RetentionCounts, error) {
	var c RetentionCounts
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	err := s.Pool.QueryRow(ctx, `SELECT (SELECT count(*) `+pruneVersionsWhere+` AND NOT (`+deletedItem+`)),
		(SELECT count(*) `+pruneItemsWhere+`),
		(SELECT count(*) FROM item_versions x WHERE x.item_id IN (SELECT i.id `+pruneItemsWhere+`))`, accountID, cutoff).
		Scan(&c.Versions, &c.Items, &c.ItemVers)
	return c, err
}

// deletedItem matches items (alias i, collection c) removed completely, so
// the version preview does not count them twice.
const deletedItem = `(i.deleted_at IS NOT NULL AND i.deleted_at <= $2) OR EXISTS (SELECT 1 FROM collection_deletions d
	WHERE d.collection_id = c.id AND d.restored_at IS NULL AND d.deleted_at <= $2)`

// withAccountLock runs fn on a connection holding the account's sync lock
// (ErrBusy if a sync or another job holds it).
func (s *Store) withAccountLock(ctx context.Context, id int64, fn func(*pgxpool.Conn) error) error {
	conn, err := s.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var ok bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2::int)", SyncLockNamespace, id).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return ErrBusy
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1, $2::int)", SyncLockNamespace, id)
	}()
	return fn(conn)
}

// ApplyRetention prunes an account's archive for days (see above) in
// batches of batch rows, records the cutoff and audits the counts.
func (s *Store) ApplyRetention(ctx context.Context, actor string, accountID int64, days, batch int) (RetentionCounts, error) {
	var res RetentionCounts
	if batch <= 0 {
		batch = 1000
	}
	cutoff := time.Now().Add(-time.Duration(days) * 24 * time.Hour)
	err := s.withAccountLock(ctx, accountID, func(conn *pgxpool.Conn) error {
		for {
			tag, err := conn.Exec(ctx, `DELETE FROM item_versions WHERE id IN (SELECT v.id `+pruneVersionsWhere+` AND NOT (`+deletedItem+`) LIMIT $3)`, accountID, cutoff, batch)
			if err != nil {
				return err
			}
			res.Versions += tag.RowsAffected()
			if tag.RowsAffected() < int64(batch) {
				break
			}
		}
		for {
			rows, err := conn.Query(ctx, `SELECT i.id `+pruneItemsWhere+` LIMIT $3`, accountID, cutoff, batch)
			if err != nil {
				return err
			}
			ids, err := pgx.CollectRows(rows, pgx.RowTo[int64])
			if err != nil {
				return err
			}
			if len(ids) == 0 {
				break
			}
			n, err := deleteItems(ctx, conn, ids)
			if err != nil {
				return err
			}
			res.Items += int64(len(ids))
			res.ItemVers += n
		}
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			if _, err := tx.Exec(ctx, `DELETE FROM item_deletions d USING items i, collections c WHERE d.item_id = i.id
				AND i.collection_id = c.id AND c.account_id = $1 AND d.restored_at IS NOT NULL AND d.restored_at <= $2`, accountID, cutoff); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `DELETE FROM collection_deletions d USING collections c WHERE d.collection_id = c.id
				AND c.account_id = $1 AND d.restored_at IS NOT NULL AND d.restored_at <= $2`, accountID, cutoff); err != nil {
				return err
			}
			gone := `SELECT c.id FROM collections c JOIN collection_deletions d ON d.collection_id = c.id
				WHERE c.account_id = $1 AND d.restored_at IS NULL AND d.deleted_at <= $2
				AND NOT EXISTS (SELECT 1 FROM items i WHERE i.collection_id = c.id)`
			if _, err := tx.Exec(ctx, `WITH g AS (`+gone+`), d AS (DELETE FROM collection_deletions WHERE collection_id IN (SELECT id FROM g))
				DELETE FROM collections WHERE id IN (SELECT id FROM g)`, accountID, cutoff); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE archive_accounts SET retention_cutoff = GREATEST(retention_cutoff, $2), retention_run_at = now()
				WHERE id = $1`, accountID, cutoff); err != nil {
				return err
			}
			return Audit(ctx, tx, actor, "retention.apply", "account", fmt.Sprint(accountID), map[string]any{
				"days": days, "cutoff": cutoff.UTC().Format(time.RFC3339), "versions": res.Versions, "items": res.Items, "item_versions": res.ItemVers})
		})
	})
	return res, err
}

// deleteItems removes items with their versions and deletion intervals in
// one transaction and returns the number of versions deleted.
func deleteItems(ctx context.Context, q interface {
	Begin(context.Context) (pgx.Tx, error)
}, ids []int64) (int64, error) {
	var n int64
	err := pgx.BeginFunc(ctx, q, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `DELETE FROM item_deletions WHERE item_id = ANY($1)`, ids); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `UPDATE items SET current_version_id = NULL WHERE id = ANY($1)`, ids); err != nil {
			return err
		}
		tag, err := tx.Exec(ctx, `DELETE FROM item_versions WHERE item_id = ANY($1)`, ids)
		if err != nil {
			return err
		}
		n = tag.RowsAffected()
		_, err = tx.Exec(ctx, `DELETE FROM items WHERE id = ANY($1)`, ids)
		return err
	})
	return n, err
}

// RetentionTarget is an account with an effective retention period.
type RetentionTarget struct {
	ID    int64
	Email string
	Days  int
}

// RetentionTargets lists accounts with retention (own, else def; def <= 0 = unlimited).
func (s *Store) RetentionTargets(ctx context.Context, def int) ([]RetentionTarget, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, email, coalesce(retention_days, NULLIF($1, 0)) FROM archive_accounts
		WHERE coalesce(retention_days, NULLIF($1, 0)) IS NOT NULL ORDER BY id`, max(def, 0))
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (RetentionTarget, error) {
		var t RetentionTarget
		return t, r.Scan(&t.ID, &t.Email, &t.Days)
	})
}

// SetAccountRetention sets an account's own retention (0 = global default).
func (s *Store) SetAccountRetention(ctx context.Context, actor string, id int64, days int) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET retention_days = NULLIF($2, 0), updated_at = now() WHERE id = $1`, id, days)
		if err != nil {
			return mapCheck(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "account.retention", "account", fmt.Sprint(id), map[string]any{"days": days})
	})
}

// ErrConfirm means the purge confirmation did not match the account e-mail.
var ErrConfirm = errors.New("confirmation does not match the account e-mail")

// PurgeCounts is what a purge removed.
type PurgeCounts struct {
	Collections, Items, Versions, Runs int64
	AccountDeleted                     bool
}

// PurgeAccount permanently deletes an account's archive (collections, items,
// versions, deletion history, sync runs), confirmed by its e-mail address.
// With deleteAccount the account row and its assignments go too; otherwise
// the account is disabled so the next sync does not refill it. The audit
// entry keeps only ids and counts.
func (s *Store) PurgeAccount(ctx context.Context, actor string, id int64, confirm string, deleteAccount bool) (PurgeCounts, error) {
	var res PurgeCounts
	acc, err := s.GetAccount(ctx, id)
	if err != nil {
		return res, err
	}
	if !strings.EqualFold(strings.TrimSpace(confirm), acc.Email) {
		return res, ErrConfirm
	}
	err = s.withAccountLock(ctx, id, func(conn *pgxpool.Conn) error {
		return pgx.BeginFunc(ctx, conn, func(tx pgx.Tx) error {
			cols := `SELECT id FROM collections WHERE account_id = $1`
			items := `SELECT id FROM items WHERE collection_id IN (` + cols + `)`
			steps := []struct {
				sql string
				n   *int64
			}{
				// restore plans hold titles and UIDs of the archive: they go too
				{`DELETE FROM restore_jobs WHERE source_account_id = $1`, nil},
				{`DELETE FROM restore_job_items WHERE item_id IN (` + items + `)`, nil},
				{`DELETE FROM item_deletions WHERE item_id IN (` + items + `)`, nil},
				{`UPDATE items SET current_version_id = NULL WHERE collection_id IN (` + cols + `)`, nil},
				{`DELETE FROM item_versions WHERE item_id IN (` + items + `)`, &res.Versions},
				{`DELETE FROM items WHERE collection_id IN (` + cols + `)`, &res.Items},
				{`DELETE FROM collection_deletions WHERE collection_id IN (` + cols + `)`, nil},
				{`DELETE FROM collections WHERE account_id = $1`, &res.Collections},
				{`DELETE FROM sync_runs WHERE account_id = $1`, &res.Runs},
			}
			for _, st := range steps {
				tag, err := tx.Exec(ctx, st.sql, id)
				if err != nil {
					return err
				}
				if st.n != nil {
					*st.n = tag.RowsAffected()
				}
			}
			if _, err := tx.Exec(ctx, `DELETE FROM notification_conditions WHERE right(key, length($1)) = $1`, fmt.Sprintf(":acc:%d", id)); err != nil {
				return err
			}
			if deleteAccount {
				if _, err := tx.Exec(ctx, `DELETE FROM user_account_access WHERE account_id = $1`, id); err != nil {
					return err
				}
				if _, err := tx.Exec(ctx, `DELETE FROM archive_accounts WHERE id = $1`, id); err != nil {
					return err
				}
				res.AccountDeleted = true
			} else if _, err := tx.Exec(ctx, `UPDATE archive_accounts SET enabled = false, last_sync_at = NULL, last_status = NULL,
				last_error = NULL, consecutive_failures = 0, retention_cutoff = NULL, retention_run_at = NULL, updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
			return Audit(ctx, tx, actor, "account.purge", "account", fmt.Sprint(id), map[string]any{
				"collections": res.Collections, "items": res.Items, "versions": res.Versions, "runs": res.Runs, "account_deleted": deleteAccount})
		})
	})
	return res, err
}

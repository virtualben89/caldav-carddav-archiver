// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// SyncLockNamespace is the advisory lock namespace of per-account sync locks
// ("sync"); retention and purge take the same lock.
const SyncLockNamespace = 0x73796e63

// ErrBusy means a sync (or retention run) of the account holds its lock.
var ErrBusy = errors.New("the account is being synced right now")

// MaxBackoff caps the failure backoff (unless the interval itself is longer).
const MaxBackoff = 24 * time.Hour

// NextDue is when an account should be synced next. Healthy accounts run in
// a fixed slot per interval, offset by a hash of their id (jitter that is
// stable across restarts, so accounts do not all start at :00), and at least
// half an interval after the last sync. After consecutive failures the delay
// doubles per failure (interval, 2x, 4x ...) up to MaxBackoff. A never synced
// account is due immediately (zero time).
func NextDue(id int64, last *time.Time, interval time.Duration, failures int) time.Time {
	if last == nil || interval <= 0 {
		return time.Time{}
	}
	if failures > 0 {
		limit := max(MaxBackoff, interval)
		d := interval
		for i := 1; i < failures && d < limit; i++ {
			d *= 2
		}
		return last.Add(min(d, limit))
	}
	h := fnv.New64a()
	_, _ = fmt.Fprint(h, id)
	offset := int64(h.Sum64() % uint64(interval)) //nolint:gosec // interval > 0, result < interval
	earliest := last.Add(interval / 2).UnixNano()
	iv := int64(interval)
	k := (earliest - offset + iv - 1) / iv // ceil, earliest > offset for any real date
	return time.Unix(0, k*iv+offset).UTC()
}

// SchedState is what the scheduler needs to compute NextDue.
type SchedState struct {
	ID       int64
	Last     *time.Time
	Interval time.Duration // 0 = global default
	Failures int
}

// Due returns NextDue with def for accounts without their own interval.
func (x SchedState) Due(def time.Duration) time.Time {
	iv := x.Interval
	if iv <= 0 {
		iv = def
	}
	return NextDue(x.ID, x.Last, iv, x.Failures)
}

// ScheduleStates lists the enabled accounts' scheduling state.
func (s *Store) ScheduleStates(ctx context.Context) ([]SchedState, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, last_sync_at, coalesce(extract(epoch FROM sync_interval)::bigint, 0), consecutive_failures
		FROM archive_accounts WHERE enabled ORDER BY last_sync_at NULLS FIRST, id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (SchedState, error) {
		var x SchedState
		var secs int64
		err := r.Scan(&x.ID, &x.Last, &secs, &x.Failures)
		x.Interval = time.Duration(secs) * time.Second
		return x, err
	})
}

// DueAccounts returns enabled accounts whose NextDue (own interval or def)
// has passed, least recently synced first.
func (s *Store) DueAccounts(ctx context.Context, def time.Duration) ([]int64, error) {
	states, err := s.ScheduleStates(ctx)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var ids []int64
	for _, x := range states {
		if !x.Due(def).After(now) {
			ids = append(ids, x.ID)
		}
	}
	return ids, nil
}

// --- authentication mode ---

// SetAccountAuth switches an account between its own app password and the
// server's service account (secret "" in service_account mode; the server
// must have one) and audits it. The secret is never logged.
func (s *Store) SetAccountAuth(ctx context.Context, actor string, box *secrets.Box, id int64, mode, username, secret string) error {
	if username == "" || (mode == "app_password" && secret == "") || (mode != "app_password" && mode != "service_account") {
		return ErrInvalid
	}
	var ct []byte
	keyID := ""
	if secret != "" {
		var err error
		if ct, keyID, err = box.Encrypt([]byte(secret), secrets.AccountAAD(id, "secret")); err != nil {
			return err
		}
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if secret == "" {
			var svc bool
			err := tx.QueryRow(ctx, `SELECT s.service_username IS NOT NULL FROM archive_accounts a JOIN source_servers s ON s.id=a.server_id
				WHERE a.id=$1 FOR SHARE OF s`, id).Scan(&svc)
			if errors.Is(err, pgx.ErrNoRows) {
				return ErrNotFound
			}
			if err != nil {
				return err
			}
			if !svc {
				return ErrInvalid
			}
		}
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET auth_mode=$2, username=$3, secret_enc=$4, secret_key_id=$5,
			consecutive_failures=0, updated_at=now() WHERE id=$1`, id, mode, username, ct, keyID)
		if err != nil {
			return mapCheck(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "account.auth_mode", "account", fmt.Sprint(id),
			map[string]any{"auth_mode": mode, "username": username, "server_credential": secret == ""})
	})
}

// --- deletion guard ---

// Guard is a pending set of deletions withheld by the safety guard.
type Guard struct {
	CollectionID   int64
	AccountID      int64
	AccountEmail   string
	CollectionName string
	CollectionHref string
	Scope          string // items or collection
	Reason         string
	Withheld       int
	Active         int
	Hrefs          []string
	DetectedAt     time.Time
	UpdatedAt      time.Time
	Override       string // "" or "apply"
}

// MaxGuardHrefs bounds the stored list of withheld hrefs per collection.
const MaxGuardHrefs = 5000

// RecordGuard stores (or refreshes) withheld deletions of a collection. A
// pending "apply" override is kept.
func (s *Store) RecordGuard(ctx context.Context, colID int64, scope, reason string, withheld, active int, hrefs []string) error {
	if hrefs == nil {
		hrefs = []string{}
	}
	if len(hrefs) > MaxGuardHrefs {
		hrefs = hrefs[:MaxGuardHrefs]
	}
	_, err := s.Pool.Exec(ctx, `INSERT INTO deletion_guards (collection_id, scope, reason, withheld, active, hrefs)
		VALUES ($1,$2,$3,$4,$5,$6) ON CONFLICT (collection_id) DO UPDATE SET scope=EXCLUDED.scope, reason=EXCLUDED.reason,
		withheld=EXCLUDED.withheld, active=EXCLUDED.active, hrefs=EXCLUDED.hrefs, updated_at=now()`,
		colID, scope, reason, withheld, active, hrefs)
	return err
}

// ClearGuard removes a resolved guard entry (no-op if none).
func (s *Store) ClearGuard(ctx context.Context, colID int64) error {
	_, err := s.Pool.Exec(ctx, `DELETE FROM deletion_guards WHERE collection_id=$1 AND override IS NULL`, colID)
	return err
}

// GuardOverride reports whether an admin approved the withheld deletions of
// the collection, and by whom.
func (s *Store) GuardOverride(ctx context.Context, colID int64) (string, bool, error) {
	var actor string
	err := s.Pool.QueryRow(ctx, `SELECT coalesce(override_actor,'') FROM deletion_guards WHERE collection_id=$1 AND override='apply'`, colID).Scan(&actor)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", false, nil
	}
	return actor, err == nil, err
}

// ConsumeGuardOverride deletes an applied override after the sync used it and
// audits the applied deletions on behalf of the approving admin.
func (s *Store) ConsumeGuardOverride(ctx context.Context, colID int64, applied int) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var actor string
		err := tx.QueryRow(ctx, `DELETE FROM deletion_guards WHERE collection_id=$1 AND override='apply' RETURNING coalesce(override_actor,'')`, colID).Scan(&actor)
		if errors.Is(err, pgx.ErrNoRows) {
			return nil
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, "scheduler", "guard.applied", "collection", fmt.Sprint(colID), map[string]any{"deleted": applied, "approved_by": actor})
	})
}

// ApproveGuard marks the withheld deletions of a collection to be applied by
// its next sync (one-shot).
func (s *Store) ApproveGuard(ctx context.Context, actor string, colID int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var n int
		err := tx.QueryRow(ctx, `UPDATE deletion_guards SET override='apply', override_actor=$2 WHERE collection_id=$1 RETURNING withheld`,
			colID, actor).Scan(&n)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "guard.approve", "collection", fmt.Sprint(colID), map[string]any{"withheld": n})
	})
}

// KeepGuard dismisses withheld deletions: the hrefs (or, for a vanished
// collection, the collection itself) stay active in the archive and their
// absence on the server is ignored until they reappear.
func (s *Store) KeepGuard(ctx context.Context, actor string, colID int64) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var n int
		var scope string
		err := tx.QueryRow(ctx, `WITH g AS (DELETE FROM deletion_guards WHERE collection_id=$1 RETURNING scope, hrefs, withheld)
			UPDATE collections c SET guard_kept = ARRAY(SELECT DISTINCT x FROM unnest(c.guard_kept ||
				CASE WHEN g.scope='collection' THEN ARRAY[c.href] ELSE g.hrefs END) x ORDER BY 1)
			FROM g WHERE c.id=$1 RETURNING g.withheld, g.scope`, colID).Scan(&n, &scope)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		return Audit(ctx, tx, actor, "guard.keep", "collection", fmt.Sprint(colID), map[string]any{"withheld": n, "scope": scope})
	})
}

// GuardKept returns the hrefs kept by an admin for a collection.
func (s *Store) GuardKept(ctx context.Context, colID int64) ([]string, error) {
	var kept []string
	err := s.Pool.QueryRow(ctx, `SELECT guard_kept FROM collections WHERE id=$1`, colID).Scan(&kept)
	return kept, err
}

// SetGuardKept replaces the kept hrefs (the syncer drops reappeared ones).
func (s *Store) SetGuardKept(ctx context.Context, colID int64, kept []string) error {
	if kept == nil {
		kept = []string{}
	}
	_, err := s.Pool.Exec(ctx, `UPDATE collections SET guard_kept=$2 WHERE id=$1`, colID, kept)
	return err
}

const guardCols = `g.collection_id, a.id, a.email, c.display_name, c.href, g.scope, g.reason, g.withheld, g.active, g.hrefs,
	g.detected_at, g.updated_at, coalesce(g.override,'')`

func scanGuard(r pgx.Row) (Guard, error) {
	var g Guard
	err := r.Scan(&g.CollectionID, &g.AccountID, &g.AccountEmail, &g.CollectionName, &g.CollectionHref, &g.Scope, &g.Reason,
		&g.Withheld, &g.Active, &g.Hrefs, &g.DetectedAt, &g.UpdatedAt, &g.Override)
	if errors.Is(err, pgx.ErrNoRows) {
		return g, ErrNotFound
	}
	return g, err
}

// Guards lists all pending guards (admin view), newest first.
func (s *Store) Guards(ctx context.Context) ([]Guard, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+guardCols+` FROM deletion_guards g JOIN collections c ON c.id=g.collection_id
		JOIN archive_accounts a ON a.id=c.account_id ORDER BY g.updated_at DESC`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Guard, error) { return scanGuard(r) })
}

// GetGuard loads the guard of one collection.
func (s *Store) GetGuard(ctx context.Context, colID int64) (Guard, error) {
	return scanGuard(s.Pool.QueryRow(ctx, `SELECT `+guardCols+` FROM deletion_guards g JOIN collections c ON c.id=g.collection_id
		JOIN archive_accounts a ON a.id=c.account_id WHERE g.collection_id=$1`, colID))
}

// GuardItem is an archived item whose deletion is withheld.
type GuardItem struct {
	ID    int64
	Href  string
	Kind  string
	Title string
}

// GuardItems lists up to limit withheld items of a collection.
func (s *Store) GuardItems(ctx context.Context, colID int64, limit int) ([]GuardItem, error) {
	rows, err := s.Pool.Query(ctx, `SELECT i.id, i.href, i.kind, coalesce(v.summary, v.fn, '') FROM deletion_guards g
		JOIN items i ON i.collection_id=g.collection_id AND i.href = ANY(g.hrefs)
		LEFT JOIN item_versions v ON v.id=i.current_version_id
		WHERE g.collection_id=$1 ORDER BY lower(coalesce(v.summary, v.fn, '')), i.id LIMIT $2`, colID, limit)
	if err != nil {
		return nil, err
	}
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (GuardItem, error) {
		var x GuardItem
		return x, r.Scan(&x.ID, &x.Href, &x.Kind, &x.Title)
	})
	slices.SortStableFunc(items, func(a, b GuardItem) int { return naturalCmp(a.Title, b.Title) })
	return items, err
}

// naturalCmp compares case-insensitively with digit runs as numbers (s2 < s10).
func naturalCmp(a, b string) int {
	a, b = strings.ToLower(a), strings.ToLower(b)
	for a != "" && b != "" {
		da, db := digitRun(a), digitRun(b)
		if da > 0 && db > 0 {
			x, y := strings.TrimLeft(a[:da], "0"), strings.TrimLeft(b[:db], "0")
			if c := cmp.Or(cmp.Compare(len(x), len(y)), strings.Compare(x, y)); c != 0 {
				return c
			}
			a, b = a[da:], b[db:]
			continue
		}
		if a[0] != b[0] {
			return cmp.Compare(a[0], b[0])
		}
		a, b = a[1:], b[1:]
	}
	return cmp.Compare(len(a), len(b))
}

// digitRun is the length of the leading ASCII digit run of s.
func digitRun(s string) int {
	n := 0
	for n < len(s) && s[n] >= '0' && s[n] <= '9' {
		n++
	}
	return n
}

// --- collection deletion history ---

// CollectionDeletion is one interval in which a collection was missing.
type CollectionDeletion struct {
	DeletedAt  time.Time
	RestoredAt *time.Time
}

// VisibleCollectionDeletions lists a collection's deletion history if v may see it.
func (s *Store) VisibleCollectionDeletions(ctx context.Context, v Viewer, colID int64) ([]CollectionDeletion, error) {
	rows, err := s.Pool.Query(ctx, `SELECT d.deleted_at, d.restored_at FROM collection_deletions d
		JOIN collections c ON c.id=d.collection_id JOIN archive_accounts a ON a.id=c.account_id
		WHERE `+visible+` AND d.collection_id=$3 ORDER BY d.deleted_at DESC`, v.Admin, v.UserID, colID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CollectionDeletion, error) {
		var x CollectionDeletion
		return x, r.Scan(&x.DeletedAt, &x.RestoredAt)
	})
}

// --- generic settings ---

// IntSetting reads an integer setting (def if unset).
func (s *Store) IntSetting(ctx context.Context, key string, def int) (int, error) {
	var v int
	err := s.Pool.QueryRow(ctx, `SELECT value::int FROM settings WHERE key=$1 AND jsonb_typeof(value)='number'`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	return v, err
}

// StringSetting reads a string setting (def if unset).
func (s *Store) StringSetting(ctx context.Context, key, def string) (string, error) {
	var v string
	err := s.Pool.QueryRow(ctx, `SELECT value #>> '{}' FROM settings WHERE key=$1 AND jsonb_typeof(value)='string'`, key).Scan(&v)
	if errors.Is(err, pgx.ErrNoRows) {
		return def, nil
	}
	return v, err
}

// SetSettings stores several settings (values are JSON-encoded; nil deletes)
// in one transaction with one audit entry.
func (s *Store) SetSettings(ctx context.Context, actor string, values map[string]any) error {
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		for k, v := range values {
			var err error
			if v == nil {
				_, err = tx.Exec(ctx, `DELETE FROM settings WHERE key=$1`, k)
			} else {
				// Marshal explicitly: pgx would send a Go string as raw (invalid) JSON text.
				b, merr := json.Marshal(v)
				if merr != nil {
					return merr
				}
				_, err = tx.Exec(ctx, `INSERT INTO settings (key, value) VALUES ($1, $2::jsonb) ON CONFLICT (key) DO UPDATE SET value=EXCLUDED.value`, k, string(b))
			}
			if err != nil {
				return err
			}
		}
		return Audit(ctx, tx, actor, "settings.update", "setting", "", values)
	})
}

// Setting keys added in M5.
const (
	SettingFailureThreshold = "notify_failure_threshold" // consecutive failed runs before "sync failed" (default 2)
	SettingNotifyLanguage   = "notify_language"          // en or de
	SettingRetentionDays    = "retention_days_default"   // global default retention (unset = unlimited)
	SettingAuditRetention   = "audit_retention_days"     // unset = unlimited
)

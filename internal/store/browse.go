// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// Viewer scopes archive reads: admins see everything, users only accounts
// assigned to them. Every browse query below takes a Viewer and filters in
// SQL, so an unassigned object is indistinguishable from a missing one
// (ErrNotFound) and IDOR is impossible by construction.
type Viewer struct {
	UserID int64
	Admin  bool
}

// ViewerOf returns the scope for u.
func ViewerOf(u *User) Viewer { return Viewer{UserID: u.ID, Admin: u.IsAdmin()} }

// visible is the access predicate on archive_accounts alias a; it uses $1
// (admin) and $2 (user id).
const visible = `($1::boolean OR EXISTS (SELECT 1 FROM user_account_access x WHERE x.account_id = a.id AND x.user_id = $2))`

// AccountView is an account with server name and archive counters. It holds
// no credential material.
type AccountView struct {
	ID           int64
	ServerID     int64
	ServerName   string
	Email        string
	DisplayName  string
	AuthMode     string
	Username     string
	PrincipalURL string
	SyncInterval time.Duration
	Enabled      bool
	LastSyncAt   *time.Time
	LastStatus   string
	LastError    string
	Collections  int64
	Items        int64
	Versions     int64
	Deleted      int64

	Failures        int        // consecutive failed runs
	RetentionDays   int        // own retention (0 = global default)
	RetentionCutoff *time.Time // earliest reliably reconstructible point (last retention run)
	Guards          int        // collections with withheld deletions
	ServerCred      bool       // service_account mode with the server's credential

	RestoreMode      string     // "" = no restore credential
	RestoreUsername  string     // login (app_password) or impersonated user (service_account)
	RestoreTestedAt  *time.Time // last "Test write access"
	RestoreTestError string     // "" = last test passed
}

const accountViewSQL = `SELECT a.id, a.server_id, s.name, a.email, a.display_name, a.auth_mode, a.username,
	coalesce(a.principal_url,''), coalesce(extract(epoch FROM a.sync_interval)::bigint, 0), a.enabled, a.last_sync_at,
	coalesce(a.last_status,''), coalesce(a.last_error,''),
	a.consecutive_failures, coalesce(a.retention_days, 0), a.retention_cutoff,
	(SELECT count(*) FROM deletion_guards g JOIN collections c ON c.id = g.collection_id WHERE c.account_id = a.id),
	a.auth_mode = 'service_account' AND a.secret_enc IS NULL,
	coalesce(a.restore_mode,''), coalesce(a.restore_username,''), a.restore_tested_at, coalesce(a.restore_test_error,''),
	(SELECT count(*) FROM collections c WHERE c.account_id = a.id),
	(SELECT count(*) FROM items i JOIN collections c ON c.id = i.collection_id WHERE c.account_id = a.id),
	(SELECT count(*) FROM item_versions v JOIN items i ON i.id = v.item_id JOIN collections c ON c.id = i.collection_id
		WHERE c.account_id = a.id),
	(SELECT count(*) FROM items i JOIN collections c ON c.id = i.collection_id WHERE c.account_id = a.id AND i.deleted_at IS NOT NULL)
	FROM archive_accounts a JOIN source_servers s ON s.id = a.server_id WHERE ` + visible

func scanAccountView(r pgx.Row) (AccountView, error) {
	var a AccountView
	var secs int64
	err := r.Scan(&a.ID, &a.ServerID, &a.ServerName, &a.Email, &a.DisplayName, &a.AuthMode, &a.Username, &a.PrincipalURL,
		&secs, &a.Enabled, &a.LastSyncAt, &a.LastStatus, &a.LastError,
		&a.Failures, &a.RetentionDays, &a.RetentionCutoff, &a.Guards, &a.ServerCred,
		&a.RestoreMode, &a.RestoreUsername, &a.RestoreTestedAt, &a.RestoreTestError, &a.Collections, &a.Items, &a.Versions, &a.Deleted)
	if errors.Is(err, pgx.ErrNoRows) {
		return a, ErrNotFound
	}
	a.SyncInterval = time.Duration(secs) * time.Second
	return a, err
}

// VisibleAccounts lists the accounts v may see.
func (s *Store) VisibleAccounts(ctx context.Context, v Viewer) ([]AccountView, error) {
	rows, err := s.Pool.Query(ctx, accountViewSQL+` ORDER BY lower(a.email), a.id`, v.Admin, v.UserID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (AccountView, error) { return scanAccountView(r) })
}

// VisibleAccount loads one account if v may see it.
func (s *Store) VisibleAccount(ctx context.Context, v Viewer, id int64) (AccountView, error) {
	return scanAccountView(s.Pool.QueryRow(ctx, accountViewSQL+` AND a.id = $3`, v.Admin, v.UserID, id))
}

// CollectionView is an archived collection with counters.
type CollectionView struct {
	ID           int64
	AccountID    int64
	AccountEmail string
	Kind         string
	Href         string
	DisplayName  string
	Description  string
	Components   []string
	DeletedAt    *time.Time
	FirstSeenAt  time.Time
	LastSeenAt   time.Time
	Items        int64
	Deleted      int64
	RestoredBy   int64 // restore job that created this collection on the server (0 = none)
}

const collectionViewSQL = `SELECT c.id, c.account_id, a.email, c.kind, c.href, c.display_name, c.description, c.components,
	c.deleted_at, c.first_seen_at, c.last_seen_at,
	(SELECT count(*) FROM items i WHERE i.collection_id = c.id),
	(SELECT count(*) FROM items i WHERE i.collection_id = c.id AND i.deleted_at IS NOT NULL),
	coalesce((SELECT max(j.id) FROM restore_jobs j WHERE j.target_account_id = c.account_id
		AND (j.collection_href = c.href OR j.splits @> jsonb_build_array(jsonb_build_object('href', c.href)))), 0)
	FROM collections c JOIN archive_accounts a ON a.id = c.account_id WHERE ` + visible

func scanCollectionView(r pgx.Row) (CollectionView, error) {
	var c CollectionView
	err := r.Scan(&c.ID, &c.AccountID, &c.AccountEmail, &c.Kind, &c.Href, &c.DisplayName, &c.Description, &c.Components,
		&c.DeletedAt, &c.FirstSeenAt, &c.LastSeenAt, &c.Items, &c.Deleted, &c.RestoredBy)
	if errors.Is(err, pgx.ErrNoRows) {
		return c, ErrNotFound
	}
	return c, err
}

// VisibleCollections lists an account's collections (incl. deleted ones).
func (s *Store) VisibleCollections(ctx context.Context, v Viewer, accountID int64) ([]CollectionView, error) {
	rows, err := s.Pool.Query(ctx, collectionViewSQL+` AND c.account_id = $3 ORDER BY c.deleted_at NULLS FIRST, c.kind, lower(c.display_name), c.id`,
		v.Admin, v.UserID, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CollectionView, error) { return scanCollectionView(r) })
}

// VisibleAllCollections lists the collections of every account v may see
// (accountID > 0 restricts to one account), grouped by account e-mail.
func (s *Store) VisibleAllCollections(ctx context.Context, v Viewer, accountID int64) ([]CollectionView, error) {
	rows, err := s.Pool.Query(ctx, collectionViewSQL+` AND ($3 = 0 OR c.account_id = $3)
		ORDER BY lower(a.email), a.id, c.deleted_at NULLS FIRST, c.kind, lower(c.display_name), c.id`, v.Admin, v.UserID, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (CollectionView, error) { return scanCollectionView(r) })
}

// VisibleCollection loads one collection if v may see it.
func (s *Store) VisibleCollection(ctx context.Context, v Viewer, id int64) (CollectionView, error) {
	return scanCollectionView(s.Pool.QueryRow(ctx, collectionViewSQL+` AND c.id = $3`, v.Admin, v.UserID, id))
}

// ItemFilter selects items in a collection.
type ItemFilter struct {
	Kind           string // "" = all
	IncludeDeleted bool
	Title          string // substring of summary / FN ("" = all)
	Offset, Limit  int
}

// ItemRow is one line of the item list.
type ItemRow struct {
	ID        int64
	Kind      string
	UID       string
	Href      string
	Title     string
	Start     *time.Time
	DeletedAt *time.Time
	Versions  int64
	UpdatedAt *time.Time // fetch time of the current version
}

// likePattern escapes LIKE wildcards in a user-supplied substring.
func likePattern(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`)
	return "%" + r.Replace(s) + "%"
}

// VisibleItems lists items of a collection v may see, with the total count.
func (s *Store) VisibleItems(ctx context.Context, v Viewer, collectionID int64, f ItemFilter) ([]ItemRow, int, error) {
	if f.Limit <= 0 || f.Limit > 500 {
		f.Limit = 50
	}
	pat := ""
	if t := strings.TrimSpace(f.Title); t != "" {
		pat = likePattern(t)
	}
	rows, err := s.Pool.Query(ctx, `SELECT i.id, i.kind, i.uid, i.href, coalesce(cv.summary, cv.fn, ''), cv.dtstart, i.deleted_at,
		(SELECT count(*) FROM item_versions x WHERE x.item_id = i.id), cv.fetched_at, count(*) OVER ()
		FROM items i JOIN collections c ON c.id = i.collection_id JOIN archive_accounts a ON a.id = c.account_id
		LEFT JOIN item_versions cv ON cv.id = i.current_version_id
		WHERE `+visible+` AND i.collection_id = $3 AND ($4 = '' OR i.kind = $4) AND ($5 OR i.deleted_at IS NULL)
			AND ($6 = '' OR cv.summary ILIKE $6 OR cv.fn ILIKE $6)
		ORDER BY lower(coalesce(cv.summary, cv.fn, '')), i.id LIMIT $7 OFFSET $8`,
		v.Admin, v.UserID, collectionID, f.Kind, f.IncludeDeleted, pat, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, err
	}
	total := 0
	items, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (ItemRow, error) {
		var it ItemRow
		err := r.Scan(&it.ID, &it.Kind, &it.UID, &it.Href, &it.Title, &it.Start, &it.DeletedAt, &it.Versions, &it.UpdatedAt, &total)
		return it, err
	})
	return items, total, err
}

// ItemView is an item with its location in the archive.
type ItemView struct {
	ItemRow
	CollectionID      int64
	CollectionName    string
	CollectionDeleted bool
	AccountID         int64
	AccountEmail      string
	FirstSeenAt       time.Time
	LastSeenAt        time.Time
	CurrentVersionID  int64
}

// VisibleItem loads one item if v may see it.
func (s *Store) VisibleItem(ctx context.Context, v Viewer, id int64) (ItemView, error) {
	var it ItemView
	err := s.Pool.QueryRow(ctx, `SELECT i.id, i.kind, i.uid, i.href, coalesce(cv.summary, cv.fn, ''), cv.dtstart, i.deleted_at,
		(SELECT count(*) FROM item_versions x WHERE x.item_id = i.id), cv.fetched_at,
		c.id, c.display_name, c.deleted_at IS NOT NULL, a.id, a.email, i.first_seen_at, i.last_seen_at, coalesce(i.current_version_id, 0)
		FROM items i JOIN collections c ON c.id = i.collection_id JOIN archive_accounts a ON a.id = c.account_id
		LEFT JOIN item_versions cv ON cv.id = i.current_version_id
		WHERE `+visible+` AND i.id = $3`, v.Admin, v.UserID, id).
		Scan(&it.ID, &it.Kind, &it.UID, &it.Href, &it.Title, &it.Start, &it.DeletedAt, &it.Versions, &it.UpdatedAt,
			&it.CollectionID, &it.CollectionName, &it.CollectionDeleted, &it.AccountID, &it.AccountEmail,
			&it.FirstSeenAt, &it.LastSeenAt, &it.CurrentVersionID)
	if errors.Is(err, pgx.ErrNoRows) {
		return it, ErrNotFound
	}
	return it, err
}

// VisibleItemCollections returns the ids among ids that v may see (sorted)
// and their distinct collection ids (by collection id).
func (s *Store) VisibleItemCollections(ctx context.Context, v Viewer, ids []int64) ([]int64, []int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT i.id, i.collection_id FROM items i JOIN collections c ON c.id = i.collection_id
		JOIN archive_accounts a ON a.id = c.account_id WHERE `+visible+` AND i.id = ANY($3) ORDER BY i.id`, v.Admin, v.UserID, ids)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	var out, cols []int64
	for rows.Next() {
		var id, col int64
		if err := rows.Scan(&id, &col); err != nil {
			return nil, nil, err
		}
		out = append(out, id)
		if !slices.Contains(cols, col) {
			cols = append(cols, col)
		}
	}
	slices.Sort(cols)
	return out, cols, rows.Err()
}

// Version is one archived version with extracted fields. Raw is only
// filled by VisibleVersion.
type Version struct {
	ID          int64
	ItemID      int64
	ItemKind    string
	No          int
	ETag        string
	SHA256      []byte
	Size        int
	FetchedAt   time.Time
	Summary     string
	Description string
	Location    string
	Start       *time.Time
	End         *time.Time
	Due         *time.Time
	Status      string
	RRule       string
	Organizer   string
	Attendees   []string
	FN          string
	Emails      []string
	Phones      []string
	Org         string
	Categories  []string
	Raw         string
}

const versionCols = `v.id, v.item_id, i.kind, v.version_no, v.etag, v.sha256, octet_length(v.raw), v.fetched_at,
	coalesce(v.summary,''), coalesce(v.description,''), coalesce(v.location,''), v.dtstart, v.dtend, v.due,
	coalesce(v.status,''), coalesce(v.rrule,''), coalesce(v.organizer,''), v.attendees, coalesce(v.fn,''), v.emails,
	v.phones, coalesce(v.org,''), v.categories`

func versionDest(x *Version) []any {
	return []any{&x.ID, &x.ItemID, &x.ItemKind, &x.No, &x.ETag, &x.SHA256, &x.Size, &x.FetchedAt, &x.Summary, &x.Description,
		&x.Location, &x.Start, &x.End, &x.Due, &x.Status, &x.RRule, &x.Organizer, &x.Attendees, &x.FN, &x.Emails, &x.Phones,
		&x.Org, &x.Categories}
}

const versionFrom = ` FROM item_versions v JOIN items i ON i.id = v.item_id JOIN collections c ON c.id = i.collection_id
	JOIN archive_accounts a ON a.id = c.account_id WHERE ` + visible

// VisibleVersions lists an item's versions (newest first, without raw data).
func (s *Store) VisibleVersions(ctx context.Context, v Viewer, itemID int64) ([]Version, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+versionCols+versionFrom+` AND v.item_id = $3 ORDER BY v.version_no DESC`,
		v.Admin, v.UserID, itemID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (Version, error) {
		var x Version
		return x, r.Scan(versionDest(&x)...)
	})
}

// VisibleVersion loads one version including raw data if v may see it.
func (s *Store) VisibleVersion(ctx context.Context, v Viewer, id int64) (Version, error) {
	var x Version
	err := s.Pool.QueryRow(ctx, `SELECT `+versionCols+`, v.raw`+versionFrom+` AND v.id = $3`, v.Admin, v.UserID, id).
		Scan(append(versionDest(&x), &x.Raw)...)
	if errors.Is(err, pgx.ErrNoRows) {
		return x, ErrNotFound
	}
	return x, err
}

// RunView is a sync run with its account e-mail.
type RunView struct {
	Run
	AccountEmail string
}

// RecentRuns returns the latest sync runs of accounts v may see
// (accountID > 0 restricts to one account).
func (s *Store) RecentRuns(ctx context.Context, v Viewer, accountID int64, limit int) ([]RunView, error) {
	rows, err := s.Pool.Query(ctx, `SELECT r.id, r.account_id, r.started_at, r.finished_at, r.status, r.collections_seen,
		r.items_new, r.items_changed, r.items_deleted, r.items_unchanged, coalesce(r.error,''), a.email
		FROM sync_runs r JOIN archive_accounts a ON a.id = r.account_id
		WHERE `+visible+` AND ($3 = 0 OR r.account_id = $3) ORDER BY r.started_at DESC, r.id DESC LIMIT $4`,
		v.Admin, v.UserID, accountID, limit)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (RunView, error) {
		var x RunView
		return x, r.Scan(&x.ID, &x.AccountID, &x.StartedAt, &x.FinishedAt, &x.Status, &x.Counts.CollectionsSeen,
			&x.Counts.New, &x.Counts.Changed, &x.Counts.Deleted, &x.Counts.Unchanged, &x.Error, &x.AccountEmail)
	})
}

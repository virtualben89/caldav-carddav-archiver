// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/extract"
)

// StoredCollection is the archive's view of a collection.
type StoredCollection struct {
	ID        int64
	Kind      string
	Href      string
	SyncToken string
	CTag      string
	Deleted   bool
	// LastFullSyncAt is zero until a full reconciliation completed.
	LastFullSyncAt time.Time
	// Kept are hrefs an admin chose to keep despite their absence (guard "keep").
	Kept []string
}

// RemoteCollection carries the server properties to persist.
type RemoteCollection struct {
	Kind, Href, DisplayName, Description, Color string
	Components                                  []string
}

// Collections returns all archived collections of an account.
func (s *Store) Collections(ctx context.Context, accountID int64) ([]StoredCollection, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id, kind, href, sync_token, ctag, deleted_at IS NOT NULL, last_full_sync_at, guard_kept
		FROM collections WHERE account_id=$1 ORDER BY id`, accountID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (StoredCollection, error) {
		var c StoredCollection
		var last *time.Time
		err := r.Scan(&c.ID, &c.Kind, &c.Href, &c.SyncToken, &c.CTag, &c.Deleted, &last, &c.Kept)
		if last != nil {
			c.LastFullSyncAt = *last
		}
		return c, err
	})
}

// UpsertCollection records a collection seen on the server (clearing a
// previous deletion mark and closing its deletion interval). Sync state is
// NOT touched here; see SetCollectionState.
func (s *Store) UpsertCollection(ctx context.Context, accountID int64, c RemoteCollection) (int64, error) {
	comps := c.Components
	if comps == nil {
		comps = []string{}
	}
	var id int64
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO collections (account_id, kind, href, display_name, description, color, components)
			VALUES ($1,$2,$3,$4,$5,$6,$7)
			ON CONFLICT (account_id, href) DO UPDATE SET kind=EXCLUDED.kind, display_name=EXCLUDED.display_name,
				description=EXCLUDED.description, color=EXCLUDED.color, components=EXCLUDED.components,
				deleted_at=NULL, last_seen_at=now()
			RETURNING id`, accountID, c.Kind, c.Href, c.DisplayName, c.Description, c.Color, comps).Scan(&id)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `UPDATE collection_deletions SET restored_at=now() WHERE collection_id=$1 AND restored_at IS NULL`, id)
		return err
	})
	return id, err
}

// SetCollectionState stores the sync token and ctag after a collection was
// fully processed. full also records a completed full reconciliation.
func (s *Store) SetCollectionState(ctx context.Context, id int64, syncToken, ctag string, full bool) error {
	_, err := s.Pool.Exec(ctx, `UPDATE collections SET sync_token=$2, ctag=$3, last_seen_at=now(),
		last_full_sync_at = CASE WHEN $4 THEN now() ELSE last_full_sync_at END WHERE id=$1`, id, syncToken, ctag, full)
	return err
}

// MarkCollectionsDeleted sets deleted_at on the given collections (and only
// on them; their items keep their own state).
func (s *Store) MarkCollectionsDeleted(ctx context.Context, ids []int64) error {
	_, err := s.Pool.Exec(ctx, `WITH d AS (UPDATE collections SET deleted_at=now() WHERE id = ANY($1) AND deleted_at IS NULL
			RETURNING id)
		INSERT INTO collection_deletions (collection_id, deleted_at) SELECT id, now() FROM d`, ids)
	return err
}

// ItemState is the archive's view of an item's current version.
type ItemState struct {
	ETag    string
	SHA256  []byte
	Deleted bool
}

// ItemStates returns href -> state for all items of a collection.
func (s *Store) ItemStates(ctx context.Context, collectionID int64) (map[string]ItemState, error) {
	rows, err := s.Pool.Query(ctx, `SELECT i.href, coalesce(v.etag,''), v.sha256, i.deleted_at IS NOT NULL
		FROM items i LEFT JOIN item_versions v ON v.id = i.current_version_id WHERE i.collection_id=$1`, collectionID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]ItemState{}
	for rows.Next() {
		var href string
		var st ItemState
		if err := rows.Scan(&href, &st.ETag, &st.SHA256, &st.Deleted); err != nil {
			return nil, err
		}
		out[href] = st
	}
	return out, rows.Err()
}

// Outcome of storing one fetched object.
type Outcome int

// Outcomes.
const (
	OutcomeNew       Outcome = iota // first time seen: version 1
	OutcomeChanged                  // content differs: new version
	OutcomeUnchanged                // same content (a reappearing item just loses deleted_at)
)

// Decide is the versioning rule: a new version is written only if the
// SHA-256 differs from the current version (or there is none).
func Decide(existing *ItemState, sum []byte) (Outcome, bool) {
	switch {
	case existing == nil || existing.SHA256 == nil:
		return OutcomeNew, true
	case !bytes.Equal(existing.SHA256, sum):
		return OutcomeChanged, true
	default:
		return OutcomeUnchanged, false
	}
}

// Fetched is a downloaded object ready to archive.
type Fetched struct {
	Href string
	ETag string
	Data []byte
}

// StoreBatch archives fetched objects of one collection in a single
// transaction and returns the outcome per object.
func (s *Store) StoreBatch(ctx context.Context, collectionID int64, objs []Fetched) ([]Outcome, error) {
	outcomes := make([]Outcome, 0, len(objs))
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		outcomes = outcomes[:0]
		for _, o := range objs {
			oc, err := storeOne(ctx, tx, collectionID, o)
			if err != nil {
				return err
			}
			outcomes = append(outcomes, oc)
		}
		return nil
	})
	return outcomes, err
}

func storeOne(ctx context.Context, tx pgx.Tx, collectionID int64, o Fetched) (Outcome, error) {
	sum := sha256.Sum256(o.Data)
	f := extract.Parse(o.Data)

	var itemID int64
	var versionNo int
	var existing *ItemState
	var st ItemState
	err := tx.QueryRow(ctx, `SELECT i.id, coalesce(v.version_no,0), v.sha256, i.deleted_at IS NOT NULL
		FROM items i LEFT JOIN item_versions v ON v.id = i.current_version_id
		WHERE i.collection_id=$1 AND i.href=$2 FOR UPDATE OF i`, collectionID, o.Href).
		Scan(&itemID, &versionNo, &st.SHA256, &st.Deleted)
	switch {
	case err == nil:
		existing = &st
	case !errors.Is(err, pgx.ErrNoRows):
		return 0, err
	}

	outcome, write := Decide(existing, sum[:])
	if existing != nil && existing.Deleted {
		// Reappearing item: close its deletion interval (point-in-time history).
		if _, err := tx.Exec(ctx, `UPDATE item_deletions SET restored_at=now() WHERE item_id=$1 AND restored_at IS NULL`, itemID); err != nil {
			return 0, err
		}
	}
	if existing == nil {
		err := tx.QueryRow(ctx, `INSERT INTO items (collection_id, href, uid, kind) VALUES ($1,$2,$3,$4) RETURNING id`,
			collectionID, o.Href, f.UID, f.Kind).Scan(&itemID)
		if err != nil {
			return 0, err
		}
	}
	if write {
		var versionID int64
		occStart, occEnd := OccurArgs(f.Occur)
		err := tx.QueryRow(ctx, `INSERT INTO item_versions (item_id, version_no, etag, sha256, raw,
			summary, description, location, dtstart, dtend, due, status, rrule, organizer, attendees,
			fn, emails, phones, org, categories, occ)
			VALUES ($1,$2,$3,$4,$5, NULLIF($6,''),NULLIF($7,''),NULLIF($8,''),$9,$10,$11,NULLIF($12,''),NULLIF($13,''),
			NULLIF($14,''),$15, NULLIF($16,''),$17,$18,NULLIF($19,''),$20, `+occSQL("$21", "$22")+`)
			RETURNING id`,
			itemID, versionNo+1, o.ETag, sum[:], string(o.Data),
			f.Summary, f.Description, f.Location, f.Start, f.End, f.Due, f.Status, f.RRule, f.Organizer, nonNil(f.Attendees),
			f.FN, nonNil(f.Emails), nonNil(f.Phones), f.Org, nonNil(f.Categories), occStart, occEnd).Scan(&versionID)
		if err != nil {
			return 0, err
		}
		_, err = tx.Exec(ctx, `UPDATE items SET current_version_id=$2, uid=$3, kind=$4, deleted_at=NULL, last_seen_at=now() WHERE id=$1`,
			itemID, versionID, f.UID, f.Kind)
		return outcome, err
	}
	// Same content: keep the version, record the new ETag, clear a deletion mark.
	_, err = tx.Exec(ctx, `UPDATE items SET deleted_at=NULL, last_seen_at=now() WHERE id=$1`, itemID)
	if err == nil {
		_, err = tx.Exec(ctx, `UPDATE item_versions SET etag=$2 FROM items WHERE items.id=$1 AND item_versions.id=items.current_version_id AND item_versions.etag<>$2`, itemID, o.ETag)
	}
	return outcome, err
}

// OccurArgs turns occurrence spans into the two arrays occSQL expects (a
// nil end = open upper bound).
func OccurArgs(spans []extract.Span) ([]time.Time, []*time.Time) {
	starts := make([]time.Time, 0, len(spans))
	ends := make([]*time.Time, 0, len(spans))
	for _, s := range spans {
		starts = append(starts, s.Start)
		if s.Open && s.End.IsZero() {
			ends = append(ends, nil)
		} else {
			e := s.End
			ends = append(ends, &e)
		}
	}
	return starts, ends
}

// occSQL builds the occurrence multirange from the start/end array
// parameters (NULL when there are none).
func occSQL(starts, ends string) string {
	return `(SELECT range_agg(tstzrange(s, e, '[]')) FROM unnest(` + starts + `::timestamptz[], ` + ends + `::timestamptz[]) u(s, e))`
}

func nonNil(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// MarkItemsDeleted sets deleted_at on the given hrefs (not yet deleted),
// opens a deletion interval for each and returns how many were newly marked.
func (s *Store) MarkItemsDeleted(ctx context.Context, collectionID int64, hrefs []string) (int, error) {
	if len(hrefs) == 0 {
		return 0, nil
	}
	tag, err := s.Pool.Exec(ctx, `WITH d AS (UPDATE items SET deleted_at=now() WHERE collection_id=$1 AND href = ANY($2) AND deleted_at IS NULL
			RETURNING id)
		INSERT INTO item_deletions (item_id, deleted_at) SELECT id, now() FROM d`, collectionID, hrefs)
	return int(tag.RowsAffected()), err
}

// TouchItems updates last_seen_at for items confirmed by a full listing.
func (s *Store) TouchItems(ctx context.Context, collectionID int64, hrefs []string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE items SET last_seen_at=now() WHERE collection_id=$1 AND href = ANY($2) AND deleted_at IS NULL`,
		collectionID, hrefs)
	return err
}

// RunCounts are the counters of a sync run.
type RunCounts struct {
	CollectionsSeen, New, Changed, Deleted, Unchanged int
}

// StartRun creates a sync run in state running.
func (s *Store) StartRun(ctx context.Context, accountID int64) (int64, error) {
	var id int64
	err := s.Pool.QueryRow(ctx, `INSERT INTO sync_runs (account_id) VALUES ($1) RETURNING id`, accountID).Scan(&id)
	if err == nil {
		_, err = s.Pool.Exec(ctx, `UPDATE archive_accounts SET last_status='running' WHERE id=$1`, accountID)
	}
	return id, err
}

// FinishRun closes a run, updates the account's last_* fields and the
// consecutive failure counter (failed: +1, otherwise reset) and returns it.
func (s *Store) FinishRun(ctx context.Context, runID, accountID int64, status string, c RunCounts, errText string) (int, error) {
	failures := 0
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `UPDATE sync_runs SET finished_at=now(), status=$2, collections_seen=$3, items_new=$4,
			items_changed=$5, items_deleted=$6, items_unchanged=$7, error=NULLIF($8,'') WHERE id=$1`,
			runID, status, c.CollectionsSeen, c.New, c.Changed, c.Deleted, c.Unchanged, errText)
		if err != nil {
			return err
		}
		return tx.QueryRow(ctx, `UPDATE archive_accounts SET last_sync_at=now(), last_status=$2, last_error=NULLIF($3,''),
			consecutive_failures = CASE WHEN $2='failed' THEN consecutive_failures+1 ELSE 0 END WHERE id=$1
			RETURNING consecutive_failures`, accountID, status, errText).Scan(&failures)
	})
	return failures, err
}

// Run is a sync run row.
type Run struct {
	ID         int64
	AccountID  int64
	StartedAt  time.Time
	FinishedAt *time.Time
	Status     string
	Counts     RunCounts
	Error      string
}

// GetRun loads one sync run.
func (s *Store) GetRun(ctx context.Context, id int64) (Run, error) {
	var r Run
	err := s.Pool.QueryRow(ctx, `SELECT id, account_id, started_at, finished_at, status, collections_seen, items_new,
		items_changed, items_deleted, items_unchanged, coalesce(error,'') FROM sync_runs WHERE id=$1`, id).
		Scan(&r.ID, &r.AccountID, &r.StartedAt, &r.FinishedAt, &r.Status, &r.Counts.CollectionsSeen, &r.Counts.New,
			&r.Counts.Changed, &r.Counts.Deleted, &r.Counts.Unchanged, &r.Error)
	if errors.Is(err, pgx.ErrNoRows) {
		return r, ErrNotFound
	}
	return r, err
}

// FailStaleRuns marks runs left in "running" by a crashed process as failed.
func (s *Store) FailStaleRuns(ctx context.Context, accountID int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE sync_runs SET status='failed', finished_at=now(), error='interrupted (process stopped)'
		WHERE account_id=$1 AND status='running'`, accountID)
	return err
}

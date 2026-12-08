// SPDX-License-Identifier: AGPL-3.0-only

package store

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
)

// RestoreLockNamespace is the advisory lock namespace of running restore jobs
// (key = job id): a job runs in at most one process, and a "running" job
// whose lock is free was interrupted and can be resumed.
const RestoreLockNamespace = 0x63636172 // "ccar"

// Restore job and item states.
const (
	JobQueued   = "queued"
	JobRunning  = "running"
	JobDone     = "done"
	JobPartial  = "partial"
	JobFailed   = "failed"
	JobCanceled = "canceled"

	ItemPending   = "pending"
	ItemAttempted = "attempted" // a PUT was sent, outcome unknown (crash)
	ItemWritten   = "written"
	ItemSkipped   = "skipped" // not written because the job was canceled
	ItemFailed    = "failed"
)

// JobStatuses lists all job states (filters).
var JobStatuses = []string{JobQueued, JobRunning, JobDone, JobPartial, JobFailed, JobCanceled}

// SetRestoreCredential stores (mode app_password: username + secret;
// service_account: impersonated username) or removes (mode "") an account's
// restore credential. The last test result is reset.
func (s *Store) SetRestoreCredential(ctx context.Context, actor string, box *secrets.Box, id int64, mode, username, secret string) error {
	var enc []byte
	var keyID *string
	switch mode {
	case "":
		username = ""
	case "app_password":
		if secret == "" || username == "" {
			return ErrInvalid
		}
		ct, k, err := box.Encrypt([]byte(secret), secrets.AccountAAD(id, "restore_secret"))
		if err != nil {
			return err
		}
		enc, keyID = ct, &k
	case "service_account":
		if username == "" {
			return ErrInvalid
		}
	default:
		return ErrInvalid
	}
	return pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if mode == "service_account" {
			var svc bool
			err := tx.QueryRow(ctx, `SELECT s.service_username IS NOT NULL FROM archive_accounts a JOIN source_servers s ON s.id = a.server_id
				WHERE a.id = $1 FOR SHARE OF s`, id).Scan(&svc)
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
		tag, err := tx.Exec(ctx, `UPDATE archive_accounts SET restore_mode = NULLIF($2,''), restore_username = NULLIF($3,''),
			restore_secret_enc = $4, restore_secret_key_id = $5, restore_tested_at = NULL, restore_test_error = NULL, updated_at = now()
			WHERE id = $1`, id, mode, username, enc, keyID)
		if err != nil {
			return mapCheck(err)
		}
		if tag.RowsAffected() == 0 {
			return ErrNotFound
		}
		return Audit(ctx, tx, actor, "account.restore_credential", "account", fmt.Sprint(id),
			map[string]any{"mode": mode, "username": username})
	})
}

// SetRestoreTest records the result of "Test write access" ("" = passed).
func (s *Store) SetRestoreTest(ctx context.Context, id int64, errText string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE archive_accounts SET restore_tested_at = now(), restore_test_error = NULLIF($2,'') WHERE id = $1`, id, errText)
	return err
}

// RestoreJob is a restore of archived data into a new collection.
type RestoreJob struct {
	ID                 int64
	CreatedBy          string
	CreatedAt          time.Time
	SourceKind         string // collection, items, version
	SourceAccountID    int64
	SourceCollectionID int64
	SourceItemIDs      []int64
	SourceVersionID    int64
	SourceLabel        string
	PointInTime        *time.Time
	IncludeDeleted     bool
	TargetAccountID    int64
	TargetEmail        string // filled by reads
	CollectionKind     string // calendar or addressbook
	CollectionName     string
	CollectionSegment  string
	CollectionHref     string // "" until created
	Components         []string
	NewUIDs            bool
	StripScheduling    bool
	Status             string
	CancelRequested    bool
	CreateAttempted    bool
	Total, Written     int
	Skipped, Failed    int
	Error              string
	StartedAt          *time.Time
	FinishedAt         *time.Time
	ArchivedID         int64          // archived collection with CollectionHref (after a sync), 0 = none
	Splits             []RestoreSplit // extra collections for components the server refused in the main one
}

// RestoreSplit is an extra new calendar of a job for one component (e.g.
// VTODO) that the server would not accept in the job's main calendar.
type RestoreSplit struct {
	Component string `json:"component"`
	Name      string `json:"name"`
	Segment   string `json:"segment"`
	Href      string `json:"href,omitempty"`      // "" until created
	Attempted bool   `json:"attempted,omitempty"` // creation request sent
}

// Finished reports whether the job reached a final state.
func (j RestoreJob) Finished() bool {
	switch j.Status {
	case JobDone, JobPartial, JobFailed, JobCanceled:
		return true
	}
	return false
}

// RestoreJobItem is one version to write.
type RestoreJobItem struct {
	ID         int64
	JobID      int64
	ItemID     int64
	VersionID  int64
	Kind       string
	UID        string
	Title      string
	Deleted    bool
	Name       string
	NewUID     string
	Status     string
	HTTPStatus int
	Error      string
}

// CreateRestoreJob inserts a queued job with its resolved plan and audits it.
func (s *Store) CreateRestoreJob(ctx context.Context, actor string, j RestoreJob, items []RestoreJobItem) (int64, error) {
	if len(items) == 0 {
		return 0, ErrInvalid
	}
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		err := tx.QueryRow(ctx, `INSERT INTO restore_jobs (created_by, source_kind, source_account_id, source_collection_id, source_item_ids,
			source_version_id, source_label, point_in_time, include_deleted, target_account_id, collection_kind, collection_name,
			collection_segment, components, new_uids, strip_scheduling, total)
			VALUES ($1,$2,NULLIF($3,0),NULLIF($4,0),$5,NULLIF($6,0),$7,$8,$9,$10,$11,$12,$13,$14,$15,$16,$17) RETURNING id`,
			actor, j.SourceKind, j.SourceAccountID, j.SourceCollectionID, nonNilIDs(j.SourceItemIDs), j.SourceVersionID, j.SourceLabel,
			j.PointInTime, j.IncludeDeleted, j.TargetAccountID, j.CollectionKind, j.CollectionName, j.CollectionSegment,
			nonNil(j.Components), j.NewUIDs, j.StripScheduling, len(items)).Scan(&j.ID)
		if err != nil {
			return mapCheck(err)
		}
		rows := make([][]any, len(items))
		for i, it := range items {
			var newUID any
			if it.NewUID != "" {
				newUID = it.NewUID
			}
			rows[i] = []any{j.ID, it.ItemID, it.VersionID, it.Kind, it.UID, it.Title, it.Deleted, it.Name, newUID}
		}
		if _, err := tx.CopyFrom(ctx, pgx.Identifier{"restore_job_items"},
			[]string{"job_id", "item_id", "version_id", "kind", "uid", "title", "deleted", "name", "new_uid"}, pgx.CopyFromRows(rows)); err != nil {
			return err
		}
		d := map[string]any{"source": j.SourceKind, "source_label": j.SourceLabel, "target_account_id": j.TargetAccountID,
			"name": j.CollectionName, "items": len(items), "include_deleted": j.IncludeDeleted, "new_uids": j.NewUIDs,
			"strip_scheduling": j.StripScheduling}
		if j.PointInTime != nil {
			d["at"] = j.PointInTime.UTC().Format(time.RFC3339)
		}
		return Audit(ctx, tx, actor, "restore.create", "restore_job", fmt.Sprint(j.ID), d)
	})
	return j.ID, err
}

func nonNilIDs(a []int64) []int64 {
	if a == nil {
		return []int64{}
	}
	return a
}

const jobCols = `j.id, j.created_by, j.created_at, j.source_kind, coalesce(j.source_account_id,0), coalesce(j.source_collection_id,0),
	j.source_item_ids, coalesce(j.source_version_id,0), j.source_label, j.point_in_time, j.include_deleted, coalesce(j.target_account_id,0),
	coalesce(t.email,''), j.collection_kind, j.collection_name, j.collection_segment, coalesce(j.collection_href,''), j.components,
	j.new_uids, j.strip_scheduling, j.status, j.cancel_requested, j.create_attempted, j.total, j.written, j.skipped, j.failed,
	coalesce(j.error,''), j.started_at, j.finished_at, j.splits,
	coalesce((SELECT c.id FROM collections c WHERE c.account_id = j.target_account_id AND c.href = j.collection_href), 0)
	FROM restore_jobs j LEFT JOIN archive_accounts t ON t.id = j.target_account_id`

func scanJob(r pgx.Row) (RestoreJob, error) {
	var j RestoreJob
	err := r.Scan(&j.ID, &j.CreatedBy, &j.CreatedAt, &j.SourceKind, &j.SourceAccountID, &j.SourceCollectionID, &j.SourceItemIDs,
		&j.SourceVersionID, &j.SourceLabel, &j.PointInTime, &j.IncludeDeleted, &j.TargetAccountID, &j.TargetEmail, &j.CollectionKind,
		&j.CollectionName, &j.CollectionSegment, &j.CollectionHref, &j.Components, &j.NewUIDs, &j.StripScheduling, &j.Status,
		&j.CancelRequested, &j.CreateAttempted, &j.Total, &j.Written, &j.Skipped, &j.Failed, &j.Error, &j.StartedAt, &j.FinishedAt, &j.Splits, &j.ArchivedID)
	if errors.Is(err, pgx.ErrNoRows) {
		return j, ErrNotFound
	}
	return j, err
}

// RestoreJob loads one job.
func (s *Store) RestoreJob(ctx context.Context, id int64) (RestoreJob, error) {
	return scanJob(s.Pool.QueryRow(ctx, `SELECT `+jobCols+` WHERE j.id = $1`, id))
}

// JobFilter selects restore jobs.
type JobFilter struct {
	Status    string // "" = all
	AccountID int64  // source or target account, 0 = all
	Offset    int
	Limit     int
}

// RestoreJobs lists jobs (newest first) with the total count.
func (s *Store) RestoreJobs(ctx context.Context, f JobFilter) ([]RestoreJob, int, error) {
	if f.Limit <= 0 || f.Limit > 200 {
		f.Limit = 50
	}
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM restore_jobs j WHERE ($1 = '' OR j.status = $1)
		AND ($2 = 0 OR j.source_account_id = $2 OR j.target_account_id = $2)`, f.Status, f.AccountID).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+jobCols+` WHERE ($1 = '' OR j.status = $1)
		AND ($2 = 0 OR j.source_account_id = $2 OR j.target_account_id = $2) ORDER BY j.id DESC LIMIT $3 OFFSET $4`,
		f.Status, f.AccountID, f.Limit, f.Offset)
	if err != nil {
		return nil, 0, err
	}
	jobs, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (RestoreJob, error) { return scanJob(r) })
	return jobs, total, err
}

const jobItemCols = `id, job_id, coalesce(item_id,0), coalesce(version_id,0), kind, uid, title, deleted, name, coalesce(new_uid,''),
	status, coalesce(http_status,0), coalesce(error,'')`

func scanJobItem(r pgx.CollectableRow) (RestoreJobItem, error) {
	var x RestoreJobItem
	return x, r.Scan(&x.ID, &x.JobID, &x.ItemID, &x.VersionID, &x.Kind, &x.UID, &x.Title, &x.Deleted, &x.Name, &x.NewUID,
		&x.Status, &x.HTTPStatus, &x.Error)
}

// RestoreJobItems lists a job's items (onlyFailed: failed ones) with the total.
func (s *Store) RestoreJobItems(ctx context.Context, jobID int64, onlyFailed bool, offset, limit int) ([]RestoreJobItem, int, error) {
	var total int
	if err := s.Pool.QueryRow(ctx, `SELECT count(*) FROM restore_job_items WHERE job_id = $1 AND (NOT $2 OR status = 'failed')`,
		jobID, onlyFailed).Scan(&total); err != nil {
		return nil, 0, err
	}
	rows, err := s.Pool.Query(ctx, `SELECT `+jobItemCols+` FROM restore_job_items WHERE job_id = $1 AND (NOT $2 OR status = 'failed')
		ORDER BY id LIMIT $3 OFFSET $4`, jobID, onlyFailed, limit, offset)
	if err != nil {
		return nil, 0, err
	}
	items, err := pgx.CollectRows(rows, scanJobItem)
	return items, total, err
}

// OpenRestoreItems returns the items still to write (pending or attempted).
func (s *Store) OpenRestoreItems(ctx context.Context, jobID int64) ([]RestoreJobItem, error) {
	rows, err := s.Pool.Query(ctx, `SELECT `+jobItemCols+` FROM restore_job_items WHERE job_id = $1 AND status IN ('pending','attempted') ORDER BY id`, jobID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, scanJobItem)
}

// VersionRaw returns the raw data of an archived version (ErrNotFound if
// it was removed, e.g. by retention).
func (s *Store) VersionRaw(ctx context.Context, versionID int64) (string, error) {
	var raw string
	err := s.Pool.QueryRow(ctx, `SELECT raw FROM item_versions WHERE id = $1`, versionID).Scan(&raw)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", ErrNotFound
	}
	return raw, err
}

// UpdateRestoreItem stores an item's state (status, new UID, HTTP status, error).
func (s *Store) UpdateRestoreItem(ctx context.Context, it RestoreJobItem) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_job_items SET status = $2, new_uid = NULLIF($3,''), http_status = NULLIF($4,0),
		error = NULLIF($5,''), updated_at = now() WHERE id = $1`, it.ID, it.Status, it.NewUID, it.HTTPStatus, it.Error)
	return err
}

// RunnableRestoreJobs lists queued and running jobs (running ones are only
// resumed by whoever gets the job's advisory lock).
func (s *Store) RunnableRestoreJobs(ctx context.Context) ([]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT id FROM restore_jobs WHERE status IN ('queued','running') ORDER BY id`)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowTo[int64])
}

// StartRestoreJob marks a job running (a resumed job keeps its start time).
func (s *Store) StartRestoreJob(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET status = 'running', started_at = coalesce(started_at, now()), updated_at = now()
		WHERE id = $1 AND status IN ('queued','running')`, id)
	return err
}

// MarkCreateAttempted records that the collection creation request is about to be sent.
func (s *Store) MarkCreateAttempted(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET create_attempted = true, updated_at = now() WHERE id = $1`, id)
	return err
}

// SetRestoreCollection records the created collection's canonical href.
func (s *Store) SetRestoreCollection(ctx context.Context, id int64, href string) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET collection_href = $2, updated_at = now() WHERE id = $1`, id, href)
	return err
}

// SetRestoreSplits stores the job's main components and split collections.
func (s *Store) SetRestoreSplits(ctx context.Context, id int64, components []string, splits []RestoreSplit) error {
	if splits == nil {
		splits = []RestoreSplit{}
	}
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs SET components = $2, splits = $3, updated_at = now() WHERE id = $1`,
		id, nonNil(components), splits)
	return err
}

// RestoreCancelRequested reports whether cancellation was requested (true
// also when the job vanished, e.g. by a purge).
func (s *Store) RestoreCancelRequested(ctx context.Context, id int64) (bool, error) {
	var c bool
	err := s.Pool.QueryRow(ctx, `SELECT cancel_requested FROM restore_jobs WHERE id = $1`, id).Scan(&c)
	if errors.Is(err, pgx.ErrNoRows) {
		return true, nil
	}
	return c, err
}

// FinishRestoreJob sets the final status; counters are recomputed from the
// items (open items become "skipped" when the job was canceled or failed).
func (s *Store) FinishRestoreJob(ctx context.Context, id int64, status, errText string) (RestoreJob, error) {
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `UPDATE restore_job_items SET status = 'skipped', updated_at = now()
			WHERE job_id = $1 AND status IN ('pending','attempted')`, id); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `UPDATE restore_jobs j SET status = $2, error = NULLIF($3,''), finished_at = now(), updated_at = now(),
			written = c.w, skipped = c.s, failed = c.f
			FROM (SELECT count(*) FILTER (WHERE status = 'written') AS w, count(*) FILTER (WHERE status = 'skipped') AS s,
				count(*) FILTER (WHERE status = 'failed') AS f FROM restore_job_items WHERE job_id = $1) c
			WHERE j.id = $1`, id, status, errText)
		return err
	})
	if err != nil {
		return RestoreJob{}, err
	}
	return s.RestoreJob(ctx, id)
}

// RefreshRestoreCounts updates the progress counters of a running job.
func (s *Store) RefreshRestoreCounts(ctx context.Context, id int64) error {
	_, err := s.Pool.Exec(ctx, `UPDATE restore_jobs j SET written = c.w, failed = c.f, updated_at = now()
		FROM (SELECT count(*) FILTER (WHERE status = 'written') AS w, count(*) FILTER (WHERE status = 'failed') AS f
			FROM restore_job_items WHERE job_id = $1) c WHERE j.id = $1`, id)
	return err
}

// CancelRestoreJob requests cancellation. A queued job is canceled at once
// (returns true); a running job stops after its current requests.
func (s *Store) CancelRestoreJob(ctx context.Context, actor string, id int64) (bool, error) {
	var now bool
	err := pgx.BeginFunc(ctx, s.Pool, func(tx pgx.Tx) error {
		var status string
		err := tx.QueryRow(ctx, `SELECT status FROM restore_jobs WHERE id = $1 FOR UPDATE`, id).Scan(&status)
		if errors.Is(err, pgx.ErrNoRows) {
			return ErrNotFound
		}
		if err != nil {
			return err
		}
		switch status {
		case JobQueued:
			now = true
			if _, err := tx.Exec(ctx, `UPDATE restore_job_items SET status = 'skipped', updated_at = now() WHERE job_id = $1 AND status = 'pending'`, id); err != nil {
				return err
			}
			if _, err := tx.Exec(ctx, `UPDATE restore_jobs SET status = 'canceled', cancel_requested = true, skipped = total,
				finished_at = now(), updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
		case JobRunning:
			if _, err := tx.Exec(ctx, `UPDATE restore_jobs SET cancel_requested = true, updated_at = now() WHERE id = $1`, id); err != nil {
				return err
			}
		default:
			return ErrInvalid // already finished
		}
		return Audit(ctx, tx, actor, "restore.cancel", "restore_job", fmt.Sprint(id), map[string]any{"status": status})
	})
	return now, err
}

// RestoreJobCounts returns the number of jobs per status (metrics).
func (s *Store) RestoreJobCounts(ctx context.Context) (map[string]int64, error) {
	rows, err := s.Pool.Query(ctx, `SELECT status, count(*) FROM restore_jobs GROUP BY status`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]int64{}
	for rows.Next() {
		var st string
		var n int64
		if err := rows.Scan(&st, &n); err != nil {
			return nil, err
		}
		out[st] = n
	}
	return out, rows.Err()
}

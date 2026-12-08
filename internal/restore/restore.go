// SPDX-License-Identifier: AGPL-3.0-only

// Package restore writes archived data back to a DAV server: always into a
// new collection, with conditional PUTs only (never overwriting, never
// deleting). Jobs are planned from the point-in-time resolver used by the
// export, stored in the database and executed asynchronously, resumably.
package restore

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"path"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/export"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Error is a planning error; Key is the i18n key shown in the UI.
type Error struct {
	Key string
	Msg string
}

func (e *Error) Error() string { return e.Msg }

// Planning errors and limits.
var (
	ErrEmpty      = &Error{"restore.err_empty", "nothing to restore at this point in time"}
	ErrMixed      = &Error{"restore.err_mixed", "select either calendar items or contacts, not both"}
	ErrTooMany    = &Error{"restore.err_too_many", "too many items selected (at most 1000)"}
	ErrName       = &Error{"restore.err_name", "the collection name must be 1-200 characters without control characters"}
	ErrNoTarget   = &Error{"restore.err_target", "target account not found"}
	ErrNoCred     = &Error{"restore.err_no_credential", "the target account has no restore credential"}
	ErrNoSource   = &Error{"restore.err_source", "choose a collection, items or a version to restore"}
	ErrBusy       = errors.New("restore job is already running in another process")
	maxSelection  = 1000
	maxNameRunes  = 200
	defaultPrefix = "Restored-"
)

// Options tunes the engine; zero values get defaults.
type Options struct {
	Concurrency      int    // parallel PUTs per job, default 2
	JobParallel      int    // jobs run at the same time by the worker, default 2
	Prefix           string // collection name prefix, default "Restored-"
	Instance         string // instance name (marker in the collection description)
	UserAgent        string
	MaxResponseBytes int64
	MaxResourceBytes int64
	Location         *time.Location // default names are in this zone
	Retries          int            // retries of 5xx/network errors per request, default 3
	RetryBase        time.Duration  // first backoff, default 2s (x4 per retry)
	Tick             time.Duration  // worker poll interval, default 5s
	Logger           *slog.Logger
}

// Engine plans and runs restore jobs.
type Engine struct {
	st   *store.Store
	box  *secrets.Box
	slot func(ctx context.Context, serverID int64) (func(), error)
	opts Options
	kick chan struct{}

	mu     sync.Mutex
	active map[int64]bool

	splitMu sync.Mutex // job.Splits while workers run (split.go)
}

// New creates an engine. slot limits concurrent DAV work per source server
// (the syncer's semaphore); nil means unlimited.
func New(st *store.Store, box *secrets.Box, slot func(context.Context, int64) (func(), error), o Options) *Engine {
	if o.Concurrency <= 0 {
		o.Concurrency = 2
	}
	if o.JobParallel <= 0 {
		o.JobParallel = 2
	}
	if o.Prefix == "" {
		o.Prefix = defaultPrefix
	}
	if o.Instance == "" {
		o.Instance = "caldav-carddav-archiver"
	}
	if o.Location == nil {
		o.Location = time.UTC
	}
	if o.Retries < 0 {
		o.Retries = 0
	} else if o.Retries == 0 {
		o.Retries = 3
	}
	if o.RetryBase <= 0 {
		o.RetryBase = 2 * time.Second
	}
	if o.Tick <= 0 {
		o.Tick = 5 * time.Second
	}
	if o.Logger == nil {
		o.Logger = slog.Default()
	}
	return &Engine{st: st, box: box, slot: slot, opts: o, kick: make(chan struct{}, 1), active: map[int64]bool{}}
}

// Request describes what to restore. Exactly one of CollectionID, ItemIDs
// and VersionID is set.
type Request struct {
	CollectionID    int64
	ItemIDs         []int64
	VersionID       int64
	At              *time.Time // nil = now (ignored for a version)
	IncludeDeleted  bool       // collection only; selected items are always restored
	TargetAccountID int64      // 0 = the source account
	Name            string     // "" = default name
	NewUIDs         bool
	StripScheduling bool
}

// PlanItem is a planned write with preview details.
type PlanItem struct {
	store.RestoreJobItem
	Size       int
	Scheduling bool // has ORGANIZER/ATTENDEE
	DupUID     bool // UID repeats in the plan: will get a new UID
}

// Plan is a dry run: the job and its items as they would be written.
type Plan struct {
	Job          store.RestoreJob
	Items        []PlanItem
	Kinds        map[string]int // item kind -> count
	Deleted      int
	Bytes        int64
	DupUIDs      int
	Scheduling   int
	Target       store.Account
	TargetServer string
	SourceCutoff *time.Time // retention cutoff of the source account: earlier states are incomplete
	At           time.Time  // resolved point in time
}

var admin = store.Viewer{Admin: true}

// Source describes what a request restores (cheap: no item data).
type Source struct {
	Kind           string // collection, items, version
	AccountID      int64
	AccountEmail   string
	CollectionID   int64 // 0 for a selection spanning collections
	CollectionKind string
	Label          string // "<account>/<collection>"
	OrigName       string // basis of the default name
	Components     []string
	ItemIDs        []int64 // items source: visible selected ids (sorted)
	Version        *store.Version
	Item           *store.ItemView
	Cutoff         *time.Time // retention cutoff of the source account
}

func colName(c store.CollectionView) string {
	return cmp(c.DisplayName, path.Base(strings.TrimRight(c.Href, "/")))
}

// Source validates and describes the source of r (admin scope).
func (e *Engine) Source(ctx context.Context, r Request) (*Source, error) {
	src := &Source{}
	var col store.CollectionView
	var err error
	switch {
	case r.CollectionID > 0 && len(r.ItemIDs) == 0 && r.VersionID == 0:
		if col, err = e.st.VisibleCollection(ctx, admin, r.CollectionID); err != nil {
			return nil, err
		}
		src.Kind, src.OrigName = "collection", colName(col)
	case len(r.ItemIDs) > 0 && r.CollectionID == 0 && r.VersionID == 0:
		if len(r.ItemIDs) > maxSelection {
			return nil, ErrTooMany
		}
		ids, cols, err := e.st.VisibleItemCollections(ctx, admin, r.ItemIDs)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			return nil, store.ErrNotFound
		}
		src.Kind, src.ItemIDs = "items", ids
		for i, cid := range cols {
			c, err := e.st.VisibleCollection(ctx, admin, cid)
			if err != nil {
				return nil, err
			}
			if i > 0 && c.Kind != col.Kind {
				return nil, ErrMixed
			}
			if i == 0 {
				col = c
			}
		}
		src.OrigName = colName(col)
		if len(cols) > 1 {
			src.Label = fmt.Sprintf("%s/%d selected items", col.AccountEmail, len(ids))
			col.Components, col.ID = nil, 0
		}
	case r.VersionID > 0 && r.CollectionID == 0 && len(r.ItemIDs) == 0:
		v, err := e.st.VisibleVersion(ctx, admin, r.VersionID)
		if err != nil {
			return nil, err
		}
		it, err := e.st.VisibleItem(ctx, admin, v.ItemID)
		if err != nil {
			return nil, err
		}
		if col, err = e.st.VisibleCollection(ctx, admin, it.CollectionID); err != nil {
			return nil, err
		}
		src.Kind, src.Version, src.Item = "version", &v, &it
		src.OrigName = cmp(cmp(v.Summary, v.FN), colName(col))
		src.Label = fmt.Sprintf("%s/%s v%d", col.AccountEmail, colName(col), v.No)
	default:
		return nil, ErrNoSource
	}
	src.AccountID, src.AccountEmail, src.CollectionID, src.CollectionKind, src.Components = col.AccountID, col.AccountEmail, col.ID, col.Kind, col.Components
	if src.Label == "" {
		src.Label = col.AccountEmail + "/" + colName(col)
	}
	if acc, err := e.st.VisibleAccount(ctx, admin, col.AccountID); err == nil {
		src.Cutoff = acc.RetentionCutoff
	}
	return src, nil
}

// maxPlanItems bounds one job (the plan rows live in the database).
const maxPlanItems = 200000

// Plan resolves a request without writing anything. Items are streamed from
// the point-in-time resolver; their data is not kept.
func (e *Engine) Plan(ctx context.Context, r Request) (*Plan, error) {
	src, err := e.Source(ctx, r)
	if err != nil {
		return nil, err
	}
	p := &Plan{Kinds: map[string]int{}, SourceCutoff: src.Cutoff}
	j := &p.Job
	j.SourceKind, j.SourceAccountID, j.SourceCollectionID, j.SourceItemIDs, j.CollectionKind, j.SourceLabel =
		src.Kind, src.AccountID, src.CollectionID, src.ItemIDs, src.CollectionKind, src.Label
	j.NewUIDs, j.StripScheduling, j.IncludeDeleted = r.NewUIDs, r.StripScheduling, r.IncludeDeleted || src.Kind == "items"

	names := export.Names{}
	uids := map[string]bool{}
	comps := map[string]bool{}
	ext := ".ics"
	if j.CollectionKind == dav.KindAddressBook {
		ext = ".vcf"
	}
	add := func(it store.ExportItem) error {
		if len(p.Items) >= maxPlanItems {
			return ErrTooMany
		}
		base := it.UID
		if strings.TrimSpace(base) == "" {
			base = strings.TrimSuffix(strings.TrimSuffix(hrefBase(it.Href), ".ics"), ".vcf")
		}
		pi := PlanItem{RestoreJobItem: store.RestoreJobItem{ItemID: it.ItemID, VersionID: it.VersionID, Kind: it.Kind, UID: it.UID,
			Title: it.Title, Deleted: it.Deleted, Name: names.Unique(export.SafeName(base), ext), Status: store.ItemPending}, Size: len(it.Raw)}
		if it.UID != "" && uids[it.UID] {
			// Assigned up front: SOGo does not reliably refuse a duplicate UID.
			pi.DupUID, pi.NewUID = true, NewUID()
			p.DupUIDs++
		}
		uids[it.UID] = true
		if j.CollectionKind == dav.KindCalendar && HasScheduling(it.Raw) {
			pi.Scheduling = true
			p.Scheduling++
		}
		switch it.Kind {
		case "event":
			comps["VEVENT"] = true
		case "todo":
			comps["VTODO"] = true
		case "other":
			for _, c := range src.Components {
				comps[c] = true
			}
		}
		p.Kinds[it.Kind]++
		if it.Deleted {
			p.Deleted++
		}
		p.Bytes += int64(len(it.Raw))
		p.Items = append(p.Items, pi)
		return nil
	}
	switch src.Kind {
	case "collection", "items":
		err = e.st.ExportSnapshot(ctx, admin, r.At, func(sn *store.Snapshot) error {
			p.At = sn.At
			if src.Kind == "items" {
				return sn.ItemsByID(ctx, src.ItemIDs, true, add)
			}
			return sn.Items(ctx, src.CollectionID, r.IncludeDeleted, add)
		})
		at := p.At
		j.PointInTime = &at
	case "version":
		v, it := src.Version, src.Item
		j.SourceVersionID, p.At = v.ID, v.FetchedAt
		err = add(store.ExportItem{ItemID: it.ID, VersionID: v.ID, Href: it.Href, UID: it.UID, Kind: it.Kind,
			Title: cmp(v.Summary, v.FN), Raw: v.Raw, Deleted: it.DeletedAt != nil})
	}
	if err != nil {
		return nil, err
	}
	if len(p.Items) == 0 {
		return nil, ErrEmpty
	}
	if j.CollectionKind == dav.KindCalendar {
		for _, c := range []string{"VEVENT", "VTODO", "VJOURNAL"} {
			if comps[c] {
				j.Components = append(j.Components, c)
			}
		}
	}
	j.Total = len(p.Items)

	// Target: the source account unless another one was chosen.
	tid := r.TargetAccountID
	if tid == 0 {
		tid = j.SourceAccountID
	}
	tgt, err := e.st.GetAccount(ctx, tid)
	if errors.Is(err, store.ErrNotFound) {
		return nil, ErrNoTarget
	} else if err != nil {
		return nil, err
	}
	srv, err := e.st.GetServer(ctx, tgt.ServerID)
	if err != nil {
		return nil, err
	}
	p.Target, p.TargetServer, j.TargetAccountID, j.TargetEmail = tgt, srv.Name, tgt.ID, tgt.Email

	j.CollectionName = strings.TrimSpace(r.Name)
	if j.CollectionName == "" {
		j.CollectionName = e.DefaultName(src.OrigName, time.Now())
	}
	if !validDisplayName(j.CollectionName) {
		return nil, ErrName
	}
	j.CollectionSegment = Segment(j.CollectionName)
	return p, nil
}

func cmp(a, b string) string {
	if strings.TrimSpace(a) != "" {
		return a
	}
	return b
}

func hrefBase(href string) string {
	b := path.Base(strings.TrimRight(href, "/"))
	if u, err := url.PathUnescape(b); err == nil {
		b = u
	}
	if b == "." || b == "/" {
		return ""
	}
	return b
}

// DefaultName is "<prefix><YYYY-MM-DD HH-MM> <original name>" in the configured zone.
func (e *Engine) DefaultName(orig string, now time.Time) string {
	n := e.opts.Prefix + now.In(e.opts.Location).Format("2006-01-02 15-04")
	if orig = strings.TrimSpace(orig); orig != "" {
		n += " " + orig
	}
	if utf8.RuneCountInString(n) > maxNameRunes {
		n = string([]rune(n)[:maxNameRunes])
	}
	return n
}

func validDisplayName(n string) bool {
	if n == "" || utf8.RuneCountInString(n) > maxNameRunes || !utf8.ValidString(n) {
		return false
	}
	for _, r := range n {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) && r != '‍' {
			return false
		}
	}
	return true
}

// Segment derives the URL path segment of a new collection from its name:
// lower-case ASCII letters, digits and "-", plus a random suffix so a new
// collection never collides with an existing one. The name itself never
// reaches the URL.
func Segment(name string) string {
	var b strings.Builder
	dash := false
	for _, r := range strings.ToLower(name) {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			dash = false
		} else if !dash && b.Len() > 0 {
			b.WriteByte('-')
			dash = true
		}
		if b.Len() >= 48 {
			break
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		s = "restored"
	}
	return s + "-" + strings.ReplaceAll(NewUID()[:8], "-", "")
}

// Create plans r and stores it as a queued job (audited as restore.create).
func (e *Engine) Create(ctx context.Context, actor string, r Request) (int64, *Plan, error) {
	p, err := e.Plan(ctx, r)
	if err != nil {
		return 0, nil, err
	}
	if p.Target.RestoreMode == "" {
		return 0, p, ErrNoCred
	}
	items := make([]store.RestoreJobItem, len(p.Items))
	for i, it := range p.Items {
		items[i] = it.RestoreJobItem
	}
	id, err := e.st.CreateRestoreJob(ctx, actor, p.Job, items)
	if err != nil {
		return 0, p, err
	}
	p.Job.ID = id
	e.Kick()
	return id, p, nil
}

// Kick makes the worker look for queued jobs now.
func (e *Engine) Kick() {
	select {
	case e.kick <- struct{}{}:
	default:
	}
}

// Running reports whether this process currently runs job id.
func (e *Engine) Running(id int64) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.active[id]
}

// Worker runs queued (and interrupted) jobs until ctx ends.
func (e *Engine) Worker(ctx context.Context) {
	sem := make(chan struct{}, e.opts.JobParallel)
	var wg sync.WaitGroup
	defer wg.Wait()
	t := time.NewTicker(e.opts.Tick)
	defer t.Stop()
	for {
		ids, err := e.st.RunnableRestoreJobs(ctx)
		if err != nil && ctx.Err() == nil {
			e.opts.Logger.Error("restore: listing jobs", "err", err)
		}
		for _, id := range ids {
			e.mu.Lock()
			busy := e.active[id]
			e.mu.Unlock()
			if busy {
				continue
			}
			select {
			case sem <- struct{}{}:
			default:
				continue
			}
			wg.Add(1)
			go func() {
				defer wg.Done()
				defer func() { <-sem }()
				if err := e.RunJob(ctx, id); err != nil && !errors.Is(err, ErrBusy) && ctx.Err() == nil {
					e.opts.Logger.Error("restore job failed to run", "job", id, "err", err)
				}
			}()
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-e.kick:
		}
	}
}

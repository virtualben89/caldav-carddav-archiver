// SPDX-License-Identifier: AGPL-3.0-only

// Package syncer archives one DAV account: discovery, per-collection
// incremental sync (sync-collection, falling back to ctag + ETag listing),
// versioned storage and deletion marking guarded by the archive safety rules.
package syncer

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// ErrBusy means another sync of the same account holds the lock.
var ErrBusy = errors.New("a sync for this account is already running")

// advisory lock namespace for per-account sync locks (shared with retention and purge).
const lockNamespace = store.SyncLockNamespace

// Options tunes the syncer. Zero values get defaults.
type Options struct {
	DeleteGuardPercent   int   // default 50
	DeleteGuardMin       int   // default 10
	MaxResponseBytes     int64 // per DAV response
	MaxResourceBytes     int64 // per item
	UserAgent            string
	AccountTimeout       time.Duration // overall deadline per account sync, default 30m
	PerServerConcurrency int           // parallel account syncs per source server, default 2
	FullResyncInterval   time.Duration // full reconciliation per collection; 0 disables
	Logger               *slog.Logger
}

// Syncer runs account syncs.
type Syncer struct {
	st   *store.Store
	box  *secrets.Box
	opts Options

	mu   sync.Mutex
	sems map[int64]chan struct{}
}

// New creates a Syncer.
func New(st *store.Store, box *secrets.Box, opts Options) *Syncer {
	if opts.DeleteGuardPercent <= 0 {
		opts.DeleteGuardPercent = 50
	}
	if opts.DeleteGuardMin <= 0 {
		opts.DeleteGuardMin = 10
	}
	if opts.AccountTimeout <= 0 {
		opts.AccountTimeout = 30 * time.Minute
	}
	if opts.PerServerConcurrency <= 0 {
		opts.PerServerConcurrency = 2
	}
	if opts.Logger == nil {
		opts.Logger = slog.Default()
	}
	return &Syncer{st: st, box: box, opts: opts, sems: map[int64]chan struct{}{}}
}

// Summary describes a finished run.
type Summary struct {
	RunID     int64
	AccountID int64
	Status    string // success, partial, failed
	store.RunCounts
	Errors   []string
	Duration time.Duration
}

func (s *Syncer) serverSem(id int64) chan struct{} {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sems[id] == nil {
		s.sems[id] = make(chan struct{}, s.opts.PerServerConcurrency)
	}
	return s.sems[id]
}

// ServerSlot waits for one of the per-server slots shared with syncs (used
// by restore jobs) and returns its release function.
func (s *Syncer) ServerSlot(ctx context.Context, serverID int64) (func(), error) {
	sem := s.serverSem(serverID)
	select {
	case sem <- struct{}{}:
		return func() { <-sem }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// SyncAccount archives one account. actor ("cli", "scheduler") goes into the
// audit log. It returns ErrBusy if the account is being synced elsewhere
// (another goroutine or process). A returned Summary with status "failed"
// is not an error; err is reserved for not being able to run at all.
func (s *Syncer) SyncAccount(ctx context.Context, accountID int64, actor string) (*Summary, error) {
	acc, err := s.st.GetAccount(ctx, accountID)
	if err != nil {
		return nil, fmt.Errorf("account %d: %w", accountID, err)
	}
	if !acc.Enabled {
		return nil, fmt.Errorf("account %d is disabled", accountID)
	}
	srv, err := s.st.GetServer(ctx, acc.ServerID)
	if err != nil {
		return nil, fmt.Errorf("server %d: %w", acc.ServerID, err)
	}

	// Wait for the per-server slot first, without holding a pooled connection,
	// so queued syncs cannot exhaust the pool.
	sem := s.serverSem(srv.ID)
	select {
	case sem <- struct{}{}:
		defer func() { <-sem }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}

	conn, err := s.st.Pool.Acquire(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2::int)", lockNamespace, accountID).Scan(&locked); err != nil {
		return nil, err
	}
	if !locked {
		return nil, ErrBusy
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1, $2::int)", lockNamespace, accountID)
	}()

	// We hold the lock, so any "running" run is a leftover of a crash.
	if err := s.st.FailStaleRuns(ctx, accountID); err != nil {
		return nil, err
	}
	runID, err := s.st.StartRun(ctx, accountID)
	if err != nil {
		return nil, err
	}
	start := time.Now()
	sum := &Summary{RunID: runID, AccountID: accountID}
	log := s.opts.Logger.With("account", accountID, "run", runID)
	log.Info("sync started", "actor", actor)

	runCtx, cancel := context.WithTimeout(ctx, s.opts.AccountTimeout)
	fatal := s.run(runCtx, log, acc, srv, sum)
	cancel()

	switch {
	case fatal != nil:
		sum.Status = "failed"
		sum.Errors = append([]string{tagged(fatal)}, sum.Errors...)
	case len(sum.Errors) > 0:
		sum.Status = "partial"
	default:
		sum.Status = "success"
	}
	sum.Duration = time.Since(start)
	errText := strings.Join(sum.Errors, "; ")
	// Record the outcome even if ctx was canceled (shutdown, timeout).
	bg := context.WithoutCancel(ctx)
	failures, err := s.st.FinishRun(bg, runID, accountID, sum.Status, sum.RunCounts, errText)
	if err != nil {
		return sum, err
	}
	metrics.SyncRuns.Inc(sum.Status)
	metrics.SyncDuration.Observe(sum.Duration.Seconds())
	s.notifyRun(bg, log, acc, sum.Status, failures, errText)
	if err := store.Audit(bg, s.st.Pool, actor, "sync.run", "account", fmt.Sprint(accountID), map[string]any{
		"run_id": runID, "status": sum.Status, "new": sum.New, "changed": sum.Changed,
		"deleted": sum.Deleted, "unchanged": sum.Unchanged,
	}); err != nil {
		return sum, err
	}
	log.Info("sync finished", "status", sum.Status, "new", sum.New, "changed", sum.Changed,
		"deleted", sum.Deleted, "unchanged", sum.Unchanged, "duration", sum.Duration.Round(time.Millisecond), "error", errText)
	return sum, nil
}

// Running reports whether any process currently holds the account's sync lock.
func (s *Syncer) Running(ctx context.Context, accountID int64) (bool, error) {
	var held bool
	// pg_advisory_lock(int4, int4) appears as classid=key1, objid=key2, objsubid=2.
	err := s.st.Pool.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM pg_locks WHERE locktype='advisory' AND granted
		AND classid=$1::bigint::oid AND objid=$2::bigint::oid AND objsubid=2 AND database=(SELECT oid FROM pg_database WHERE datname=current_database()))`,
		lockNamespace, accountID).Scan(&held)
	return held, err
}

// Client builds a DAV client for an account (also used by "account test").
// Accounts in service_account mode without an own secret log in with the
// server's service account in the provider's impersonation format.
func (s *Syncer) Client(acc store.Account, srv store.Server) (*dav.Client, error) {
	user := acc.Username
	var secret string
	var err error
	if acc.UsesServerCredential() {
		if !srv.HasServiceAccount() {
			return nil, fmt.Errorf("server %d has no service account configured", srv.ID)
		}
		if user, err = provider.ServiceLogin(srv.Kind, acc.Username, srv.ServiceUsername); err != nil {
			return nil, err
		}
		secret, err = srv.ServiceSecret(s.box)
	} else {
		secret, err = acc.Secret(s.box)
	}
	if err != nil {
		return nil, err
	}
	return dav.New(dav.Options{
		BaseURL: srv.BaseURL, Username: user, Password: secret,
		TLSSkipVerify: srv.TLSSkipVerify, CAPEM: srv.CAPEM, UserAgent: s.opts.UserAgent,
		MaxResponseBytes: s.opts.MaxResponseBytes, MaxResourceBytes: s.opts.MaxResourceBytes,
		Logger: s.opts.Logger.With("server", srv.ID),
	})
}

// run returns a fatal error, or nil with per-collection problems in sum.Errors.
func (s *Syncer) run(ctx context.Context, log *slog.Logger, acc store.Account, srv store.Server, sum *Summary) error {
	client, err := s.Client(acc, srv)
	if err != nil {
		return err
	}
	remote, err := client.Discover(ctx, acc.PrincipalURL)
	if err != nil {
		return err
	}
	remote = slices.DeleteFunc(remote, func(c dav.Collection) bool { return provider.SkipCollection(srv.Kind, acc.Email, c.Href) })
	stored, err := s.st.Collections(ctx, acc.ID)
	if err != nil {
		return err
	}
	byHref := map[string]*store.StoredCollection{}
	for i := range stored {
		byHref[stored[i].Href] = &stored[i]
	}
	remoteHrefs := map[string]bool{}
	remoteKinds := map[string]int{}
	for _, c := range remote {
		remoteHrefs[c.Href] = true
		remoteKinds[c.Kind]++
	}

	// Collections gone from the server. Guard: if every collection of a kind
	// vanished at once, assume a server/discovery problem, not a deletion.
	gone := map[string][]*store.StoredCollection{}
	for i := range stored {
		c := &stored[i]
		if !c.Deleted && !remoteHrefs[c.Href] {
			gone[c.Kind] = append(gone[c.Kind], c)
		}
	}
	for kind, cols := range gone {
		var del []int64
		withheld := 0
		for _, c := range cols {
			if remoteKinds[kind] > 0 {
				del = append(del, c.ID)
				continue
			}
			// Guard: every collection of a kind vanished at once.
			approved, err := s.approved(ctx, c.ID)
			switch {
			case err != nil:
				return err
			case slices.Contains(c.Kept, c.Href): // admin chose "keep"
			case approved:
				if err := s.st.MarkCollectionsDeleted(ctx, []int64{c.ID}); err != nil {
					return err
				}
				if err := s.st.ConsumeGuardOverride(ctx, c.ID, 0); err != nil {
					return err
				}
				s.resolveGuard(ctx, log, acc.ID, c.ID)
			default:
				withheld++
				msg := fmt.Sprintf(fmtGuardCols, len(cols), kind)
				s.withhold(ctx, log, acc, c.ID, "collection", msg, 1, 0, nil)
			}
		}
		if withheld > 0 {
			sum.Errors = append(sum.Errors, fmt.Sprintf(fmtGuardCols, withheld, kind))
		}
		if len(del) > 0 {
			if err := s.st.MarkCollectionsDeleted(ctx, del); err != nil {
				return err
			}
			for _, id := range del {
				if err := s.st.ClearGuard(ctx, id); err != nil {
					return err
				}
			}
			log.Info("collections deleted on server", "kind", kind, "count", len(del))
		}
	}

	sum.CollectionsSeen = len(remote)
	for _, rc := range remote {
		id, err := s.st.UpsertCollection(ctx, acc.ID, store.RemoteCollection{
			Kind: rc.Kind, Href: rc.Href, DisplayName: rc.DisplayName, Description: rc.Description,
			Color: rc.Color, Components: rc.Components,
		})
		if err != nil {
			return err
		}
		if err := s.syncCollection(ctx, log, client, acc, id, byHref[rc.Href], rc, sum); err != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("collection %s: %w", rc.Href, err)
			}
			sum.Errors = append(sum.Errors, fmt.Sprintf("collection %s: %s", rc.Href, tagged(err)))
		}
	}
	return nil
}

// Plan is how a collection gets synchronized.
type Plan int

// Plans.
const (
	PlanSkip Plan = iota // nothing changed (same sync token or same ctag)
	PlanSync             // incremental sync-collection from the stored token
	PlanFull             // full ETag listing
)

// FullDue reports whether a full reconciliation is due: never done or older
// than interval. interval <= 0 disables it.
func FullDue(last time.Time, interval time.Duration, now time.Time) bool {
	return interval > 0 && (last.IsZero() || now.Sub(last) >= interval)
}

// PlanFor decides the strategy from the stored and the current server state.
// fullDue forces a full listing: some servers answer an unknown sync token
// with an empty 207, which would hide deletions forever.
func PlanFor(storedToken, storedCTag, remoteToken, remoteCTag string, fullDue bool) Plan {
	switch {
	case fullDue:
		return PlanFull
	case storedToken != "" && remoteToken != "" && storedToken == remoteToken:
		return PlanSkip
	case storedToken != "" && remoteToken != "":
		return PlanSync
	case remoteToken == "" && storedCTag != "" && storedCTag == remoteCTag:
		return PlanSkip
	default:
		return PlanFull
	}
}

// GuardDeletions implements the archive safety guard. full is true for a
// complete listing with listed members. It returns a non-nil error if the
// deletions must not be applied.
func GuardDeletions(full bool, listed, active, toDelete, pct, minN int) error {
	if toDelete == 0 {
		return nil
	}
	if full && listed == 0 && active > 0 {
		return fmt.Errorf(fmtGuardEmpty, active)
	}
	if toDelete*100 > active*pct && toDelete > minN {
		return fmt.Errorf(fmtGuardItems,
			toDelete, active, pct, minN)
	}
	return nil
}

func (s *Syncer) syncCollection(ctx context.Context, log *slog.Logger, c *dav.Client, acc store.Account, colID int64,
	prev *store.StoredCollection, rc dav.Collection, sum *Summary) error {
	var token, ctag string
	var lastFull time.Time
	var kept []string
	if prev != nil {
		token, ctag, lastFull, kept = prev.SyncToken, prev.CTag, prev.LastFullSyncAt, prev.Kept
	}
	items, err := s.st.ItemStates(ctx, colID)
	if err != nil {
		return err
	}
	plan := PlanFor(token, ctag, rc.SyncToken, rc.CTag, FullDue(lastFull, s.opts.FullResyncInterval, time.Now()))
	log = log.With("collection", rc.Href)

	var changed []dav.Resource
	var deleted []string
	newToken := rc.SyncToken
	full, listedN := false, 0
	switch plan {
	case PlanSkip:
		log.Debug("collection unchanged")
		return nil
	case PlanSync:
		res, err := c.SyncCollection(ctx, rc.Href, token)
		switch {
		case errors.Is(err, dav.ErrInvalidSyncToken):
			log.Info("sync token invalid, falling back to full listing")
			plan = PlanFull
		case err != nil:
			return err
		default:
			changed, deleted, newToken = res.Changed, res.Deleted, res.Token
		}
	}
	if plan == PlanFull {
		list, err := c.List(ctx, rc.Href)
		if err != nil {
			return err
		}
		full, listedN, changed = true, len(list), list
		seen := map[string]bool{}
		for _, r := range list {
			seen[r.Href] = true
		}
		for h, st := range items {
			if !st.Deleted && !seen[h] {
				deleted = append(deleted, h)
			}
		}
	}

	// Skip members whose ETag matches the archived current version.
	var fetch, confirmed []string
	for _, r := range changed {
		st, ok := items[r.Href]
		if ok && !st.Deleted && r.ETag != "" && r.ETag == st.ETag {
			sum.Unchanged++
			confirmed = append(confirmed, r.Href)
			continue
		}
		fetch = append(fetch, r.Href)
	}
	active := 0
	for _, st := range items {
		if !st.Deleted {
			active++
		}
	}
	// Hrefs kept by an admin ("keep" on a guard) are not deleted; one that is
	// listed again (or the collection itself, present now) leaves the kept set.
	keptSet := map[string]bool{}
	var stillKept []string
	listed := map[string]bool{}
	for _, r := range changed {
		listed[r.Href] = true
	}
	for _, h := range kept {
		if !listed[h] && h != rc.Href {
			keptSet[h] = true
			stillKept = append(stillKept, h)
		}
	}
	if len(stillKept) != len(kept) {
		if err := s.st.SetGuardKept(ctx, colID, stillKept); err != nil {
			return err
		}
	}
	var del []string
	for _, h := range deleted {
		if st, ok := items[h]; ok && !st.Deleted && !keptSet[h] {
			del = append(del, h)
		}
	}

	complete := true
	var problems []string
	for start := 0; start < len(fetch); start += dav.MultigetBatch {
		batch := fetch[start:min(start+dav.MultigetBatch, len(fetch))]
		res, err := c.Fetch(ctx, rc.Kind, rc.Href, batch)
		if err != nil {
			return err
		}
		objs := make([]store.Fetched, 0, len(res.Objects))
		for _, o := range res.Objects {
			objs = append(objs, store.Fetched{Href: o.Href, ETag: o.ETag, Data: o.Data})
		}
		outcomes, err := s.st.StoreBatch(ctx, colID, objs)
		if err != nil {
			return err
		}
		for _, oc := range outcomes {
			switch oc {
			case store.OutcomeNew:
				sum.New++
			case store.OutcomeChanged:
				sum.Changed++
			default:
				sum.Unchanged++
			}
		}
		if len(res.NotFound) > 0 {
			// Vanished between listing and fetch: the next sync sees it as deleted.
			complete = false
		}
		for _, err := range res.Failed {
			complete = false
			problems = append(problems, err.Error())
		}
	}

	approved, err := s.approved(ctx, colID)
	if err != nil {
		return err
	}
	gerr := GuardDeletions(full, listedN, active, len(del), s.opts.DeleteGuardPercent, s.opts.DeleteGuardMin)
	if gerr != nil && !approved {
		complete = false
		problems = append(problems, gerr.Error())
		log.Warn("deletions withheld", "err", gerr)
		s.withhold(ctx, log, acc, colID, "items", gerr.Error(), len(del), active, del)
	} else {
		n, err := s.st.MarkItemsDeleted(ctx, colID, del)
		if err != nil {
			return err
		}
		sum.Deleted += n
		if approved { // one-shot admin override used
			log.Info("withheld deletions applied (admin override)", "count", n)
			if err := s.st.ConsumeGuardOverride(ctx, colID, n); err != nil {
				return err
			}
		} else if err := s.st.ClearGuard(ctx, colID); err != nil {
			return err
		}
		s.resolveGuard(ctx, log, acc.ID, colID)
	}
	if full && len(confirmed) > 0 {
		if err := s.st.TouchItems(ctx, colID, confirmed); err != nil {
			return err
		}
	}
	// Only a fully processed collection advances its sync state, so an
	// interrupted or guarded sync is retried from the same point.
	if complete {
		if err := s.st.SetCollectionState(ctx, colID, newToken, rc.CTag, full); err != nil {
			return err
		}
	}
	if len(problems) > 0 {
		return errors.New(strings.Join(problems, "; "))
	}
	return nil
}

// approved reports a pending admin override for the collection's guard.
func (s *Syncer) approved(ctx context.Context, colID int64) (bool, error) {
	_, ok, err := s.st.GuardOverride(ctx, colID)
	return ok, err
}

func guardKey(accountID, colID int64) string {
	return fmt.Sprintf("guard:col:%d:acc:%d", colID, accountID)
}

// withhold records withheld deletions and notifies once per open guard.
func (s *Syncer) withhold(ctx context.Context, log *slog.Logger, acc store.Account, colID int64, scope, reason string, n, active int, hrefs []string) {
	if err := s.st.RecordGuard(ctx, colID, scope, reason, n, active, hrefs); err != nil {
		log.Error("recording withheld deletions failed", "err", err)
	}
	s.emit(ctx, log, store.Event{Kind: store.EvGuard, Severity: "warning", Open: guardKey(acc.ID, colID),
		Params: map[string]any{"account_id": acc.ID, "email": acc.Email, "collection_id": colID, "withheld": n, "active": active, "scope": scope}})
}

func (s *Syncer) resolveGuard(ctx context.Context, log *slog.Logger, accountID, colID int64) {
	if err := s.st.ResolveCondition(ctx, guardKey(accountID, colID)); err != nil {
		log.Warn("resolving guard condition failed", "err", err)
	}
}

func (s *Syncer) emit(ctx context.Context, log *slog.Logger, ev store.Event) {
	if _, err := s.st.Emit(ctx, ev); err != nil {
		log.Error("queueing notification failed", "kind", ev.Kind, "err", err)
	}
}

// DefaultFailureThreshold is the number of failed runs in a row before
// "sync failed" is notified (setting notify_failure_threshold).
const DefaultFailureThreshold = 2

// notifyRun sends "sync failed" once the threshold of consecutive failures is
// reached (once per failure streak) and "recovered" once afterwards.
func (s *Syncer) notifyRun(ctx context.Context, log *slog.Logger, acc store.Account, status string, failures int, errText string) {
	key := fmt.Sprintf("sync_failed:acc:%d", acc.ID)
	if status != "failed" {
		s.emit(ctx, log, store.Event{Kind: store.EvSyncRecovered, Severity: "info", Resolve: key,
			Params: map[string]any{"account_id": acc.ID, "email": acc.Email, "status": status}})
		return
	}
	threshold, err := s.st.IntSetting(ctx, store.SettingFailureThreshold, DefaultFailureThreshold)
	if err != nil {
		log.Warn("reading failure threshold failed", "err", err)
		threshold = DefaultFailureThreshold
	}
	if failures < max(threshold, 1) {
		return
	}
	if len(errText) > 300 {
		errText = errText[:300] + "…"
	}
	s.emit(ctx, log, store.Event{Kind: store.EvSyncFailed, Severity: "error", Open: key,
		Params: map[string]any{"account_id": acc.ID, "email": acc.Email, "failures": failures, "error": errText}})
}

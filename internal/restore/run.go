// SPDX-License-Identifier: AGPL-3.0-only

package restore

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// actor of audit entries written by the job runner.
const actorRunner = "restore"

// Client builds a DAV client with an account's restore (write) credential.
func (e *Engine) Client(acc store.Account, srv store.Server) (*dav.Client, error) {
	var user, secret string
	var err error
	switch acc.RestoreMode {
	case "app_password":
		user = acc.RestoreUsername
		secret, err = acc.RestoreSecret(e.box)
	case "service_account":
		if !srv.HasServiceAccount() {
			return nil, fmt.Errorf("server %d has no service account configured", srv.ID)
		}
		if user, err = provider.ServiceLogin(srv.Kind, acc.RestoreUsername, srv.ServiceUsername); err == nil {
			secret, err = srv.ServiceSecret(e.box)
		}
	default:
		return nil, ErrNoCred
	}
	if err != nil {
		return nil, err
	}
	return dav.New(dav.Options{BaseURL: srv.BaseURL, Username: user, Password: secret, TLSSkipVerify: srv.TLSSkipVerify,
		CAPEM: srv.CAPEM, UserAgent: e.opts.UserAgent, MaxResponseBytes: e.opts.MaxResponseBytes,
		MaxResourceBytes: e.opts.MaxResourceBytes, Logger: e.opts.Logger.With("server", srv.ID)})
}

// HomeCheck is the result of "Test write access" for one home set.
type HomeCheck struct {
	Kind       string
	Href       string
	Privileges []string
	CanCreate  bool // bind, write or all
}

// TestWrite checks the restore credential of an account without creating
// anything: discovery of the home sets and their current-user-privilege-set.
// The result is stored on the account ("" = passed).
func (e *Engine) TestWrite(ctx context.Context, accountID int64) ([]HomeCheck, error) {
	acc, err := e.st.GetAccount(ctx, accountID)
	if err != nil {
		return nil, err
	}
	srv, err := e.st.GetServer(ctx, acc.ServerID)
	if err != nil {
		return nil, err
	}
	res, err := e.testWrite(ctx, acc, srv)
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if serr := e.st.SetRestoreTest(context.WithoutCancel(ctx), accountID, msg); serr != nil && err == nil {
		err = serr
	}
	return res, err
}

func (e *Engine) testWrite(ctx context.Context, acc store.Account, srv store.Server) ([]HomeCheck, error) {
	c, err := e.Client(acc, srv)
	if err != nil {
		return nil, err
	}
	w, err := c.NewWriter(ctx, acc.PrincipalURL)
	if err != nil {
		return nil, err
	}
	var out []HomeCheck
	ok := false
	for _, kind := range []string{dav.KindCalendar, dav.KindAddressBook} {
		for _, h := range w.Homes(kind) {
			privs, err := c.Privileges(ctx, h)
			if err != nil {
				return out, err
			}
			hc := HomeCheck{Kind: kind, Href: h, Privileges: privs,
				CanCreate: slices.Contains(privs, "all") || slices.Contains(privs, "bind") || slices.Contains(privs, "write")}
			ok = ok || hc.CanCreate
			out = append(out, hc)
		}
	}
	if !ok {
		return out, errors.New("the restore login may not create collections in any home set (no bind/write privilege)")
	}
	return out, nil
}

// marker identifies a collection created by job id (in its description).
func (e *Engine) marker(id int64) string {
	return fmt.Sprintf("(job #%d, %s)", id, e.opts.Instance)
}

// RunJob executes (or resumes) job id. It returns ErrBusy if another
// process runs it. On ctx cancellation (shutdown) the job stays "running"
// and is resumed later; already written items are never sent again.
func (e *Engine) RunJob(ctx context.Context, id int64) error {
	e.mu.Lock()
	if e.active[id] {
		e.mu.Unlock()
		return ErrBusy
	}
	e.active[id] = true
	e.mu.Unlock()
	defer func() {
		e.mu.Lock()
		delete(e.active, id)
		e.mu.Unlock()
	}()

	job, err := e.st.RestoreJob(ctx, id)
	if err != nil {
		return err
	}
	if job.Finished() {
		return nil
	}
	if job.TargetAccountID == 0 {
		return e.finish(ctx, job, store.JobFailed, "the target account no longer exists")
	}
	tgt, err := e.st.GetAccount(ctx, job.TargetAccountID)
	if err != nil {
		return err
	}
	srv, err := e.st.GetServer(ctx, tgt.ServerID)
	if err != nil {
		return err
	}
	if e.slot != nil { // shared per-server limit, taken before a pooled connection
		release, err := e.slot(ctx, srv.ID)
		if err != nil {
			return err
		}
		defer release()
	}
	conn, err := e.st.Pool.Acquire(ctx)
	if err != nil {
		return err
	}
	defer conn.Release()
	var locked bool
	if err := conn.QueryRow(ctx, "SELECT pg_try_advisory_lock($1, $2::int)", store.RestoreLockNamespace, id).Scan(&locked); err != nil {
		return err
	}
	if !locked {
		return ErrBusy
	}
	defer func() {
		_, _ = conn.Exec(context.WithoutCancel(ctx), "SELECT pg_advisory_unlock($1, $2::int)", store.RestoreLockNamespace, id)
	}()
	// Re-read under the lock: another process may have finished it meanwhile.
	if job, err = e.st.RestoreJob(ctx, id); err != nil || job.Finished() {
		return err
	}
	resumed := job.Status == store.JobRunning
	if err := e.st.StartRestoreJob(ctx, id); err != nil {
		return err
	}
	if err := store.Audit(ctx, e.st.Pool, actorRunner, "restore.start", "restore_job", fmt.Sprint(id),
		map[string]any{"resumed": resumed, "target_account_id": job.TargetAccountID, "items": job.Total}); err != nil {
		return err
	}
	log := e.opts.Logger.With("job", id)
	log.Info("restore started", "resumed", resumed, "items", job.Total)

	status, errText := e.execute(ctx, &job, tgt, srv)
	if ctx.Err() != nil {
		log.Info("restore interrupted, will resume", "err", ctx.Err())
		return ctx.Err()
	}
	return e.finish(ctx, job, status, errText)
}

// execute creates the collection and writes the open items. It returns the
// final status and error text.
func (e *Engine) execute(ctx context.Context, job *store.RestoreJob, tgt store.Account, srv store.Server) (string, string) {
	if c, err := e.st.RestoreCancelRequested(ctx, job.ID); err != nil || c {
		return store.JobCanceled, "" // nothing created yet
	}
	client, err := e.Client(tgt, srv)
	if err != nil {
		return store.JobFailed, "restore credential: " + err.Error()
	}
	w, err := client.NewWriter(ctx, tgt.PrincipalURL)
	if err != nil {
		return store.JobFailed, err.Error()
	}
	href, err := e.collection(ctx, w, job)
	if err != nil {
		return store.JobFailed, "creating the collection failed: " + explain(err)
	}
	job.CollectionHref = href
	for _, sp := range job.Splits { // resumed job: its split calendars exist already
		if sp.Href != "" {
			if err := w.Reclaim(dav.KindCalendar, sp.Segment, sp.Href); err != nil {
				return store.JobFailed, "the " + sp.Component + " collection " + sp.Href + " cannot be adopted: " + err.Error()
			}
		}
	}

	items, err := e.st.OpenRestoreItems(ctx, job.ID)
	if err != nil {
		return store.JobFailed, err.Error()
	}
	work := make(chan store.RestoreJobItem)
	canceled := false
	var wg sync.WaitGroup
	for range e.opts.Concurrency {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for it := range work {
				e.writeItem(ctx, w, job, it)
			}
		}()
	}
	done := make(chan struct{})
	go func() { // progress counters for the UI
		t := time.NewTicker(2 * time.Second)
		defer t.Stop()
		for {
			select {
			case <-done:
				return
			case <-t.C:
				_ = e.st.RefreshRestoreCounts(ctx, job.ID)
			}
		}
	}()
	for _, it := range items {
		c, err := e.st.RestoreCancelRequested(ctx, job.ID)
		if err != nil || c || ctx.Err() != nil {
			canceled = c
			break
		}
		work <- it
	}
	close(work)
	wg.Wait()
	close(done)
	if canceled {
		return store.JobCanceled, ""
	}
	if err := e.st.RefreshRestoreCounts(ctx, job.ID); err != nil {
		return store.JobFailed, err.Error()
	}
	cur, err := e.st.RestoreJob(ctx, job.ID)
	if err != nil {
		return store.JobFailed, err.Error()
	}
	open, err := e.st.OpenRestoreItems(ctx, job.ID)
	switch {
	case err != nil:
		return store.JobFailed, err.Error()
	case len(open) > 0: // only after an interruption
		return store.JobPartial, "some items were not written"
	case cur.Failed > 0 && cur.Written == 0:
		return store.JobFailed, "no item could be written"
	case cur.Failed > 0:
		return store.JobPartial, ""
	}
	return store.JobDone, ""
}

// collection creates the job's collection, or adopts it when resuming.
func (e *Engine) collection(ctx context.Context, w *dav.Writer, job *store.RestoreJob) (string, error) {
	marker := e.marker(job.ID)
	if job.CollectionHref != "" { // recorded after the server confirmed the creation
		return job.CollectionHref, w.Reclaim(job.CollectionKind, job.CollectionSegment, job.CollectionHref)
	}
	if job.CreateAttempted {
		href, err := w.Adopt(ctx, job.CollectionKind, job.CollectionSegment, marker)
		if err == nil {
			return href, e.st.SetRestoreCollection(ctx, job.ID, href)
		}
		// the first attempt did not create it: create below
	}
	if err := e.st.MarkCreateAttempted(ctx, job.ID); err != nil {
		return "", err
	}
	props := dav.CollectionProps{DisplayName: job.CollectionName, Description: e.description(job), Components: job.Components}
	href, err := w.CreateCollection(ctx, job.CollectionKind, job.CollectionSegment, props)
	var rest []string
	if err != nil && job.CollectionKind == dav.KindCalendar && len(job.Components) > 1 && componentRefused(err) {
		// One component per calendar: keep the primary one here, split the rest.
		primary := primaryComponent(job.Components)
		for _, c := range job.Components {
			if c != primary {
				rest = append(rest, c)
			}
		}
		job.Components = []string{primary}
		if err := e.st.SetRestoreSplits(ctx, job.ID, job.Components, job.Splits); err != nil {
			return "", err
		}
		props.Components = job.Components
		href, err = w.CreateCollection(ctx, job.CollectionKind, job.CollectionSegment, props)
	}
	if err != nil {
		return "", err
	}
	if err := e.st.SetRestoreCollection(ctx, job.ID, href); err != nil {
		return "", err
	}
	job.CollectionHref = href
	for _, c := range rest {
		if _, err := e.ensureSplit(ctx, w, job, c); err != nil {
			return "", fmt.Errorf("%s collection: %w", c, err)
		}
	}
	return href, nil
}

// description of a new collection; it carries the job marker for adoption.
func (e *Engine) description(job *store.RestoreJob) string {
	at := "version of " + job.SourceLabel
	if job.PointInTime != nil {
		at = job.PointInTime.UTC().Format(time.RFC3339)
	}
	return fmt.Sprintf("Restored by caldav-carddav-archiver from %s at %s %s", job.SourceLabel, at, e.marker(job.ID))
}

// explain adds a hint to common write errors.
func explain(err error) string {
	var we *dav.WriteError
	if errors.As(err, &we) {
		switch we.Code {
		case http.StatusUnauthorized:
			return err.Error() + ": the restore login was rejected"
		case http.StatusForbidden:
			return err.Error() + ": the restore login may not create collections here (missing permission)"
		case http.StatusNotImplemented, http.StatusMethodNotAllowed:
			return err.Error() + ": the server does not support creating collections over DAV"
		case http.StatusInsufficientStorage:
			return err.Error() + ": quota exceeded"
		}
	}
	return err.Error()
}

// writeItem PUTs one item (If-None-Match: *) and records the outcome.
func (e *Engine) writeItem(ctx context.Context, w *dav.Writer, job *store.RestoreJob, it store.RestoreJobItem) {
	wasAttempted := it.Status == store.ItemAttempted
	fail := func(code int, msg string) {
		it.Status, it.HTTPStatus, it.Error = store.ItemFailed, code, msg
		metrics.RestoreItems.Inc("failed")
		_ = e.st.UpdateRestoreItem(context.WithoutCancel(ctx), it)
	}
	if it.VersionID == 0 {
		fail(0, "the archived version no longer exists (retention or purge)")
		return
	}
	raw, err := e.st.VersionRaw(ctx, it.VersionID)
	if errors.Is(err, store.ErrNotFound) {
		fail(0, "the archived version no longer exists (retention or purge)")
		return
	} else if err != nil {
		return // left open; resumed later
	}
	calendar := job.CollectionKind == dav.KindCalendar
	if job.NewUIDs && it.NewUID == "" && it.UID != "" {
		it.NewUID = NewUID()
	}
	comp := ""
	if calendar {
		comp = itemComponent(raw)
	}
	col := e.target(job, comp)
	uidRetried, splitTried := false, false
	for {
		data := raw
		if calendar && job.StripScheduling {
			data = StripScheduling(data)
			if strings.Contains(col, "/SOGo/dav/") { // mailcow and other SOGo servers
				data = DetachOrganizer(data)
			}
		}
		if it.NewUID != "" {
			data, _ = RewriteUID(data, it.UID, it.NewUID)
		}
		it.Status = store.ItemAttempted // persisted with the new UID before sending
		if err := e.st.UpdateRestoreItem(ctx, it); err != nil {
			return
		}
		err := e.put(ctx, w, col, it.Name, []byte(data))
		var we *dav.WriteError
		switch {
		case err == nil:
			it.Status, it.HTTPStatus, it.Error = store.ItemWritten, 0, ""
			metrics.RestoreItems.Inc("written")
			_ = e.st.UpdateRestoreItem(context.WithoutCancel(ctx), it)
			return
		case ctx.Err() != nil:
			return // stays "attempted": resume checks it via If-None-Match
		case !uidRetried && dav.UIDConflict(err) && it.UID != "" && !job.NewUIDs:
			uidRetried = true
			it.NewUID = NewUID() // fallback: same content under a new UID, reported per item
			continue
		case !splitTried && comp != "" && componentRefused(err):
			// The calendar does not take this component: write it into its own new calendar.
			splitTried = true
			href, serr := e.ensureSplit(ctx, w, job, comp)
			if serr != nil {
				fail(0, "creating the "+comp+" collection failed: "+explain(serr))
				return
			}
			col = href
			continue
		case errors.As(err, &we) && we.Code == http.StatusPreconditionFailed && we.Condition == "" && wasAttempted:
			// our own write from before an interruption: the name exists in our new collection
			it.Status, it.HTTPStatus, it.Error = store.ItemWritten, 0, ""
			_ = e.st.UpdateRestoreItem(context.WithoutCancel(ctx), it)
			return
		case errors.As(err, &we):
			fail(we.Code, err.Error())
			return
		default:
			fail(0, err.Error())
			return
		}
	}
}

// put retries network errors and 5xx with backoff; 4xx are final.
func (e *Engine) put(ctx context.Context, w *dav.Writer, col, name string, data []byte) error {
	delay := e.opts.RetryBase
	for try := 0; ; try++ {
		_, err := w.Put(ctx, col, name, data)
		var we *dav.WriteError
		var ne net.Error
		transient := (errors.As(err, &we) && we.Code >= 500) || errors.As(err, &ne) ||
			errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, syscall.ECONNRESET)
		if !transient || try >= e.opts.Retries || ctx.Err() != nil {
			return err
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		delay *= 4
	}
}

// finish records the final state, audits, notifies and counts.
func (e *Engine) finish(ctx context.Context, job store.RestoreJob, status, errText string) error {
	bg := context.WithoutCancel(ctx)
	j, err := e.st.FinishRestoreJob(bg, job.ID, status, errText)
	if errors.Is(err, store.ErrNotFound) {
		return nil // deleted meanwhile (purge)
	}
	if err != nil {
		return err
	}
	metrics.RestoreJobs.Inc(status)
	params := map[string]any{"job_id": j.ID, "name": j.CollectionName, "email": j.TargetEmail, "total": j.Total,
		"written": j.Written, "failed": j.Failed, "status": status}
	if err := store.Audit(bg, e.st.Pool, actorRunner, "restore.finish", "restore_job", fmt.Sprint(j.ID), map[string]any{
		"status": status, "written": j.Written, "failed": j.Failed, "skipped": j.Skipped, "collection_href": j.CollectionHref,
		"splits": j.Splits, "error": errText}); err != nil {
		return err
	}
	ev := store.Event{Kind: store.EvRestoreDone, Severity: "info", Params: params}
	switch status {
	case store.JobFailed:
		ev.Kind, ev.Severity = store.EvRestoreFailed, "error"
		params["error"] = errText
	case store.JobPartial:
		ev.Severity = "warning"
	case store.JobCanceled:
		return nil
	}
	_, err = e.st.Emit(bg, ev)
	e.opts.Logger.Info("restore finished", "job", j.ID, "status", status, "written", j.Written, "failed", j.Failed, "error", errText)
	return err
}

// Cancel requests cancellation of a job (audited as restore.cancel).
func (e *Engine) Cancel(ctx context.Context, actor string, id int64) error {
	now, err := e.st.CancelRestoreJob(ctx, actor, id)
	if err == nil && now {
		metrics.RestoreJobs.Inc(store.JobCanceled)
		err = store.Audit(ctx, e.st.Pool, actorRunner, "restore.finish", "restore_job", fmt.Sprint(id),
			map[string]any{"status": store.JobCanceled})
	}
	return err
}

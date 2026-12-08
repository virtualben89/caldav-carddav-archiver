// SPDX-License-Identifier: AGPL-3.0-only

// Package jobs runs the daily maintenance of serve: archive retention,
// audit log retention and the provider check for removed accounts.
package jobs

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

const actor = "scheduler"

// Jobs holds the dependencies of the daily jobs.
type Jobs struct {
	Store     *store.Store
	Box       *secrets.Box
	Logger    *slog.Logger
	UserAgent string
	Batch     int // retention delete batch size, default 1000
}

// Run executes Daily a few minutes after start and then every 24 h; a
// pending re-extraction (after an upgrade) runs right away in the background.
func (j *Jobs) Run(ctx context.Context) {
	go func() {
		if err := j.Reextract(ctx); err != nil && ctx.Err() == nil {
			j.Logger.Error("re-extraction failed (retried at the next start)", "err", err)
		}
	}()
	wait := 3*time.Minute + time.Duration(rand.Int64N(int64(2*time.Minute))) //nolint:gosec // jitter, not security
	for {
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
		j.Daily(ctx)
		wait = 24 * time.Hour
	}
}

// Daily runs all maintenance jobs once; errors are logged.
func (j *Jobs) Daily(ctx context.Context) {
	if err := j.Retention(ctx); err != nil && ctx.Err() == nil {
		j.Logger.Error("retention job failed", "err", err)
	}
	if err := j.AuditRetention(ctx); err != nil && ctx.Err() == nil {
		j.Logger.Error("audit retention failed", "err", err)
	}
	if err := j.CheckProviders(ctx); err != nil && ctx.Err() == nil {
		j.Logger.Error("provider check failed", "err", err)
	}
}

// Reextract reads dates and occurrences of all archived event/task versions
// again after an extraction change (store.ExtractVersion), in batches with
// a resumable cursor; only changed rows are written. Audited once when done.
func (j *Jobs) Reextract(ctx context.Context) error {
	cursor, done, err := j.Store.ReextractState(ctx)
	if err != nil || done {
		return err
	}
	j.Logger.Info("re-extracting dates and occurrences of archived events (one-time, background)", "from_id", cursor)
	changed := 0
	for {
		next, n, done, err := j.Store.ReextractBatch(ctx, cursor, 500)
		if err != nil {
			return err
		}
		changed += n
		cursor = next
		if done {
			j.Logger.Info("re-extraction finished", "changed_versions", changed)
			return store.Audit(ctx, j.Store.Pool, actor, "archive.reextract", "", "",
				map[string]any{"version": store.ExtractVersion, "changed": changed})
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(20 * time.Millisecond): // leave room for syncs and the UI
		}
	}
}

// Retention applies each account's retention period (own or global default).
func (j *Jobs) Retention(ctx context.Context) error {
	def, err := j.Store.IntSetting(ctx, store.SettingRetentionDays, 0)
	if err != nil {
		return err
	}
	targets, err := j.Store.RetentionTargets(ctx, def)
	if err != nil {
		return err
	}
	for _, t := range targets {
		res, err := j.Store.ApplyRetention(ctx, actor, t.ID, t.Days, j.Batch)
		if errors.Is(err, store.ErrBusy) {
			j.Logger.Info("retention skipped: account is syncing", "account", t.ID)
			continue
		}
		if err != nil {
			return fmt.Errorf("account %d: %w", t.ID, err)
		}
		metrics.RetentionDel.Add(float64(res.Versions+res.ItemVers), "versions")
		metrics.RetentionDel.Add(float64(res.Items), "items")
		j.Logger.Info("retention applied", "account", t.ID, "days", t.Days, "versions", res.Versions, "items", res.Items)
		if res.Versions+res.Items > 0 {
			if _, err := j.Store.Emit(ctx, store.Event{Kind: store.EvRetention, Severity: "info", Params: map[string]any{
				"account_id": t.ID, "email": t.Email, "days": t.Days, "versions": res.Versions + res.ItemVers, "items": res.Items}}); err != nil {
				return err
			}
		}
	}
	return nil
}

// AuditRetention deletes audit entries older than the configured period.
func (j *Jobs) AuditRetention(ctx context.Context) error {
	days, err := j.Store.IntSetting(ctx, store.SettingAuditRetention, 0)
	if err != nil || days <= 0 {
		return err
	}
	n, err := j.Store.DeleteOldAudit(ctx, actor, days)
	if n > 0 {
		j.Logger.Info("old audit entries deleted", "count", n, "days", days)
	}
	return err
}

// Removed is an archived account missing or inactive on the provider.
type Removed struct {
	store.ServerAccount
	Reason string // missing or inactive
}

// FindRemoved compares the provider's accounts with the archived ones.
func FindRemoved(remote []provider.RemoteAccount, archived []store.ServerAccount) []Removed {
	byEmail := map[string]provider.RemoteAccount{}
	for _, ra := range remote {
		byEmail[strings.ToLower(ra.Email)] = ra
	}
	var out []Removed
	for _, acc := range archived {
		ra, ok := byEmail[strings.ToLower(acc.Email)]
		switch {
		case !ok:
			out = append(out, Removed{acc, "missing"})
		case !ra.Active:
			out = append(out, Removed{acc, "inactive"})
		}
	}
	return out
}

// CheckProviders lists the accounts of every server with an API key and
// notifies (once per account until it is back) about archived accounts that
// were removed or deactivated on the provider. Nothing is changed.
func (j *Jobs) CheckProviders(ctx context.Context) error {
	srvs, err := j.Store.ListServers(ctx)
	if err != nil {
		return err
	}
	for _, sv := range srvs {
		if !sv.HasAPIKey() || !provider.Caps(sv.Kind).ListAccounts {
			continue
		}
		accs, err := j.Store.ServerAccounts(ctx, sv.ID)
		if err != nil || len(accs) == 0 {
			if err != nil {
				return err
			}
			continue
		}
		remote, lerr := j.list(ctx, sv)
		msg := ""
		if lerr != nil {
			msg = lerr.Error()
		}
		if err := j.Store.RecordAPICheck(ctx, sv.ID, msg); err != nil {
			return err
		}
		if lerr != nil {
			j.Logger.Warn("provider check: listing failed", "server", sv.ID, "err", lerr)
			continue
		}
		removed := FindRemoved(remote, accs)
		gone := map[int64]bool{}
		for _, r := range removed {
			gone[r.ID] = true
			if _, err := j.Store.Emit(ctx, store.Event{Kind: store.EvAccountRemoved, Severity: "warning",
				Open:   fmt.Sprintf("removed:acc:%d", r.ID),
				Params: map[string]any{"account_id": r.ID, "email": r.Email, "reason": r.Reason, "server_id": sv.ID}}); err != nil {
				return err
			}
		}
		for _, a := range accs {
			if !gone[a.ID] {
				if err := j.Store.ResolveCondition(ctx, fmt.Sprintf("removed:acc:%d", a.ID)); err != nil {
					return err
				}
			}
		}
		if err := store.Audit(ctx, j.Store.Pool, actor, "provider.check", "server", fmt.Sprint(sv.ID),
			map[string]any{"accounts": len(remote), "removed": len(removed)}); err != nil {
			return err
		}
	}
	return nil
}

func (j *Jobs) list(ctx context.Context, sv store.Server) ([]provider.RemoteAccount, error) {
	key, err := sv.APIKey(j.Box)
	if err != nil {
		return nil, err
	}
	p, err := provider.New(provider.Config{Kind: sv.Kind, BaseURL: sv.BaseURL, APIURL: sv.APIURL, APIKey: key,
		TLSSkipVerify: sv.TLSSkipVerify, CAPEM: sv.CAPEM, UserAgent: j.UserAgent})
	if err != nil {
		return nil, err
	}
	lctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	return p.ListAccounts(lctx)
}

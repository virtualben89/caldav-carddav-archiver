// SPDX-License-Identifier: AGPL-3.0-only

// Package importer creates archive accounts for remote provider accounts
// and checks each with a DAV discovery (web wizard and CLI share it).
package importer

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dav"
	"github.com/virtualben89/caldav-carddav-archiver/internal/provider"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Auth modes.
const (
	ModeServiceAccount = "service_account"
	ModeAppPassword    = "app_password"
)

// MaxBatch bounds one import run (DAV tests run inside the request).
const MaxBatch = 500

// Result statuses.
const (
	StatusOK      = "ok"      // created, DAV test passed
	StatusFailed  = "failed"  // created, DAV test failed
	StatusExists  = "exists"  // already archived on this server: untouched (idempotent)
	StatusSkipped = "skipped" // app password left empty
	StatusError   = "error"   // not created (store error)
)

// Request describes one import batch. Passwords are keyed by lower-cased
// e-mail and only held in memory until they are encrypted.
type Request struct {
	Server        store.Server
	Accounts      []provider.RemoteAccount
	Mode          string
	Passwords     map[string]string
	Interval      time.Duration
	UserIDs       []int64
	DisableFailed bool // create accounts that fail the test disabled
	Actor         string
	Concurrency   int           // parallel DAV tests, default 8
	TestTimeout   time.Duration // per account, default 30s
}

// Result is the outcome for one account. It holds no secrets.
type Result struct {
	Email        string `json:"email"`
	AccountID    int64  `json:"account_id,omitempty"`
	Status       string `json:"status"`
	Enabled      bool   `json:"enabled"`
	Calendars    int    `json:"calendars"`
	AddressBooks int    `json:"address_books"`
	ErrKind      string `json:"err_kind,omitempty"` // auth, network, tls, not_found, other
	Error        string `json:"error,omitempty"`
}

// ClientFunc builds a DAV client for an account (syncer.Syncer.Client).
type ClientFunc func(store.Account, store.Server) (*dav.Client, error)

// Run creates the accounts, tests them with bounded concurrency, disables
// failures if requested, assigns users and audits a summary.
func Run(ctx context.Context, st *store.Store, box *secrets.Box, client ClientFunc, req Request) ([]Result, error) {
	switch {
	case req.Mode != ModeServiceAccount && req.Mode != ModeAppPassword:
		return nil, errors.New("invalid auth mode")
	case req.Mode == ModeServiceAccount && (!provider.Caps(req.Server.Kind).ServiceAccount || !req.Server.HasServiceAccount()):
		return nil, errors.New("the server has no usable service account")
	case len(req.Accounts) > MaxBatch:
		return nil, fmt.Errorf("at most %d accounts per import", MaxBatch)
	}
	if req.Concurrency <= 0 {
		req.Concurrency = 8
	}
	if req.TestTimeout <= 0 {
		req.TestTimeout = 30 * time.Second
	}
	res := make([]Result, len(req.Accounts))
	var created []int
	for i, ra := range req.Accounts {
		r := &res[i]
		r.Email = ra.Email
		secret := ""
		if req.Mode == ModeAppPassword {
			secret = req.Passwords[strings.ToLower(ra.Email)]
			if secret == "" {
				r.Status = StatusSkipped
				continue
			}
		}
		id, err := st.CreateAccount(ctx, req.Actor, box, store.Account{
			ServerID: req.Server.ID, Email: ra.Email, DisplayName: ra.Name, AuthMode: req.Mode, Username: ra.Email,
			PrincipalURL: provider.PrincipalURL(req.Server.Kind, ra.Email), SyncInterval: req.Interval,
			RemoteID: ra.ID, ImportSource: "provider",
		}, secret)
		switch {
		case errors.Is(err, store.ErrConflict):
			r.Status = StatusExists
		case err != nil:
			r.Status, r.ErrKind, r.Error = StatusError, "other", "account could not be created"
			if ctx.Err() != nil {
				return res, ctx.Err()
			}
		default:
			r.AccountID, r.Enabled = id, true
			created = append(created, i)
		}
	}

	sem := make(chan struct{}, req.Concurrency)
	var wg sync.WaitGroup
	for _, i := range created {
		wg.Add(1)
		sem <- struct{}{}
		go func(r *Result) {
			defer func() { <-sem; wg.Done() }()
			test(ctx, st, client, req.Server, req.TestTimeout, r)
		}(&res[i])
	}
	wg.Wait()

	counts := map[string]int{}
	for i := range res {
		r := &res[i]
		counts[r.Status]++
		if r.AccountID == 0 {
			continue
		}
		if r.Status == StatusFailed && req.DisableFailed {
			if err := st.SetAccountEnabled(ctx, req.Actor, r.AccountID, false); err != nil {
				return res, err
			}
			r.Enabled = false
		}
		if err := st.AddAccountUsers(ctx, req.Actor, r.AccountID, req.UserIDs); err != nil {
			return res, err
		}
	}
	err := store.Audit(ctx, st.Pool, req.Actor, "provider.import", "server", fmt.Sprint(req.Server.ID), map[string]any{
		"auth_mode": req.Mode, "requested": len(req.Accounts), "ok": counts[StatusOK], "failed": counts[StatusFailed],
		"exists": counts[StatusExists], "skipped": counts[StatusSkipped], "error": counts[StatusError],
		"disable_failed": req.DisableFailed, "user_ids": req.UserIDs})
	return res, err
}

func test(ctx context.Context, st *store.Store, client ClientFunc, srv store.Server, timeout time.Duration, r *Result) {
	acc, err := st.GetAccount(ctx, r.AccountID)
	var cols []dav.Collection
	if err == nil {
		var c *dav.Client
		if c, err = client(acc, srv); err == nil {
			tctx, cancel := context.WithTimeout(ctx, timeout)
			cols, err = c.Discover(tctx, acc.PrincipalURL)
			cancel()
		}
	}
	if err != nil {
		r.Status, r.ErrKind, r.Error = StatusFailed, Classify(err), err.Error() // DAV errors never contain credentials
		return
	}
	r.Status = StatusOK
	for _, c := range cols {
		if c.Kind == dav.KindCalendar {
			r.Calendars++
		} else {
			r.AddressBooks++
		}
	}
}

// Retest runs the DAV test again for existing accounts (e.g. all failed
// ones after fixing a password) with bounded concurrency. With enable, a
// disabled account that passes is enabled. The run is audited.
func Retest(ctx context.Context, st *store.Store, client ClientFunc, ids []int64, enable bool, actor string, concurrency int) ([]Result, error) {
	if concurrency <= 0 {
		concurrency = 8
	}
	res := make([]Result, len(ids))
	servers := map[int64]store.Server{}
	sem := make(chan struct{}, concurrency)
	var wg sync.WaitGroup
	for i, id := range ids {
		acc, err := st.GetAccount(ctx, id)
		if err != nil {
			return nil, err
		}
		srv, ok := servers[acc.ServerID]
		if !ok {
			if srv, err = st.GetServer(ctx, acc.ServerID); err != nil {
				return nil, err
			}
			servers[acc.ServerID] = srv
		}
		res[i] = Result{Email: acc.Email, AccountID: id, Enabled: acc.Enabled}
		wg.Add(1)
		sem <- struct{}{}
		go func(r *Result) {
			defer func() { <-sem; wg.Done() }()
			test(ctx, st, client, srv, 30*time.Second, r)
		}(&res[i])
	}
	wg.Wait()
	counts := map[string]int{}
	for i := range res {
		r := &res[i]
		counts[r.Status]++
		if r.Status == StatusOK && enable && !r.Enabled {
			if err := st.SetAccountEnabled(ctx, actor, r.AccountID, true); err != nil {
				return res, err
			}
			r.Enabled = true
		}
	}
	return res, store.Audit(ctx, st.Pool, actor, "account.retest", "", "", map[string]any{
		"accounts": ids, "ok": counts[StatusOK], "failed": counts[StatusFailed], "enable": enable})
}

// Classify maps a DAV error to a category (also an i18n key suffix).
func Classify(err error) string {
	var se *dav.StatusError
	var cv *tls.CertificateVerificationError
	var ua x509.UnknownAuthorityError
	var he x509.HostnameError
	var ne net.Error
	switch {
	case errors.As(err, &se) && (se.Code == 401 || se.Code == 403):
		return "auth"
	case errors.As(err, &se) && se.Code == 404:
		return "not_found"
	case errors.As(err, &cv), errors.As(err, &ua), errors.As(err, &he):
		return "tls"
	case errors.As(err, &ne), errors.Is(err, context.DeadlineExceeded):
		return "network"
	}
	return "other"
}

// SPDX-License-Identifier: AGPL-3.0-only

// Package notify delivers notification events (queued in the database by
// store.Emit) to SMTP, Gotify, ntfy and generic JSON webhook channels, with
// retries, backoff and a delivery log. Messages contain event metadata only
// (account address, counts, error summaries), never archive content or
// secrets.
package notify

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Message is a rendered notification.
type Message struct {
	EventID  int64
	Kind     string
	Severity string
	Time     time.Time
	Instance string
	Title    string
	Body     string
	Link     string // "" without ARCHIVER_BASE_URL
	Params   map[string]any
}

// Format renders an event in lang. Catalog texts use {name} placeholders
// filled from the event parameters (plain text, never HTML).
func Format(cat i18n.Catalog, lang, instance, baseURL string, d store.Delivery) Message {
	vals := map[string]string{"instance": instance}
	for k, v := range d.Params {
		s := oneLine(fmt.Sprint(v))
		if t, ok := cat[lang]["notify.param."+k+"."+s]; ok { // enum values such as reason=missing
			s = t
		}
		vals[k] = s
	}
	fill := func(key string) string {
		s := cat.T(lang, key)
		for k, v := range vals {
			s = strings.ReplaceAll(s, "{"+k+"}", v)
		}
		return s
	}
	m := Message{EventID: d.EventID, Kind: d.Kind, Severity: d.Severity, Time: d.EventTS, Instance: instance, Params: d.Params,
		Title: oneLine("[" + instance + "] " + fill("notify.title."+d.Kind)), Body: fill("notify.body." + d.Kind)}
	if baseURL != "" {
		m.Link = strings.TrimRight(baseURL, "/") + linkPath(d)
		m.Body += "\n\n" + m.Link
	}
	return m
}

func linkPath(d store.Delivery) string {
	id := func(k string) string {
		if v, ok := d.Params[k].(float64); ok {
			return fmt.Sprint(int64(v))
		}
		return ""
	}
	switch d.Kind {
	case store.EvSyncFailed, store.EvSyncRecovered, store.EvAccountRemoved, store.EvRetention:
		if a := id("account_id"); a != "" {
			return "/admin/accounts/" + a
		}
	case store.EvGuard:
		return "/admin/guards"
	case store.EvRestoreDone, store.EvRestoreFailed:
		if j := id("job_id"); j != "" {
			return "/admin/restore/" + j
		}
	case store.EvLoginLockout, store.EvAdminCreated:
		if u := id("user_id"); u != "" {
			return "/admin/users/" + u
		}
	case store.EvKeyRotated:
		return "/admin/audit?action=key.rotate"
	}
	return "/"
}

func oneLine(s string) string { return strings.Join(strings.Fields(s), " ") }

// Sender delivers one message over a channel.
type Sender func(ctx context.Context, ch store.Channel, sec store.ChannelSecrets, m Message) error

// Senders by channel kind.
var Senders = map[string]Sender{"smtp": sendSMTP, "gotify": sendGotify, "ntfy": sendNtfy, "webhook": sendWebhook}

// Dispatcher sends queued deliveries.
type Dispatcher struct {
	Store    *store.Store
	Box      *secrets.Box
	Catalog  i18n.Catalog
	Instance string
	BaseURL  string
	Logger   *slog.Logger
	Tick     time.Duration // poll interval, default 5s
	Keep     int           // finished deliveries kept per channel, default 100
	Workers  int           // channels delivered to at the same time, default 8

	once sync.Once
	mu   sync.Mutex
	busy map[int64]bool // channels with a running worker
	sem  chan struct{}
	wg   sync.WaitGroup
}

// A worker run sends at most perChannel deliveries; with the one-minute
// send timeout that stays within the lease.
const (
	perChannel = 4
	lease      = 5 * time.Minute
)

// MaxAttempts per delivery; Backoff(n) is the wait after the n-th failure.
const MaxAttempts = 5

// Backoff returns the delay before retry n (1-based): 30s, 2m, 8m, 32m.
func Backoff(n int) time.Duration {
	d := 30 * time.Second
	for i := 1; i < n; i++ {
		d *= 4
	}
	return d
}

// Run delivers until ctx is canceled. Every channel is served by its own
// worker (at most Workers at a time), so a slow or hanging channel never
// delays the others: the next tick only skips the busy channel.
func (d *Dispatcher) Run(ctx context.Context) {
	if d.Tick <= 0 {
		d.Tick = 5 * time.Second
	}
	if d.Keep <= 0 {
		d.Keep = 100
	}
	t := time.NewTicker(d.Tick)
	defer t.Stop()
	defer d.wg.Wait() // in-flight deliveries record their result
	lastPrune := time.Time{}
	for {
		if err := d.dispatch(ctx, false); err != nil && ctx.Err() == nil {
			d.Logger.Error("notification dispatch failed", "err", err)
		}
		if time.Since(lastPrune) > time.Hour {
			lastPrune = time.Now()
			if err := d.Store.PruneDeliveries(ctx, d.Keep); err != nil && ctx.Err() == nil {
				d.Logger.Warn("pruning delivery log failed", "err", err)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// RunOnce sends the deliveries due now and waits until they are done.
func (d *Dispatcher) RunOnce(ctx context.Context) error { return d.dispatch(ctx, true) }

// dispatch claims due deliveries of idle channels and starts one worker per
// channel; a channel's deliveries are sent in order.
func (d *Dispatcher) dispatch(ctx context.Context, wait bool) error {
	d.once.Do(func() {
		d.busy = map[int64]bool{}
		if d.Workers <= 0 {
			d.Workers = 8
		}
		d.sem = make(chan struct{}, d.Workers)
	})
	d.mu.Lock()
	skip := make([]int64, 0, len(d.busy))
	for id := range d.busy {
		skip = append(skip, id)
	}
	d.mu.Unlock()
	ds, err := d.Store.ClaimDeliveries(ctx, perChannel, lease, skip)
	if err != nil || len(ds) == 0 {
		return err
	}
	lang, err := d.Store.StringSetting(ctx, store.SettingNotifyLanguage, i18n.Default)
	if err != nil {
		return err
	}
	var order []int64
	byChan := map[int64][]store.Delivery{}
	for _, del := range ds {
		if byChan[del.ChannelID] == nil {
			order = append(order, del.ChannelID)
		}
		byChan[del.ChannelID] = append(byChan[del.ChannelID], del)
	}
	for _, id := range order {
		ch, err := d.Store.GetChannel(ctx, id)
		if err != nil {
			return err // the claimed rows are retried when their lease ends
		}
		d.mu.Lock()
		d.busy[id] = true
		d.mu.Unlock()
		d.wg.Add(1)
		go d.work(ctx, ch, lang, byChan[id])
	}
	if wait {
		d.wg.Wait()
	}
	return nil
}

// work sends one channel's deliveries in order and records each result.
func (d *Dispatcher) work(ctx context.Context, ch store.Channel, lang string, dels []store.Delivery) {
	defer d.wg.Done()
	defer func() { d.mu.Lock(); delete(d.busy, ch.ID); d.mu.Unlock() }()
	select {
	case d.sem <- struct{}{}:
		defer func() { <-d.sem }()
	case <-ctx.Done():
		return // leases expire; the next start retries
	}
	for _, del := range dels {
		err := d.deliver(ctx, &ch, lang, del)
		var retry *time.Time
		result := "sent"
		if err != nil {
			result = "failed"
			if del.Attempts+1 < MaxAttempts && ch.Enabled {
				t := time.Now().Add(Backoff(del.Attempts + 1))
				retry, result = &t, "retry"
			}
			d.Logger.Warn("notification delivery failed", "channel", ch.ID, "kind", ch.Kind, "event", del.Kind,
				"attempt", del.Attempts+1, "err", err)
		}
		metrics.Notifications.Inc(ch.Kind, result)
		msg := ""
		if err != nil {
			msg = err.Error()
		}
		if ferr := d.Store.FinishDelivery(context.WithoutCancel(ctx), del.ID, err == nil, msg, retry); ferr != nil {
			d.Logger.Error("recording notification delivery failed", "channel", ch.ID, "err", ferr)
		}
	}
}

func (d *Dispatcher) deliver(ctx context.Context, ch *store.Channel, lang string, del store.Delivery) error {
	if !ch.Enabled {
		return errors.New("channel disabled")
	}
	send, ok := Senders[ch.Kind]
	if !ok {
		return fmt.Errorf("unknown channel kind %q", ch.Kind)
	}
	sec, err := ch.Secrets(d.Box)
	if err != nil {
		return errors.New("channel secrets cannot be decrypted (master key?)")
	}
	sctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	return send(sctx, *ch, sec, Format(d.Catalog, lang, d.Instance, d.BaseURL, del))
}

// CheckURL validates a channel URL: absolute http(s), no credentials or fragment.
func CheckURL(raw string) error {
	u, err := url.Parse(raw)
	switch {
	case err != nil, u.Host == "":
		return errors.New("not an absolute URL")
	case u.Scheme != "http" && u.Scheme != "https":
		return errors.New("only http and https are allowed")
	case u.User != nil:
		return errors.New("credentials in the URL are not allowed")
	case u.Fragment != "":
		return errors.New("fragments are not allowed")
	}
	return nil
}

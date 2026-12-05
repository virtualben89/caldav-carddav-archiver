// SPDX-License-Identifier: AGPL-3.0-only

//go:build integration

package notify

import (
	"bytes"
	"context"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/virtualben89/caldav-carddav-archiver/internal/dbtest"
	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/secrets"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func TestDispatcherRetryAndLog(t *testing.T) {
	ctx := context.Background()
	st := &store.Store{Pool: dbtest.Pool(t)}
	box, _ := secrets.New(bytes.Repeat([]byte{5}, 32))
	cat, _ := i18n.Load()

	var calls atomic.Int32
	var lastBody atomic.Value
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		lastBody.Store(string(b))
		if calls.Add(1) == 1 || r.Header.Get("X-Gotify-Key") != "gotify-app-token" {
			w.WriteHeader(http.StatusServiceUnavailable) // first attempt fails
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()
	id, err := st.CreateChannel(ctx, "test", box, store.Channel{Name: "g", Kind: "gotify", Enabled: true, MinSeverity: "info",
		Events: store.EventKinds, Config: store.ChannelConfig{URL: ts.URL + "/?token=url-secret"}}, store.ChannelSecrets{Token: "gotify-app-token"}) //nolint:gosec // test credential
	if err != nil {
		t.Fatal(err)
	}
	if err := st.SetSettings(ctx, "test", map[string]any{store.SettingNotifyLanguage: "de"}); err != nil {
		t.Fatal(err)
	}
	if _, err := st.Emit(ctx, store.Event{Kind: store.EvSyncFailed, Severity: "error", Open: "sync_failed:acc:9",
		Params: map[string]any{"account_id": 9, "email": "bob@example.com", "failures": 2, "error": "PROPFIND /: 401"}}); err != nil {
		t.Fatal(err)
	}
	d := &Dispatcher{Store: st, Box: box, Catalog: cat, Instance: "Test", BaseURL: "https://arch.example", Logger: slog.New(slog.DiscardHandler)}
	before := metrics.Notifications.Get("gotify", "retry")
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	log, _ := st.Deliveries(ctx, id, 10)
	if len(log) != 1 || log[0].Status != "pending" || log[0].Attempts != 1 || !strings.Contains(log[0].LastError, "503") ||
		metrics.Notifications.Get("gotify", "retry") != before+1 {
		t.Fatalf("after failure: %+v", log)
	}
	// Not due yet (backoff): nothing is sent.
	if err := d.RunOnce(ctx); err != nil || calls.Load() != 1 {
		t.Fatalf("retried before backoff: %d", calls.Load())
	}
	if _, err := st.Pool.Exec(ctx, `UPDATE notification_deliveries SET next_attempt_at=now()`); err != nil {
		t.Fatal(err)
	}
	if err := d.RunOnce(ctx); err != nil {
		t.Fatal(err)
	}
	log, _ = st.Deliveries(ctx, id, 10)
	if log[0].Status != "sent" || log[0].Attempts != 2 || log[0].LastError != "" {
		t.Fatalf("after retry: %+v", log[0])
	}
	body, _ := lastBody.Load().(string)
	if !strings.Contains(body, "Synchronisierung fehlgeschlagen: bob@example.com") || !strings.Contains(body, "https://arch.example/admin/accounts/9") {
		t.Fatalf("message: %s", body)
	}
	// Permanent failure after MaxAttempts; secrets never in the log.
	if _, err := st.Pool.Exec(ctx, `UPDATE notification_channels SET config = jsonb_set(config, '{url}', to_jsonb('http://127.0.0.1:1/x?token=url-secret'::text))`); err != nil {
		t.Fatal(err)
	}
	if err := st.QueueTest(ctx, "test", id); err != nil {
		t.Fatal(err)
	}
	for range MaxAttempts {
		if _, err := st.Pool.Exec(ctx, `UPDATE notification_deliveries SET next_attempt_at=now() WHERE status='pending'`); err != nil {
			t.Fatal(err)
		}
		if err := d.RunOnce(ctx); err != nil {
			t.Fatal(err)
		}
	}
	log, _ = st.Deliveries(ctx, id, 10)
	if log[0].Kind != "test" || log[0].Status != "failed" || log[0].Attempts != MaxAttempts {
		t.Fatalf("permanent failure: %+v", log[0])
	}
	var all string
	_ = st.Pool.QueryRow(ctx, `SELECT coalesce(string_agg(coalesce(last_error,''), ' '), '') FROM notification_deliveries`).Scan(&all)
	if strings.Contains(all, "url-secret") || strings.Contains(all, "gotify-app-token") {
		t.Fatalf("secret in delivery log: %s", all)
	}
	// Pruning keeps the newest entries per channel.
	if err := st.PruneDeliveries(ctx, 1); err != nil {
		t.Fatal(err)
	}
	if log, _ = st.Deliveries(ctx, id, 10); len(log) != 1 {
		t.Fatalf("pruned log %d", len(log))
	}
}

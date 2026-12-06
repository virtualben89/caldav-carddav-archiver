// SPDX-License-Identifier: AGPL-3.0-only

package notify

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

func testMessage() Message {
	return Message{EventID: 42, Kind: store.EvSyncFailed, Severity: "error", Time: time.Date(2026, 12, 5, 10, 0, 0, 0, time.UTC),
		Instance: "Archive", Title: "[Archive] Sync failed: a@x", Body: "line 1\nline 2", Link: "https://arch.example/admin/accounts/7",
		Params: map[string]any{"account_id": 7, "email": "a@x"}}
}

func TestFormat(t *testing.T) {
	cat, err := i18n.Load()
	if err != nil {
		t.Fatal(err)
	}
	d := store.Delivery{EventID: 3, Kind: store.EvSyncFailed, Severity: "error", EventTS: time.Now(),
		Params: map[string]any{"account_id": float64(7), "email": "alice@example.com", "failures": float64(3), "error": "PROPFIND /dav/: 401\nUnauthorized"}}
	en := Format(cat, "en", "Home Archive", "https://arch.example/", d)
	de := Format(cat, "de", "Home Archive", "", d)
	if en.Title != "[Home Archive] Sync failed: alice@example.com" || !strings.Contains(en.Body, "failed to sync 3 times in a row") ||
		!strings.Contains(en.Body, "PROPFIND /dav/: 401 Unauthorized") || en.Link != "https://arch.example/admin/accounts/7" ||
		!strings.HasSuffix(en.Body, "\n\nhttps://arch.example/admin/accounts/7") {
		t.Fatalf("en: %+v", en)
	}
	if de.Title != "[Home Archive] Synchronisierung fehlgeschlagen: alice@example.com" || !strings.Contains(de.Body, "3-mal in Folge") || de.Link != "" {
		t.Fatalf("de: %+v", de)
	}
	// Every event kind has texts in both languages without leftover placeholders for its parameters.
	params := map[string]any{"account_id": float64(1), "email": "e@x", "failures": 2, "error": "x", "status": "success", "withheld": 3,
		"active": 4, "scope": "items", "reason": "missing", "server_id": 1, "days": 30, "versions": 5, "items": 6, "secrets": 7,
		"key_id": "ab12", "username": "bob", "ip": "10.0.0.1", "actor": "cli", "user_id": float64(2),
		"job_id": float64(9), "name": "Restored-x", "written": 3, "failed": 1, "total": 4}
	for _, kind := range append(store.EventKinds, store.EvTest) {
		for _, lang := range i18n.Languages {
			m := Format(cat, lang, "I", "", store.Delivery{Kind: kind, Params: params})
			if strings.Contains(m.Title+m.Body, "{") || strings.Contains(m.Title, "notify.") || strings.Contains(m.Body, "notify.") {
				t.Errorf("%s/%s: %q %q", kind, lang, m.Title, m.Body)
			}
		}
	}
	if m := Format(cat, "de", "I", "", store.Delivery{Kind: store.EvAccountRemoved, Params: params}); !strings.Contains(m.Title, "nicht mehr vorhanden") {
		t.Fatalf("enum parameter not translated: %q", m.Title)
	}
}

type captured struct {
	mu   sync.Mutex
	reqs []*http.Request
	body [][]byte
}

func (c *captured) handler(status int) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		c.reqs, c.body = append(c.reqs, r), append(c.body, b)
		c.mu.Unlock()
		w.WriteHeader(status)
	}
}

func TestGotifyNtfyWebhook(t *testing.T) {
	var c captured
	ts := httptest.NewServer(c.handler(200))
	defer ts.Close()
	ctx := context.Background()
	m := testMessage()

	ch := store.Channel{Kind: "gotify", Config: store.ChannelConfig{URL: ts.URL + "/"}}
	if err := sendGotify(ctx, ch, store.ChannelSecrets{Token: "gtok"}, m); err != nil {
		t.Fatal(err)
	}
	var g map[string]any
	_ = json.Unmarshal(c.body[0], &g)
	if c.reqs[0].URL.Path != "/message" || c.reqs[0].Header.Get("X-Gotify-Key") != "gtok" || g["title"] != m.Title || g["priority"] != float64(8) {
		t.Fatalf("gotify: %v %v", c.reqs[0].URL, g)
	}

	ch = store.Channel{Kind: "ntfy", Config: store.ChannelConfig{URL: ts.URL, Topic: "alerts", Auth: "basic", BasicUser: "u", Priority: 5, Tags: []string{"cal"}}}
	if err := sendNtfy(ctx, ch, store.ChannelSecrets{Password: "npw"}, m); err != nil {
		t.Fatal(err)
	}
	var n map[string]any
	_ = json.Unmarshal(c.body[1], &n)
	if u, p, ok := c.reqs[1].BasicAuth(); !ok || u != "u" || p != "npw" || n["topic"] != "alerts" || n["priority"] != float64(5) ||
		n["click"] != m.Link || n["message"] != m.Body {
		t.Fatalf("ntfy: %v", n)
	}
	ch.Config.Auth = "token"
	if err := sendNtfy(ctx, ch, store.ChannelSecrets{Token: "ntok"}, m); err != nil || c.reqs[2].Header.Get("Authorization") != "Bearer ntok" {
		t.Fatal(err)
	}

	ch = store.Channel{Kind: "webhook", Config: store.ChannelConfig{URL: ts.URL + "/hook?x=1", Auth: "header", HeaderName: "X-Api-Key", Sign: true}}
	if err := sendWebhook(ctx, ch, store.ChannelSecrets{HeaderValue: "hv", HMACSecret: "sig-secret"}, m); err != nil {
		t.Fatal(err)
	}
	r, body := c.reqs[3], c.body[3]
	var p WebhookPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	if r.Header.Get("X-Api-Key") != "hv" || p.Version != 1 || p.ID != 42 || p.Event != "sync_failed" || p.Severity != "error" ||
		p.Time != "2026-12-05T10:00:00Z" || p.Params["email"] != "a@x" || p.Link != m.Link || r.Header.Get("Content-Type") != "application/json" {
		t.Fatalf("webhook: %+v %v", p, r.Header)
	}
	// The receiver can verify the signature; a tampered body fails.
	ts2 := r.Header.Get("X-Archiver-Timestamp")
	if r.Header.Get("X-Archiver-Signature") != Signature("sig-secret", ts2, body) ||
		Signature("sig-secret", ts2, append(body, ' ')) == Signature("sig-secret", ts2, body) {
		t.Fatal("bad HMAC signature")
	}
	ch.Config.Auth, ch.Config.Sign = "bearer", false
	if err := sendWebhook(ctx, ch, store.ChannelSecrets{Token: "btok"}, m); err != nil || c.reqs[4].Header.Get("Authorization") != "Bearer btok" ||
		c.reqs[4].Header.Get("X-Archiver-Signature") != "" {
		t.Fatal("bearer webhook", err)
	}
}

func TestHTTPHardening(t *testing.T) {
	ctx := context.Background()
	var other captured
	evil := httptest.NewServer(other.handler(200))
	defer evil.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/same" {
			http.Redirect(w, r, "/ok", http.StatusTemporaryRedirect)
			return
		}
		if r.URL.Path == "/ok" {
			w.WriteHeader(204)
			return
		}
		http.Redirect(w, r, evil.URL+"/steal", http.StatusTemporaryRedirect)
	}))
	defer redir.Close()
	sec := store.ChannelSecrets{Token: "top-secret-token"}
	if err := sendWebhook(ctx, store.Channel{Config: store.ChannelConfig{URL: redir.URL + "/x", Auth: "bearer"}}, sec, testMessage()); err == nil ||
		!strings.Contains(err.Error(), "another origin") || len(other.reqs) != 0 {
		t.Fatalf("cross-origin redirect followed: %v", err)
	}
	if err := sendWebhook(ctx, store.Channel{Config: store.ChannelConfig{URL: redir.URL + "/same", Auth: "bearer"}}, sec, testMessage()); err != nil {
		t.Fatalf("same-origin redirect: %v", err)
	}
	// Errors never contain the URL path/query (may hold a token) or secrets.
	err := sendWebhook(ctx, store.Channel{Config: store.ChannelConfig{URL: "http://127.0.0.1:1/hook?token=query-secret", Auth: "bearer"}}, sec, testMessage())
	if err == nil || strings.Contains(err.Error(), "query-secret") || strings.Contains(err.Error(), "top-secret") || !strings.Contains(err.Error(), "127.0.0.1:1") {
		t.Fatalf("error: %v", err)
	}
	fail := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(500)
		_, _ = w.Write([]byte(strings.Repeat("echo top-secret-token ", 10000)))
	}))
	defer fail.Close()
	if err := sendGotify(ctx, store.Channel{Config: store.ChannelConfig{URL: fail.URL}}, sec, testMessage()); err == nil ||
		strings.Contains(err.Error(), "top-secret") || !strings.Contains(err.Error(), "unexpected status 500") {
		t.Fatalf("status error: %v", err)
	}
	for _, bad := range []string{"ftp://x", "file:///etc/passwd", "https://user:pw@x/", "/relative", "https://x/#frag", "gopher://x"} {
		if CheckURL(bad) == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if CheckURL("http://192.168.1.10:8080/message") != nil {
		t.Error("LAN target must be allowed")
	}
	if Backoff(1) != 30*time.Second || Backoff(2) != 2*time.Minute || Backoff(4) != 32*time.Minute {
		t.Fatal("backoff")
	}
}

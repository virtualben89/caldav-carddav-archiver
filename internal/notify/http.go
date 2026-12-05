// SPDX-License-Identifier: AGPL-3.0-only

package notify

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Outbound HTTP rules (admin-configured targets; private/LAN addresses are
// allowed on purpose, e.g. Gotify in the LAN): http/https only, 15 s
// timeout, at most 3 redirects and only within the same origin (so no
// https -> http downgrade and no credential leak to other hosts), response
// bodies read up to 64 KiB and discarded. Errors carry method, host and
// status only, never the URL path/query (which may hold a token).
const (
	httpTimeout  = 15 * time.Second
	maxRespBytes = 64 << 10
)

func httpClient(base *url.URL) *http.Client {
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12}
	tr.Proxy = nil // a proxy would see the bearer tokens; not needed for push targets
	return &http.Client{
		Timeout:   httpTimeout,
		Transport: tr,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			if len(via) >= 3 {
				return errors.New("too many redirects")
			}
			if req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
				return errors.New("redirect to another origin refused")
			}
			return nil
		},
	}
}

// post sends body as JSON and returns an error for non-2xx responses.
func post(ctx context.Context, rawURL string, body []byte, hdr http.Header) error {
	if err := CheckURL(rawURL); err != nil {
		return err
	}
	u, _ := url.Parse(rawURL)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, rawURL, bytes.NewReader(body))
	if err != nil {
		return errors.New("invalid request")
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "caldav-carddav-archiver")
	resp, err := httpClient(u).Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // drop the URL, it may contain a token
		}
		return fmt.Errorf("POST %s: %w", u.Host, err)
	}
	defer func() { _ = resp.Body.Close() }()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxRespBytes))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return fmt.Errorf("POST %s: unexpected status %d", u.Host, resp.StatusCode)
	}
	return nil
}

// gotifyPriority maps severities when no priority is configured.
func gotifyPriority(cfg int, sev string) int {
	if cfg > 0 {
		return cfg
	}
	switch sev {
	case "error":
		return 8
	case "warning":
		return 5
	}
	return 2
}

func sendGotify(ctx context.Context, ch store.Channel, sec store.ChannelSecrets, m Message) error {
	body, err := json.Marshal(map[string]any{"title": m.Title, "message": m.Body, "priority": gotifyPriority(ch.Config.Priority, m.Severity)})
	if err != nil {
		return err
	}
	return post(ctx, strings.TrimRight(ch.Config.URL, "/")+"/message", body, http.Header{"X-Gotify-Key": {sec.Token}})
}

func sendNtfy(ctx context.Context, ch store.Channel, sec store.ChannelSecrets, m Message) error {
	prio := ch.Config.Priority
	if prio == 0 {
		prio = map[string]int{"error": 4, "warning": 3}[m.Severity]
		if prio == 0 {
			prio = 2
		}
	}
	tags := ch.Config.Tags
	if len(tags) == 0 {
		tags = []string{map[string]string{"error": "rotating_light", "warning": "warning"}[m.Severity]}
		if tags[0] == "" {
			tags = []string{"information_source"}
		}
	}
	msg := map[string]any{"topic": ch.Config.Topic, "title": m.Title, "message": m.Body, "priority": prio, "tags": tags}
	if m.Link != "" {
		msg["click"] = m.Link
	}
	body, err := json.Marshal(msg)
	if err != nil {
		return err
	}
	hdr := http.Header{}
	switch ch.Config.Auth {
	case "token":
		hdr.Set("Authorization", "Bearer "+sec.Token)
	case "basic":
		req := http.Request{Header: http.Header{}}
		req.SetBasicAuth(ch.Config.BasicUser, sec.Password)
		hdr.Set("Authorization", req.Header.Get("Authorization"))
	}
	// ntfy accepts JSON publishing at the server root with the topic in the body.
	return post(ctx, strings.TrimRight(ch.Config.URL, "/")+"/", body, hdr)
}

// WebhookPayload is the documented JSON body of generic webhooks (version 1).
type WebhookPayload struct {
	Version  int            `json:"version"`
	ID       int64          `json:"id"`
	Event    string         `json:"event"`
	Severity string         `json:"severity"`
	Time     string         `json:"time"`
	Instance string         `json:"instance"`
	Title    string         `json:"title"`
	Message  string         `json:"message"`
	Link     string         `json:"link,omitempty"`
	Params   map[string]any `json:"params"`
}

// Signature is the X-Archiver-Signature value: "sha256=" + hex HMAC-SHA256
// over "<timestamp>.<body>" with the channel's signing secret.
func Signature(secret, timestamp string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(secret))
	mac.Write([]byte(timestamp))
	mac.Write([]byte("."))
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

func sendWebhook(ctx context.Context, ch store.Channel, sec store.ChannelSecrets, m Message) error {
	params := m.Params
	if params == nil {
		params = map[string]any{}
	}
	body, err := json.Marshal(WebhookPayload{Version: 1, ID: m.EventID, Event: m.Kind, Severity: m.Severity,
		Time: m.Time.UTC().Format(time.RFC3339), Instance: m.Instance, Title: m.Title, Message: m.Body, Link: m.Link, Params: params})
	if err != nil {
		return err
	}
	hdr := http.Header{}
	switch ch.Config.Auth {
	case "bearer":
		hdr.Set("Authorization", "Bearer "+sec.Token)
	case "header":
		hdr.Set(ch.Config.HeaderName, sec.HeaderValue)
	}
	if ch.Config.Sign && sec.HMACSecret != "" {
		ts := strconv.FormatInt(time.Now().Unix(), 10)
		hdr.Set("X-Archiver-Timestamp", ts)
		hdr.Set("X-Archiver-Signature", Signature(sec.HMACSecret, ts, body))
	}
	return post(ctx, ch.Config.URL, body, hdr)
}

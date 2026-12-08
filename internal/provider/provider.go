// SPDX-License-Identifier: AGPL-3.0-only

// Package provider lists the accounts of a mail server's management API
// (Mailcow, Stalwart) so they can be imported as archive accounts, and knows
// each provider's DAV conventions (principal paths, service-account login).
//
// The HTTP client is hardened like the DAV client: TLS options from the
// server record, timeouts, capped response sizes, redirects only within the
// API origin and never https -> http. Errors carry a category and a short
// message; API keys and response bodies never appear in errors or logs.
package provider

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Server kinds.
const (
	KindMailcow  = "mailcow"
	KindStalwart = "stalwart"
	KindGeneric  = "generic"
)

// RemoteAccount is an account as reported by the provider.
type RemoteAccount struct {
	ID     string `json:"id"` // provider id (Mailcow: username, Stalwart: account id)
	Email  string `json:"email"`
	Name   string `json:"name"`
	Domain string `json:"domain"`
	Active bool   `json:"active"`
	Kind   string `json:"kind"` // user, group or shared
}

// Capabilities describes what a provider supports.
type Capabilities struct {
	ListAccounts   bool // management API can list accounts
	ServiceAccount bool // one credential can read every user's DAV data
	AppPasswords   bool // per-user DAV app passwords
}

// Caps returns the capabilities of a server kind.
func Caps(kind string) Capabilities {
	switch kind {
	case KindStalwart:
		return Capabilities{ListAccounts: true, ServiceAccount: true, AppPasswords: true}
	case KindMailcow:
		// No supported mechanism lets one credential read all SOGo DAV data
		// (see docs/providers.md), so Mailcow is app-password only.
		return Capabilities{ListAccounts: true, AppPasswords: true}
	}
	return Capabilities{AppPasswords: true}
}

// PrincipalURL returns a DAV principal path hint for email ("" = use
// well-known discovery).
func PrincipalURL(kind, email string) string {
	if kind == KindMailcow {
		return "/SOGo/dav/" + url.PathEscape(email) + "/"
	}
	return ""
}

// SkipCollection reports whether a discovered collection is not user data
// and is not archived: mailcow's SOGo shows the domain's global address list
// (every mailbox as a vCard, no sync-collection) as Contacts/<domain>/ in
// every mailbox.
func SkipCollection(kind, email, href string) bool {
	d := domainOf(email)
	return kind == KindMailcow && d != "" && strings.HasSuffix(strings.ToLower(strings.TrimRight(href, "/")), "/contacts/"+d)
}

// ServiceLogin formats the DAV login that lets the service account
// serviceUser act as the account email.
func ServiceLogin(kind, email, serviceUser string) (string, error) {
	if kind == KindStalwart {
		// Stalwart master-user login; serviceUser needs the "impersonate" permission.
		return email + "%" + serviceUser, nil
	}
	return "", &Error{Kind: ErrNotSupported, Msg: kind + " has no service-account mode"}
}

// ErrKind categorizes provider errors (also used as i18n key suffix).
type ErrKind string

// Error categories.
const (
	ErrUnauthorized ErrKind = "unauthorized"  // key/credential rejected
	ErrForbidden    ErrKind = "forbidden"     // valid, but missing permission or IP not allowed
	ErrNotFound     ErrKind = "not_found"     // wrong URL / API not present
	ErrTLS          ErrKind = "tls"           // certificate problem
	ErrNetwork      ErrKind = "network"       // connect, DNS, timeout
	ErrUnexpected   ErrKind = "unexpected"    // response we cannot interpret
	ErrNotSupported ErrKind = "not_supported" // kind has no such feature
	ErrNoKey        ErrKind = "no_api_key"    // server has no API key configured
)

// Error is a categorized provider error. Msg never contains secrets or
// response bodies (only short, server-provided status texts).
type Error struct {
	Kind ErrKind
	Msg  string
}

func (e *Error) Error() string { return string(e.Kind) + ": " + e.Msg }

// KindOf returns the category of err (ErrUnexpected for foreign errors).
func KindOf(err error) ErrKind {
	var pe *Error
	if errors.As(err, &pe) {
		return pe.Kind
	}
	return ErrUnexpected
}

// Config configures a provider client.
type Config struct {
	Kind             string
	BaseURL          string // DAV base URL of the server
	APIURL           string // management API base; default: origin of BaseURL
	APIKey           string // secret; Stalwart also accepts "user:password" (basic auth)
	TLSSkipVerify    bool
	CAPEM            string
	UserAgent        string
	Timeout          time.Duration // per request, default 30s
	MaxResponseBytes int64         // default 32 MiB
	PageSize         int           // Stalwart page size, default min(500, server limit)
}

// Provider lists accounts of one server.
type Provider interface {
	Capabilities() Capabilities
	// ListAccounts returns all accounts (all pages).
	ListAccounts(ctx context.Context) ([]RemoteAccount, error)
	// Test checks reachability, key and listing permission; returns the account count.
	Test(ctx context.Context) (int, error)
	PrincipalURL(email string) string
	ServiceLogin(email, serviceUser string) (string, error)
}

// New builds the provider for cfg.Kind.
func New(cfg Config) (Provider, error) {
	if cfg.Kind == KindGeneric {
		return nil, &Error{Kind: ErrNotSupported, Msg: "generic servers have no account listing"}
	}
	if cfg.Kind != KindMailcow && cfg.Kind != KindStalwart {
		return nil, &Error{Kind: ErrNotSupported, Msg: "unknown server kind"}
	}
	if cfg.APIKey == "" {
		return nil, &Error{Kind: ErrNoKey, Msg: "no API key configured"}
	}
	c, err := newClient(cfg)
	if err != nil {
		return nil, err
	}
	if cfg.Kind == KindMailcow {
		return &mailcow{c}, nil
	}
	return &stalwart{client: c}, nil
}

// APIBase returns the management API base URL: the override, else the
// scheme and host of the DAV base URL.
func APIBase(baseURL, apiURL string) (*url.URL, error) {
	raw := apiURL
	if raw == "" {
		raw = baseURL
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return nil, &Error{Kind: ErrUnexpected, Msg: "API URL must be an absolute http(s) URL without credentials, query or fragment"}
	}
	if apiURL == "" {
		u.Path = ""
	}
	u.Path = strings.TrimRight(u.Path, "/")
	u.RawPath = ""
	return u, nil
}

type client struct {
	cfg  Config
	base *url.URL
	hc   *http.Client
}

func newClient(cfg Config) (*client, error) {
	base, err := APIBase(cfg.BaseURL, cfg.APIURL)
	if err != nil {
		return nil, err
	}
	if cfg.Timeout <= 0 {
		cfg.Timeout = 30 * time.Second
	}
	if cfg.MaxResponseBytes <= 0 {
		cfg.MaxResponseBytes = 32 << 20
	}
	if cfg.UserAgent == "" {
		cfg.UserAgent = "caldav-carddav-archiver"
	}
	tlsCfg := &tls.Config{MinVersion: tls.VersionTLS12}
	if cfg.TLSSkipVerify {
		tlsCfg.InsecureSkipVerify = true //nolint:gosec // explicit per-server opt-in
	}
	if cfg.CAPEM != "" {
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM([]byte(cfg.CAPEM)) {
			return nil, &Error{Kind: ErrTLS, Msg: "CA PEM contains no certificates"}
		}
		tlsCfg.RootCAs = pool
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tlsCfg
	return &client{cfg: cfg, base: base, hc: &http.Client{
		Transport: tr,
		Timeout:   cfg.Timeout,
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			// Keys travel in headers: never follow to another origin or downgrade.
			if len(via) >= 3 || req.URL.Scheme != base.Scheme || req.URL.Host != base.Host {
				return errRedirect
			}
			return nil
		},
	}}, nil
}

var errRedirect = errors.New("redirect to another origin refused")

func (c *client) url(path string) string { return c.base.String() + path }

// do sends one request and returns status and body (capped). Transport
// errors are categorized; the URL is reduced to its path.
func (c *client) do(ctx context.Context, method, path string, hdr http.Header, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.url(path), bytes.NewReader(body))
	if err != nil {
		return 0, nil, &Error{Kind: ErrUnexpected, Msg: "building request failed"}
	}
	for k, v := range hdr {
		req.Header[k] = v
	}
	req.Header.Set("User-Agent", c.cfg.UserAgent)
	req.Header.Set("Accept", "application/json")
	resp, err := c.hc.Do(req) //nolint:gosec // URL is the configured API origin
	if err != nil {
		return 0, nil, transportError(method, path, err)
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, c.cfg.MaxResponseBytes+1))
	if err != nil {
		return 0, nil, &Error{Kind: ErrNetwork, Msg: fmt.Sprintf("%s %s: reading response failed", method, path)}
	}
	if int64(len(data)) > c.cfg.MaxResponseBytes {
		return 0, nil, &Error{Kind: ErrUnexpected, Msg: fmt.Sprintf("%s %s: response exceeds %d bytes", method, path, c.cfg.MaxResponseBytes)}
	}
	return resp.StatusCode, data, nil
}

func transportError(method, path string, err error) error {
	var (
		cv  *tls.CertificateVerificationError
		ua  x509.UnknownAuthorityError
		he  x509.HostnameError
		ci  x509.CertificateInvalidError
		rhe tls.RecordHeaderError
	)
	switch {
	case errors.Is(err, errRedirect):
		return &Error{Kind: ErrUnexpected, Msg: fmt.Sprintf("%s %s: %v", method, path, errRedirect)}
	case errors.As(err, &cv), errors.As(err, &ua), errors.As(err, &he), errors.As(err, &ci), errors.As(err, &rhe):
		return &Error{Kind: ErrTLS, Msg: fmt.Sprintf("%s %s: TLS handshake failed: %v", method, path, tlsCause(err))}
	}
	msg := "connection failed"
	var ue *url.Error
	if errors.As(err, &ue) && ue.Timeout() {
		msg = "timeout"
	}
	return &Error{Kind: ErrNetwork, Msg: fmt.Sprintf("%s %s: %s", method, path, msg)}
}

// tlsCause drops the *url.Error wrapper (which holds the full URL).
func tlsCause(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		return ue.Err
	}
	return err
}

// statusError maps a non-2xx status to a category.
func statusError(method, path string, code int) error {
	k := ErrUnexpected
	switch code {
	case http.StatusUnauthorized:
		k = ErrUnauthorized
	case http.StatusForbidden:
		k = ErrForbidden
	case http.StatusNotFound, http.StatusMethodNotAllowed:
		k = ErrNotFound
	}
	return &Error{Kind: k, Msg: fmt.Sprintf("%s %s: HTTP %d", method, path, code)}
}

// short trims a server-provided message for display.
func short(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if r := []rune(s); len(r) > 200 {
		s = string(r[:200]) + "…"
	}
	return s
}

func domainOf(email string) string {
	_, d, _ := strings.Cut(email, "@")
	return strings.ToLower(d)
}

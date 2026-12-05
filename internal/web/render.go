// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"path"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// Page is the data passed to every template. Page-specific values live in Data.
type Page struct {
	Lang     string
	Title    string // i18n key
	User     *store.User
	CSRF     string
	Instance string
	Version  string
	Path     string
	Flash    string // translated
	FlashErr string // translated
	Error    string // i18n key of a form error
	Data     any

	s       *Server
	pending bool // session awaits the second factor
}

// T translates key; args are applied with fmt.Sprintf.
func (p *Page) T(key string, args ...any) string {
	msg, ok := p.s.catalog[p.Lang][key]
	if !ok {
		p.s.onMissing(p.Lang, key)
		msg = p.s.catalog.T(p.Lang, key)
	}
	if len(args) > 0 && strings.Contains(msg, "%") { // "one" forms may omit the count
		return fmt.Sprintf(msg, args...)
	}
	return msg
}

// TN translates the plural form of key for n; n is the first format argument.
func (p *Page) TN(key string, n any, args ...any) string {
	c, _ := strconv.Atoi(fmt.Sprint(n)) // templates hand over int or int64
	return p.T(i18n.Plural(key, c), append([]any{n}, args...)...)
}

// Admin reports whether the viewer is an admin.
func (p *Page) Admin() bool { return p.User != nil && p.User.IsAdmin() }

// FullNav hides the navigation until login, password change and admin 2FA
// enrollment are complete (cosmetic only: access is enforced by need()).
func (p *Page) FullNav() bool {
	return p.User != nil && !p.pending && !p.User.MustChangePassword && (p.User.TOTPEnabled || !p.User.IsAdmin())
}

// Active reports whether the current path is in the section prefix.
func (p *Page) Active(prefix string) bool {
	return p.Path == prefix || strings.HasPrefix(p.Path, prefix+"/")
}

// Dash is the placeholder for an empty cell, announced as "none".
func (p *Page) Dash() template.HTML {
	return template.HTML(`<span aria-label="` + template.HTMLEscapeString(p.T("none")) + `">—</span>`) //nolint:gosec // translated, escaped
}

// stamp renders t in the configured zone as <time>: locale-aware text plus
// zone abbreviation, machine-readable datetime and full RFC3339 title.
func (p *Page) stamp(t time.Time) template.HTML {
	rfc := t.In(p.s.opts.Location).Format(time.RFC3339)
	return template.HTML(fmt.Sprintf(`<time datetime="%s" title="%s">%s</time>`, rfc, rfc, p.TimeText(t))) //nolint:gosec // formatted times only
}

// TimeText is the plain-text form of Time, for places markup is not allowed
// (<option>).
func (p *Page) TimeText(t time.Time) string {
	t = t.In(p.s.opts.Location)
	if p.Lang == "de" {
		return t.Format("02.01.2006, 15:04 MST")
	}
	return t.Format("2006-01-02 15:04 MST")
}

// Time renders a time.Time or *time.Time ("—" when empty).
func (p *Page) Time(v any) template.HTML {
	switch t := v.(type) {
	case time.Time:
		if !t.IsZero() {
			return p.stamp(t)
		}
	case *time.Time:
		if t != nil && !t.IsZero() {
			return p.stamp(*t)
		}
	}
	return p.Dash()
}

// Date renders an iCalendar date: all-day values (midnight UTC) as a plain
// date, everything else as a timestamp.
func (p *Page) Date(t *time.Time) template.HTML {
	if t == nil || t.IsZero() {
		return p.Dash()
	}
	if u := t.UTC(); u.Hour() == 0 && u.Minute() == 0 {
		if p.Lang == "de" {
			return template.HTML(u.Format("02.01.2006")) //nolint:gosec // formatted time
		}
		return template.HTML(u.Format("2006-01-02")) //nolint:gosec // formatted time
	}
	return p.stamp(*t)
}

// St translates a sync status ("" = never synced).
func (p *Page) St(status string) string {
	if status == "" {
		status = "never"
	}
	return p.T("status." + status)
}

var funcs = template.FuncMap{
	"hex":        func(b []byte) string { return hex.EncodeToString(b) },
	"join":       strings.Join,
	"lower":      strings.ToLower,
	"list":       func(v ...string) []string { return v },
	"add":        func(a, b int) int { return a + b },
	"dur":        fmtDur,
	"hl":         highlight,
	"prettyjson": func(b []byte) string { return prettyJSON(b) },
	"hasStr":     func(list []string, s string) bool { return slices.Contains(list, s) },
	"has": func(list []int64, id int64) bool {
		for _, x := range list {
			if x == id {
				return true
			}
		}
		return false
	},
	"short": func(s string, n int) string {
		r := []rune(s)
		if len(r) <= n {
			return s
		}
		return string(r[:n]) + "…"
	},
}

// fmtDur prints 1h0m0s as 1h and 30m0s as 30m ("" for 0).
func fmtDur(d time.Duration) string {
	if d == 0 {
		return ""
	}
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = s[:len(s)-2]
	}
	if strings.HasSuffix(s, "h0m") {
		s = s[:len(s)-2]
	}
	return s
}

// loadTemplates parses layout.html + partials.html once and every other
// page on top of a clone, so each page can define its own "content".
func (s *Server) loadTemplates() error {
	staticFuncs := template.FuncMap{"static": s.staticURL}
	base, err := template.New("").Funcs(funcs).Funcs(staticFuncs).ParseFS(templateFS, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return err
	}
	names, err := fs.Glob(templateFS, "templates/*.html")
	if err != nil {
		return err
	}
	s.pages = map[string]*template.Template{}
	for _, n := range names {
		name := strings.TrimSuffix(path.Base(n), ".html")
		if name == "layout" || name == "partials" {
			continue
		}
		t, err := template.Must(base.Clone()).ParseFS(templateFS, n)
		if err != nil {
			return err
		}
		s.pages[name] = t
	}
	return nil
}

// hashStatic computes content hashes for cache-busting URLs.
func (s *Server) hashStatic(static fs.FS) error {
	s.staticHash = map[string]string{}
	return fs.WalkDir(static, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		b, err := fs.ReadFile(static, p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		s.staticHash[p] = hex.EncodeToString(sum[:6])
		return nil
	})
}

func (s *Server) staticURL(name string) string {
	return "/static/" + name + "?h=" + s.staticHash[name]
}

// staticHandler serves embedded assets with an ETag; requests carrying the
// current content hash are cacheable forever.
func (s *Server) staticHandler(static fs.FS) http.Handler {
	fsrv := http.StripPrefix("/static/", http.FileServerFS(static))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		name := strings.TrimPrefix(r.URL.Path, "/static/")
		h, ok := s.staticHash[name]
		if !ok {
			s.notFound(w, r)
			return
		}
		w.Header().Set("ETag", `"`+h+`"`)
		if r.URL.Query().Get("h") == h {
			w.Header().Set("Cache-Control", "public, max-age=31536000, immutable")
		} else {
			w.Header().Set("Cache-Control", "public, max-age=0, must-revalidate")
		}
		fsrv.ServeHTTP(w, r)
	})
}

// page builds the common page data for r.
func (s *Server) page(r *http.Request, title string, data any) *Page {
	p := &Page{Lang: s.lang(r), Title: title, Instance: s.opts.InstanceName, Version: s.opts.Version, Path: r.URL.Path, Data: data, s: s}
	if a := authFrom(r); a != nil {
		p.User = &a.User
		p.CSRF = a.Session.CSRF
		p.pending = a.Session.State == store.SessionPending2FA
	}
	q := r.URL.Query()
	if k := q.Get("ok"); strings.HasPrefix(k, "flash.") && s.hasKey(k) {
		p.Flash = p.T(k)
	}
	if k := q.Get("err"); strings.HasPrefix(k, "flash.") && s.hasKey(k) {
		p.FlashErr = p.T(k)
	}
	return p
}

func (s *Server) hasKey(k string) bool {
	_, ok := s.catalog[i18n.Default][k]
	return ok
}

// render executes the named page template into a buffer first, so a
// template error never produces a half-written page.
func (s *Server) render(w http.ResponseWriter, r *http.Request, status int, name string, p *Page) {
	s.renderTemplate(w, r, status, name, "layout", p)
}

// renderFragment executes a named sub-template (htmx partial response).
func (s *Server) renderFragment(w http.ResponseWriter, r *http.Request, page, tmpl string, p *Page) {
	s.renderTemplate(w, r, http.StatusOK, page, tmpl, p)
}

func (s *Server) renderTemplate(w http.ResponseWriter, r *http.Request, status int, page, tmpl string, p *Page) {
	t, ok := s.pages[page]
	if !ok {
		s.serverError(w, r, fmt.Errorf("unknown page %q", page))
		return
	}
	var buf bytes.Buffer
	if err := t.ExecuteTemplate(&buf, tmpl, p); err != nil {
		s.serverError(w, r, err)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Add("Vary", "Cookie, Accept-Language")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

// errorPage renders a localized error page without internal details.
func (s *Server) errorPage(w http.ResponseWriter, r *http.Request, status int) {
	s.errorPageKey(w, r, status, "")
}

// errorPageKey is errorPage with a specific message key (default by status).
func (s *Server) errorPageKey(w http.ResponseWriter, r *http.Request, status int, key string) {
	if key != "" {
		s.renderError(w, r, status, key)
		return
	}
	key = "error.500"
	switch status {
	case http.StatusForbidden:
		key = "error.403"
	case http.StatusNotFound:
		key = "error.404"
	case http.StatusTooManyRequests:
		key = "error.429"
	case http.StatusBadRequest:
		key = "error.400"
	}
	s.renderError(w, r, status, key)
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, key string) {
	p := s.page(r, key+".title", map[string]string{"Key": key})
	t, ok := s.pages["error"]
	var buf bytes.Buffer
	if !ok || t.ExecuteTemplate(&buf, "layout", p) != nil {
		http.Error(w, http.StatusText(status), status)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(buf.Bytes())
}

func (s *Server) notFound(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusNotFound)
}

func (s *Server) forbidden(w http.ResponseWriter, r *http.Request) {
	s.errorPage(w, r, http.StatusForbidden)
}

func (s *Server) serverError(w http.ResponseWriter, r *http.Request, err error) {
	s.opts.Logger.Error("request failed", "request_id", RequestID(r.Context()), "path", r.URL.Path, "err", err)
	s.errorPage(w, r, http.StatusInternalServerError)
}

// lang resolves the UI language: user preference > lang cookie > Accept-Language.
func (s *Server) lang(r *http.Request) string {
	if a := authFrom(r); a != nil && a.User.Language != "" {
		return a.User.Language
	}
	if c, err := r.Cookie(langCookie); err == nil && validLang(c.Value) {
		return c.Value
	}
	return i18n.Match(r.Header.Get("Accept-Language"))
}

func validLang(l string) bool {
	for _, x := range i18n.Languages {
		if l == x {
			return true
		}
	}
	return false
}

// redirect sends a 303, or HX-Redirect for htmx requests (a plain redirect
// would be followed by XHR and swapped into the target element).
func redirect(w http.ResponseWriter, r *http.Request, url string) {
	if r.Header.Get("HX-Request") != "" {
		w.Header().Set("HX-Redirect", url)
		w.WriteHeader(http.StatusOK)
		return
	}
	// Callers pass local paths only; user-supplied targets go through safeNext.
	http.Redirect(w, r, url, http.StatusSeeOther) //nolint:gosec // see above
}

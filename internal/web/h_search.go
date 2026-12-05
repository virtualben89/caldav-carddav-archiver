// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"errors"
	"html/template"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// collGroup is the collections of one account (an <optgroup>).
type collGroup struct {
	Email string
	Cols  []store.CollectionView
}

// scopeData feeds the account select and the "collection_options" partial
// (shared by search and export).
type scopeData struct {
	Accounts   []store.AccountView
	Groups     []collGroup
	Account    int64
	Collection int64
	ForExport  bool // account select offers "choose" instead of "all"
}

func groupCollections(cols []store.CollectionView) []collGroup {
	var out []collGroup
	for _, c := range cols {
		if len(out) == 0 || out[len(out)-1].Cols[0].AccountID != c.AccountID {
			out = append(out, collGroup{Email: c.AccountEmail})
		}
		out[len(out)-1].Cols = append(out[len(out)-1].Cols, c)
	}
	return out
}

// loadScope fills the selects with what v may see. All collections are
// listed (no-JS fallback); htmx narrows them to the chosen account.
func (s *Server) loadScope(r *http.Request, v store.Viewer, account, collection int64) (scopeData, error) {
	d := scopeData{Account: account, Collection: collection}
	var err error
	if d.Accounts, err = s.st.VisibleAccounts(r.Context(), v); err != nil {
		return d, err
	}
	cols, err := s.st.VisibleAllCollections(r.Context(), v, 0)
	d.Groups = groupCollections(cols)
	return d, err
}

func queryID(r *http.Request, name string) int64 {
	id, err := strconv.ParseInt(r.FormValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0
	}
	return id
}

// collectionOptions is the htmx endpoint behind the account select: the
// collections of one account (an unassigned account yields none).
func (s *Server) collectionOptions(w http.ResponseWriter, r *http.Request, a *Auth) {
	acc := queryID(r, "account")
	cols, err := s.st.VisibleAllCollections(r.Context(), store.ViewerOf(&a.User), acc)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.renderFragment(w, r, "search", "collection_options", s.page(r, "search.title", scopeData{Groups: groupCollections(cols)}))
}

type searchData struct {
	scopeData
	Q           string
	Kind        string
	From, To    string // yyyy-mm-dd as entered
	Deleted     bool
	AllVersions bool
	Searched    bool
	Res         store.SearchResult
	Page, Pages int
	PrevURL     string
	NextURL     string
}

// parseDay parses a yyyy-mm-dd date as midnight in loc.
func parseDay(v string, loc *time.Location) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	t, err := time.ParseInLocation(time.DateOnly, v, loc)
	if err != nil {
		return nil, err
	}
	return &t, nil
}

func (s *Server) search(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	q := r.URL.Query()
	d := searchData{Q: strings.TrimSpace(q.Get("q")), From: q.Get("from"), To: q.Get("to"),
		Deleted: q.Get("deleted") == "1", AllVersions: q.Get("scope") == "all"}
	var err error
	if d.scopeData, err = s.loadScope(r, v, queryID(r, "account"), queryID(r, "collection")); err != nil {
		s.serverError(w, r, err)
		return
	}
	switch k := q.Get("kind"); k {
	case "event", "todo", "contact":
		d.Kind = k
	}
	d.Page, _ = strconv.Atoi(q.Get("page"))
	d.Page = min(max(d.Page, 1), store.SearchMaxTotal/store.SearchPageSize)
	p := s.page(r, "search.title", &d)
	status := http.StatusOK

	from, errFrom := parseDay(d.From, s.opts.Location)
	to, errTo := parseDay(d.To, s.opts.Location)
	if to != nil {
		end := to.AddDate(0, 0, 1) // inclusive end date
		to = &end
	}
	d.Searched = d.Q != "" || d.Account > 0 || d.Collection > 0 || d.Kind != "" || from != nil || to != nil
	switch {
	case utf8.RuneCountInString(d.Q) > store.SearchMaxQuery:
		p.Error, d.Searched, status = "search.too_long", false, http.StatusUnprocessableEntity
	case errFrom != nil || errTo != nil:
		p.Error, d.Searched, status = "search.bad_date", false, http.StatusUnprocessableEntity
	case d.Searched:
		d.Res, err = s.st.Search(r.Context(), v, store.SearchQuery{Text: d.Q, AccountID: d.Account, CollectionID: d.Collection,
			Kind: d.Kind, From: from, To: to, IncludeDeleted: d.Deleted, AllVersions: d.AllVersions, Page: d.Page, Trgm: s.trgm})
		if errors.Is(err, store.ErrSearchTimeout) {
			p.Error, d.Searched, status = "search.timeout", false, http.StatusServiceUnavailable
		} else if err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	d.Pages = max(1, (d.Res.Total+store.SearchPageSize-1)/store.SearchPageSize)
	pageURL := func(n int) string {
		q.Set("page", strconv.Itoa(n))
		return "/search?" + q.Encode()
	}
	if d.Page > 1 {
		d.PrevURL = pageURL(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = pageURL(d.Page + 1)
	}
	s.render(w, r, status, "search", p)
}

// highlight HTML-escapes a snippet and only then turns the store's
// sentinels into <mark> (balanced), so ts_headline output is never trusted
// as markup.
func highlight(snippet string) template.HTML {
	esc := template.HTMLEscapeString(snippet)
	var b strings.Builder
	open := false
	for _, r := range esc {
		switch string(r) {
		case store.HLStart:
			if !open {
				b.WriteString("<mark>")
				open = true
			}
		case store.HLStop:
			if open {
				b.WriteString("</mark>")
				open = false
			}
		default:
			b.WriteRune(r)
		}
	}
	if open {
		b.WriteString("</mark>")
	}
	return template.HTML(b.String()) //nolint:gosec // escaped above; only <mark> added
}

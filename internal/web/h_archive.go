// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"github.com/virtualben89/caldav-carddav-archiver/internal/scheduler"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

// notFoundOr maps store.ErrNotFound (missing OR not visible to the viewer)
// to 404 and everything else to 500.
func (s *Server) notFoundOr(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	s.serverError(w, r, err)
}

type dashboardData struct {
	Accounts  []store.AccountView
	Runs      []store.RunView
	Scheduler *scheduler.Status // admins only; nil if the scheduler is off
	Health    *healthData       // admins only
}

func (s *Server) dashboard(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	accs, err := s.st.VisibleAccounts(r.Context(), v)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	runs, err := s.st.RecentRuns(r.Context(), v, 0, 15)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	d := dashboardData{Accounts: accs, Runs: runs}
	if a.User.IsAdmin() && s.opts.Scheduler != nil {
		st := s.opts.Scheduler.Status()
		d.Scheduler = &st
	}
	if a.User.IsAdmin() {
		if d.Health, err = s.health(r.Context(), accs); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	s.render(w, r, http.StatusOK, "dashboard", s.page(r, "nav.dashboard", d))
}

func (s *Server) archiveAccounts(w http.ResponseWriter, r *http.Request, a *Auth) {
	accs, err := s.st.VisibleAccounts(r.Context(), store.ViewerOf(&a.User))
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "archive_accounts", s.page(r, "nav.archive", accs))
}

type archiveAccountData struct {
	Account     store.AccountView
	Collections []store.CollectionView
}

func (s *Server) archiveAccount(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	acc, err := s.st.VisibleAccount(r.Context(), v, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	cols, err := s.st.VisibleCollections(r.Context(), v, acc.ID)
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "archive_account", s.page(r, "nav.archive", archiveAccountData{acc, cols}))
}

const itemsPerPage = 50

type archiveCollectionData struct {
	Collection store.CollectionView
	Items      []store.ItemRow
	Kind       string
	Deleted    bool
	Title      string
	Total      int
	Page       int
	Pages      int
	PrevURL    string
	NextURL    string
	Deletions  []store.CollectionDeletion
}

func (s *Server) archiveCollection(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	col, err := s.st.VisibleCollection(r.Context(), v, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	q := r.URL.Query()
	d := archiveCollectionData{Collection: col, Deleted: q.Get("deleted") == "1", Title: strings.TrimSpace(q.Get("q"))}
	if len(d.Title) > 200 {
		d.Title = d.Title[:200]
	}
	switch k := q.Get("kind"); k {
	case "event", "todo", "contact", "other":
		d.Kind = k
	}
	d.Page, _ = strconv.Atoi(q.Get("page"))
	d.Page = max(d.Page, 1)
	d.Items, d.Total, err = s.st.VisibleItems(r.Context(), v, col.ID, store.ItemFilter{
		Kind: d.Kind, IncludeDeleted: d.Deleted, Title: d.Title, Offset: (d.Page - 1) * itemsPerPage, Limit: itemsPerPage,
	})
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	if d.Deletions, err = s.st.VisibleCollectionDeletions(r.Context(), v, col.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	d.Pages = max(1, (d.Total+itemsPerPage-1)/itemsPerPage)
	pageURL := func(n int) string {
		q.Set("page", strconv.Itoa(n))
		return fmt.Sprintf("/archive/collections/%d?%s", col.ID, q.Encode())
	}
	if d.Page > 1 {
		d.PrevURL = pageURL(d.Page - 1)
	}
	if d.Page < d.Pages {
		d.NextURL = pageURL(d.Page + 1)
	}
	s.render(w, r, http.StatusOK, "archive_collection", s.page(r, "nav.archive", d))
}

type archiveItemData struct {
	Item     store.ItemView
	Versions []store.Version
	Shown    store.Version // selected version incl. raw
	DiffA    *store.Version
	DiffB    *store.Version
	Diff     []DiffLine
}

// itemVersion loads a version by query parameter and checks that it belongs
// to item (visibility is enforced by the store query itself).
func (s *Server) itemVersion(r *http.Request, v store.Viewer, itemID int64, param string) (*store.Version, error) {
	id, err := strconv.ParseInt(r.URL.Query().Get(param), 10, 64)
	if err != nil || id <= 0 {
		return nil, store.ErrNotFound
	}
	x, err := s.st.VisibleVersion(r.Context(), v, id)
	if err != nil {
		return nil, err
	}
	if x.ItemID != itemID {
		return nil, store.ErrNotFound
	}
	return &x, nil
}

func (s *Server) archiveItem(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	it, err := s.st.VisibleItem(r.Context(), v, pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	d := archiveItemData{Item: it}
	if d.Versions, err = s.st.VisibleVersions(r.Context(), v, it.ID); err != nil {
		s.serverError(w, r, err)
		return
	}
	q := r.URL.Query()
	if q.Has("v") {
		x, err := s.itemVersion(r, v, it.ID, "v")
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		d.Shown = *x
	} else if it.CurrentVersionID > 0 {
		if d.Shown, err = s.st.VisibleVersion(r.Context(), v, it.CurrentVersionID); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	if q.Has("a") || q.Has("b") {
		if d.DiffA, err = s.itemVersion(r, v, it.ID, "a"); err == nil {
			d.DiffB, err = s.itemVersion(r, v, it.ID, "b")
		}
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		d.Diff = lineDiff(d.DiffA.Raw, d.DiffB.Raw)
	}
	s.render(w, r, http.StatusOK, "archive_item", s.page(r, "nav.archive", d))
}

func (s *Server) downloadVersion(w http.ResponseWriter, r *http.Request, a *Auth) {
	x, err := s.st.VisibleVersion(r.Context(), store.ViewerOf(&a.User), pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	ctype, ext := "text/calendar; charset=utf-8", "ics"
	if x.ItemKind == "contact" || strings.HasPrefix(strings.ToUpper(strings.TrimSpace(x.Raw)), "BEGIN:VCARD") {
		ctype, ext = "text/vcard; charset=utf-8", "vcf"
	}
	// Built from integers only: safe in the header without escaping.
	name := fmt.Sprintf("%s-%d-v%d.%s", x.ItemKind, x.ItemID, x.No, ext)
	w.Header().Set("Content-Type", ctype)
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"; filename*=UTF-8''`+url.PathEscape(name))
	w.Header().Set("Cache-Control", "no-store")
	_, _ = w.Write([]byte(x.Raw))
}

// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/virtualben89/caldav-carddav-archiver/internal/export"
	"github.com/virtualben89/caldav-carddav-archiver/internal/metrics"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
)

type exportData struct {
	scopeData
	At             string // datetime-local value
	IncludeDeleted bool
	Zone           string
}

func (s *Server) exportForm(w http.ResponseWriter, r *http.Request, a *Auth) {
	d, err := s.loadScope(r, store.ViewerOf(&a.User), queryID(r, "account"), queryID(r, "collection"))
	d.ForExport = true
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "export", s.page(r, "export.title", exportData{scopeData: d, Zone: s.opts.Location.String()}))
}

// parseLocalTime parses an <input type="datetime-local"> value in loc.
func parseLocalTime(v string, loc *time.Location) (*time.Time, error) {
	if v == "" {
		return nil, nil
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05"} {
		if t, err := time.ParseInLocation(layout, v, loc); err == nil {
			return &t, nil
		}
	}
	return nil, errors.New("invalid time")
}

// exportZip streams an account or collection ZIP. POST + CSRF because every
// export is audited; the response is the download itself.
func (s *Server) exportZip(w http.ResponseWriter, r *http.Request, a *Auth) {
	v := store.ViewerOf(&a.User)
	accID, colID := queryID(r, "account"), queryID(r, "collection")
	d := exportData{At: r.PostFormValue("at"), IncludeDeleted: r.PostFormValue("include_deleted") == "1", Zone: s.opts.Location.String()}
	at, err := parseLocalTime(d.At, s.opts.Location)
	if err != nil || (accID == 0 && colID == 0) {
		if d.scopeData, err = s.loadScope(r, v, accID, colID); err != nil {
			s.serverError(w, r, err)
			return
		}
		d.ForExport = true
		p := s.page(r, "export.title", d)
		p.Error = "export.bad_input"
		s.render(w, r, http.StatusUnprocessableEntity, "export", p)
		return
	}
	// RBAC before anything is written: a collection decides the account.
	colPart := "all"
	if colID > 0 {
		col, err := s.st.VisibleCollection(r.Context(), v, colID)
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		accID, colPart = col.AccountID, col.DisplayName
		if strings.TrimSpace(colPart) == "" {
			colPart = "collection-" + itoa(col.ID)
		}
	}
	acc, err := s.st.VisibleAccount(r.Context(), v, accID)
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	select {
	case s.exportSem <- struct{}{}:
		defer func() { <-s.exportSem }()
	default:
		s.errorPageKey(w, r, http.StatusTooManyRequests, "error.export_busy")
		return
	}

	stamp := time.Now()
	if at != nil {
		stamp = *at
	}
	name := "cca-" + export.SafeName(acc.Email) + "-" + export.SafeName(colPart) + "-" + stamp.In(s.opts.Location).Format("20060102-1504") + ".zip"
	name = strings.ReplaceAll(name, " ", "_")
	w.Header().Set("Content-Type", "application/zip")
	w.Header().Set("Content-Disposition", contentDisposition(name))
	w.Header().Set("Cache-Control", "no-store")
	// Large exports outlive the server's 60 s write timeout.
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(time.Hour))

	metrics.Exports.Inc()
	res, err := export.Write(r.Context(), s.st, v, w, export.Options{AccountID: acc.ID, CollectionID: colID, At: at,
		IncludeDeleted: d.IncludeDeleted, Instance: s.opts.InstanceName, AppVersion: s.opts.Version})
	details := map[string]any{"account_id": acc.ID, "collection_id": colID, "include_deleted": d.IncludeDeleted,
		"items": res.Items, "complete": err == nil}
	if at != nil {
		details["at"] = at.UTC().Format(time.RFC3339)
	}
	target, targetID := "account", itoa(acc.ID)
	if colID > 0 {
		target, targetID = "collection", itoa(colID)
	}
	if aerr := store.Audit(context.WithoutCancel(r.Context()), s.st.Pool, a.User.Actor(), "export", target, targetID, details); aerr != nil {
		s.opts.Logger.Error("audit failed", "request_id", RequestID(r.Context()), "err", aerr)
	}
	if err != nil {
		// Headers are gone; the client gets a truncated (invalid) ZIP.
		s.opts.Logger.Error("export failed", "request_id", RequestID(r.Context()), "account_id", acc.ID, "err", err)
	}
}

// contentDisposition builds an attachment header with an ASCII fallback
// and the RFC 6266 / 5987 filename* for non-ASCII names.
func contentDisposition(name string) string {
	ascii := []byte{}
	var ext strings.Builder
	for _, r := range name {
		if r < 0x80 && r > 0x20 && r != '"' && r != '\\' {
			ascii = append(ascii, byte(r))
		} else {
			ascii = append(ascii, '_')
		}
	}
	for _, c := range []byte(name) {
		if c < 0x80 && (c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("!#$&+-.^_`|~", c) >= 0) {
			ext.WriteByte(c)
		} else {
			fmt.Fprintf(&ext, "%%%02X", c)
		}
	}
	return `attachment; filename="` + string(ascii) + `"; filename*=UTF-8''` + ext.String()
}

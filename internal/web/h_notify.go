// SPDX-License-Identifier: AGPL-3.0-only

package web

import (
	"errors"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/virtualben89/caldav-carddav-archiver/internal/i18n"
	"github.com/virtualben89/caldav-carddav-archiver/internal/notify"
	"github.com/virtualben89/caldav-carddav-archiver/internal/store"
	"github.com/virtualben89/caldav-carddav-archiver/internal/syncer"
)

var channelKinds = []string{"smtp", "gotify", "ntfy", "webhook"}

type notifyListData struct {
	Channels  []store.Channel
	Language  string
	Threshold int
}

func (s *Server) adminNotifications(w http.ResponseWriter, r *http.Request, _ *Auth) {
	ctx := r.Context()
	d := notifyListData{}
	var err error
	if d.Channels, err = s.st.ListChannels(ctx); err == nil {
		if d.Language, err = s.st.StringSetting(ctx, store.SettingNotifyLanguage, i18n.Default); err == nil {
			d.Threshold, err = s.st.IntSetting(ctx, store.SettingFailureThreshold, syncer.DefaultFailureThreshold)
		}
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_notifications", s.page(r, "notify.title", d))
}

func (s *Server) adminNotificationSettings(w http.ResponseWriter, r *http.Request, a *Auth) {
	lang := r.PostFormValue("language")
	n, err := strconv.Atoi(r.PostFormValue("threshold"))
	if !validLang(lang) || err != nil || n < 1 || n > 100 {
		s.errorPage(w, r, http.StatusBadRequest)
		return
	}
	if err := s.st.SetSettings(r.Context(), a.User.Actor(), map[string]any{
		store.SettingNotifyLanguage: lang, store.SettingFailureThreshold: n}); err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/notifications?ok=flash.saved")
}

type channelFormData struct {
	Channel    store.Channel
	HasSecrets bool
	Kinds      []string
	EventKinds []string
	Severities []string
	To         string // recipients, one per line
	Tags       string
	Log        []store.Delivery
}

func (s *Server) channelData(c store.Channel) channelFormData {
	return channelFormData{Channel: c, HasSecrets: c.HasSecrets(), Kinds: channelKinds, EventKinds: store.EventKinds,
		Severities: store.Severities, To: strings.Join(c.Config.To, "\n"), Tags: strings.Join(c.Config.Tags, ", ")}
}

func (s *Server) adminChannelNew(w http.ResponseWriter, r *http.Request, _ *Auth) {
	kind := r.URL.Query().Get("kind")
	if !slices.Contains(channelKinds, kind) {
		kind = "gotify"
	}
	c := store.Channel{Kind: kind, Enabled: true, MinSeverity: "warning", Events: slices.Clone(store.EventKinds),
		Config: store.ChannelConfig{Port: 587, TLS: "starttls", Auth: "none"}}
	s.render(w, r, http.StatusOK, "admin_channel", s.page(r, "notify.title", s.channelData(c)))
}

func (s *Server) adminChannel(w http.ResponseWriter, r *http.Request, _ *Auth) {
	c, err := s.st.GetChannel(r.Context(), pathID(r))
	if err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	d := s.channelData(c)
	if d.Log, err = s.st.Deliveries(r.Context(), c.ID, 50); err != nil {
		s.serverError(w, r, err)
		return
	}
	s.render(w, r, http.StatusOK, "admin_channel", s.page(r, "notify.title", d))
}

var (
	topicRE  = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)
	tagRE    = regexp.MustCompile(`^[A-Za-z0-9_+-]{1,32}$`)
	headerRE = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

// splitList splits on newlines and commas, trimming empty entries.
func splitList(v string) []string {
	var out []string
	for _, f := range strings.FieldsFunc(v, func(r rune) bool { return r == '\n' || r == '\r' || r == ',' }) {
		if f = strings.TrimSpace(f); f != "" {
			out = append(out, f)
		}
	}
	return out
}

// parseChannel reads the channel form. Secret fields are write-only: an
// empty field keeps the stored value (old), "clear_secrets" removes all.
func parseChannel(r *http.Request, old store.ChannelSecrets) (store.Channel, store.ChannelSecrets, string) {
	f := r.PostFormValue
	c := store.Channel{ID: pathID(r), Name: strings.TrimSpace(f("name")), Kind: f("kind"), Enabled: f("enabled") == "1",
		MinSeverity: f("min_severity")}
	for _, e := range r.PostForm["event"] {
		if slices.Contains(store.EventKinds, e) && !slices.Contains(c.Events, e) {
			c.Events = append(c.Events, e)
		}
	}
	sec := old
	if f("clear_secrets") == "1" {
		sec = store.ChannelSecrets{}
	}
	set := func(dst *string, name string) {
		if v := f(name); v != "" {
			*dst = v
		}
	}
	if c.Kind == "ntfy" {
		set(&sec.Password, "basic_password")
	} else {
		set(&sec.Password, "password")
	}
	set(&sec.Token, "token")
	set(&sec.HeaderValue, "header_value")
	set(&sec.HMACSecret, "hmac_secret")
	if len(sec.Password) > 4096 || len(sec.Token) > 4096 || len(sec.HeaderValue) > 4096 || len(sec.HMACSecret) > 4096 {
		return c, sec, "form.too_long"
	}
	cfg := &c.Config
	prio, _ := strconv.Atoi(f("priority"))
	cfg.Priority = prio
	switch {
	case c.Name == "" || len(c.Name) > 100:
		return c, sec, "notify.bad_name"
	case !slices.Contains(channelKinds, c.Kind):
		return c, sec, "notify.bad_kind"
	case !slices.Contains(store.Severities, c.MinSeverity):
		return c, sec, "notify.bad_severity"
	}
	switch c.Kind {
	case "smtp":
		cfg.Host, cfg.TLS = strings.TrimSpace(f("host")), f("tls")
		cfg.Port, _ = strconv.Atoi(f("port"))
		cfg.Username, cfg.From = strings.TrimSpace(f("username")), strings.TrimSpace(f("from"))
		cfg.To, cfg.CAPEM = splitList(f("to")), strings.TrimSpace(f("ca_pem"))
		cfg.Priority = 0
		switch {
		case notify.CheckSMTP(*cfg) != nil || len(cfg.Username) > 254 || len(cfg.CAPEM) > 64<<10:
			return c, sec, "notify.bad_smtp"
		case cfg.Username != "" && sec.Password == "":
			return c, sec, "notify.need_secret"
		}
		sec = store.ChannelSecrets{Password: sec.Password}
	case "gotify":
		cfg.URL = strings.TrimSpace(f("url"))
		switch {
		case notify.CheckURL(cfg.URL) != nil || len(cfg.URL) > 2000:
			return c, sec, "notify.bad_url"
		case prio < 0 || prio > 10:
			return c, sec, "notify.bad_priority"
		case sec.Token == "":
			return c, sec, "notify.need_secret"
		}
		sec = store.ChannelSecrets{Token: sec.Token}
	case "ntfy":
		cfg.URL, cfg.Topic, cfg.Auth = strings.TrimSpace(f("url")), strings.TrimSpace(f("topic")), f("auth")
		cfg.BasicUser, cfg.Tags = strings.TrimSpace(f("basic_user")), splitList(f("tags"))
		switch {
		case notify.CheckURL(cfg.URL) != nil || len(cfg.URL) > 2000:
			return c, sec, "notify.bad_url"
		case !topicRE.MatchString(cfg.Topic):
			return c, sec, "notify.bad_topic"
		case prio < 0 || prio > 5:
			return c, sec, "notify.bad_priority"
		case len(cfg.Tags) > 10 || slices.ContainsFunc(cfg.Tags, func(t string) bool { return !tagRE.MatchString(t) }):
			return c, sec, "notify.bad_tags"
		}
		switch cfg.Auth {
		case "none":
			sec = store.ChannelSecrets{}
		case "token":
			sec = store.ChannelSecrets{Token: sec.Token}
		case "basic":
			if cfg.BasicUser == "" || len(cfg.BasicUser) > 254 || strings.Contains(cfg.BasicUser, ":") {
				return c, sec, "notify.bad_auth"
			}
			sec = store.ChannelSecrets{Password: sec.Password}
		default:
			return c, sec, "notify.bad_auth"
		}
		if cfg.Auth != "none" && sec.Empty() {
			return c, sec, "notify.need_secret"
		}
	case "webhook":
		cfg.URL, cfg.Auth, cfg.Sign = strings.TrimSpace(f("url")), f("auth"), f("sign") == "1"
		cfg.HeaderName = strings.TrimSpace(f("header_name"))
		if notify.CheckURL(cfg.URL) != nil || len(cfg.URL) > 2000 {
			return c, sec, "notify.bad_url"
		}
		keep := store.ChannelSecrets{HMACSecret: sec.HMACSecret}
		switch cfg.Auth {
		case "none":
			cfg.HeaderName = ""
		case "bearer":
			cfg.HeaderName, keep.Token = "", sec.Token
			if keep.Token == "" {
				return c, sec, "notify.need_secret"
			}
		case "header":
			lower := strings.ToLower(cfg.HeaderName)
			if !headerRE.MatchString(cfg.HeaderName) || lower == "host" || lower == "content-type" || lower == "content-length" ||
				strings.HasPrefix(lower, "x-archiver-") {
				return c, sec, "notify.bad_header"
			}
			if keep.HeaderValue = sec.HeaderValue; keep.HeaderValue == "" || strings.ContainsAny(keep.HeaderValue, "\r\n") {
				return c, sec, "notify.need_secret"
			}
		default:
			return c, sec, "notify.bad_auth"
		}
		if !cfg.Sign {
			keep.HMACSecret = ""
		} else if keep.HMACSecret == "" {
			return c, sec, "notify.need_secret"
		}
		sec = keep
	}
	return c, sec, ""
}

func (s *Server) adminChannelSave(w http.ResponseWriter, r *http.Request, a *Auth) {
	ctx := r.Context()
	var old store.ChannelSecrets
	isNew := r.PathValue("id") == ""
	if !isNew {
		ch, err := s.st.GetChannel(ctx, pathID(r))
		if err != nil {
			s.notFoundOr(w, r, err)
			return
		}
		if old, err = ch.Secrets(s.opts.Box); err != nil {
			s.serverError(w, r, err)
			return
		}
	}
	c, sec, key := parseChannel(r, old)
	var err error
	if key == "" {
		if isNew {
			c.ID, err = s.st.CreateChannel(ctx, a.User.Actor(), s.opts.Box, c, sec)
		} else {
			err = s.st.UpdateChannel(ctx, a.User.Actor(), s.opts.Box, c, sec)
		}
		if key = errKey(err); key == "" && err != nil {
			s.notFoundOr(w, r, err)
			return
		}
	}
	if key != "" { // secrets are never echoed back
		d := s.channelData(c)
		d.HasSecrets = !old.Empty()
		p := s.page(r, "notify.title", d)
		p.Error = key
		s.render(w, r, http.StatusUnprocessableEntity, "admin_channel", p)
		return
	}
	redirect(w, r, "/admin/notifications/"+itoa(c.ID)+"?ok=flash.saved")
}

func (s *Server) adminChannelDelete(w http.ResponseWriter, r *http.Request, a *Auth) {
	if err := s.st.DeleteChannel(r.Context(), a.User.Actor(), pathID(r)); err != nil {
		s.notFoundOr(w, r, err)
		return
	}
	redirect(w, r, "/admin/notifications?ok=flash.deleted")
}

func (s *Server) adminChannelTest(w http.ResponseWriter, r *http.Request, a *Auth) {
	id := pathID(r)
	err := s.st.QueueTest(r.Context(), a.User.Actor(), id)
	if errors.Is(err, store.ErrNotFound) {
		s.notFound(w, r)
		return
	}
	if err != nil {
		s.serverError(w, r, err)
		return
	}
	redirect(w, r, "/admin/notifications/"+itoa(id)+"?ok=flash.test_queued")
}

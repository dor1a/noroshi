// Package web serves the public status pages and the admin pages on two
// separate listeners.
package web

import (
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"net/http"
	"net/url"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/dor1a/noroshi/internal/auth"
	"github.com/dor1a/noroshi/internal/config"
	"github.com/dor1a/noroshi/internal/i18n"
	"github.com/dor1a/noroshi/internal/judge"
	"github.com/dor1a/noroshi/internal/metrics"
	"github.com/dor1a/noroshi/internal/notify"
	"github.com/dor1a/noroshi/internal/store"
	"github.com/dor1a/noroshi/internal/uptime"
)

//go:embed templates/*.html
var templateFS embed.FS

//go:embed static
var staticFS embed.FS

// Window is the number of days shown in the uptime bars.
const Window = 90

// Leader tells the admin view whether this instance runs the checks.
type Leader interface{ IsLeader() bool }

// Server holds what the handlers need.
type Server struct {
	store    *store.Store
	auth     *auth.Auth
	metrics  *metrics.Metrics
	leader   Leader
	env      config.Env
	log      *slog.Logger
	tpl      *template.Template
	cacheTTL time.Duration

	mu    sync.Mutex
	cache map[string]cachedPage

	targets    map[string]notify.Target
	pageNotify map[string][]string
	sender     *notify.Sender
	bg         sync.WaitGroup

	pages map[string]PageMeta
	admin AdminMeta

	apiTokens []apiToken

	hideCredit bool
}

// SetFooter turns the "Powered by noroshi" line on every page on or off.
func (s *Server) SetFooter(poweredBy bool) { s.hideCredit = !poweredBy }

// AdminMeta is what the config file says about the admin pages.
type AdminMeta struct {
	Title i18n.Text
	Logo  *Logo
	// Wordmark is drawn in the masthead instead of the logo and the title,
	// and WordmarkDark instead of it in the dark mode. Logo stays the favicon.
	Wordmark     *Logo
	WordmarkDark *Logo
	// Gravatar shows each admin's Gravatar image. The browser then asks
	// gravatar.com for a hash of the admin's email address.
	Gravatar bool
}

// SetAdmin records the admin title, logo, wordmarks, and avatar setting.
func (s *Server) SetAdmin(m AdminMeta) { s.admin = m }

func (s *Server) brandTitle(locale string) string {
	if t := s.admin.Title.Get(locale); t != "" {
		return t
	}
	return "noroshi"
}

func (s *Server) brandLogoURL() string {
	if l := s.admin.Logo; l != nil {
		return "/admin/logo?v=" + l.Version
	}
	return asset("favicon.svg")
}

// brandWordmarkURLs are the admin wordmark and its dark version, empty when
// the config sets none or the image failed to load.
func (s *Server) brandWordmarkURLs() (light, dark string) {
	if l := s.admin.Wordmark; l != nil {
		light = "/admin/wordmark?v=" + l.Version
	}
	if l := s.admin.WordmarkDark; l != nil {
		dark = "/admin/wordmark-dark?v=" + l.Version
	}
	return light, dark
}

// gravatarURL is the Gravatar image for an email address. d=blank returns a
// transparent image when the address has none, so the initial underneath
// shows through.
func gravatarURL(email string) string {
	sum := sha256.Sum256([]byte(strings.ToLower(strings.TrimSpace(email))))
	return gravatarOrigin + "/avatar/" + hex.EncodeToString(sum[:]) + "?s=64&d=blank"
}

const gravatarOrigin = "https://gravatar.com"

// PageMeta is what the config file says about a page beyond its content.
type PageMeta struct {
	Private bool
	Logo    *Logo
	// Wordmark is drawn in the title's place, and WordmarkDark instead of it
	// in the dark mode. HideTitle drops the title text beside it.
	Wordmark     *Logo
	WordmarkDark *Logo
	HideTitle    bool
	// Description and OGImage are what link previews show under the title
	// and beside it.
	Description i18n.Text
	OGImage     string
}

// Logo is a page logo loaded at startup.
type Logo struct {
	Data        []byte
	ContentType string
	Version     string
}

// DefaultLogo is the bundled noroshi mark, used when a page's logo file
// cannot be read.
func DefaultLogo() *Logo {
	b, err := staticFS.ReadFile("static/favicon.svg")
	if err != nil {
		panic(err)
	}
	sum := sha256.Sum256(b)
	return &Logo{Data: b, ContentType: "image/svg+xml", Version: hex.EncodeToString(sum[:])[:10]}
}

// SetPages records page visibility and logos from the config file.
func (s *Server) SetPages(meta map[string]PageMeta) { s.pages = meta }

func (s *Server) private(key string) bool { return s.pages[key].Private }

func (s *Server) logoURL(key string) string {
	if l := s.pages[key].Logo; l != nil {
		return "/p/" + key + "/logo?v=" + l.Version
	}
	return ""
}

// brand is how a page names itself in the masthead: an optional wordmark
// (with a dark-mode version) and whether the title text shows.
type brand struct {
	Wordmark, WordmarkDark string
	ShowTitle              bool
}

func (s *Server) brand(key string) brand {
	meta := s.pages[key]
	b := brand{ShowTitle: !meta.HideTitle}
	if l := meta.Wordmark; l != nil {
		b.Wordmark = "/p/" + key + "/wordmark?v=" + l.Version
	}
	if l := meta.WordmarkDark; l != nil {
		b.WordmarkDark = "/p/" + key + "/wordmark-dark?v=" + l.Version
	}
	return b
}

type viewKey struct{}

// adminView marks a request as coming through the admin listener, where
// private pages are visible.
func adminView(h http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), viewKey{}, true)))
	})
}

func isAdminView(r *http.Request) bool {
	v, _ := r.Context().Value(viewKey{}).(bool)
	return v
}

// visible drops private pages unless the request came through the admin listener.
func (s *Server) visible(r *http.Request, pages []store.PageRow) []store.PageRow {
	if isAdminView(r) {
		return pages
	}
	out := pages[:0:0]
	for _, p := range pages {
		if !s.private(p.Key) {
			out = append(out, p)
		}
	}
	return out
}

type cachedPage struct {
	data *pageData
	at   time.Time
}

// New parses templates and wires the auth error page.
func New(st *store.Store, a *auth.Auth, m *metrics.Metrics, leader Leader, env config.Env, log *slog.Logger) (*Server, error) {
	s := &Server{
		store: st, auth: a, metrics: m, leader: leader, env: env, log: log,
		cacheTTL: 30 * time.Second,
		cache:    map[string]cachedPage{},
		sender:   notify.NewSender(),
	}
	tpl, err := template.New("").Funcs(funcs).Funcs(template.FuncMap{
		"poweredBy":   func() bool { return !s.hideCredit },
		"defaultMode": func() string { return s.env.Mode },
	}).ParseFS(templateFS, "templates/*.html")
	if err != nil {
		return nil, err
	}
	s.tpl = tpl
	a.OnErr = func(w http.ResponseWriter, r *http.Request, status int, key string) {
		s.renderError(w, r, status, i18n.T(s.locale(w, r), key))
	}
	return s, nil
}

// SetNotifiers configures the announcement channels and which pages use them.
func (s *Server) SetNotifiers(targets []notify.Target, pageNotify map[string][]string) {
	s.targets = map[string]notify.Target{}
	for _, t := range targets {
		s.targets[t.Key] = t
	}
	s.pageNotify = pageNotify
}

// Drain waits for announcements still being sent, until ctx ends.
func (s *Server) Drain(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		s.bg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

// invalidate drops cached pages after an admin change.
func (s *Server) invalidate() {
	s.mu.Lock()
	s.cache = map[string]cachedPage{}
	s.mu.Unlock()
}

var funcs = template.FuncMap{
	"t":        i18n.T,
	"tf":       tf,
	"pct":      pct,
	"fmtTime":  fmtTime,
	"dayClass": dayClass,
	"incidentTable": func(locale string, rows []incidentRow) any {
		return struct {
			Locale string
			Rows   []incidentRow
		}{locale, rows}
	},
	"glyph":      glyph,
	"statusIcon": statusIcon,
	"favicon":    favicon,
	"og":         og,
	"initial":    initial,
	"breakable":  breakable,
	"asset":      asset,
	"fmtRange":   fmtRange,
	"stateIcon":  stateIcon,
	"tipHead":    tipHead,
	"tipDate":    tipDate,
}

// pct prints a percentage with two decimals and never rounds a real outage
// up to 100.
func pct(p float64) string {
	s := strconv.FormatFloat(p, 'f', 2, 64)
	if p < 100 && strings.HasPrefix(s, "100") {
		return "99.99"
	}
	return s
}

// tipHead and tipDate fill the top of one uptime tick's tooltip: "99.95%
// uptime" in the tick's colour and "Mon, Oct 13". dayViews fills the rest.
func tipHead(locale string, d uptime.Day) string {
	switch {
	case d.HasData():
		return fmt.Sprintf(i18n.T(locale, "uptime.percent"), pct(d.Percent()))
	case d.Worst == judge.Maintenance:
		return i18n.T(locale, "status.under_maintenance")
	}
	return i18n.T(locale, "uptime.nodata")
}

func tipDate(locale string, d uptime.Day) string {
	if locale == "ko" {
		return fmt.Sprintf("%d월 %d일 (%s)", d.Date.Month(), d.Date.Day(), []string{"일", "월", "화", "수", "목", "금", "토"}[d.Date.Weekday()])
	}
	return d.Date.Format("Mon, Jan 2")
}

// fmtDuration prints a duration to the nearest minute, "1h 23m" or "1시간
// 23분", so it matches the stretches printed next to it. Anything longer than
// zero shows at least a minute.
func fmtDuration(locale string, d time.Duration) string {
	mins := int((d + time.Minute/2) / time.Minute)
	if mins == 0 && d > 0 {
		mins = 1
	}
	h, m := mins/60, mins%60
	if locale == "ko" {
		switch {
		case h == 0:
			return fmt.Sprintf("%d분", m)
		case m == 0:
			return fmt.Sprintf("%d시간", h)
		}
		return fmt.Sprintf("%d시간 %d분", h, m)
	}
	switch {
	case h == 0:
		return fmt.Sprintf("%dm", m)
	case m == 0:
		return fmt.Sprintf("%dh", h)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

// assetVersion changes whenever an embedded static file changes, so browsers
// do not keep an old stylesheet after an upgrade.
var assetVersion = func() string {
	h := sha256.New()
	fs.WalkDir(staticFS, "static", func(path string, d fs.DirEntry, err error) error { //nolint:errcheck
		if err == nil && !d.IsDir() {
			b, _ := staticFS.ReadFile(path)
			h.Write(b)
		}
		return nil
	})
	return hex.EncodeToString(h.Sum(nil))[:10]
}()

func asset(name string) string { return "/static/" + name + "?v=" + assetVersion }

// favicon uses the view's Favicon field when it has one, and the bundled
// icon otherwise, so every template can share one head.
func favicon(v any) string {
	rv := reflect.Indirect(reflect.ValueOf(v))
	if rv.Kind() == reflect.Struct {
		if f := rv.FieldByName("Favicon"); f.IsValid() && f.Kind() == reflect.String && f.String() != "" {
			return f.String()
		}
	}
	return asset("favicon.svg")
}

// docTitle joins the parts of a browser tab title, the name first and then
// what the tab shows: "Example - Incidents".
func docTitle(parts ...string) string {
	var keep []string
	for _, p := range parts {
		if p != "" {
			keep = append(keep, p)
		}
	}
	return strings.Join(keep, " - ")
}

// breakable lets a long check target wrap at its separators instead of in
// the middle of a word: after a path slash or "=", before ".", "?", or "&".
func breakable(s string) template.HTML {
	var b strings.Builder
	for i, r := range s {
		esc := template.HTMLEscapeString(string(r))
		switch {
		case r == '.' || r == '?' || r == '&':
			b.WriteString("<wbr>" + esc)
		case r == '=' || (r == '/' && !strings.HasPrefix(s[i+1:], "/")):
			b.WriteString(esc + "<wbr>")
		default:
			b.WriteString(esc)
		}
	}
	return template.HTML(b.String())
}

// initial is the first letter of a user name, for the account badge.
func initial(name string) string {
	for _, r := range name {
		return strings.ToUpper(string(r))
	}
	return "?"
}

func glyph(s judge.Status) string { return s.Glyph() }

// statusIcon is the filled badge for the overall verdict: a circle in the
// status colour with the symbol cut out in the page colour.
func statusIcon(s judge.Status) template.HTML {
	const open = `<svg viewBox="0 0 20 20" focusable="false">`
	disc := `<circle cx="10" cy="10" r="10" fill="currentColor"/>`
	mark := `stroke="var(--paper)" stroke-width="2.2" stroke-linecap="round" stroke-linejoin="round" fill="none"`
	var symbol string
	switch s {
	case judge.Operational:
		symbol = `<path d="M5.6 10.4l3 3 5.8-6.4" ` + mark + `/>`
	case judge.Degraded, judge.Partial:
		symbol = `<path d="M10 5.4v5.4" ` + mark + `/><circle cx="10" cy="14.3" r="1.3" fill="var(--paper)"/>`
	case judge.Major:
		symbol = `<path d="M6.8 6.8l6.4 6.4M13.2 6.8l-6.4 6.4" ` + mark + `/>`
	case judge.Maintenance:
		symbol = `<path d="M6 10h8" ` + mark + `/>`
	default:
		disc = `<circle cx="10" cy="10" r="8.9" fill="none" stroke="currentColor" stroke-width="2.2"/>`
	}
	return template.HTML(open + disc + symbol + `</svg>`)
}

// stateIcon draws an admin check state with the status page's badges.
func stateIcon(state string) template.HTML {
	switch state {
	case "up":
		return statusIcon(judge.Operational)
	case "down":
		return statusIcon(judge.Major)
	case "slow":
		return statusIcon(judge.Degraded)
	default:
		return statusIcon(judge.NoData)
	}
}

// fmtRange prints the uptime window, e.g. "Jul 16 – Oct 13" or "7월 16일 – 10월 13일".
func fmtRange(locale string, from, to time.Time) string {
	if locale == "ko" {
		return fmt.Sprintf("%d월 %d일 – %d월 %d일", from.Month(), from.Day(), to.Month(), to.Day())
	}
	return from.Format("Jan 2") + " – " + to.Format("Jan 2")
}

func dayClass(d uptime.Day) string {
	if !d.HasData() {
		if d.Worst == judge.Maintenance {
			return "d-maint"
		}
		return "d-none"
	}
	var c string
	switch p := d.Percent(); {
	case p >= 99.9:
		c = "d-ok"
	case p >= 99:
		c = "d-minor"
	case p >= 95:
		c = "d-warn"
	default:
		c = "d-bad"
	}
	// Maintenance is left out of the percentage, so a day that had some
	// gets a band to keep it visible.
	if d.Maint > 0 {
		c += " has-maint"
	}
	return c
}

// Themes are the colour sets in style.css.
var themes = map[string]bool{"tokyonight": true, "ink": true, "dancheong": true, "klein": true}

// theme picks the colour set: ?theme= (remembered in a cookie), then the
// cookie, then NOROSHI_THEME.
func (s *Server) theme(w http.ResponseWriter, r *http.Request) string {
	if v := r.URL.Query().Get("theme"); themes[v] {
		http.SetCookie(w, &http.Cookie{Name: "noroshi_theme", Value: v, Path: "/", MaxAge: 365 * 24 * 3600, SameSite: http.SameSiteLaxMode})
		return v
	}
	if c, err := r.Cookie("noroshi_theme"); err == nil && themes[c.Value] {
		return c.Value
	}
	if themes[s.env.Theme] {
		return s.env.Theme
	}
	return "tokyonight"
}

// locale picks the UI language: ?lang=, then the cookie, then
// Accept-Language, then the configured default. ?lang= is remembered.
func (s *Server) locale(w http.ResponseWriter, r *http.Request) string {
	if l := i18n.Normalize(r.URL.Query().Get("lang")); l != "" {
		http.SetCookie(w, &http.Cookie{Name: "noroshi_lang", Value: l, Path: "/", MaxAge: 365 * 24 * 3600, SameSite: http.SameSiteLaxMode})
		return l
	}
	if c, err := r.Cookie("noroshi_lang"); err == nil {
		if l := i18n.Normalize(c.Value); l != "" {
			return l
		}
	}
	if l := i18n.FromAcceptLanguage(r.Header.Get("Accept-Language")); l != "" {
		return l
	}
	return s.env.DefaultLocale
}

func (s *Server) render(w http.ResponseWriter, status int, name string, data any) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	if err := s.tpl.ExecuteTemplate(w, name, data); err != nil {
		s.log.Error("render failed", "template", name, "err", err)
	}
}

type errorView struct {
	Locale, Theme, DocTitle, Message string
}

func fmtTime(t time.Time, loc *time.Location) string {
	return t.In(loc).Format("2006-01-02 15:04 MST")
}

func (s *Server) renderError(w http.ResponseWriter, r *http.Request, status int, msg string) {
	s.render(w, status, "error", errorView{Locale: s.locale(w, r), Theme: s.theme(w, r), DocTitle: docTitle("noroshi", msg), Message: msg})
}

func (s *Server) fail(w http.ResponseWriter, r *http.Request, err error) {
	s.log.Error("request failed", "path", r.URL.Path, "err", err)
	s.renderError(w, r, http.StatusInternalServerError, http.StatusText(http.StatusInternalServerError))
}

func staticHandler() http.Handler {
	sub, err := fs.Sub(staticFS, "static")
	if err != nil {
		panic(err)
	}
	fsrv := http.FileServer(http.FS(sub))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=3600")
		http.StripPrefix("/static/", fsrv).ServeHTTP(w, r)
	})
}

func (s *Server) health(w http.ResponseWriter, _ *http.Request) {
	w.Write([]byte("ok\n")) //nolint:errcheck
}

func (s *Server) ready(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 3*time.Second)
	defer cancel()
	if err := s.store.Ping(ctx); err != nil {
		http.Error(w, "database unreachable", http.StatusServiceUnavailable)
		return
	}
	w.Write([]byte("ok\n")) //nolint:errcheck
}

// PublicHandler serves status pages. It needs no authentication.
func (s *Server) PublicHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /{$}", s.handleIndex)
	mux.HandleFunc("GET /p/{key}", s.handlePage)
	mux.HandleFunc("GET /p/{key}/live", s.handleLive)
	mux.HandleFunc("GET /p/{key}/incidents/{id}", s.handlePublicIncident)
	mux.HandleFunc("GET /p/{key}/logo", s.handleLogo)
	mux.HandleFunc("GET /p/{key}/wordmark", s.handleWordmark)
	mux.HandleFunc("GET /p/{key}/wordmark-dark", s.handleWordmark)
	mux.HandleFunc("GET /api/v1/pages/{key}", s.handleAPI)
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusNotFound, i18n.T(s.locale(w, r), "page.notfound"))
	})
	return securityHeaders(mux)
}

// AdminHandler serves login, the admin pages, and the admin API. Everything
// except the login flow, the signed-out page, the logo, and static files
// requires a session, or a bearer token for the API, so the listener can sit
// behind a public hostname. Cross-origin form posts are refused.
func (s *Server) AdminHandler() http.Handler {
	mux := http.NewServeMux()
	mux.Handle("GET /static/", staticHandler())
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /login", s.auth.Login)
	mux.HandleFunc("GET /oauth/callback", s.auth.Callback)
	mux.HandleFunc("GET /logout", s.auth.Logout)
	mux.HandleFunc("GET /signed-out", s.handleSignedOut)
	mux.Handle("GET /admin", s.auth.Require(http.HandlerFunc(s.handleAdmin)))
	// The logo and wordmarks need no session: the signed-out page shows them,
	// and an image request that bounced through login would sign the browser
	// back in.
	mux.HandleFunc("GET /admin/logo", s.handleAdminLogo)
	mux.HandleFunc("GET /admin/wordmark", s.handleAdminWordmark)
	mux.HandleFunc("GET /admin/wordmark-dark", s.handleAdminWordmark)
	mux.Handle("GET /admin/checks/{id}", s.auth.Require(http.HandlerFunc(s.handleAdminCheck)))
	mux.Handle("GET /admin/incidents", s.auth.Require(http.HandlerFunc(s.handleIncidents)))
	mux.Handle("GET /admin/incidents/new", s.auth.Require(http.HandlerFunc(s.handleIncidentNew)))
	mux.Handle("POST /admin/incidents", s.auth.Require(http.HandlerFunc(s.handleIncidentCreate)))
	mux.Handle("GET /admin/incidents/{id}", s.auth.Require(http.HandlerFunc(s.handleIncident)))
	mux.Handle("POST /admin/incidents/{id}/updates", s.auth.Require(http.HandlerFunc(s.handleIncidentUpdate)))
	mux.Handle("POST /admin/incidents/{id}/delete", s.auth.Require(http.HandlerFunc(s.handleIncidentDelete)))
	mux.Handle("POST /admin/incidents/{id}/edit", s.auth.Require(http.HandlerFunc(s.handleIncidentEdit)))
	mux.Handle("POST /admin/incidents/{id}/complete", s.auth.Require(http.HandlerFunc(s.handleMaintenanceComplete)))
	mux.Handle("POST /admin/incidents/{id}/updates/{uid}", s.auth.Require(http.HandlerFunc(s.handleUpdateEdit)))
	mux.Handle("POST /admin/incidents/{id}/updates/{uid}/delete", s.auth.Require(http.HandlerFunc(s.handleUpdateDelete)))
	// Scripts write incidents with bearer tokens instead of a session.
	mux.Handle("GET /api/v1/admin/pages", s.apiAuth(s.handleAPIPages))
	mux.Handle("GET /api/v1/admin/incidents", s.apiAuth(s.handleAPIIncidents))
	mux.Handle("POST /api/v1/admin/incidents", s.apiAuth(s.handleAPIIncidentCreate))
	mux.Handle("GET /api/v1/admin/incidents/{id}", s.apiAuth(s.handleAPIIncident))
	mux.Handle("DELETE /api/v1/admin/incidents/{id}", s.apiAuth(s.handleAPIIncidentDelete))
	mux.Handle("PATCH /api/v1/admin/incidents/{id}", s.apiAuth(s.handleAPIIncidentEdit))
	mux.Handle("POST /api/v1/admin/incidents/{id}/updates", s.apiAuth(s.handleAPIIncidentUpdate))
	mux.Handle("PATCH /api/v1/admin/incidents/{id}/updates/{uid}", s.apiAuth(s.handleAPIUpdateEdit))
	mux.Handle("DELETE /api/v1/admin/incidents/{id}/updates/{uid}", s.apiAuth(s.handleAPIUpdateDelete))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		apiError(w, http.StatusNotFound, "not found")
	})
	// Every page, private ones included, for signed-in admins.
	viewer := func(h http.HandlerFunc) http.Handler { return s.auth.Require(adminView(h)) }
	mux.Handle("GET /pages", viewer(s.handleIndex))
	mux.Handle("GET /p/{key}", viewer(s.handlePage))
	mux.Handle("GET /p/{key}/live", viewer(s.handleLive))
	mux.Handle("GET /p/{key}/incidents/{id}", viewer(s.handlePublicIncident))
	mux.Handle("GET /p/{key}/logo", viewer(s.handleLogo))
	mux.Handle("GET /p/{key}/wordmark", viewer(s.handleWordmark))
	mux.Handle("GET /p/{key}/wordmark-dark", viewer(s.handleWordmark))
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "/admin", http.StatusFound)
	})
	mux.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		s.renderError(w, r, http.StatusNotFound, i18n.T(s.locale(w, r), "page.notfound"))
	})
	var imgSrc []string
	if s.admin.Gravatar {
		imgSrc = append(imgSrc, gravatarOrigin)
	}
	return securityHeaders(http.NewCrossOriginProtection().Handler(mux), imgSrc...)
}

// OpsHandler serves probes and metrics for the platform. Metrics name every
// check target, so keep this listener off public routes.
func (s *Server) OpsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", s.health)
	mux.HandleFunc("GET /readyz", s.ready)
	mux.Handle("GET /metrics", s.metrics.Handler())
	return mux
}

// securityHeaders sets the headers every response gets. imgSrc lists extra
// origins that pages may load images from.
func securityHeaders(h http.Handler, imgSrc ...string) http.Handler {
	csp := "default-src 'self'; style-src 'self' 'unsafe-inline'; img-src " +
		strings.Join(append([]string{"'self'", "data:"}, imgSrc...), " ") + "; frame-ancestors 'none'"
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hd := w.Header()
		hd.Set("X-Content-Type-Options", "nosniff")
		hd.Set("Referrer-Policy", "same-origin")
		hd.Set("X-Frame-Options", "DENY")
		hd.Set("Content-Security-Policy", csp)
		h.ServeHTTP(w, r)
	})
}

// ---- public pages ----

type pageData struct {
	Page       store.PageRow
	Loc        *time.Location
	Overall    judge.Status
	Groups     []groupData
	UpdatedAt  time.Time
	Components []componentData // flat, for the API
	Incidents  []store.Incident
}

type groupData struct {
	Key        string
	Name       i18n.Text
	Components []componentData
}

type componentData struct {
	ID          int64
	GroupKey    string
	Key         string
	Name        i18n.Text
	Description i18n.Text
	Status      judge.Status
	Summary     uptime.Summary
	Links       []store.IncidentLink
}

// loadPage builds (or reuses) the data behind one page.
func (s *Server) loadPage(ctx context.Context, p store.PageRow) (*pageData, error) {
	s.mu.Lock()
	if c, ok := s.cache[p.Key]; ok && time.Since(c.at) < s.cacheTTL {
		s.mu.Unlock()
		return c.data, nil
	}
	s.mu.Unlock()

	loc, err := time.LoadLocation(p.Timezone)
	if err != nil {
		loc = time.UTC
	}
	now := time.Now()
	local := now.In(loc)
	from := time.Date(local.Year(), local.Month(), local.Day()-(Window-1), 0, 0, 0, 0, loc)

	comps, err := s.store.PageComponents(ctx, p.ID)
	if err != nil {
		return nil, err
	}
	ids := make([]int64, len(comps))
	for i, c := range comps {
		ids[i] = c.ID
	}
	events, err := s.store.StatusEvents(ctx, ids, from)
	if err != nil {
		return nil, err
	}
	cov, err := s.store.Coverage(ctx, from)
	if err != nil {
		return nil, err
	}
	overrides, err := s.store.Overrides(ctx, ids, from)
	if err != nil {
		return nil, err
	}
	links, err := s.store.IncidentLinks(ctx, ids, from)
	if err != nil {
		return nil, err
	}
	incidents, err := s.store.PageIncidents(ctx, p.ID, now.AddDate(0, 0, -PastDays))
	if err != nil {
		return nil, err
	}
	// One that spans pages shows here with this page's components only.
	for i := range incidents {
		incidents[i] = incidents[i].ForPage(p)
	}

	d := &pageData{Page: p, Loc: loc, UpdatedAt: now, Incidents: incidents}
	var statuses []judge.Status
	for _, c := range comps {
		evs := uptime.Apply(events[c.ID], overrides[c.ID])
		// A scheduled maintenance declares statuses ahead of time; the
		// component shows what holds now.
		status := judge.NoData
		for _, e := range evs {
			if e.At.After(now) {
				break
			}
			status = e.Status
		}
		cd := componentData{
			ID: c.ID, GroupKey: c.GroupKey, Key: c.Key, Name: c.Name, Description: c.Description,
			Status: status, Summary: uptime.Compute(evs, cov, loc, now, Window), Links: links[c.ID],
		}
		statuses = append(statuses, status)
		d.Components = append(d.Components, cd)
		if n := len(d.Groups); n == 0 || d.Groups[n-1].Key != c.GroupKey {
			d.Groups = append(d.Groups, groupData{Key: c.GroupKey, Name: c.GroupName})
		}
		g := &d.Groups[len(d.Groups)-1]
		g.Components = append(g.Components, cd)
	}
	d.Overall = overall(statuses)

	s.mu.Lock()
	s.cache[p.Key] = cachedPage{data: d, at: now}
	s.mu.Unlock()
	return d, nil
}

// overall is the page banner status. A page with some components still
// waiting for data shows the worst known status rather than "no data".
func overall(statuses []judge.Status) judge.Status {
	if len(statuses) == 0 {
		return judge.Operational
	}
	return judge.Worst(statuses)
}

func (s *Server) findPage(r *http.Request, key string) (*store.PageRow, []store.PageRow, error) {
	pages, err := s.store.Pages(r.Context())
	if err != nil {
		return nil, nil, err
	}
	pages = s.visible(r, pages)
	for i := range pages {
		if pages[i].Key == key {
			return &pages[i], pages, nil
		}
	}
	return nil, pages, nil
}

type pageView struct {
	Locale    string
	Theme     string
	DocTitle  string
	OG        *ogView
	Title     string
	Brand     brand
	Logo      string
	Favicon   string
	Home      string
	Private   bool
	Multi     bool
	LivePath  string
	Window    int
	Overall   judge.Status
	Groups    []groupView
	UpdatedAt time.Time
	Loc       *time.Location
	From, To  time.Time
	Active    []incidentView
	Upcoming  []incidentView // scheduled maintenance, soonest first
	Past      []incidentView
	PastDays  int
}

type groupView struct {
	Name       string
	OK         int
	Total      int
	Components []componentView
}

type componentView struct {
	Name        string
	Description string
	Status      judge.Status
	Days        []dayView
	HasData     bool
	Percent     float64
}

// dayView is one uptime tick and what its tooltip lists under the date.
type dayView struct {
	uptime.Day
	Lines   []tipLine
	Related []relatedView
}

// tipLine is the time a day spent in one status and when that was.
type tipLine struct {
	Status  judge.Status
	Total   string
	Windows []string
	More    int
}

type relatedView struct{ Title, URL string }

// maxWindows is how many stretches a tooltip lists per status.
const maxWindows = 3

// tipOrder is the order of the lines in a tooltip, worst first.
var tipOrder = []judge.Status{judge.Major, judge.Partial, judge.Maintenance}

// dayViews adds the tooltip detail to each day: time per status with the
// stretches in the page's time zone, and the incidents that declared a
// status on the component during the day.
func dayViews(locale string, days []uptime.Day, links []store.IncidentLink, loc *time.Location, pageKey string) []dayView {
	out := make([]dayView, len(days))
	for i, d := range days {
		v := dayView{Day: d}
		for _, st := range tipOrder {
			var line tipLine
			var total time.Duration
			for _, sp := range d.Spans {
				if sp.Status != st {
					continue
				}
				total += sp.Dur
				if len(line.Windows) < maxWindows {
					line.Windows = append(line.Windows, fmtWindow(locale, sp, loc))
				} else {
					line.More++
				}
			}
			if total > 0 {
				line.Status, line.Total = st, fmtDuration(locale, total)
				v.Lines = append(v.Lines, line)
			}
		}
		end := d.Date.AddDate(0, 0, 1)
		seen := map[int64]bool{}
		for _, l := range links {
			if seen[l.IncidentID] || !l.Start.Before(end) || (l.End != nil && !l.End.After(d.Date)) {
				continue
			}
			seen[l.IncidentID] = true
			v.Related = append(v.Related, relatedView{
				Title: l.Title,
				URL:   "/p/" + pageKey + "/incidents/" + strconv.FormatInt(l.IncidentID, 10),
			})
		}
		out[i] = v
	}
	return out
}

// fmtWindow prints a stretch as "22:36–22:47". One that runs to midnight
// ends at "24:00", and one still going says so instead of an end.
func fmtWindow(locale string, sp uptime.Span, loc *time.Location) string {
	start := sp.Start.In(loc).Format("15:04")
	if sp.Ongoing {
		return start + "–" + i18n.T(locale, "uptime.ongoing")
	}
	end := sp.End.In(loc)
	if end.Hour() == 0 && end.Minute() == 0 && end.After(sp.Start) {
		return start + "–24:00"
	}
	return start + "–" + end.Format("15:04")
}

func (s *Server) pageView(d *pageData, locale, theme string, multi, admin bool) pageView {
	title := d.Page.Title.Get(locale)
	v := pageView{
		Locale: locale, Theme: theme, DocTitle: docTitle(title, i18n.T(locale, "page.doc")), Title: title, Multi: multi,
		Logo: s.logoURL(d.Page.Key), Brand: s.brand(d.Page.Key), Home: "/", Private: s.private(d.Page.Key),
		LivePath: "/p/" + d.Page.Key + "/live?lang=" + locale,
		Window:   Window, Overall: d.Overall, UpdatedAt: d.UpdatedAt, Loc: d.Loc,
	}
	today := d.UpdatedAt.In(d.Loc)
	v.To = time.Date(today.Year(), today.Month(), today.Day(), 0, 0, 0, 0, d.Loc)
	v.From = v.To.AddDate(0, 0, -(Window - 1))
	v.Favicon = v.Logo
	path := "/"
	if multi {
		path = "/p/" + d.Page.Key
	}
	v.OG = s.pageOG(d.Page.Key, title, v.DocTitle, locale, path, admin)
	if admin {
		v.Home = "/pages"
	}
	v.PastDays = PastDays
	for _, in := range d.Incidents {
		iv := s.incidentView(in, locale, d.Loc, false)
		switch {
		case in.Active(d.UpdatedAt):
			v.Active = append(v.Active, iv)
		case in.Maintenance() && in.Phase(d.UpdatedAt) == store.PhaseUpcoming:
			v.Upcoming = append([]incidentView{iv}, v.Upcoming...)
		default:
			v.Past = append(v.Past, iv)
		}
	}
	for _, g := range d.Groups {
		gv := groupView{Name: g.Name.Get(locale), Total: len(g.Components)}
		for _, c := range g.Components {
			if c.Status == judge.Operational {
				gv.OK++
			}
			gv.Components = append(gv.Components, componentView{
				Name: c.Name.Get(locale), Description: c.Description.Get(locale), Status: c.Status,
				Days:    dayViews(locale, c.Summary.Days, c.Links, d.Loc, d.Page.Key),
				HasData: c.Summary.HasData(), Percent: c.Summary.Percent(),
			})
		}
		v.Groups = append(v.Groups, gv)
	}
	return v
}

type pageItem struct {
	Key, Title string
	Status     judge.Status
	Private    bool
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	locale := s.locale(w, r)
	pages, err := s.store.Pages(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	pages = s.visible(r, pages)
	admin := isAdminView(r)
	if len(pages) == 1 && !admin {
		d, err := s.loadPage(r.Context(), pages[0])
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.render(w, http.StatusOK, "page", s.pageView(d, locale, s.theme(w, r), false, false))
		return
	}
	var items []pageItem
	for _, p := range pages {
		d, err := s.loadPage(r.Context(), p)
		if err != nil {
			s.fail(w, r, err)
			return
		}
		items = append(items, pageItem{Key: p.Key, Title: p.Title.Get(locale), Status: d.Overall, Private: s.private(p.Key)})
	}
	if admin {
		base, err := s.adminBase(w, r, "pages")
		if err != nil {
			s.fail(w, r, err)
			return
		}
		s.render(w, http.StatusOK, "admin_pages", struct {
			adminBase
			Pages []pageItem
		}{base, items})
		return
	}
	s.render(w, http.StatusOK, "pages", struct {
		Locale, Theme, DocTitle string
		Pages                   []pageItem
	}{locale, s.theme(w, r), docTitle("noroshi", i18n.T(locale, "page.list")), items})
}

func (s *Server) handlePage(w http.ResponseWriter, r *http.Request) {
	locale := s.locale(w, r)
	p, all, err := s.findPage(r, r.PathValue("key"))
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if p == nil {
		s.renderError(w, r, http.StatusNotFound, i18n.T(locale, "page.notfound"))
		return
	}
	d, err := s.loadPage(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, http.StatusOK, "page", s.pageView(d, locale, s.theme(w, r), len(all) > 1 || isAdminView(r), isAdminView(r)))
}

func (s *Server) handleLive(w http.ResponseWriter, r *http.Request) {
	locale := s.locale(w, r)
	p, all, err := s.findPage(r, r.PathValue("key"))
	if err != nil || p == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	d, err := s.loadPage(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, http.StatusOK, "live", s.pageView(d, locale, s.theme(w, r), len(all) > 1 || isAdminView(r), isAdminView(r)))
}

type apiIncident struct {
	ID        int64      `json:"id"`
	Kind      string     `json:"kind"`
	Title     string     `json:"title"`
	Stage     string     `json:"stage"`
	StartedAt time.Time  `json:"started_at"`
	EndsAt    *time.Time `json:"ends_at,omitempty"` // a maintenance's planned end
	URL       string     `json:"url"`
}

type apiComponent struct {
	Group     string       `json:"group"`
	Key       string       `json:"key"`
	Name      string       `json:"name"`
	Status    judge.Status `json:"status"`
	Uptime90d *float64     `json:"uptime_90d"`
}

func (s *Server) handleAPI(w http.ResponseWriter, r *http.Request) {
	locale := s.locale(w, r)
	p, _, err := s.findPage(r, r.PathValue("key"))
	if err != nil || p == nil {
		http.Error(w, `{"error":"not found"}`, http.StatusNotFound)
		return
	}
	d, err := s.loadPage(r.Context(), *p)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	out := struct {
		Page       string         `json:"page"`
		Title      string         `json:"title"`
		Status     judge.Status   `json:"status"`
		UpdatedAt  time.Time      `json:"updated_at"`
		Components []apiComponent `json:"components"`
		Incidents  []apiIncident  `json:"incidents"`
	}{Page: p.Key, Title: p.Title.Get(locale), Status: d.Overall, UpdatedAt: d.UpdatedAt, Incidents: []apiIncident{}}
	for _, in := range d.Incidents {
		upcoming := in.Maintenance() && in.Phase(d.UpdatedAt) == store.PhaseUpcoming
		if in.Active(d.UpdatedAt) || upcoming {
			ai := apiIncident{
				ID: in.ID, Kind: in.Kind, Title: in.Title, Stage: in.Stage, StartedAt: in.StartedAt,
				URL: s.env.BaseURL + incidentPath(in.PageKey, in.ID),
			}
			if in.Maintenance() {
				ai.Stage, ai.EndsAt = "maint_"+in.Phase(d.UpdatedAt), in.ResolvedAt
			}
			out.Incidents = append(out.Incidents, ai)
		}
	}
	for _, c := range d.Components {
		ac := apiComponent{Group: c.GroupKey, Key: c.Key, Name: c.Name.Get(locale), Status: c.Status}
		if c.Summary.HasData() {
			v := c.Summary.Percent()
			ac.Uptime90d = &v
		}
		out.Components = append(out.Components, ac)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Access-Control-Allow-Origin", "*")
	json.NewEncoder(w).Encode(out) //nolint:errcheck
}

// ---- admin ----

type adminRow struct {
	ID           int64
	Page         string
	PageKey      string
	Component    string
	ComponentKey string
	Key          string
	Type         string
	TypeLabel    string
	Target       string
	StateKey     string
	StateLabel   string
	Streak       string
	Since        string
	LastRun      string
	Latency      string
	Result       string
	ResultClass  string
	Expiry       string
	ExpiryClass  string

	LatencyClass string
	LatencyTip   string
}

type adminBase struct {
	Locale       string
	Theme        string
	DocTitle     string
	Brand        string
	Logo         string
	Favicon      string
	Wordmark     string
	WordmarkDark string
	Section      string
	UserName     string
	Avatar       string
	LogoutURL    string
	Dev          bool
	ProberKey    string
	ProberText   string
	ProberLine   string
}

func (s *Server) adminBase(w http.ResponseWriter, r *http.Request, section string) (adminBase, error) {
	locale := s.locale(w, r)
	brand := s.brandTitle(locale)
	b := adminBase{
		Locale: locale, Theme: s.theme(w, r), DocTitle: docTitle(brand, i18n.T(locale, "admin.nav_"+section)),
		Brand: brand, Logo: s.brandLogoURL(), Section: section, Dev: s.auth.DevMode(),
	}
	b.Favicon = b.Logo
	b.Wordmark, b.WordmarkDark = s.brandWordmarkURLs()
	if u := auth.UserFrom(r.Context()); u != nil {
		b.UserName = u.Name
		b.LogoutURL = u.LogoutURL()
		if s.admin.Gravatar && u.Email != "" {
			b.Avatar = gravatarURL(u.Email)
		}
	}
	sess, err := s.store.LastSession(r.Context())
	if err != nil {
		return b, err
	}
	state := "admin.prober_none"
	b.ProberKey = "none"
	switch {
	case s.leader.IsLeader():
		b.ProberKey, state = "leader", "admin.this_leader"
	case sess != nil && time.Since(sess.LastSeenAt) < 2*time.Minute:
		b.ProberKey, state = "other", "admin.other_leader"
	case sess != nil:
		b.ProberKey, state = "stopped", "admin.prober_stopped"
	}
	b.ProberText = i18n.T(locale, "admin.prober") + ": " + i18n.T(locale, state)
	b.ProberLine = b.ProberText
	if sess != nil {
		b.ProberLine += fmt.Sprintf(". %s %s (%s)", i18n.T(locale, "admin.prober_seen"),
			sess.LastSeenAt.Local().Format("2006-01-02 15:04:05"), sess.Instance)
	}
	return b, nil
}

func (s *Server) adminRow(locale string, c store.AdminCheck) adminRow {
	row := adminRow{
		LatencyTip: latencyTip(locale, c.Spec),
		ID:         c.ID, Page: c.PageTitle.Get(locale), PageKey: c.PageKey, Component: c.ComponentName.Get(locale),
		ComponentKey: c.ComponentKey, Key: c.Key, Type: c.Type, TypeLabel: typeLabel(locale, c.Type),
		Target: c.Spec.Target(), StateKey: string(judge.Unknown),
		Since: "-", LastRun: "-", Latency: "-", Result: "-", Expiry: "-",
		StateLabel: i18n.T(locale, "state.unknown"),
	}
	st := c.State
	if st == nil {
		return row
	}
	row.StateKey = string(st.State.State)
	if st.Degraded && st.State.State == judge.Up {
		// A slow but working check shows as degraded rather than up.
		row.StateKey = "slow"
	}
	row.StateLabel = i18n.T(locale, "state."+row.StateKey)
	// One of the two counts is always zero, so only the running one is shown.
	switch {
	case st.ConsecutiveFail > 0:
		row.Streak = fmt.Sprintf(i18n.T(locale, "admin.streak_fail"), st.ConsecutiveFail)
	case st.ConsecutiveOK > 0:
		row.Streak = fmt.Sprintf(i18n.T(locale, "admin.streak_ok"), st.ConsecutiveOK)
	}
	if !st.Since.IsZero() {
		row.Since = ago(st.Since)
	}
	if st.LastAt != nil {
		row.LastRun = ago(*st.LastAt)
	}
	if st.LastLatencyMS != nil {
		row.Latency = fmt.Sprintf("%d ms", *st.LastLatencyMS)
		row.LatencyClass = latencyClass(*st.LastLatencyMS, c.Spec)
	}
	if st.LastDetail != "" {
		row.Result = st.LastDetail
	}
	if st.LastOK != nil {
		if *st.LastOK {
			row.ResultClass = "t-ok"
		} else {
			row.ResultClass = "t-bad"
		}
	}
	var parts []string
	worst := ""
	for _, e := range []struct {
		label string
		at    *time.Time
	}{{i18n.T(locale, "admin.cert"), st.CertExpiry}, {i18n.T(locale, "admin.domain"), st.DomainExpiry}} {
		if e.at == nil {
			continue
		}
		left := int(time.Until(*e.at).Hours() / 24)
		var txt string
		if left < 0 {
			txt = i18n.T(locale, "admin.expired")
			worst = "t-bad"
		} else {
			txt = fmt.Sprintf(i18n.T(locale, "admin.days_left"), left)
			if time.Until(*e.at) < c.Spec.WarnBefore.Duration && worst == "" {
				worst = "t-warn"
			}
		}
		parts = append(parts, fmt.Sprintf("%s %s (%s)", e.label, e.at.Format("2006-01-02"), txt))
	}
	if len(parts) > 0 {
		row.Expiry = strings.Join(parts, ", ")
		row.ExpiryClass = worst
	}
	return row
}

// latencyClass colours a latency against the check's own limits: amber
// above slow_after (half the timeout when slow_after is unset), red from 80%
// of the timeout, where the check is close to failing.
func latencyClass(ms int, c config.Check) string {
	warn, bad := latencyLimits(c)
	d := time.Duration(ms) * time.Millisecond
	switch {
	case bad > 0 && d >= bad:
		return "t-bad"
	case warn > 0 && d > warn:
		return "t-warn"
	}
	return ""
}

func latencyLimits(c config.Check) (warn, bad time.Duration) {
	t := c.Timeout.Duration
	warn = c.SlowAfter.Duration
	if warn == 0 {
		warn = t / 2
	}
	return warn, t * 8 / 10
}

func latencyTip(locale string, c config.Check) string {
	warn, bad := latencyLimits(c)
	if bad == 0 {
		return ""
	}
	return fmt.Sprintf(i18n.T(locale, "admin.latency_tip"), warn, bad)
}

func ago(t time.Time) string {
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return fmt.Sprintf("%ds", int(d.Seconds()))
	case d < time.Hour:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%dh %dm", int(d.Hours()), int(d.Minutes())%60)
	default:
		return t.Local().Format("2006-01-02 15:04")
	}
}

func (s *Server) handleSignedOut(w http.ResponseWriter, r *http.Request) {
	locale := s.locale(w, r)
	brand := s.brandTitle(locale)
	logo := s.brandLogoURL()
	light, dark := s.brandWordmarkURLs()
	s.render(w, http.StatusOK, "signed_out", struct {
		Locale, Theme, DocTitle, Brand, Logo, Favicon, Wordmark, WordmarkDark string
	}{locale, s.theme(w, r), docTitle(brand, i18n.T(locale, "admin.signed_out_title")), brand, logo, logo, light, dark})
}

func (s *Server) handleAdmin(w http.ResponseWriter, r *http.Request) {
	base, err := s.adminBase(w, r, "checks")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	checks, err := s.store.AdminChecks(r.Context())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	rows := make([]adminRow, 0, len(checks))
	for _, c := range checks {
		rows = append(rows, s.adminRow(base.Locale, c))
	}
	recent, recorded, err := s.recentOutages(r.Context(), base.Locale, checks, time.Now())
	if err != nil {
		s.fail(w, r, err)
		return
	}
	s.render(w, http.StatusOK, "admin", struct {
		adminBase
		Recent   []outageView
		Recorded int
		Sections []adminSection
	}{base, recent, recorded, adminSections(rows, s.private)})
}

// adminTime is how the admin pages print a moment, in the server's zone.
const adminTime = "2006-01-02 15:04:05"

// recentWindow is how far back the admin overview lists outages.
const recentWindow = 24 * time.Hour

// outageView is one component outage on the admin overview.
type outageView struct {
	Page, Component, Status, Start, End, Duration string
	StatusKey                                     judge.Status
	Ongoing                                       bool
	Cause, CauseURL, RecordURL                    string
	at                                            time.Time
}

// recordedIn reports whether an incident declared a status on the
// component at some point in [start, end).
func recordedIn(links []store.IncidentLink, start, end time.Time) bool {
	return slices.ContainsFunc(links, func(l store.IncidentLink) bool {
		return l.Start.Before(end) && (l.End == nil || l.End.After(start))
	})
}

// recentOutages lists the component outages of the last day, newest first,
// with the failure that started each one and a link to record it. An
// outage that an incident already names on its component is left out and
// only counted in recorded.
func (s *Server) recentOutages(ctx context.Context, locale string, checks []store.AdminCheck, now time.Time) (out []outageView, recorded int, err error) {
	pages, err := s.store.Pages(ctx)
	if err != nil {
		return nil, 0, err
	}
	locs := map[string]*time.Location{}
	for _, p := range pages {
		locs[p.Key] = pageLocation(p)
	}
	type comp struct{ page, pageKey, name, key string }
	comps := map[int64]comp{}
	var ids []int64
	for _, c := range checks {
		if _, ok := comps[c.ComponentID]; ok {
			continue
		}
		comps[c.ComponentID] = comp{c.PageTitle.Get(locale), c.PageKey, c.ComponentName.Get(locale), c.ComponentKey}
		ids = append(ids, c.ComponentID)
	}
	from := now.Add(-recentWindow)
	events, err := s.store.StatusEvents(ctx, ids, from)
	if err != nil {
		return nil, 0, err
	}
	links, err := s.store.IncidentLinks(ctx, ids, from)
	if err != nil {
		return nil, 0, err
	}
	for _, id := range ids {
		cm := comps[id]
		loc := locs[cm.pageKey]
		if loc == nil {
			loc = time.UTC
		}
		for _, o := range uptime.Outages(events[id], from) {
			v := outageView{
				Page: cm.page, Component: cm.name, StatusKey: o.Worst, Status: i18n.T(locale, "status."+string(o.Worst)),
				Start: o.Start.Local().Format(adminTime), at: o.Start,
			}
			end := now
			if o.End != nil {
				end = *o.End
				v.End = o.End.Local().Format(adminTime)
			} else {
				v.Ongoing = true
			}
			if recordedIn(links[id], o.Start, end) {
				recorded++
				continue
			}
			v.Duration = fmtDuration(locale, end.Sub(o.Start))
			// The component turns down a moment after the failing result is stored.
			f, ok, err := s.store.FailureBefore(ctx, id, o.Start.Add(5*time.Second))
			if err != nil {
				return nil, 0, err
			}
			if ok {
				v.Cause = f.Key + ": " + f.Detail
				v.CauseURL = checkPeriodURL(f.CheckID, o.Start, end)
			}
			v.RecordURL = recordLink(cm.pageKey, cm.key, o.Worst, o.Start, o.End, loc)
			out = append(out, v)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].at.After(out[j].at) })
	return out, recorded, nil
}

// checkPeriodURL opens a check's page on the stretch around an outage.
func checkPeriodURL(checkID int64, start, end time.Time) string {
	pad := 10 * time.Minute
	v := url.Values{
		"from": {start.Add(-pad).Local().Format(localInput)},
		"to":   {end.Add(pad).Local().Format(localInput)},
	}
	return fmt.Sprintf("/admin/checks/%d?%s", checkID, v.Encode())
}

// recordLink opens the new incident form filled with one component's
// outage: the start rounded down and the end rounded up to the minute, so
// the period covers it, in the page's time zone that the form uses.
func recordLink(pageKey, componentKey string, st judge.Status, start time.Time, end *time.Time, loc *time.Location) string {
	v := url.Values{
		"page": {pageKey}, "component": {componentKey}, "status": {string(st)},
		"started_at": {start.In(loc).Truncate(time.Minute).Format(localInput)},
	}
	if end != nil {
		e := end.In(loc)
		if t := e.Truncate(time.Minute); !t.Equal(e) {
			e = t.Add(time.Minute)
		}
		v.Set("resolved_at", e.Format(localInput))
	}
	return "/admin/incidents/new?" + v.Encode()
}

// adminSection is one status page's checks on the admin overview.
type adminSection struct {
	Title, Key string
	Private    bool
	Down       int
	Components []checkGroup
}

// checkGroup is a component with its checks, which share one cell.
type checkGroup struct {
	Name string
	Down bool
	rank int
	Rows []adminRow
}

// adminSections splits the rows by page and then by component, both in
// config order. Within a page the components with problems come first;
// within a component the checks keep their config order.
func adminSections(rows []adminRow, private func(string) bool) []adminSection {
	var out []adminSection
	index := map[string]int{}
	for _, r := range rows {
		i, ok := index[r.PageKey]
		if !ok {
			i = len(out)
			index[r.PageKey] = i
			out = append(out, adminSection{Title: r.Page, Key: r.PageKey, Private: private(r.PageKey)})
		}
		sec := &out[i]
		down := r.StateKey == string(judge.Down)
		if down {
			sec.Down++
		}
		n := len(sec.Components)
		if n == 0 || sec.Components[n-1].Rows[0].ComponentKey != r.ComponentKey {
			sec.Components = append(sec.Components, checkGroup{Name: r.Component, rank: rank(r.StateKey)})
			n++
		}
		c := &sec.Components[n-1]
		c.Rows = append(c.Rows, r)
		c.Down = c.Down || down
		c.rank = min(c.rank, rank(r.StateKey))
	}
	for _, sec := range out {
		sort.SliceStable(sec.Components, func(a, b int) bool { return sec.Components[a].rank < sec.Components[b].rank })
	}
	return out
}

// typeLabel names a check type for people: "HTTP request" rather than "http".
func typeLabel(locale, typ string) string {
	key := "check.type." + typ
	if v := i18n.T(locale, key); v != key {
		return v
	}
	return typ
}

func rank(state string) int {
	switch state {
	case string(judge.Down):
		return 0
	case string(judge.Unknown):
		return 1
	default:
		return 2
	}
}

type resultView struct {
	At, Class, Label, Latency, LatencyClass, Detail string
}

// failureView is one run of consecutive failures on the check page.
type failureView struct {
	Start, End, Duration, Detail string
	Count                        int
	Judged                       bool // long enough to mark the check down
	Ongoing                      bool
	RecordURL                    string
}

// failureViews formats the runs, newest first. A run that reached the fail
// threshold is what turned the check down; a shorter one recovered first.
func failureViews(locale string, runs []store.FailureRun, threshold int, now time.Time) []failureView {
	out := make([]failureView, 0, len(runs))
	for _, f := range runs {
		v := failureView{
			Start:  f.Start.Local().Format(adminTime),
			Detail: f.Detail, Count: f.Count, Judged: f.Count >= threshold,
		}
		end := now
		if f.End != nil {
			end = *f.End
			v.End = f.End.Local().Format(adminTime)
		} else {
			v.Ongoing = true
		}
		v.Duration = fmtDuration(locale, end.Sub(f.Start))
		out = append(out, v)
	}
	return out
}

// resultLimit is how many results the check page lists for a period.
const resultLimit = 200

type rangePreset struct {
	Key string
	Dur time.Duration
}

// allPresets are the periods the check page can offer, shortest first.
var allPresets = []rangePreset{
	{"1h", time.Hour}, {"6h", 6 * time.Hour}, {"24h", 24 * time.Hour},
	{"7d", 7 * 24 * time.Hour}, {"14d", 14 * 24 * time.Hour}, {"30d", 30 * 24 * time.Hour}, {"90d", 90 * 24 * time.Hour},
}

const (
	defaultRange = "14d"
	localInput   = "2006-01-02T15:04" // datetime-local
)

// rangePresets are the presets that fit in the retention, plus "all" for
// the whole retention when it is not a preset itself.
func rangePresets(retention time.Duration) []rangePreset {
	var out []rangePreset
	for _, p := range allPresets {
		if p.Dur <= retention {
			out = append(out, p)
		}
	}
	if len(out) == 0 || out[len(out)-1].Dur < retention {
		out = append(out, rangePreset{"all", retention})
	}
	return out
}

// retention is how far back raw results reach.
func (s *Server) retention() time.Duration {
	if s.env.ResultRetention > 0 {
		return s.env.ResultRetention
	}
	return config.DefaultResultRetention
}

// presetLabel names a preset: "24 hours", or "all 30 days" for the whole retention.
func presetLabel(locale string, p rangePreset) string {
	if p.Key == "all" {
		return fmt.Sprintf(i18n.T(locale, "admin.range_all"), int(p.Dur/(24*time.Hour)))
	}
	return i18n.T(locale, "admin.range_"+p.Key)
}

// checkRange is the period the check page shows. Preset is empty for a
// period typed in by hand. Bad is set when the query could not be used and
// the default period shows instead.
type checkRange struct {
	Preset   string
	From, To time.Time
	Bad      bool
}

// parseRange reads ?range=, or ?from= and ?to= as local times in loc, and
// keeps the period inside the retention of raw results.
func parseRange(q url.Values, now time.Time, loc *time.Location, retention time.Duration) checkRange {
	earliest := now.Add(-retention)
	presets := rangePresets(retention)
	def := presets[len(presets)-1].Key
	for _, p := range presets {
		if p.Key == defaultRange {
			def = defaultRange
		}
	}
	preset := func(key string) (checkRange, bool) {
		for _, p := range presets {
			if p.Key == key {
				from := now.Add(-p.Dur)
				if from.Before(earliest) {
					from = earliest
				}
				return checkRange{Preset: key, From: from, To: now}, true
			}
		}
		return checkRange{}, false
	}
	fallback := func() checkRange {
		r, _ := preset(def)
		r.Bad = true
		return r
	}
	if q.Get("from") == "" && q.Get("to") == "" {
		key := q.Get("range")
		if key == "" {
			key = def
		}
		if r, ok := preset(key); ok {
			return r
		}
		return fallback()
	}
	r := checkRange{From: earliest, To: now}
	for _, f := range []struct {
		name string
		dst  *time.Time
	}{{"from", &r.From}, {"to", &r.To}} {
		if v := q.Get(f.name); v != "" {
			t, err := time.ParseInLocation(localInput, v, loc)
			if err != nil {
				return fallback()
			}
			*f.dst = t
		}
	}
	if r.From.Before(earliest) {
		r.From = earliest
	}
	if r.To.After(now) {
		r.To = now
	}
	if !r.From.Before(r.To) {
		return fallback()
	}
	return r
}

// rangeLabel names the period in section titles: "last 24 hours" or
// "2026-10-30 22:00–23:00".
func rangeLabel(locale string, r checkRange, loc *time.Location) string {
	if r.Preset != "" {
		return fmt.Sprintf(i18n.T(locale, "admin.range_last"), presetLabel(locale, rangePreset{r.Preset, r.To.Sub(r.From)}))
	}
	from, to := r.From.In(loc), r.To.In(loc)
	if from.Format("2006-01-02") == to.Format("2006-01-02") {
		return from.Format("2006-01-02 15:04") + "–" + to.Format("15:04")
	}
	return from.Format("2006-01-02 15:04") + " – " + to.Format("2006-01-02 15:04")
}

type presetView struct {
	Label, Href string
	Active      bool
}

func (s *Server) handleAdminCheck(w http.ResponseWriter, r *http.Request) {
	base, err := s.adminBase(w, r, "checks")
	if err != nil {
		s.fail(w, r, err)
		return
	}
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil {
		s.renderError(w, r, http.StatusNotFound, i18n.T(base.Locale, "page.notfound"))
		return
	}
	c, err := s.store.AdminCheck(r.Context(), id)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	if c == nil {
		s.renderError(w, r, http.StatusNotFound, i18n.T(base.Locale, "page.notfound"))
		return
	}
	// Admin pages show times in the server's zone (TZ), like every other time here.
	now, loc := time.Now(), time.Local
	q := r.URL.Query()
	retention := s.retention()
	rng := parseRange(q, now, loc, retention)
	failedOnly := q.Get("failed") == "1"
	results, total, err := s.store.Results(r.Context(), id, rng.From, rng.To, failedOnly, resultLimit)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	runs, err := s.store.FailureRuns(r.Context(), id, now.Add(-retention), rng.From, rng.To, 50)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	slices := chartSlices(rng.To.Sub(rng.From), c.Spec.Interval.Duration)
	buckets, err := s.store.LatencyBuckets(r.Context(), id, rng.From, rng.To, slices)
	if err != nil {
		s.fail(w, r, err)
		return
	}
	warn, bad := latencyLimits(c.Spec)
	row := s.adminRow(base.Locale, *c)
	base.DocTitle = docTitle(base.Brand, row.Component+" / "+row.Key)
	view := struct {
		adminBase
		Row        adminRow
		Interval   string
		Timeout    string
		Thresholds string
		Results    []resultView
		Failures   []failureView
		Range      string
		RangeBad   bool
		Presets    []presetView
		From, To   string
		Min, Max   string
		FailedOnly bool
		Total      int
		Chart      template.HTML
	}{
		adminBase:  base,
		Row:        row,
		Interval:   c.Spec.Interval.String(),
		Timeout:    c.Spec.Timeout.String(),
		Thresholds: fmt.Sprintf(i18n.T(base.Locale, "admin.thresh_fmt"), c.Spec.FailThreshold, c.Spec.RecoverThreshold),
		Failures:   failureViews(base.Locale, runs, c.Spec.FailThreshold, now),
		Range:      rangeLabel(base.Locale, rng, loc),
		RangeBad:   rng.Bad,
		From:       rng.From.In(loc).Format(localInput),
		To:         rng.To.In(loc).Format(localInput),
		Min:        now.Add(-retention).In(loc).Format(localInput),
		Max:        now.In(loc).Format(localInput),
		FailedOnly: failedOnly,
		Total:      total,
		Chart:      latencyChart(base.Locale, buckets, slices, rng.From, rng.To, warn, bad),
	}
	// A run that marked the check down can be recorded as an incident.
	pageLoc := time.UTC
	if p, err := s.pageByKey(r.Context(), c.PageKey); err == nil && p != nil {
		pageLoc = pageLocation(*p)
	}
	for i, f := range runs {
		if view.Failures[i].Judged {
			view.Failures[i].RecordURL = recordLink(c.PageKey, c.ComponentKey, judge.Major, f.Start, f.End, pageLoc)
		}
	}
	for _, p := range rangePresets(retention) {
		href := "?range=" + p.Key
		if failedOnly {
			href += "&failed=1"
		}
		view.Presets = append(view.Presets, presetView{Label: presetLabel(base.Locale, p), Href: href, Active: rng.Preset == p.Key})
	}
	for _, res := range results {
		rv := resultView{
			At:           res.At.In(loc).Format("2006-01-02 15:04:05"),
			Latency:      fmt.Sprintf("%d ms", res.LatencyMS),
			Detail:       res.Detail,
			LatencyClass: latencyClass(res.LatencyMS, c.Spec),
		}
		switch {
		case res.Skipped:
			rv.Class, rv.Label = "unknown", i18n.T(base.Locale, "admin.skipped")
		case res.OK && res.Slow:
			rv.Class, rv.Label = "slow", i18n.T(base.Locale, "state.slow")
		case res.OK:
			rv.Class, rv.Label = "up", i18n.T(base.Locale, "state.up")
		default:
			rv.Class, rv.Label = "down", i18n.T(base.Locale, "state.down")
		}
		view.Results = append(view.Results, rv)
	}
	s.render(w, http.StatusOK, "admin_check", view)
}

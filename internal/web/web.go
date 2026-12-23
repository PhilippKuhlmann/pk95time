// Package web is the standalone web interface of PK95 Time in PK95 Design (the package of
// ~/code/pk95design, copied unchanged to ui/; Time's own behaviour is static/time.js). It runs only with a password (PK95_UI_PASSWORD or
// PK95_UI_PASSWORD_HASH): login, session and CSRF here, the pages render from the app's own
// API (called in-process with the session) and their actions call the API from the browser
// with the session cookie and the CSRF header. The API token never reaches the browser.
package web

import (
	"bytes"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"io/fs"
	"log/slog"
	"math"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/go-webauthn/webauthn/webauthn"
	"golang.org/x/crypto/bcrypt"
)

//go:embed ui static templates
var files embed.FS

// Config of the interface.
type Config struct {
	Version      string
	User         string // default admin
	Password     string // PK95_UI_PASSWORD
	PasswordHash string // PK95_UI_PASSWORD_HASH (bcrypt), wins over Password
	URL          string // PK95_UI_URL, the interface's HTTPS address; without it no passkeys
	DataDir      string // where the passkeys are kept
	// TrustedProxies is PK95_TRUSTED_PROXIES: IPs or CIDRs whose X-Forwarded-For names the
	// visitor for the login limit; empty: the header is ignored.
	TrustedProxies string
	API            http.Handler
	Sessions       *Sessions
	Now            func() time.Time
	// Demo (PK95_DEMO=1): the demo banner and login hint; passkeys show none and refuse
	// adding (403 "In der Demo nicht möglich.").
	Demo bool
}

// Handler serves the interface and passes everything else to the API.
type Handler struct {
	c        Config
	proxies  []netip.Prefix // see clientAddr
	hash     []byte
	pages    map[string]*template.Template
	login    *template.Template
	assets   http.Handler
	static   http.Handler
	pageList map[string]pageFunc

	etags map[string]string // ETag of each file under /ui/ and /static/

	wa   *webauthn.WebAuthn // nil: passkeys are off
	keys *passkeyStore
}

type navItem struct{ Key, Path, Label, Icon string }

// The menu of Core's Time pages (api.ManifestFor).
var nav = []navItem{
	{"overview", "/", "Übersicht", "home"},
	{"sources", "/sources", "Zeitquellen", "signal"},
	{"clients", "/clients", "Clients", "list"},
	{"client-setup", "/client-setup", "Clients einrichten", "terminal"},
	{"settings", "/settings", "Einstellungen", "cog"},
}

// New checks the configuration and parses the templates.
func New(c Config) (*Handler, error) {
	if c.Password == "" && c.PasswordHash == "" {
		return nil, errors.New("web: no password")
	}
	if c.User == "" {
		c.User = "admin"
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.Sessions == nil {
		c.Sessions = NewSessions(c.Now)
	}
	h := &Handler{c: c, pages: map[string]*template.Template{}, proxies: parseProxies(c.TrustedProxies)}
	if c.PasswordHash != "" {
		if _, err := bcrypt.Cost([]byte(c.PasswordHash)); err != nil {
			return nil, fmt.Errorf("PK95_UI_PASSWORD_HASH is not a bcrypt hash: %w", err)
		}
		h.hash = []byte(c.PasswordHash)
		if c.Password != "" {
			slog.Warn("PK95_UI_PASSWORD_HASH and PK95_UI_PASSWORD are both set: the hash counts")
		}
	}
	icons, err := spriteIcons()
	if err != nil {
		return nil, err
	}
	funcs := h.funcs(icons)
	base, err := template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/partials.html")
	if err != nil {
		return nil, err
	}
	h.pageList = map[string]pageFunc{
		"/": h.overview, "/sources": h.sources, "/clients": h.clients,
		"/client-setup": h.clientSetup, "/settings": h.settings,
	}
	for _, n := range nav {
		t, err := template.Must(base.Clone()).ParseFS(files, "templates/"+n.Key+".html")
		if err != nil {
			return nil, err
		}
		h.pages[n.Key] = t
	}
	if h.pages["account"], err = template.Must(base.Clone()).ParseFS(files, "templates/account.html"); err != nil {
		return nil, err
	}
	if err := h.setupPasskeys(); err != nil {
		return nil, err
	}
	// login and error pages: the sheet of PK95 Design, with the head of layout.html
	if h.login, err = template.New("").Funcs(funcs).ParseFS(files, "templates/layout.html", "templates/login.html"); err != nil {
		return nil, err
	}
	if h.etags, err = assetTags(); err != nil {
		return nil, err
	}
	ui, _ := fs.Sub(files, "ui")
	st, _ := fs.Sub(files, "static")
	h.assets = http.StripPrefix("/ui/", http.FileServerFS(ui))
	h.static = http.StripPrefix("/static/", http.FileServerFS(st))
	return h, nil
}

// spriteIcons: the symbols of ui/icons.svg; {{icon}} refuses others, so a typo fails the page test.
func spriteIcons() (map[string]bool, error) {
	b, err := files.ReadFile("ui/icons.svg")
	if err != nil {
		return nil, err
	}
	icons := map[string]bool{}
	for _, m := range regexp.MustCompile(`<symbol[^>]* id="([a-z0-9-]+)"`).FindAllSubmatch(b, -1) {
		icons[string(m[1])] = true
	}
	if len(icons) == 0 {
		return nil, errors.New("web: no symbols in ui/icons.svg")
	}
	return icons, nil
}

// assetTags: an ETag per embedded file of ui/ and static/, so a request without the version
// (fonts.css loads the fonts, a stale tab) revalidates instead of keeping an old file.
func assetTags() (map[string]string, error) {
	tags := map[string]string{}
	err := fs.WalkDir(files, ".", func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !(strings.HasPrefix(p, "ui/") || strings.HasPrefix(p, "static/")) {
			return err
		}
		b, err := files.ReadFile(p)
		if err != nil {
			return err
		}
		sum := sha256.Sum256(b)
		tags["/"+p] = `"` + hex.EncodeToString(sum[:8]) + `"`
		return nil
	})
	return tags, err
}

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	p := r.URL.Path
	switch {
	case strings.HasPrefix(p, "/ui/") || strings.HasPrefix(p, "/static/"):
		if strings.HasSuffix(p, "/") || (r.Method != http.MethodGet && r.Method != http.MethodHead) {
			http.NotFound(w, r)
			return
		}
		// the pages link ?v=<version>: kept a week; anything else (the fonts of fonts.css)
		// revalidates by its ETag, so an update never shows an old file
		if r.URL.Query().Get("v") == h.c.Version {
			w.Header().Set("Cache-Control", "public, max-age=604800, immutable")
		} else {
			w.Header().Set("Cache-Control", "no-cache")
		}
		if tag := h.etags[p]; tag != "" {
			w.Header().Set("ETag", tag)
		}
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if strings.HasPrefix(p, "/ui/") {
			h.assets.ServeHTTP(w, r)
		} else {
			h.static.ServeHTTP(w, r)
		}
	case p == "/login" && r.Method == http.MethodPost:
		h.handleLogin(w, r)
	case p == "/login" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		if h.c.Sessions.lookup(r) != nil {
			http.Redirect(w, r, "/", http.StatusSeeOther)
			return
		}
		h.renderLogin(w, r, http.StatusOK, "", "", false)
	case p == "/login/passkey/options" && r.Method == http.MethodGet:
		h.passkeyLoginOptions(w, r)
	case p == "/login/passkey" && r.Method == http.MethodPost:
		h.passkeyLogin(w, r)
	case p == "/logout" && r.Method == http.MethodPost:
		h.handleLogout(w, r)
	case p == "/account" && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.servePage(w, r, func(*http.Request) (string, string, any) { return "account", "Passkeys", nil })
	case strings.HasPrefix(p, "/account/"):
		h.account(w, r)
	case h.pageList[p] != nil && (r.Method == http.MethodGet || r.Method == http.MethodHead):
		h.servePage(w, r, h.pageList[p])
	case wantsPage(r):
		h.errorPage(w, r, http.StatusNotFound)
	default:
		h.c.API.ServeHTTP(w, r)
	}
}

// wantsPage: a browser opening a page that does not exist; /api and /core keep answering JSON.
func wantsPage(r *http.Request) bool {
	p := r.URL.Path
	return (r.Method == http.MethodGet || r.Method == http.MethodHead) &&
		!strings.HasPrefix(p, "/api/") && !strings.HasPrefix(p, "/core/") && p != "/api" && p != "/core" &&
		strings.Contains(r.Header.Get("Accept"), "text/html")
}

// errorView: an error page of PK95 Design (site/seiten/fehler*.html).
type errorView struct {
	Version, Title, Text, Href, Button string
	Code, Wait                         int
}

// errorPages: what each error says and the one way on.
var errorPages = map[int]errorView{
	http.StatusForbidden: {Title: "Kein Zugriff", Text: "Diese Seite ist für dein Konto gesperrt.", Href: "/", Button: "Zur Übersicht"},
	http.StatusNotFound: {Title: "Diese Seite gibt es nicht", Text: "Vielleicht ist die Adresse falsch geschrieben. Alle Seiten von PK95 Time erreichst du über die Übersicht.",
		Href: "/", Button: "Zur Übersicht"},
	419: {Title: "Formular abgelaufen", Text: "Das Formular war zu lange offen oder du bist inzwischen abgemeldet. Lade die Seite neu und versuche es noch einmal.",
		Href: "/", Button: "Neu laden"},
	http.StatusTooManyRequests: {Title: "Zu viele Versuche", Text: "Zum Schutz vor fremden Zugriffen ist die Anmeldung kurz gesperrt.", Href: "/login", Button: "Zur Anmeldung"},
	http.StatusInternalServerError: {Title: "Da ist etwas schiefgelaufen", Text: "Der Fehler liegt an PK95 Time, nicht an dir. Kommt er wieder, steht der Grund im Protokoll.",
		Href: "", Button: "Neu laden"},
}

// errorPage writes the error page of code; text replaces the standard text when not empty.
func (h *Handler) errorPage(w http.ResponseWriter, r *http.Request, code int, text ...string) {
	v, ok := errorPages[code]
	if !ok {
		v = errorPages[http.StatusInternalServerError]
	}
	v.Version, v.Code = h.c.Version, code
	if len(text) > 0 && text[0] != "" {
		v.Text = text[0]
	}
	h.writeError(w, r, v)
}

// lockedPage: the 429 page after too many failed logins, its button counts down the wait.
func (h *Handler) lockedPage(w http.ResponseWriter, r *http.Request, wait time.Duration) {
	v := errorPages[http.StatusTooManyRequests]
	v.Version, v.Code = h.c.Version, http.StatusTooManyRequests
	v.Text += " " + lockedMessage(wait)
	v.Wait = int(math.Ceil(wait.Seconds()))
	h.writeError(w, r, v)
}

func (h *Handler) writeError(w http.ResponseWriter, r *http.Request, v errorView) {
	var buf bytes.Buffer
	if err := h.login.ExecuteTemplate(&buf, "error", v); err != nil {
		slog.Error("web: error page", "code", v.Code, "error", err)
		http.Error(w, v.Title, v.Code)
		return
	}
	pageHeaders(w)
	w.WriteHeader(v.Code)
	if r.Method != http.MethodHead {
		_, _ = w.Write(buf.Bytes())
	}
}

func pageHeaders(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "frame-ancestors 'none'")
}

// ---------------------------------------------------------------- login

type loginView struct {
	Version, CSRF, Username, Error string
	Remember, Demo                 bool
}

// renderLogin shows the login form; its CSRF token is the login cookie (double submit).
func (h *Handler) renderLogin(w http.ResponseWriter, r *http.Request, code int, username, msg string, remember bool) {
	token := randomToken()
	setCookie(w, r, loginCookie, token, 3600)
	var buf bytes.Buffer
	if err := h.login.ExecuteTemplate(&buf, "login", loginView{Version: h.c.Version, CSRF: token,
		Username: username, Error: msg, Remember: remember, Demo: h.c.Demo}); err != nil {
		slog.Error("web: login page", "error", err)
		http.Error(w, "Interner Fehler.", http.StatusInternalServerError)
		return
	}
	pageHeaders(w)
	w.WriteHeader(code)
	_, _ = w.Write(buf.Bytes())
}

func (h *Handler) handleLogin(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	if err := r.ParseForm(); err != nil {
		h.renderLogin(w, r, http.StatusBadRequest, "", "Die Anmeldung kann nicht gelesen werden.", false)
		return
	}
	username := strings.TrimSpace(r.PostForm.Get("username"))
	remember := r.PostForm.Get("remember") == "1"
	c, err := r.Cookie(loginCookie)
	if err != nil || !equal(r.PostForm.Get("csrf_token"), c.Value) {
		h.renderLogin(w, r, http.StatusForbidden, username, "Das Formular war abgelaufen. Bitte erneut anmelden.", remember)
		return
	}
	addr := h.clientAddr(r)
	wait, _ := h.c.Sessions.attempt(addr)
	if wait > 0 {
		h.lockedPage(w, r, wait)
		return
	}
	if !h.checkCredentials(username, r.PostForm.Get("password")) {
		slog.Warn("web: failed login", "addr", addr)
		h.renderLogin(w, r, http.StatusUnauthorized, username, "Benutzername oder Passwort ist falsch.", remember)
		return
	}
	h.c.Sessions.succeeded(addr)
	token, ss := h.c.Sessions.create(h.c.User, remember, true)
	setCookie(w, r, sessionCookie, token, ss.cookieAge())
	setCookie(w, r, loginCookie, "", -1)
	http.Redirect(w, r, "/", http.StatusSeeOther)
}

// checkCredentials compares name and password in constant time; both are always checked.
func (h *Handler) checkCredentials(user, password string) bool {
	userOK := equal(user, h.c.User)
	passOK := h.checkPassword(password)
	return userOK && passOK
}

// checkPassword: bcrypt or a constant-time comparison.
func (h *Handler) checkPassword(password string) bool {
	if h.hash != nil {
		return bcrypt.CompareHashAndPassword(h.hash, []byte(password)) == nil
	}
	return equal(password, h.c.Password)
}

func (h *Handler) handleLogout(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, 64<<10)
	_ = r.ParseForm()
	if ss := h.c.Sessions.lookup(r); ss != nil {
		token := r.PostForm.Get("csrf_token")
		if token == "" {
			token = r.Header.Get("X-CSRF-Token")
		}
		if !equal(token, ss.csrf) {
			h.errorPage(w, r, 419)
			return
		}
		h.c.Sessions.end(r)
	}
	setCookie(w, r, sessionCookie, "", -1)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// ---------------------------------------------------------------- pages

// view is what the layout needs; Data is the page's own.
type view struct {
	Title, Active, User, Initials, CSRF, Version string
	Nav                                          []navItem
	Data                                         any
	Demo                                         bool
}

type pageFunc func(r *http.Request) (key, title string, data any)

func (h *Handler) servePage(w http.ResponseWriter, r *http.Request, f pageFunc) {
	ss := h.c.Sessions.lookup(r)
	if ss == nil {
		http.Redirect(w, r, "/login", http.StatusSeeOther)
		return
	}
	key, title, data := f(r)
	initials := []rune(ss.user)
	if len(initials) > 2 {
		initials = initials[:2]
	}
	var buf bytes.Buffer
	err := h.pages[key].ExecuteTemplate(&buf, "layout", view{Title: title, Active: key, User: ss.user,
		Initials: strings.ToUpper(string(initials)), CSRF: ss.csrf, Version: h.c.Version, Nav: nav, Data: data,
		Demo: h.c.Demo})
	if err != nil {
		slog.Error("web: page", "page", key, "error", err)
		h.errorPage(w, r, http.StatusInternalServerError)
		return
	}
	pageHeaders(w)
	_, _ = w.Write(buf.Bytes())
}

// get calls the API in-process with the request's session; the answer lands in v. It returns
// the API's error message ("" on success).
func (h *Handler) get(r *http.Request, path string, q url.Values, v any) string {
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, path, nil)
	if err != nil {
		return "Interner Fehler."
	}
	req.Header.Set("Cookie", r.Header.Get("Cookie"))
	req.Header.Set("Accept", "application/json")
	req.RemoteAddr = r.RemoteAddr
	rec := httptest.NewRecorder()
	h.c.API.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		var e struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(rec.Body.Bytes(), &e) != nil || e.Error == "" {
			e.Error = fmt.Sprintf("Fehler %d.", rec.Code)
		}
		return e.Error
	}
	if err := json.Unmarshal(rec.Body.Bytes(), v); err != nil {
		slog.Error("web: api answer", "path", path, "error", err)
		return "Die Antwort von PK95 Time ist nicht lesbar."
	}
	return ""
}

// ---------------------------------------------------------------- template functions

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case float64:
		return x, true
	case *float64:
		if x == nil {
			return 0, false
		}
		return *x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func (h *Handler) funcs(icons map[string]bool) template.FuncMap {
	return template.FuncMap{
		// icon: a symbol of ui/icons.svg (site/bausteine/symbole.html)
		"icon": func(name string) (template.HTML, error) {
			if !icons[name] {
				return "", fmt.Errorf("icon %q is not in ui/icons.svg", name)
			}
			return template.HTML(`<svg class="pk-icon" aria-hidden="true"><use href="/ui/icons.svg?v=` +
				template.HTMLEscapeString(h.c.Version) + `#` + name + `"/></svg>`), nil
		},
		"badge": badge,
		"ms": func(v any) string {
			f, _ := toFloat(v)
			return ms(f)
		},
		"signedMs": func(v any) string {
			if f, ok := toFloat(v); ok {
				return signedMsOf(f)
			}
			return "–"
		},
		"ppm": func(v any) string {
			if f, ok := toFloat(v); ok {
				return ppm(&f)
			}
			return "–"
		},
		"seconds": func(v any) string {
			f, _ := toFloat(v)
			return seconds(f)
		},
		"lastRx":     lastRx,
		"reachLabel": reachLabel,
		"compact": func(v any) string {
			f, _ := toFloat(v)
			return compact(f)
		},
		"when":     when,
		"ago":      func(v int64) string { return ago(v, h.c.Now()) },
		"leap":     func(v string) string { return orDash(leapLabels[v], v) },
		"chronyd":  func(v string) string { return orDash(chronydStates[v], v) },
		"kind":     func(v string) string { return orDash(kinds[v], v) },
		"family":   func(v string) string { return families[v] },
		"pageLink": func(v string) string { return pageLinks[v] },
		"pagePath": pagePath,
		"json": func(v any) (string, error) {
			b, err := json.Marshal(v)
			return string(b), err
		},
		"join": strings.Join,
		// interval: the distance between a client's requests ("alle 64 s"), "–" without one
		"interval": func(v any) string {
			if f, ok := toFloat(v); ok && f > 0 {
				return "alle " + seconds(f)
			}
			return "–"
		},
		"dict": func(kv ...any) map[string]any {
			m := map[string]any{}
			for i := 0; i+1 < len(kv); i += 2 {
				m[kv[i].(string)] = kv[i+1]
			}
			return m
		},
	}
}

func orDash(label, raw string) string {
	switch {
	case label != "":
		return label
	case raw != "":
		return raw
	}
	return "–"
}

func pagePath(key string) string {
	for _, n := range nav {
		if n.Key == key {
			return n.Path
		}
	}
	return "/"
}

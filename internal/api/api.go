// Package api is the HTTP API of PK95 Time (docs/api.md).
package api

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/events"
	"pk95time/internal/monitor"
	"pk95time/internal/store"
)

const (
	minTokenLen = 32
	maxBody     = 1 << 20
)

// Prober tests a time server (chrony.Prober; a fake in tests).
type Prober interface {
	Probe(ctx context.Context, address string, nts bool) chrony.ProbeResult
}

// Deps are the API's collaborators.
type Deps struct {
	Version  string
	CoreMode bool
	Token    string // PK95_CORE_TOKEN in Core mode, PK95TIME_TOKEN standalone
	Store    *store.Store
	Monitor  *monitor.Monitor
	Prober   Prober
	Now      func() time.Time
	// Session lets the web interface (internal/web) call /api/* with its session cookie
	// instead of the token; nil without the interface. /core/* always needs the token.
	Session SessionAuth
}

// SessionAuth checks the session of the web interface.
type SessionAuth interface {
	// Authorize reports whether r carries a valid session and, for a state-changing
	// method, the session's CSRF token in X-CSRF-Token.
	Authorize(r *http.Request) (signedIn, csrfOK bool)
}

// API serves the routes.
type API struct {
	d         Deps
	tokenHash [32]byte
	tokenOK   bool
	mux       *http.ServeMux
	patterns  []string // see Routes

	rlMu      sync.Mutex
	rateLimit map[string]time.Time
	srcMu     sync.Mutex // serialises source changes (uniqueness checks)
}

// New builds the handler.
func New(d Deps) *API {
	if d.Now == nil {
		d.Now = time.Now
	}
	a := &API{d: d, mux: http.NewServeMux(), rateLimit: map[string]time.Time{}}
	if len(d.Token) >= minTokenLen {
		a.tokenHash = sha256.Sum256([]byte(d.Token))
		a.tokenOK = true
	}
	a.routes()
	return a
}

// Routes lists the registered routes as "METHOD /path/{param}".
func (a *API) Routes() []string { return append([]string(nil), a.patterns...) }

func (a *API) routes() {
	m := a.mux
	handle := func(pattern string, h http.HandlerFunc) {
		a.patterns = append(a.patterns, pattern)
		m.HandleFunc(pattern, h)
	}
	handle("GET /core/health", a.handleHealth)
	handle("GET /core/manifest", a.auth(a.handleManifest))
	handle("POST /core/backup/prepare", a.auth(a.noBody(a.handleBackupPrepare)))

	handle("GET /api/status", a.apiAuth(a.handleStatus))
	handle("GET /api/dashboard", a.apiAuth(a.handleDashboard))

	handle("GET /api/network", a.apiAuth(a.handleNetwork))
	handle("PUT /api/network", a.apiAuth(a.handleNetworkUpdate))
	handle("DELETE /api/network", a.apiAuth(a.noBody(a.handleNetworkDelete)))
	handle("GET /api/network/check", a.apiAuth(a.handleNetworkCheck))

	handle("GET /api/sources", a.apiAuth(a.handleSources))
	handle("POST /api/sources", a.apiAuth(a.handleSourceCreate))
	handle("GET /api/sources/presets", a.apiAuth(a.handlePresets))
	handle("POST /api/sources/test", a.apiAuth(a.handleSourceTest))
	handle("GET /api/sources/{id}", a.apiAuth(a.handleSource))
	handle("PUT /api/sources/{id}", a.apiAuth(a.handleSourceUpdate))
	handle("DELETE /api/sources/{id}", a.apiAuth(a.noBody(a.handleSourceDelete)))

	handle("GET /api/server", a.apiAuth(a.handleServer))
	handle("PUT /api/server", a.apiAuth(a.handleServerUpdate))

	handle("GET /api/clients", a.apiAuth(a.handleClients))
	handle("DELETE /api/clients", a.apiAuth(a.noBody(a.handleClientsClear)))

	handle("GET /api/stats", a.apiAuth(a.handleStats))
	handle("GET /api/client-setup", a.apiAuth(a.handleClientSetup))

	handle("GET /api/settings", a.apiAuth(a.handleSettings))
	handle("PUT /api/settings", a.apiAuth(a.handleSettingsUpdate))

	m.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		writeError(w, http.StatusNotFound, "Nicht gefunden.")
	})
}

// ServeHTTP adds the body limit and an access log without query strings.
func (a *API) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxBody)
	rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
	start := time.Now()
	a.mux.ServeHTTP(rec, r)
	if r.URL.Path != "/core/health" {
		slog.Debug("http", "method", r.Method, "path", r.URL.Path, "status", rec.status, "ms", time.Since(start).Milliseconds())
	}
}

type statusRecorder struct {
	http.ResponseWriter
	status int
}

func (s *statusRecorder) WriteHeader(code int) {
	s.status = code
	s.ResponseWriter.WriteHeader(code)
}

// validBearer compares in constant time (over SHA-256, so the length does not leak).
func (a *API) validBearer(r *http.Request) bool {
	scheme, token, ok := strings.Cut(r.Header.Get("Authorization"), " ")
	if !ok || !strings.EqualFold(scheme, "Bearer") {
		return false
	}
	token = strings.TrimSpace(token)
	got := sha256.Sum256([]byte(token))
	match := subtle.ConstantTimeCompare(got[:], a.tokenHash[:]) == 1
	return match && a.tokenOK && len(token) >= minTokenLen
}

func (a *API) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !a.validBearer(r) {
			w.Header().Set("WWW-Authenticate", `Bearer realm="pk95time"`)
			writeError(w, http.StatusUnauthorized, "Nicht angemeldet.")
			return
		}
		h(w, r)
	}
}

// apiAuth admits the token or, with the web interface, its session; a state-changing
// request with a session also needs the CSRF header.
func (a *API) apiAuth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.validBearer(r) {
			h(w, r)
			return
		}
		if a.d.Session != nil {
			signedIn, csrfOK := a.d.Session.Authorize(r)
			switch {
			case signedIn && (safeMethod(r.Method) || csrfOK):
				h(w, r)
				return
			case signedIn:
				writeError(w, http.StatusForbidden, "Die Sitzung ist abgelaufen oder das Formular veraltet. Bitte die Seite neu laden.")
				return
			}
		}
		w.Header().Set("WWW-Authenticate", `Bearer realm="pk95time"`)
		writeError(w, http.StatusUnauthorized, "Nicht angemeldet.")
	}
}

func safeMethod(m string) bool { return m == http.MethodGet || m == http.MethodHead }

// noBody accepts routes without payload: no body, {} or [].
func (a *API) noBody(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		b, err := io.ReadAll(r.Body)
		if err != nil {
			tooLarge(w, err)
			return
		}
		switch strings.TrimSpace(string(b)) {
		case "", "{}", "[]":
		default:
			writeError(w, http.StatusBadRequest, "Diese Anfrage erwartet keinen Inhalt.")
			return
		}
		h(w, r)
	}
}

func tooLarge(w http.ResponseWriter, err error) {
	var mbe *http.MaxBytesError
	if errors.As(err, &mbe) {
		writeError(w, http.StatusRequestEntityTooLarge, "Die Anfrage ist zu groß (höchstens 1 MiB).")
		return
	}
	writeError(w, http.StatusBadRequest, "Die Anfrage kann nicht gelesen werden.")
}

// decode reads a JSON body into v (fields that are present overwrite v). false: an error
// answer was written.
func decode(w http.ResponseWriter, r *http.Request, v any) bool {
	b, err := io.ReadAll(r.Body)
	if err != nil {
		tooLarge(w, err)
		return false
	}
	if len(bytes.TrimSpace(b)) == 0 {
		writeError(w, http.StatusBadRequest, "Inhalt fehlt.")
		return false
	}
	if mt, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); mt != "application/json" {
		writeError(w, http.StatusUnsupportedMediaType, "Bitte Content-Type: application/json senden.")
		return false
	}
	if err := json.Unmarshal(b, v); err != nil {
		var te *json.UnmarshalTypeError
		if errors.As(err, &te) && te.Field != "" {
			writeFields(w, map[string]string{te.Field: "Falscher Typ."})
			return false
		}
		writeError(w, http.StatusBadRequest, "Ungültiges JSON.")
		return false
	}
	return true
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

func writeFields(w http.ResponseWriter, fields map[string]string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]any{"error": "Bitte Eingaben prüfen.", "fields": fields})
}

func pathID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		writeError(w, http.StatusNotFound, "Nicht gefunden.")
		return 0, false
	}
	return id, true
}

func internalError(w http.ResponseWriter, err error) {
	slog.Error("api", "error", err)
	writeError(w, http.StatusInternalServerError, "Interner Fehler.")
}

// limited enforces one call per key and interval; false: 429 written.
func (a *API) limited(w http.ResponseWriter, key string, every time.Duration) bool {
	a.rlMu.Lock()
	defer a.rlMu.Unlock()
	now := a.d.Now()
	if last, ok := a.rateLimit[key]; ok && now.Sub(last) < every {
		writeError(w, http.StatusTooManyRequests, "Bitte kurz warten und erneut versuchen.")
		return false
	}
	a.rateLimit[key] = now
	return true
}

// ---------------------------------------------------------------- Core routes

// Manifest is the answer of GET /core/manifest.
type Manifest struct {
	ID           string     `json:"id"`
	Name         string     `json:"name"`
	Version      string     `json:"version"`
	Protocol     int        `json:"protocol"`
	Icon         string     `json:"icon"`
	Menu         []MenuItem `json:"menu"`
	Capabilities []string   `json:"capabilities"`
	Events       []string   `json:"events"`
}

// MenuItem is one page in Core's sidebar.
type MenuItem struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Icon  string `json:"icon"`
}

// ManifestFor returns the manifest of a version.
func ManifestFor(version string) Manifest {
	return Manifest{
		ID: "time", Name: "PK95 Time", Version: version, Protocol: 1, Icon: "clock",
		Menu: []MenuItem{
			{Key: "overview", Label: "Übersicht", Icon: "clock"},
			{Key: "sources", Label: "Zeitquellen", Icon: "signal"},
			{Key: "clients", Label: "Clients", Icon: "list"},
			{Key: "client-setup", Label: "Clients einrichten", Icon: "info"},
			{Key: "settings", Label: "Einstellungen", Icon: "cog"},
		},
		Capabilities: []string{"events", "backup"},
		Events:       events.All,
	}
}

func (a *API) handleHealth(w http.ResponseWriter, _ *http.Request) {
	if err := a.d.Store.Ping(); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]any{"ok": false, "version": a.d.Version,
			"error": "Datenbank antwortet nicht."})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "version": a.d.Version,
		"state": a.d.Monitor.Status().Server.State})
}

func (a *API) handleManifest(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, ManifestFor(a.d.Version))
}

func (a *API) handleBackupPrepare(w http.ResponseWriter, _ *http.Request) {
	if err := a.d.Monitor.BackupPrepare(); err != nil {
		internalError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

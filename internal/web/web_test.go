package web

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"pk95time/internal/api"
	"pk95time/internal/chrony"
	"pk95time/internal/monitor"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

const (
	apiToken = "0123456789abcdef0123456789abcdef0123456789abcdef"
	password = "beispiel-passwort"
)

// ---------------------------------------------------------------- the real API with fakes

type fakeNet struct{ present map[netip.Addr]bool }

func (f *fakeNet) Info() (netcfg.Info, error) {
	return netcfg.Info{Interface: "eth0", Own4: netip.MustParsePrefix("192.0.2.10/24"),
		Subnet4: netip.MustParsePrefix("192.0.2.0/24"), HostIPs: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}, nil
}
func (f *fakeNet) Defaults(context.Context, string, []netip.Addr, bool, []netip.Addr) netcfg.Defaults {
	return netcfg.Defaults{Interface: "eth0", Subnet4: "192.0.2.0/24", Prefixes6: []string{}, HostIPs: []string{"192.0.2.10"},
		IPv4: "192.0.2.123", IPv4Source: "probe"}
}
func (f *fakeNet) Check(_ context.Context, ip, _ string, _ []netip.Addr) netcfg.CheckResult {
	return netcfg.CheckResult{IP: ip, OK: true}
}
func (f *fakeNet) Conflict(context.Context, string, netip.Addr) (string, bool) { return "", false }
func (f *fakeNet) Present(a netip.Addr) bool                                   { return f.present[a] }
func (f *fakeNet) Ensure(_ context.Context, _ string, a netip.Addr, _ int) error {
	f.present[a] = true
	return nil
}
func (f *fakeNet) Remove(context.Context, string, netip.Addr, int) error { return nil }
func (f *fakeNet) Listening(netip.Addr) bool                             { return true }
func (f *fakeNet) PortFree(netip.Addr) (bool, error)                     { return true, nil }
func (f *fakeNet) ForeignPort123(netip.Addr, bool) bool                  { return false }

type noChrony struct{}

func (noChrony) Run(context.Context, ...string) ([]byte, error) { return nil, fmt.Errorf("no chronyd") }

type noProber struct{}

func (noProber) Probe(context.Context, string, bool) chrony.ProbeResult {
	return chrony.ProbeResult{OK: true, Address: "203.0.113.40", Stratum: 2}
}

// newServer: the interface in front of the real API (test store, no chronyd), user "admin".
func newServer(t *testing.T, cfg Config) *httptest.Server {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	now := func() time.Time { return time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC) }
	mon, err := monitor.New(monitor.Options{Store: st, Net: &fakeNet{present: map[netip.Addr]bool{}},
		Chrony: chrony.Client{R: noChrony{}}, Paths: chrony.NewPaths(dir, filepath.Join(dir, "run")), Now: now})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Sessions == nil {
		cfg.Sessions = NewSessions(nil)
	}
	cfg.API = api.New(api.Deps{Version: "1.0.0", Token: apiToken, Store: st, Monitor: mon, Prober: noProber{},
		Session: cfg.Sessions, Now: now})
	if cfg.Version == "" {
		cfg.Version = "1.0.0"
	}
	h, err := New(cfg)
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	return srv
}

// browser: a client with cookies that does not follow redirects
func browser(t *testing.T) *http.Client {
	jar, _ := cookiejar.New(nil)
	return &http.Client{Jar: jar, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}

var csrfField = regexp.MustCompile(`name="csrf_token" value="([^"]+)"`)
var csrfMeta = regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)"`)

func fetch(t *testing.T, c *http.Client, method, u string, body io.Reader, header map[string]string) (int, string, http.Header) {
	t.Helper()
	req, _ := http.NewRequest(method, u, body)
	for k, v := range header {
		req.Header.Set(k, v)
	}
	resp, err := c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw), resp.Header
}

func match(t *testing.T, re *regexp.Regexp, body string) string {
	t.Helper()
	m := re.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("%s not in page:\n%.2000s", re, body)
	}
	return m[1]
}

// login: the form, then POST; returns the status
func login(t *testing.T, c *http.Client, base, user, pass string) (int, string) {
	t.Helper()
	_, page, _ := fetch(t, c, "GET", base+"/login", nil, nil)
	form := url.Values{"csrf_token": {match(t, csrfField, page)}, "username": {user}, "password": {pass}}
	code, body, _ := fetch(t, c, "POST", base+"/login", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	return code, body
}

// ---------------------------------------------------------------- tests

func TestOffWithoutPassword(t *testing.T) {
	if _, err := New(Config{API: http.NotFoundHandler()}); err == nil {
		t.Fatal("New without a password must fail")
	}
	if _, err := New(Config{API: http.NotFoundHandler(), PasswordHash: "kein-hash"}); err == nil {
		t.Fatal("a hash that is no bcrypt hash must fail")
	}
}

func TestLogin(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)

	// without a session: the pages lead to the login, the API stays closed
	code, _, h := fetch(t, c, "GET", srv.URL+"/", nil, nil)
	if code != http.StatusSeeOther || h.Get("Location") != "/login" {
		t.Fatalf("/ without session: %d %s", code, h.Get("Location"))
	}
	if code, _, _ := fetch(t, c, "GET", srv.URL+"/api/status", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("/api/status without session: %d", code)
	}

	if code, body := login(t, c, srv.URL, "admin", "falsch"); code != http.StatusUnauthorized || !strings.Contains(body, "Benutzername oder Passwort ist falsch.") {
		t.Fatalf("wrong password: %d", code)
	}
	if code, _ := login(t, c, srv.URL, "root", password); code != http.StatusUnauthorized {
		t.Fatalf("wrong user: %d", code)
	}
	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	code, page, h := fetch(t, c, "GET", srv.URL+"/", nil, nil)
	if code != http.StatusOK || !strings.Contains(page, "Übersicht") || h.Get("X-Frame-Options") != "DENY" {
		t.Fatalf("overview after login: %d", code)
	}
	// the API with the session cookie, read only without the CSRF header
	if code, _, _ := fetch(t, c, "GET", srv.URL+"/api/status", nil, nil); code != http.StatusOK {
		t.Fatalf("/api/status with session: %d", code)
	}
	// logout with the token ends the session
	form := url.Values{"csrf_token": {match(t, csrfField, page)}}
	code, _, h = fetch(t, c, "POST", srv.URL+"/logout", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if code != http.StatusSeeOther || h.Get("Location") != "/login" {
		t.Fatalf("logout: %d %s", code, h.Get("Location"))
	}
	if code, _, _ := fetch(t, c, "GET", srv.URL+"/api/status", nil, nil); code != http.StatusUnauthorized {
		t.Fatalf("/api/status after logout: %d", code)
	}
}

func TestLoginWithHash(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte(password), bcrypt.MinCost)
	srv := newServer(t, Config{User: "zeit", PasswordHash: string(hash), Password: "wird-ignoriert"})
	if code, _ := login(t, browser(t), srv.URL, "zeit", "wird-ignoriert"); code != http.StatusUnauthorized {
		t.Fatalf("the plain password must not count next to a hash: %d", code)
	}
	if code, _ := login(t, browser(t), srv.URL, "zeit", password); code != http.StatusSeeOther {
		t.Fatalf("login with hash: %d", code)
	}
}

func TestLoginLockout(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)
	for i := range loginFailures {
		if code, _ := login(t, c, srv.URL, "admin", "falsch"); code != http.StatusUnauthorized {
			t.Fatalf("failure %d: %d", i+1, code)
		}
	}
	code, body := login(t, c, srv.URL, "admin", password)
	if code != http.StatusTooManyRequests || !strings.Contains(body, "Zu viele Fehlversuche") {
		t.Fatalf("after %d failures: %d", loginFailures, code)
	}
}

func TestCSRF(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)

	// login without the form token (or with another one) is refused
	fetch(t, c, "GET", srv.URL+"/login", nil, nil)
	form := url.Values{"csrf_token": {"falsch"}, "username": {"admin"}, "password": {password}}
	code, body, _ := fetch(t, c, "POST", srv.URL+"/login", strings.NewReader(form.Encode()),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	if code != http.StatusForbidden || !strings.Contains(body, "Das Formular war abgelaufen") {
		t.Fatalf("login with a wrong token: %d", code)
	}

	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	_, page, _ := fetch(t, c, "GET", srv.URL+"/settings", nil, nil)
	token := match(t, csrfMeta, page)
	put := func(header map[string]string) int {
		h := map[string]string{"Content-Type": "application/json"}
		for k, v := range header {
			h[k] = v
		}
		code, _, _ := fetch(t, c, "PUT", srv.URL+"/api/settings", strings.NewReader(`{"stats_days":30}`), h)
		return code
	}
	if code := put(nil); code != http.StatusForbidden {
		t.Fatalf("PUT with session, without X-CSRF-Token: %d", code)
	}
	if code := put(map[string]string{"X-CSRF-Token": "falsch"}); code != http.StatusForbidden {
		t.Fatalf("PUT with a wrong X-CSRF-Token: %d", code)
	}
	if code := put(map[string]string{"X-CSRF-Token": token}); code != http.StatusOK {
		t.Fatalf("PUT with X-CSRF-Token: %d", code)
	}
	// the bearer token still works without a session
	if code, _, _ := fetch(t, http.DefaultClient, "PUT", srv.URL+"/api/settings", strings.NewReader(`{"stats_days":31}`),
		map[string]string{"Content-Type": "application/json", "Authorization": "Bearer " + apiToken}); code != http.StatusOK {
		t.Fatalf("PUT with bearer token: %d", code)
	}

	// logout without the token does not end the session: the page "Formular abgelaufen" (419)
	if code, body, _ := fetch(t, c, "POST", srv.URL+"/logout", nil, nil); code != 419 || !strings.Contains(body, `data-error-page="419"`) {
		t.Fatalf("logout without token: %d", code)
	}
	if code, _, _ := fetch(t, c, "GET", srv.URL+"/api/status", nil, nil); code != http.StatusOK {
		t.Fatalf("session after a refused logout: %d", code)
	}
}

func TestPages(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)
	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	for path, want := range map[string][]string{
		"/":             {"<h1", "Übersicht", "Zeitserver einrichten", "data-network-form", "192.0.2.123", "Abweichung im Zeitverlauf"},
		"/sources":      {"Zeitquellen", "Zeitquelle hinzufügen", "data-create-source"},
		"/clients":      {"Clients", "Anfragen im Zeitverlauf", "Zähler zurücksetzen", "In diesem Zeitraum hat kein Client gefragt."},
		"/client-setup": {"Clients einrichten", "Der Zeitserver antwortet noch nicht"},
		"/settings":     {"Einstellungen", "Netzwerk", "Zeitserver und Zugriff", "Ratenlimit", "Rückfallebene ohne Zeitquelle", "Meldungen und Statistik"},
	} {
		code, page, _ := fetch(t, c, "GET", srv.URL+path, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d\n%.1000s", path, code, page)
		}
		for _, w := range want {
			if !strings.Contains(page, w) {
				t.Errorf("%s: %q missing", path, w)
			}
		}
		if strings.Contains(page, apiToken) {
			t.Fatalf("%s: the API token is in the page", path)
		}
	}

	// the network is set: the settings show the address and the DNS name
	_, page, _ := fetch(t, c, "GET", srv.URL+"/settings", nil, nil)
	code, _, _ := fetch(t, c, "PUT", srv.URL+"/api/network",
		strings.NewReader(`{"ip_mode":"managed","ipv4":"192.0.2.123","ipv6":"","dns_name":"zeit.muster.internal"}`),
		map[string]string{"Content-Type": "application/json", "X-CSRF-Token": match(t, csrfMeta, page)})
	if code != http.StatusOK {
		t.Fatalf("PUT /api/network: %d", code)
	}
	_, page, _ = fetch(t, c, "GET", srv.URL+"/settings", nil, nil)
	for _, w := range []string{"192.0.2.123", "Adresse ändern", "zeit.muster.internal"} {
		if !strings.Contains(page, w) {
			t.Errorf("/settings after the network: %q missing", w)
		}
	}

	// assets: with the version kept a week, without it (the fonts of fonts.css) revalidated by ETag
	for _, p := range []string{"/ui/fonts.css", "/ui/tokens.css", "/ui/components.css", "/ui/pk95-ui.js", "/ui/theme.js",
		"/ui/icons.svg", "/static/time.js", "/static/time.css"} {
		code, _, h := fetch(t, c, "GET", srv.URL+p+"?v=1.0.0", nil, nil)
		if code != http.StatusOK || !strings.Contains(h.Get("Cache-Control"), "max-age=604800") || h.Get("ETag") == "" {
			t.Errorf("%s: %d %q %q", p, code, h.Get("Cache-Control"), h.Get("ETag"))
		}
		if !strings.Contains(page, p+"?v=") && p != "/ui/icons.svg" {
			t.Errorf("%s is not linked with the version", p)
		}
	}
	code, _, h := fetch(t, c, "GET", srv.URL+"/ui/fonts/SpaceGrotesk-Regular.woff2", nil, nil)
	if code != http.StatusOK || h.Get("Cache-Control") != "no-cache" || h.Get("ETag") == "" {
		t.Errorf("font without version: %d %q %q", code, h.Get("Cache-Control"), h.Get("ETag"))
	}
	if code, _, _ := fetch(t, c, "GET", srv.URL+"/ui/fonts/SpaceGrotesk-Regular.woff2", nil, map[string]string{"If-None-Match": h.Get("ETag")}); code != http.StatusNotModified {
		t.Errorf("revalidating the font: %d", code)
	}
}

// TestDemo: the PK95:DEMO blocks appear only in the demo; passkeys show none and refuse the rest.
func TestDemo(t *testing.T) {
	banner, hint := "data-demo-banner", "data-demo-login"
	for _, demo := range []bool{false, true} {
		srv := newServer(t, Config{Password: password, Demo: demo, URL: "https://zeit.example.com", DataDir: t.TempDir()})
		c := browser(t)
		_, page, _ := fetch(t, c, "GET", srv.URL+"/login", nil, nil)
		if strings.Contains(page, hint) != demo || strings.Contains(page, "pk95-demo-2026") != demo {
			t.Fatalf("demo %v: login hint wrong:\n%.3000s", demo, page)
		}
		if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
			t.Fatalf("login: %d", code)
		}
		for _, p := range []string{"/", "/sources", "/clients", "/client-setup", "/settings", "/account"} {
			_, page, _ := fetch(t, c, "GET", srv.URL+p, nil, nil)
			if strings.Contains(page, banner) != demo {
				t.Fatalf("demo %v: %s: banner wrong", demo, p)
			}
		}
		if !demo {
			continue
		}
		_, page, _ = fetch(t, c, "GET", srv.URL+"/", nil, nil)
		h := map[string]string{"X-CSRF-Token": match(t, csrfMeta, page), "Content-Type": "application/json"}
		if code, body, _ := fetch(t, c, "GET", srv.URL+"/account/passkeys", nil, nil); code != http.StatusOK || strings.TrimSpace(body) != "[]" {
			t.Fatalf("passkey list: %d %s", code, body)
		}
		for _, r := range []struct{ method, path, body string }{
			{"GET", "/account/passkeys/options", ""},
			{"POST", "/account/confirm", `{"password":"` + password + `"}`},
			{"POST", "/account/passkeys", `{"name":"x"}`},
			{"DELETE", "/account/passkeys/abc", ""},
		} {
			code, body, _ := fetch(t, c, r.method, srv.URL+r.path, strings.NewReader(r.body), h)
			if code != http.StatusForbidden || strings.TrimSpace(body) != `{"error":"In der Demo nicht möglich."}` {
				t.Errorf("%s %s: %d %s", r.method, r.path, code, body)
			}
		}
		if code, _, _ := fetch(t, c, "GET", srv.URL+"/login/passkey/options", nil, nil); code != http.StatusNotFound {
			t.Errorf("passkey login in the demo: %d", code)
		}
	}
}

// TestClientAddr: X-Forwarded-For counts only from PK95_TRUSTED_PROXIES, read from the right.
func TestClientAddr(t *testing.T) {
	const list = "192.0.2.10, 198.51.100.0/24,::ffff:192.0.2.20, 2001:db8:1::/48, kein-proxy, 192.0.2.0/99,"
	if n := len(parseProxies(list)); n != 4 {
		t.Fatalf("%d proxies, the invalid entries are ignored", n)
	}
	for _, c := range []struct {
		name, proxies, peer string
		xff                 []string
		want                string
	}{
		{"no list: the header is ignored", "", "192.0.2.10:5000", []string{"203.0.113.7"}, "192.0.2.10"},
		{"loopback is not trusted by itself", "", "127.0.0.1:5000", []string{"203.0.113.7"}, "127.0.0.1"},
		{"only invalid entries", "kein-proxy", "192.0.2.10:5000", []string{"203.0.113.7"}, "192.0.2.10"},
		{"untrusted peer, forged header", list, "192.0.2.11:5000", []string{"203.0.113.7"}, "192.0.2.11"},
		{"trusted peer", list, "192.0.2.10:5000", []string{"203.0.113.7"}, "203.0.113.7"},
		{"forged left part", list, "192.0.2.10:5000", []string{"192.0.2.99, 203.0.113.7"}, "203.0.113.7"},
		{"forged with a proxy's address", list, "192.0.2.10:5000", []string{"192.0.2.10, 203.0.113.7"}, "203.0.113.7"},
		{"garbage on the left is not reached", list, "192.0.2.10:5000", []string{"quatsch, 203.0.113.7"}, "203.0.113.7"},
		{"two proxies", list, "192.0.2.10:5000", []string{"203.0.113.7, 198.51.100.4"}, "203.0.113.7"},
		{"two header lines", list, "192.0.2.10:5000", []string{"192.0.2.99", "203.0.113.7"}, "203.0.113.7"},
		{"no header", list, "192.0.2.10:5000", nil, "192.0.2.10"},
		{"empty header", list, "192.0.2.10:5000", []string{""}, "192.0.2.10"},
		{"invalid header", list, "192.0.2.10:5000", []string{"203.0.113.7, unknown"}, "192.0.2.10"},
		{"invalid behind a second proxy", list, "192.0.2.10:5000", []string{"unknown, 198.51.100.4"}, "192.0.2.10"},
		{"IPv4-mapped peer", list, "[::ffff:192.0.2.10]:5000", []string{"203.0.113.7"}, "203.0.113.7"},
		{"IPv4-mapped entry", list, "192.0.2.20:5000", []string{"::ffff:203.0.113.7"}, "203.0.113.7"},
		{"IPv6", list, "[2001:db8:1::5]:5000", []string{"2001:db8:2::7"}, "2001:db8:2::7"},
	} {
		h := &Handler{proxies: parseProxies(c.proxies)}
		r := httptest.NewRequest("POST", "/login", nil)
		r.RemoteAddr = c.peer
		for _, v := range c.xff {
			r.Header.Add("X-Forwarded-For", v)
		}
		if got := h.clientAddr(r); got != c.want {
			t.Errorf("%s: %s, want %s", c.name, got, c.want)
		}
	}
}

// from sends every request with X-Forwarded-For, as a proxy on 127.0.0.1 would.
type from string

func (f from) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("X-Forwarded-For", string(f))
	return http.DefaultTransport.RoundTrip(r)
}

func TestLoginLockoutBehindProxy(t *testing.T) {
	for _, c := range []struct {
		proxies string
		other   int // the login of another visitor after the first one is locked out
	}{{"127.0.0.1", http.StatusSeeOther}, {"", http.StatusTooManyRequests}} {
		srv := newServer(t, Config{Password: password, TrustedProxies: c.proxies})
		first, other := browser(t), browser(t)
		first.Transport, other.Transport = from("203.0.113.7"), from("203.0.113.8")
		for range loginFailures {
			login(t, first, srv.URL, "admin", "falsch")
		}
		// a forged left part does not help the first visitor
		first.Transport = from("192.0.2.99, 203.0.113.7")
		if code, _ := login(t, first, srv.URL, "admin", password); code != http.StatusTooManyRequests {
			t.Errorf("proxies %q: the first visitor is not locked out: %d", c.proxies, code)
		}
		if code, _ := login(t, other, srv.URL, "admin", password); code != c.other {
			t.Errorf("proxies %q: the other visitor: %d, want %d", c.proxies, code, c.other)
		}
	}
}

// TestLoginDrawing: the login page shows Time's drawing for the light and the dark theme, and
// both files are served without a login.
func TestLoginDrawing(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)
	_, page, _ := fetch(t, c, "GET", srv.URL+"/login", nil, nil)
	srcs := regexp.MustCompile(`<img class="pk-sheetpage__plan[^"]*" src="(/ui/plans/[^"]+)"`).FindAllStringSubmatch(page, -1)
	if len(srcs) != 2 || !strings.HasPrefix(srcs[0][1], "/ui/plans/time.svg?v=") ||
		!strings.HasPrefix(srcs[1][1], "/ui/plans/time-dark.svg?v=") {
		t.Fatalf("drawings on the login page: %v", srcs)
	}
	for _, s := range srcs {
		code, body, h := fetch(t, c, "GET", srv.URL+s[1], nil, nil)
		if code != http.StatusOK || h.Get("Content-Type") != "image/svg+xml" || !strings.HasPrefix(body, "<svg ") {
			t.Errorf("%s: %d %s %.40s", s[1], code, h.Get("Content-Type"), body)
		}
	}
	plans, err := files.ReadDir("ui/plans")
	if err != nil || len(plans) != 2 {
		t.Errorf("only Time's own drawings are shipped: %v %v", plans, err)
	}
}

// Logins sent at the same moment count before the slow password check, so they cannot get past
// the limit together; correct passwords use up nothing.
func TestLoginLockoutConcurrent(t *testing.T) {
	hash, _ := bcrypt.GenerateFromPassword([]byte(password), 6) // slow enough that the requests overlap
	srv := newServer(t, Config{PasswordHash: string(hash)})
	const n = 20
	codes := make(chan int, n)
	var wg sync.WaitGroup
	for range n {
		c := browser(t)
		_, page, _ := fetch(t, c, "GET", srv.URL+"/login", nil, nil)
		form := url.Values{"csrf_token": {match(t, csrfField, page)}, "username": {"admin"}, "password": {"falsch"}}
		wg.Add(1)
		go func() {
			defer wg.Done()
			code, _, _ := fetch(t, c, "POST", srv.URL+"/login", strings.NewReader(form.Encode()),
				map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
			codes <- code
		}()
	}
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[http.StatusUnauthorized] != loginFailures || count[http.StatusTooManyRequests] != n-loginFailures {
		t.Fatalf("answers: %v, want %d checked passwords", count, loginFailures)
	}
}

func TestCorrectPasswordUsesNoAttempts(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	for i := range 2 * loginFailures {
		if code, _ := login(t, browser(t), srv.URL, "admin", password); code != http.StatusSeeOther {
			t.Fatalf("login %d: %d", i+1, code)
		}
	}
	c := browser(t)
	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatal("login")
	}
	_, page, _ := fetch(t, c, "GET", srv.URL+"/account", nil, nil)
	h := map[string]string{"Content-Type": "application/json", "X-CSRF-Token": match(t, csrfMeta, page)}
	for i := range 2 * loginFailures {
		if code, body, _ := fetch(t, c, "POST", srv.URL+"/account/confirm", strings.NewReader(`{"password":"`+password+`"}`), h); code != http.StatusNoContent {
			t.Fatalf("confirm %d: %d %s", i+1, code, body)
		}
	}
	// wrong ones still count: four, then the correct one, then one more wrong is the fifth
	for range loginFailures - 1 {
		fetch(t, c, "POST", srv.URL+"/account/confirm", strings.NewReader(`{"password":"falsch"}`), h)
	}
	fetch(t, c, "POST", srv.URL+"/account/confirm", strings.NewReader(`{"password":"`+password+`"}`), h)
	fetch(t, c, "POST", srv.URL+"/account/confirm", strings.NewReader(`{"password":"falsch"}`), h)
	if code, _, _ := fetch(t, c, "POST", srv.URL+"/account/confirm", strings.NewReader(`{"password":"`+password+`"}`), h); code != http.StatusTooManyRequests {
		t.Errorf("after %d wrong passwords: %d", loginFailures, code)
	}
}

// TestDesignOnly: every page, the login and the error pages use PK95 Design alone: nothing of the
// old kit (pk95.css, pk95.js, icons.json, Tailwind classes, Alpine) and no colour as a hex value.
func TestDesignOnly(t *testing.T) {
	for _, old := range []string{"ui/pk95.css", "ui/pk95.js", "ui/icons.json"} {
		if _, err := files.Open(old); err == nil {
			t.Errorf("%s of the old kit is still there", old)
		}
	}
	for _, want := range []string{"ui/pk95-ui.js", "ui/components.css", "ui/tokens.css", "ui/fonts.css", "ui/icons.svg", "ui/theme.js"} {
		if _, err := files.Open(want); err != nil {
			t.Errorf("%s of PK95 Design is missing", want)
		}
	}

	srv := newServer(t, Config{Password: password, Demo: true})
	c := browser(t)
	pages := map[string]string{}
	_, pages["/login"], _ = fetch(t, c, "GET", srv.URL+"/login", nil, nil)
	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	for _, p := range []string{"/", "/sources", "/clients", "/client-setup", "/settings", "/account"} {
		code, page, _ := fetch(t, c, "GET", srv.URL+p, nil, nil)
		if code != http.StatusOK {
			t.Fatalf("%s: %d", p, code)
		}
		pages[p] = page
	}
	_, pages["404"], _ = fetch(t, c, "GET", srv.URL+"/gibt-es-nicht", nil, map[string]string{"Accept": "text/html"})

	classes := regexp.MustCompile(`class="([^"]*)"`)
	alpine := regexp.MustCompile(`\s(x-[a-z]+|:[a-z-]+|@[a-z]+)=|Alpine`)
	hex := regexp.MustCompile(`#[0-9a-fA-F]{3}(?:[0-9a-fA-F]{3}(?:[0-9a-fA-F]{2})?)?\b`)
	for p, page := range pages {
		for _, m := range classes.FindAllStringSubmatch(page, -1) {
			for _, cl := range strings.Fields(m[1]) {
				// pk-: the design's blocks; tm-: static/time.css; red: a red entry of pk-menu
				if !strings.HasPrefix(cl, "pk-") && !strings.HasPrefix(cl, "tm-") && cl != "pk" && cl != "red" {
					t.Errorf("%s: class %q is not from PK95 Design", p, cl)
				}
			}
		}
		if m := alpine.FindString(page); m != "" {
			t.Errorf("%s: Alpine is back: %q", p, m)
		}
		if m := hex.FindString(page); m != "" {
			t.Errorf("%s: a colour as hex value: %q", p, m)
		}
		for _, old := range []string{"pk95.css", "pk95.js", "icons.json"} {
			if strings.Contains(page, old) {
				t.Errorf("%s still links %s", p, old)
			}
		}
	}
	for _, f := range []string{"static/time.css", "static/time.js"} {
		b, _ := files.ReadFile(f)
		if m := hex.FindString(string(b)); m != "" {
			t.Errorf("%s: a colour as hex value: %q", f, m)
		}
		if strings.Contains(string(b), "Alpine") || strings.Contains(string(b), "x-data") {
			t.Errorf("%s still uses Alpine", f)
		}
	}
}

// TestErrorPages: the web interface answers errors with its own German pages in PK95 Design;
// /api keeps answering JSON.
func TestErrorPages(t *testing.T) {
	srv := newServer(t, Config{Password: password})
	c := browser(t)
	html := map[string]string{"Accept": "text/html"}
	check := func(name string, code int, body string, want int, text string) {
		t.Helper()
		if code != want || !strings.Contains(body, fmt.Sprintf(`data-error-page="%d"`, want)) || !strings.Contains(body, text) ||
			!strings.Contains(body, `class="pk-sheet"`) {
			t.Errorf("%s: %d, want the page %d with %q:\n%.600s", name, code, want, text, body)
		}
	}

	// 404: a page that does not exist; the API keeps JSON
	code, body, _ := fetch(t, c, "GET", srv.URL+"/gibt-es-nicht", nil, html)
	check("404", code, body, http.StatusNotFound, "Diese Seite gibt es nicht")
	code, body, h := fetch(t, c, "GET", srv.URL+"/api/gibt-es-nicht", nil, html)
	if code != http.StatusNotFound || !strings.HasPrefix(h.Get("Content-Type"), "application/json") {
		t.Errorf("/api: %d %s %s", code, h.Get("Content-Type"), body)
	}

	// 419: a form that has run out (logout with an old token)
	if code, _ := login(t, c, srv.URL, "admin", password); code != http.StatusSeeOther {
		t.Fatalf("login: %d", code)
	}
	code, body, _ = fetch(t, c, "POST", srv.URL+"/logout", strings.NewReader("csrf_token=alt"),
		map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	check("419", code, body, 419, "Formular abgelaufen")

	// 429: too many failed logins, the button counts down
	other := browser(t)
	for range loginFailures {
		login(t, other, srv.URL, "admin", "falsch")
	}
	code, body = login(t, other, srv.URL, "admin", "falsch")
	check("429", code, body, http.StatusTooManyRequests, "Zu viele Versuche")
	if !strings.Contains(body, "data-pk-wait=") {
		t.Errorf("429 without the countdown")
	}

	// 403 and 500: rendered the same way
	hd, _ := New(Config{Password: password, Version: "1.0.0", API: http.NotFoundHandler()})
	for want, text := range map[int]string{http.StatusForbidden: "Kein Zugriff", http.StatusInternalServerError: "Da ist etwas schiefgelaufen"} {
		rec := httptest.NewRecorder()
		hd.errorPage(rec, httptest.NewRequest("GET", "/", nil), want)
		check(strconv.Itoa(want), rec.Code, rec.Body.String(), want, text)
		if rec.Header().Get("Content-Type") != "text/html; charset=utf-8" || rec.Header().Get("Cache-Control") != "no-store" {
			t.Errorf("%d: headers %v", want, rec.Header())
		}
	}
}

// The offset chart keeps the sign (the design's lines go below 0) and marks times without a time
// source; the requests chart carries the number of clients per bar as "extra".
func TestChartData(t *testing.T) {
	c := makeOffsetChart([]offsetPoint{{At: 1, OffsetMS: 0.412, State: "synced"}, {At: 2, OffsetMS: -0.25, State: "local"}}, "24h")
	if c.Unit != "µs" || len(c.Series) != 2 || *c.Series[0].Values[0] != 412 || c.Series[0].Values[1] != nil {
		t.Fatalf("offset chart: %+v", c)
	}
	if c.Series[1].Name != "Ohne Zeitquelle" || c.Series[1].Values[0] != nil || *c.Series[1].Values[1] != -250 {
		t.Errorf("points without a source: %+v", c.Series[1])
	}
	r := makeRequestsChart([]requestPoint{{At: 1, Requests: 10, Dropped: 3, Clients: 4}}, "24h")
	if *r.Series[0].Values[0] != 7 || *r.Series[1].Values[0] != 3 || r.Extra == nil || r.Extra.Name != "Clients" || r.Extra.Values[0] != 4 {
		t.Errorf("requests chart: %+v %+v", r.Series, r.Extra)
	}
}

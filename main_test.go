package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"pk95time/internal/api"
	"pk95time/internal/demo"
)

// TestDemo starts the app with PK95_DEMO=1 as the container does, clicks through it and checks
// that nothing leaves it: no command runs (chronyc, chronyd, ip, arping … are traps on PATH),
// no DNS lookup and no HTTP request goes out, nothing lands in the data volume, and visitors
// can change nothing (checkReadOnly). A restart
// starts fresh: the temporary directory is gone after the stop.
func TestDemo(t *testing.T) {
	root := t.TempDir()
	vol, tmp, bin, trapped := filepath.Join(root, "vol"), filepath.Join(root, "tmp"), filepath.Join(root, "bin"), filepath.Join(root, "trapped")
	for _, d := range []string{tmp, bin, trapped} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, cmd := range []string{"chronyc", "chronyd", "ip", "arping", "ndisc6", "rdisc6", "ss", "getent", "host", "nslookup"} {
		trap := "#!/bin/sh\n: > " + filepath.Join(trapped, cmd) + "\nexit 1\n"
		if err := os.WriteFile(filepath.Join(bin, cmd), []byte(trap), 0o755); err != nil {
			t.Fatal(err)
		}
	}

	// outgoing DNS and HTTP of the process are recorded
	var mu sync.Mutex
	var outgoing []string
	record := func(s string) {
		mu.Lock()
		outgoing = append(outgoing, s)
		mu.Unlock()
	}
	oldResolver, oldTransport := net.DefaultResolver, http.DefaultTransport
	t.Cleanup(func() { net.DefaultResolver, http.DefaultTransport = oldResolver, oldTransport })
	net.DefaultResolver = &net.Resolver{PreferGo: true, Dial: func(_ context.Context, network, address string) (net.Conn, error) {
		record("dns " + network + " " + address)
		return nil, errors.New("no network in the demo test")
	}}
	http.DefaultTransport = roundTrip(func(r *http.Request) (*http.Response, error) {
		record("http " + r.URL.String())
		return nil, errors.New("no network in the demo test")
	})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close()
	for k, v := range map[string]string{
		"PK95_DEMO": "1", "PK95TIME_LISTEN": addr, "PK95TIME_DATA_DIR": vol, "PK95TIME_RUN_DIR": filepath.Join(vol, "run"),
		"TMPDIR": tmp, "PATH": bin, "PK95_UI_PASSWORD": "beispiel-passwort", "PK95_UI_URL": "https://zeit.example.com",
		"PK95_TRUSTED_PROXIES": "127.0.0.1",
		"PK95_CORE_MODE":       "", "PK95_CORE_URL": "", "PK95TIME_TOKEN": "", "PK95TIME_CHRONYC": "", "PK95TIME_CHRONYD": "",
	} {
		t.Setenv(k, v)
	}

	done := make(chan error, 1)
	go func() { done <- run() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = syscall.Kill(os.Getpid(), syscall.SIGINT)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("run: %v", err)
			}
		case <-time.After(20 * time.Second):
			t.Fatal("the app did not stop")
		}
	}
	t.Cleanup(stop)

	base := "http://" + addr
	jar, _ := cookiejar.New(nil)
	c := &http.Client{Jar: jar, Transport: &http.Transport{}, Timeout: 10 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	get := func(path string) (int, string) {
		t.Helper()
		resp, err := c.Get(base + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	send := func(method, path, ctype, body string, h map[string]string) (int, string) {
		t.Helper()
		req, _ := http.NewRequest(method, base+path, strings.NewReader(body))
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		for k, v := range h {
			req.Header.Set(k, v)
		}
		resp, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		b, _ := io.ReadAll(resp.Body)
		return resp.StatusCode, string(b)
	}
	for i := 0; ; i++ {
		resp, err := c.Get(base + "/core/health")
		if err == nil {
			resp.Body.Close()
			break
		}
		if i > 100 {
			t.Fatalf("the app does not answer: %v", err)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// the login page shows the demo login; the demo password counts, PK95_UI_PASSWORD not
	visitor := map[string]string{} // X-Forwarded-For of the next logins
	login := func(user, pass string) int {
		t.Helper()
		_, page := get("/login")
		if !strings.Contains(page, "data-demo-login") {
			t.Fatalf("no demo hint on the login page")
		}
		csrf := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(page)[1]
		code, _ := send("POST", "/login", "application/x-www-form-urlencoded",
			url.Values{"csrf_token": {csrf}, "username": {user}, "password": {pass}}.Encode(), visitor)
		return code
	}
	if code := login("demo", "beispiel-passwort"); code == http.StatusSeeOther {
		t.Fatal("PK95_UI_PASSWORD counts in the demo")
	}
	// behind a trusted proxy one visitor's failures do not lock the others out
	visitor["X-Forwarded-For"] = "203.0.113.7"
	for range 5 {
		login("demo", "falsch")
	}
	if code := login("demo", "pk95-demo-2026"); code != http.StatusTooManyRequests {
		t.Fatalf("login after five failures: %d", code)
	}
	visitor["X-Forwarded-For"] = "203.0.113.8"
	if code := login("demo", "pk95-demo-2026"); code != http.StatusSeeOther {
		t.Fatalf("demo login: %d", code)
	}

	for path, want := range map[string]string{
		"/": "ptbtime1.ptb.de", "/sources": "NTP-Pool Deutschland", "/clients": "srv-dc01.muster.internal",
		"/client-setup": "zeit.muster.internal", "/settings": "192.168.10.13", "/account": "Passkeys",
	} {
		var page string
		for i := 0; i < 100; i++ { // client names come with the first poll
			var code int
			if code, page = get(path); code != http.StatusOK {
				t.Fatalf("%s: %d", path, code)
			}
			if strings.Contains(page, want) {
				break
			}
			time.Sleep(100 * time.Millisecond)
		}
		if !strings.Contains(page, want) || !strings.Contains(page, "data-demo-banner") {
			t.Errorf("%s: %q or the demo banner missing", path, want)
		}
	}

	var status struct {
		Sync struct {
			State, Reference string
		}
		Server struct{ State string }
	}
	_, body := get("/api/status")
	if err := json.Unmarshal([]byte(body), &status); err != nil || status.Sync.State != "synced" ||
		status.Sync.Reference != "ptbtime1.ptb.de" || status.Server.State != "serving" {
		t.Fatalf("status: %s", body)
	}

	_, page := get("/")
	csrf := regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)"`).FindStringSubmatch(page)[1]
	h := map[string]string{"X-CSRF-Token": csrf}
	if _, body := get("/api/network/check?ip=192.168.10.10&mode=managed"); !strings.Contains(body, `"ok":false`) ||
		!strings.Contains(body, "bc:24:11:7e:20:0a") {
		t.Fatalf("taken address: %s", body)
	}

	// passkeys: none, adding refused
	if _, body := get("/account/passkeys"); strings.TrimSpace(body) != "[]" {
		t.Fatalf("passkeys: %s", body)
	}
	if code, body := send("GET", "/account/passkeys/options", "", "", h); code != http.StatusForbidden ||
		strings.TrimSpace(body) != `{"error":"In der Demo nicht möglich."}` {
		t.Fatalf("adding a passkey: %d %s", code, body)
	}

	// read-only: every write that is not on the allow-list is refused and changes nothing
	checkReadOnly(t, get, func(method, path, body string) (int, string) {
		return send(method, path, "application/json", body, h)
	})

	// the allow-list: the login worked above; the source test answers from the fake; logout
	// comes last
	tested := map[string]bool{"POST /login": true, "POST /api/sources/test": true, "POST /logout": true}
	for r := range demo.AllowedWrites {
		if !tested[r] {
			t.Errorf("%s is allowed in the demo but not tested here", r)
		}
	}
	if code, body := send("POST", "/api/sources/test", "application/json", `{"address":"zeit.example.com"}`, h); code != http.StatusOK ||
		!strings.Contains(body, "203.0.113.40") {
		t.Errorf("source test: %d %s", code, body)
	}
	if code, body := send("POST", "/logout", "application/x-www-form-urlencoded", url.Values{"csrf_token": {csrf}}.Encode(), nil); code != http.StatusSeeOther {
		t.Errorf("logout: %d %s", code, body)
	}
	if code, _ := get("/"); code != http.StatusSeeOther {
		t.Errorf("still signed in after the logout: %d", code)
	}

	stop()

	mu.Lock()
	defer mu.Unlock()
	if len(outgoing) > 0 {
		t.Errorf("went out: %v", outgoing)
	}
	if ran, _ := os.ReadDir(trapped); len(ran) > 0 {
		for _, e := range ran {
			t.Errorf("ran %s", e.Name())
		}
	}
	if _, err := os.Stat(vol); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("the data volume was touched: %v", err)
	}
	if left, _ := os.ReadDir(tmp); len(left) > 0 {
		t.Errorf("the temporary directory is still there: %v", left)
	}
}

// checkReadOnly walks the API's route table and the interface's paths with every writing
// method, with bodies and a session that would pass outside the demo.
func checkReadOnly(t *testing.T, get func(string) (int, string), send func(method, path, body string) (int, string)) {
	t.Helper()
	bodies := map[string]string{
		"PUT /api/network":      `{"ip_mode":"managed","ipv4":"192.168.10.50","ipv6":"","dns_name":"fremd.example.com"}`,
		"POST /api/sources":     `{"kind":"server","address":"zeit.example.com","name":"fremd"}`,
		"PUT /api/sources/{id}": `{"enabled":false,"name":"fremd"}`,
		"PUT /api/server":       `{"enabled":false}`,
		"PUT /api/settings":     `{"stats_days":7}`,
	}
	before := demoData(t, get)
	methods := []string{http.MethodPost, http.MethodPut, http.MethodPatch, http.MethodDelete}
	routes := map[string]bool{}
	for _, r := range api.New(api.Deps{}).Routes() {
		method, path, _ := strings.Cut(r, " ")
		if method != http.MethodGet {
			routes[r] = true
		}
		for _, m := range methods {
			routes[m+" "+path] = true
		}
	}
	if !routes["PUT /api/settings"] || !routes["POST /core/backup/prepare"] {
		t.Fatalf("the route table is incomplete: %v", routes)
	}
	for _, path := range []string{"/", "/login", "/logout", "/login/passkey", "/login/passkey/options", "/account",
		"/account/confirm", "/account/passkeys", "/account/passkeys/abc", "/ui/pk95.js", "/api/neue-route"} {
		for _, m := range methods {
			routes[m+" "+path] = true
		}
	}
	for r := range bodies {
		if !routes[r] {
			t.Errorf("%s is no longer a route", r)
		}
	}
	for r := range routes {
		if _, ok := demo.AllowedWrites[r]; ok {
			continue
		}
		method, path, _ := strings.Cut(r, " ")
		code, body := send(method, strings.ReplaceAll(path, "{id}", "1"), bodies[r])
		if code != http.StatusForbidden || strings.TrimSpace(body) != `{"error":"In der Demo nicht möglich."}` {
			t.Errorf("%s: %d %.300s", r, code, body)
		}
	}
	if after := demoData(t, get); after != before {
		t.Errorf("the demo data changed:\n%s\n%s", before, after)
	}
}

// demoData is everything a visitor could change, without the values that move by themselves.
func demoData(t *testing.T, get func(string) (int, string)) string {
	t.Helper()
	var out strings.Builder
	for _, p := range []string{"/api/network", "/api/server", "/api/settings"} {
		code, body := get(p)
		if code != http.StatusOK {
			t.Fatalf("%s: %d %s", p, code, body)
		}
		out.WriteString(p + " " + strings.TrimSpace(body) + "\n")
	}
	for _, l := range []struct {
		path string
		keys []string
	}{
		{"/api/sources", []string{"id", "kind", "preset", "address", "name", "prefer", "max_sources", "enabled", "updated_at"}},
		{"/api/clients?hours=720", []string{"address", "first_seen_at"}},
	} {
		path, keys := l.path, l.keys
		_, body := get(path)
		var list struct{ Items []map[string]any }
		if json.Unmarshal([]byte(body), &list) != nil || len(list.Items) == 0 {
			if err := json.Unmarshal([]byte(body), &list.Items); err != nil || len(list.Items) == 0 {
				t.Fatalf("%s: %s", path, body)
			}
		}
		var lines []string
		for _, item := range list.Items {
			line := path
			for _, k := range keys {
				v, ok := item[k]
				if !ok {
					t.Fatalf("%s: no %s in %v", path, k, item)
				}
				line += fmt.Sprintf(" %v", v)
			}
			lines = append(lines, line)
		}
		sort.Strings(lines) // the clients are ordered by their last request
		out.WriteString(strings.Join(lines, "\n") + "\n")
	}
	return out.String()
}

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

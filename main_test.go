package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// TestDemo starts the app with PK95_DEMO=1 as the container does, clicks through it and checks
// that nothing leaves it: no command runs (chronyc, chronyd, ip, arping … are traps on PATH),
// no DNS lookup and no HTTP request goes out, and nothing lands in the data volume. A restart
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
		"PK95_CORE_MODE": "", "PK95_CORE_URL": "", "PK95TIME_TOKEN": "", "PK95TIME_CHRONYC": "", "PK95TIME_CHRONYD": "",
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
	login := func(user, pass string) int {
		t.Helper()
		_, page := get("/login")
		if !strings.Contains(page, "data-demo-login") {
			t.Fatalf("no demo hint on the login page")
		}
		csrf := regexp.MustCompile(`name="csrf_token" value="([^"]+)"`).FindStringSubmatch(page)[1]
		code, _ := send("POST", "/login", "application/x-www-form-urlencoded",
			url.Values{"csrf_token": {csrf}, "username": {user}, "password": {pass}}.Encode(), nil)
		return code
	}
	if code := login("demo", "beispiel-passwort"); code == http.StatusSeeOther {
		t.Fatal("PK95_UI_PASSWORD counts in the demo")
	}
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

	// visitors may change things; the source test answers from the fake
	_, page := get("/")
	csrf := regexp.MustCompile(`<meta name="csrf-token" content="([^"]+)"`).FindStringSubmatch(page)[1]
	h := map[string]string{"X-CSRF-Token": csrf}
	if code, body := send("POST", "/api/sources/test", "application/json", `{"address":"zeit.example.com"}`, h); code != http.StatusOK ||
		!strings.Contains(body, "203.0.113.40") {
		t.Fatalf("source test: %d %s", code, body)
	}
	if code, body := send("POST", "/api/sources", "application/json", `{"kind":"server","address":"zeit.example.com"}`, h); code != http.StatusCreated {
		t.Fatalf("add a source: %d %s", code, body)
	}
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

type roundTrip func(*http.Request) (*http.Response, error)

func (f roundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

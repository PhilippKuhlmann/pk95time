package api

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/monitor"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

const token = "0123456789abcdef0123456789abcdef0123456789abcdef"

type fakeNet struct{ present, foreign map[netip.Addr]bool }

func (f *fakeNet) Info() (netcfg.Info, error) {
	return netcfg.Info{Interface: "eth0", Own4: netip.MustParsePrefix("192.0.2.10/24"),
		Subnet4: netip.MustParsePrefix("192.0.2.0/24"), Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8:5:1::/64")},
		HostIPs: []netip.Addr{netip.MustParseAddr("192.0.2.10")}}, nil
}
func (f *fakeNet) Defaults(context.Context, string, []netip.Addr, bool, []netip.Addr) netcfg.Defaults {
	return netcfg.Defaults{Interface: "eth0", Subnet4: "192.0.2.0/24", Prefixes6: []string{}, HostIPs: []string{"192.0.2.10"}}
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
func (f *fakeNet) ForeignPort123(a netip.Addr, _ bool) bool              { return f.foreign[a] }

type okRunner struct{}

func (okRunner) Run(context.Context, ...string) ([]byte, error) { return nil, fmt.Errorf("no chronyd") }

type fakeProber struct{ calls int }

func (p *fakeProber) Probe(_ context.Context, address string, nts bool) chrony.ProbeResult {
	p.calls++
	return chrony.ProbeResult{OK: true, Address: "203.0.113.40", Stratum: 2, OffsetMS: 1.2, DelayMS: 14.8, NTS: nts}
}

type testAPI struct {
	srv    *httptest.Server
	prober *fakeProber
	net    *fakeNet
	now    time.Time
}

func newTestAPI(t *testing.T) *testAPI {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	ta := &testAPI{prober: &fakeProber{}, now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	ta.net = &fakeNet{present: map[netip.Addr]bool{}, foreign: map[netip.Addr]bool{}}
	mon, err := monitor.New(monitor.Options{Store: st, Net: ta.net,
		Chrony: chrony.Client{R: okRunner{}}, Paths: chrony.NewPaths(dir, filepath.Join(dir, "run")),
		Now: func() time.Time { return ta.now }})
	if err != nil {
		t.Fatal(err)
	}
	h := New(Deps{Version: "1.0.0", CoreMode: true, Token: token, Store: st, Monitor: mon, Prober: ta.prober,
		Now: func() time.Time { return ta.now }})
	ta.srv = httptest.NewServer(h)
	t.Cleanup(ta.srv.Close)
	return ta
}

func (ta *testAPI) do(t *testing.T, method, path, body string) (int, map[string]any) {
	t.Helper()
	var r io.Reader
	if body != "" {
		r = strings.NewReader(body)
	}
	req, _ := http.NewRequest(method, ta.srv.URL+path, r)
	req.Header.Set("Authorization", "Bearer "+token)
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	var m map[string]any
	if len(raw) > 0 && raw[0] == '{' {
		if err := json.Unmarshal(raw, &m); err != nil {
			t.Fatalf("%s %s: %v: %s", method, path, err, raw)
		}
	}
	return resp.StatusCode, m
}

func fields(m map[string]any) map[string]any {
	f, _ := m["fields"].(map[string]any)
	return f
}

func TestAuth(t *testing.T) {
	ta := newTestAPI(t)
	resp, err := http.Get(ta.srv.URL + "/core/health")
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("health: %v %v", err, resp)
	}
	var h map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&h)
	resp.Body.Close()
	if h["ok"] != true || h["state"] != "unconfigured" || h["version"] != "1.0.0" {
		t.Fatalf("health = %v", h)
	}
	for _, p := range []string{"/core/manifest", "/api/status", "/api/sources"} {
		resp, _ := http.Get(ta.srv.URL + p)
		resp.Body.Close()
		if resp.StatusCode != 401 {
			t.Fatalf("%s without token: %d", p, resp.StatusCode)
		}
	}
	req, _ := http.NewRequest("GET", ta.srv.URL+"/api/status", nil)
	req.Header.Set("Authorization", "Bearer "+token[:40])
	resp, _ = http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 401 {
		t.Fatalf("wrong token: %d", resp.StatusCode)
	}
}

func TestManifest(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "GET", "/core/manifest", "")
	if code != 200 || m["id"] != "time" || m["protocol"].(float64) != 1 || len(m["menu"].([]any)) != 5 ||
		len(m["events"].([]any)) != 9 {
		t.Fatalf("manifest = %d %v", code, m)
	}
}

func TestStatusAndDashboard(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "GET", "/api/status", "")
	if code != 200 || m["core_mode"] != true || m["server"].(map[string]any)["state"] != "unconfigured" ||
		m["now"] != "2026-12-08T10:00:00.000Z" {
		t.Fatalf("status = %d %v", code, m)
	}
	code, m = ta.do(t, "GET", "/api/dashboard", "")
	if code != 200 || m["clients"].(map[string]any)["requests_24h"].(float64) != 0 {
		t.Fatalf("dashboard = %d %v", code, m)
	}
	code, m = ta.do(t, "GET", "/api/client-setup", "")
	if code != 200 || m["ready"] != false || m["port"].(float64) != 123 || m["message"] == "" {
		t.Fatalf("client-setup = %d %v", code, m)
	}
}

func TestSources(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "GET", "/api/sources", "")
	items := m["items"].([]any)
	if code != 200 || len(items) != 2 || m["min_sources"].(float64) != 1 {
		t.Fatalf("list = %d %v", code, m)
	}
	first := items[0].(map[string]any)
	if first["kind"] != "preset" || first["preset"] != "pool-de" || first["state"] != "pending" {
		t.Fatalf("first = %v", first)
	}

	code, m = ta.do(t, "POST", "/api/sources", `{"kind":"server","address":"Time.Cloudflare.com","nts":true}`)
	if code != 201 || m["address"] != "time.cloudflare.com" || m["name"] != "time.cloudflare.com" || m["iburst"] != true ||
		m["min_poll"].(float64) != 6 {
		t.Fatalf("create = %d %v", code, m)
	}
	id := int(m["id"].(float64))

	for _, tc := range []struct{ body, field string }{
		{`{"kind":"server","address":"time.cloudflare.com"}`, "address"},
		{`{"kind":"preset","preset":"ptb"}`, "preset"},
		{`{"kind":"preset","preset":"cloudflare"}`, "preset"},
		{`{"kind":"preset","preset":"google","nts":true}`, "nts"},
		{`{"kind":"preset","preset":"nope"}`, "preset"},
		{`{"kind":"thing"}`, "kind"},
		{`{"kind":"server","address":"not a host"}`, "address"},
		{`{"kind":"pool","address":"192.0.2.5"}`, "address"},
		{`{"kind":"server","address":"ntp.example.com","min_poll":12,"max_poll":8}`, "max_poll"},
		{`{"kind":"pool","address":"pool.example.com","max_sources":20}`, "max_sources"},
	} {
		code, m := ta.do(t, "POST", "/api/sources", tc.body)
		if code != 422 || fields(m)[tc.field] == nil {
			t.Fatalf("%s: %d %v", tc.body, code, m)
		}
	}

	code, m = ta.do(t, "PUT", fmt.Sprintf("/api/sources/%d", id), `{"kind":"pool"}`)
	if code != 422 || fields(m)["kind"] == nil {
		t.Fatalf("kind change = %d %v", code, m)
	}
	code, m = ta.do(t, "PUT", fmt.Sprintf("/api/sources/%d", id), `{"prefer":true,"name":"Cloudflare NTS"}`)
	if code != 200 || m["prefer"] != true || m["name"] != "Cloudflare NTS" || m["nts"] != true {
		t.Fatalf("update = %d %v", code, m)
	}
	if code, _ := ta.do(t, "GET", "/api/sources/999", ""); code != 404 {
		t.Fatalf("unknown = %d", code)
	}

	// Delete down to the last enabled source.
	for _, d := range []int{id, 1} {
		if code, _ := ta.do(t, "DELETE", fmt.Sprintf("/api/sources/%d", d), ""); code != 204 {
			t.Fatalf("delete %d = %d", d, code)
		}
	}
	code, m = ta.do(t, "DELETE", "/api/sources/2", "")
	if code != 409 || m["error"] != "Die letzte Zeitquelle kann nicht gelöscht werden." {
		t.Fatalf("last = %d %v", code, m)
	}
	code, m = ta.do(t, "PUT", "/api/sources/2", `{"enabled":false}`)
	if code != 422 || fields(m)["enabled"] == nil {
		t.Fatalf("disable last = %d %v", code, m)
	}

	code, m = ta.do(t, "GET", "/api/sources/presets", "")
	if code != 0 && code != 200 {
		t.Fatalf("presets = %d", code)
	}
}

func TestSourceTest(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "POST", "/api/sources/test", `{"address":"time.cloudflare.com","nts":true}`)
	if code != 200 || m["ok"] != true || m["nts"] != true || m["stratum"].(float64) != 2 {
		t.Fatalf("test = %d %v", code, m)
	}
	// An invalid address answers 422 even inside the rate-limit window, and does not use it up.
	for _, bad := range []string{"127.0.0.1", "::1", "0.0.0.0", "224.0.1.1", "fe80::1%eth0"} {
		code, m := ta.do(t, "POST", "/api/sources/test", `{"address":"`+bad+`"}`)
		if code != 422 || fields(m)["address"] == nil {
			t.Fatalf("%s: %d %v", bad, code, m)
		}
	}
	if code, _ := ta.do(t, "POST", "/api/sources/test", `{"address":"time.cloudflare.com"}`); code != 429 {
		t.Fatalf("rate limit = %d", code)
	}
	if ta.prober.calls != 1 {
		t.Fatalf("prober calls = %d", ta.prober.calls)
	}
	ta.now = ta.now.Add(6 * time.Second)
	if code, m := ta.do(t, "POST", "/api/sources/test", `{"address":"bad host"}`); code != 422 || fields(m)["address"] == nil {
		t.Fatalf("bad = %d %v", code, m)
	}
}

func TestServer(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "GET", "/api/server", "")
	if code != 200 || m["enabled"] != true || len(m["allow"].([]any)) != 5 {
		t.Fatalf("server = %d %v", code, m)
	}
	for _, tc := range []struct{ body, field string }{
		{`{"allow":["10.0.0.0/33"]}`, "allow.0"},
		{`{"allow":["198.51.100.0/24","198.51.100.9/24"]}`, "allow.1"},
		{`{"allow":[]}`, "allow"},
		{`{"ratelimit":{"burst":0}}`, "ratelimit.burst"},
		{`{"local":{"stratum":16}}`, "local.stratum"},
		{`{"nts":{"enabled":true}}`, "nts.enabled"},
	} {
		code, m := ta.do(t, "PUT", "/api/server", tc.body)
		if code != 422 || fields(m)[tc.field] == nil {
			t.Fatalf("%s: %d %v", tc.body, code, m)
		}
	}
	code, m = ta.do(t, "PUT", "/api/server", `{"deny":["192.0.2.66"],"ratelimit":{"interval":4}}`)
	rl := m["ratelimit"].(map[string]any)
	if code != 200 || m["deny"].([]any)[0] != "192.0.2.66/32" || rl["interval"].(float64) != 4 || rl["burst"].(float64) != 8 ||
		m["restarted"] != true {
		t.Fatalf("update = %d %v", code, m)
	}
}

func TestNetwork(t *testing.T) {
	ta := newTestAPI(t)
	code, m := ta.do(t, "GET", "/api/network", "")
	if code != 200 || m["ip_mode"] != "managed" || m["ipv4"] != "" || m["defaults"].(map[string]any)["interface"] != "eth0" {
		t.Fatalf("network = %d %v", code, m)
	}
	for _, tc := range []struct{ body, field string }{
		{`{"ipv4":"198.51.100.5"}`, "ipv4"},
		{`{"ipv4":"192.0.2.10"}`, "ipv4"},
		{`{"ipv4":"192.0.2.255"}`, "ipv4"},
		{`{"ipv4":""}`, "ipv4"},
		{`{"ipv4":"192.0.2.123","ipv6":"2001:db8:9::1"}`, "ipv6"},
		{`{"ipv4":"192.0.2.123","dns_name":"zeit"}`, "dns_name"},
		{`{"ip_mode":"magic","ipv4":"192.0.2.123"}`, "ip_mode"},
		{`{"ip_mode":"existing","ipv4":"192.0.2.123"}`, "ipv4"},
	} {
		code, m := ta.do(t, "PUT", "/api/network", tc.body)
		if code != 422 || fields(m)[tc.field] == nil {
			t.Fatalf("%s: %d %v", tc.body, code, m)
		}
	}
	code, m = ta.do(t, "PUT", "/api/network",
		`{"ip_mode":"managed","ipv4":"192.0.2.123","ipv6":"2001:db8:5:1::123","dns_name":"Zeit.Muster.Internal"}`)
	if code != 200 || m["ipv4"] != "192.0.2.123" || m["ipv6"] != "2001:db8:5:1::123" || m["dns_name"] != "zeit.muster.internal" {
		t.Fatalf("put = %d %v", code, m)
	}
	code, m = ta.do(t, "GET", "/api/client-setup", "")
	if code != 200 || m["ipv4"] != "192.0.2.123" || m["dns_name"] != "zeit.muster.internal" {
		t.Fatalf("client-setup = %d %v", code, m)
	}
	if code, m := ta.do(t, "GET", "/api/network/check", ""); code != 422 || fields(m)["ip"] == nil {
		t.Fatalf("check without ip = %d %v", code, m)
	}
	if code, m := ta.do(t, "GET", "/api/network/check?ip=192.0.2.124&mode=managed", ""); code != 200 || m["ok"] != true {
		t.Fatalf("check = %d %v", code, m)
	}
	if code, _ := ta.do(t, "DELETE", "/api/network", ""); code != 204 {
		t.Fatalf("delete = %d", code)
	}
}

func TestClientsStatsSettings(t *testing.T) {
	ta := newTestAPI(t)
	if code, m := ta.do(t, "GET", "/api/clients?hours=0", ""); code != 422 || fields(m)["hours"] == nil {
		t.Fatalf("hours = %d %v", code, m)
	}
	if code, m := ta.do(t, "GET", "/api/clients?hours=720", ""); code != 200 || m["hours"].(float64) != 720 {
		t.Fatalf("clients = %d %v", code, m)
	}
	if code, _ := ta.do(t, "DELETE", "/api/clients", ""); code != 204 {
		t.Fatalf("clear = %d", code)
	}
	if code, m := ta.do(t, "GET", "/api/stats?range=1y", ""); code != 422 || fields(m)["range"] == nil {
		t.Fatalf("range = %d %v", code, m)
	}
	if code, m := ta.do(t, "GET", "/api/stats?range=90d", ""); code != 200 || m["range"] != "90d" {
		t.Fatalf("stats = %d %v", code, m)
	}
	if code, m := ta.do(t, "PUT", "/api/settings", `{"min_sources":9}`); code != 422 || fields(m)["min_sources"] == nil {
		t.Fatalf("settings = %d %v", code, m)
	}
	code, m := ta.do(t, "PUT", "/api/settings", `{"offset_warn_ms":250}`)
	if code != 200 || m["offset_warn_ms"].(float64) != 250 || m["stats_days"].(float64) != 90 {
		t.Fatalf("settings = %d %v", code, m)
	}
	if code, m := ta.do(t, "PUT", "/api/settings", `{"min_sources":"x"}`); code != 422 || fields(m)["min_sources"] == nil {
		t.Fatalf("type = %d %v", code, m)
	}
}

func TestBodyRules(t *testing.T) {
	ta := newTestAPI(t)
	req, _ := http.NewRequest("PUT", ta.srv.URL+"/api/settings", strings.NewReader(`{}`))
	req.Header.Set("Authorization", "Bearer "+token)
	resp, _ := http.DefaultClient.Do(req)
	resp.Body.Close()
	if resp.StatusCode != 415 {
		t.Fatalf("no content type = %d", resp.StatusCode)
	}
	if code, _ := ta.do(t, "DELETE", "/api/clients", `{"x":1}`); code != 400 {
		t.Fatalf("body on no-body route = %d", code)
	}
	if code, _ := ta.do(t, "POST", "/core/backup/prepare", "{}"); code != 204 {
		t.Fatalf("backup = %d", code)
	}
	big := `{"name":"` + strings.Repeat("x", 2<<20) + `"}`
	if code, _ := ta.do(t, "PUT", "/api/settings", big); code != 413 {
		t.Fatalf("big = %d", code)
	}
}

// Another chronyd (e.g. PK95 AD's) on the address: chrony would share the port (SO_REUSEPORT), so
// the address is refused for setup and the check says so.
func TestNetworkHeldByAnotherService(t *testing.T) {
	ta := newTestAPI(t)
	held := "Auf 192.0.2.123 beantwortet schon ein anderer Dienst Port 123 (z. B. der Zeitdienst von PK95 AD). " +
		"PK95 Time braucht eine eigene Adresse."
	ta.net.foreign[netip.MustParseAddr("192.0.2.123")] = true
	code, m := ta.do(t, "GET", "/api/network/check?ip=192.0.2.123&mode=managed", "")
	if code != 200 || m["ok"] != false || m["port_in_use"] != true || m["message"] != held {
		t.Fatalf("check = %d %v", code, m)
	}
	code, m = ta.do(t, "PUT", "/api/network", `{"ip_mode":"managed","ipv4":"192.0.2.123"}`)
	if code != 422 || fields(m)["ipv4"] != held {
		t.Fatalf("put = %d %v", code, m)
	}
	ta.net.foreign[netip.MustParseAddr("2001:db8:5:1::123")] = true
	code, m = ta.do(t, "PUT", "/api/network", `{"ipv4":"192.0.2.124","ipv6":"2001:db8:5:1::123"}`)
	if code != 422 || fields(m)["ipv6"] == nil || fields(m)["ipv4"] != nil {
		t.Fatalf("put v6 = %d %v", code, m)
	}

	// Set up while free; held later: the current address stays editable (dns_name only).
	ta.net.foreign = map[netip.Addr]bool{}
	if code, m := ta.do(t, "PUT", "/api/network", `{"ip_mode":"managed","ipv4":"192.0.2.123"}`); code != 200 {
		t.Fatalf("put free = %d %v", code, m)
	}
	ta.net.foreign[netip.MustParseAddr("192.0.2.123")] = true
	if code, m := ta.do(t, "PUT", "/api/network", `{"dns_name":"zeit.muster.internal"}`); code != 200 {
		t.Fatalf("dns_name on held address = %d %v", code, m)
	}
}

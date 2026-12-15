package demo

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/store"
)

var start = time.Date(2026, 12, 9, 10, 0, 0, 0, time.UTC) // a Wednesday, working hours

func seeded(t *testing.T) *store.Store {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	if err := Seed(st, start); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestSeed(t *testing.T) {
	st := seeded(t)
	srcs, _ := st.ListSources()
	if len(srcs) != 3 || srcs[0].Preset != "ptb" || !srcs[0].Prefer || srcs[1].Preset != "pool-de" ||
		srcs[2].Address != "192.168.10.1" || srcs[2].Enabled {
		t.Fatalf("sources = %+v", srcs)
	}
	now := start.UnixMilli()
	offset, reqs, err := st.Stats(now, store.Ranges["30d"])
	if err != nil {
		t.Fatal(err)
	}
	local := 0
	for _, p := range offset {
		if p.State == "local" {
			local++
		}
	}
	if first := time.UnixMilli(offset[0].At); start.Sub(first) < 12*24*time.Hour || local == 0 {
		t.Fatalf("history from %v, %d local hours", first, local)
	}
	if len(reqs) == 0 {
		t.Fatal("no request history")
	}
	list, _ := st.ListClients(now, 30*24*int64(time.Hour/time.Millisecond))
	if len(list) != len(clients) {
		t.Fatalf("%d clients, want %d", len(list), len(clients))
	}
	for _, c := range list {
		if c.RequestsTotal <= 0 {
			t.Errorf("%s has no requests", c.Address)
		}
	}
}

// Only example addresses: the Muster GmbH LAN 192.168.10.0/24 and the documentation ranges
// 192.0.2.0/24, 198.51.100.0/24, 203.0.113.0/24, 2001:db8::/32.
func TestExampleAddresses(t *testing.T) {
	docs := []netip.Prefix{netip.MustParsePrefix("192.168.10.0/24"), netip.MustParsePrefix("192.0.2.0/24"),
		netip.MustParsePrefix("198.51.100.0/24"), netip.MustParsePrefix("203.0.113.0/24"), netip.MustParsePrefix("2001:db8::/32")}
	check := func(s string) {
		a, err := netip.ParseAddr(s)
		if err != nil {
			return // a name
		}
		for _, p := range docs {
			if p.Contains(a) {
				return
			}
		}
		t.Errorf("%s is not an example address", s)
	}
	for _, s := range sources(start) {
		check(s.src.Address)
		for _, sv := range s.servers {
			check(sv.addr)
		}
	}
	for _, c := range clients {
		check(c.addr)
	}
	for a := range taken {
		check(a)
	}
	for _, a := range append([]string{ipv4, ipv6}, hostIPs...) {
		check(a)
	}
	check(Prober{}.Probe(context.Background(), "zeit.example.com", false).Address)
}

func TestChronyc(t *testing.T) {
	st := seeded(t)
	now := start.Add(10 * time.Second)
	c := chrony.Client{R: &Chronyc{Store: st, Start: start, Now: func() time.Time { return now }}}
	ctx := context.Background()

	tr, err := c.Tracking(ctx)
	if err != nil || tr.RefID != "C6336411" || tr.RefAddr != "198.51.100.17" || tr.Stratum != 2 || !tr.Synchronised() {
		t.Fatalf("tracking = %+v, %v", tr, err)
	}
	rows, err := c.Sources(ctx)
	if err != nil || len(rows) != 7 {
		t.Fatalf("sources = %+v, %v", rows, err)
	}
	if rows[0].Name != "ptbtime1.ptb.de" || rows[0].SelectState() != "selected" || rows[6].SelectState() != "unreachable" ||
		rows[5].SelectState() != "outlier" {
		t.Fatalf("states: %+v", rows)
	}
	if _, err := c.SourceStats(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := c.AuthData(ctx); err != nil {
		t.Fatal(err)
	}

	// PTB switched off: the best pool server takes over; nothing on: the local clock
	srcs, _ := st.ListSources()
	srcs[0].Enabled = false
	if err := st.UpdateSource(srcs[0]); err != nil {
		t.Fatal(err)
	}
	if tr, _ := c.Tracking(ctx); tr.RefAddr != "203.0.113.41" || !tr.Synchronised() {
		t.Fatalf("without PTB: %+v", tr)
	}
	srcs[1].Enabled = false
	if err := st.UpdateSource(srcs[1]); err != nil {
		t.Fatal(err)
	}
	if tr, _ := c.Tracking(ctx); !tr.Local() || tr.Stratum != 10 {
		t.Fatalf("without sources: %+v", tr)
	}

	// a source the visitor adds gets a server from a documentation address
	if _, err := st.CreateSource(store.Source{Kind: "server", Address: "zeit.example.com", Enabled: true}); err != nil {
		t.Fatal(err)
	}
	rows, _ = c.Sources(ctx)
	if len(rows) != 1 || rows[0].Name != "zeit.example.com" || rows[0].SelectState() != "selected" {
		t.Fatalf("added source: %+v", rows)
	}

	// clients: an hour later the online clients asked, all of them are listed
	now = start.Add(time.Hour)
	cl, err := c.Clients(ctx)
	if err != nil || len(cl) != len(clients) {
		t.Fatalf("clients = %d, %v", len(cl), err)
	}
	for _, r := range cl {
		if r.Address == "192.168.10.10" && (r.NTPHits < 50 || r.LastNTPAgo > 64) {
			t.Errorf("srv-dc01 (64 s): %+v", r)
		}
		if r.Address == "192.168.10.122" && r.NTPHits != 0 {
			t.Errorf("nb-weber is off: %+v", r)
		}
	}
	if Resolve(ctx, "192.168.10.10") != "srv-dc01.muster.internal" || Resolve(ctx, "192.168.10.60") != "" {
		t.Fatal("names")
	}
}

func TestNet(t *testing.T) {
	n := NewNet()
	ctx := context.Background()
	own := []netip.Addr{netip.MustParseAddr(ipv4)}
	for ip, want := range map[string]string{
		"192.168.10.50":          "",
		"192.168.10.13":          "",
		"192.168.10.10":          "Die Adresse 192.168.10.10 ist im Netz bereits vergeben (MAC bc:24:11:7e:20:0a).",
		"192.168.10.5":           "Die Adresse 192.168.10.5 hat das LXC schon. Dafür den Modus „vorhanden“ wählen.",
		"198.51.100.5":           "Die Adresse liegt nicht im Netz 192.168.10.0/24.",
		"2001:db8:4711:10::77":   "",
		"kein-ip":                "Keine gültige IP-Adresse.",
		"2001:db8:4711:99::1234": "Die Adresse liegt in keinem IPv6-Präfix des LXC.",
	} {
		r := n.Check(ctx, ip, "managed", own)
		if r.Message != want || r.OK != (want == "") {
			t.Errorf("%s: %+v, want %q", ip, r, want)
		}
	}
	a := netip.MustParseAddr("192.168.10.50")
	if n.Present(a) {
		t.Fatal("present before")
	}
	_ = n.Ensure(ctx, iface, a, 24)
	if !n.Present(a) || !n.Listening(a) {
		t.Fatal("not present after Ensure")
	}
	_ = n.Remove(ctx, iface, a, 24)
	_ = n.Remove(ctx, iface, netip.MustParseAddr(hostIPs[0]), 24)
	if n.Present(a) || !n.Present(netip.MustParseAddr(hostIPs[0])) {
		t.Fatal("Remove")
	}
}

func TestProc(t *testing.T) {
	prepared := 0
	now := start
	p := &Proc{Began: start, Now: func() time.Time { return now }, Prepare: func() error { prepared++; return nil }}
	if err := p.Start(); err != nil {
		t.Fatal(err)
	}
	st, _ := p.Snapshot()
	if st.State != "running" || st.PID != 41 || st.Version != "4.6.1" || st.Since != start.Add(-chronyAge).UnixMilli() || prepared != 1 {
		t.Fatalf("start: %+v, %d", st, prepared)
	}
	_ = p.Start() // no-op while it runs
	now = start.Add(time.Minute)
	_ = p.Restart()
	if st, _ = p.Snapshot(); st.Since != now.UnixMilli() || st.PID != 42 || prepared != 2 {
		t.Fatalf("restart: %+v, %d", st, prepared)
	}
}

func TestReadOnly(t *testing.T) {
	reached := false
	h := ReadOnly(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { reached = true }))
	for _, c := range []struct {
		method, path string
		want         bool
	}{
		{"GET", "/api/settings", true}, {"HEAD", "/", true},
		{"POST", "/login", true}, {"POST", "/logout", true}, {"POST", "/api/sources/test", true},
		{"PUT", "/api/settings", false}, {"POST", "/api/sources", false}, {"DELETE", "/api/clients", false},
		{"POST", "/api/neue-route", false}, {"PATCH", "/", false}, {"OPTIONS", "/", false}, {"get", "/", false},
		// only the exact method and path are allowed
		{"PUT", "/login", false}, {"POST", "/login/", false}, {"POST", "/api/sources/test/../1", false},
		{"POST", "/login/passkey", false},
	} {
		reached = false
		r := httptest.NewRequest("GET", "/", nil)
		r.Method, r.URL.Path = c.method, c.path
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if reached != c.want {
			t.Errorf("%s %s: reached the app %v", c.method, c.path, reached)
		}
		if !c.want && (w.Code != http.StatusForbidden || strings.TrimSpace(w.Body.String()) != `{"error":"`+Locked+`"}`) {
			t.Errorf("%s %s: %d %s", c.method, c.path, w.Code, w.Body)
		}
	}
	for r, why := range AllowedWrites {
		if why == "" {
			t.Errorf("%s: say why it is harmless", r)
		}
	}
}

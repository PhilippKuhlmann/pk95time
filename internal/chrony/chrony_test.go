package chrony

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"pk95time/internal/config"
	"pk95time/internal/store"
)

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestParseTracking(t *testing.T) {
	tr, err := ParseTracking(fixture(t, "tracking_synced.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if tr.RefID != "C6336411" || tr.RefAddr != "198.51.100.17" || tr.Stratum != 2 || tr.Leap != "Normal" {
		t.Fatalf("tracking = %+v", tr)
	}
	if tr.Correction != -0.000412 || tr.Frequency != -12.304 || tr.UpdateInterval != 1031.4 {
		t.Fatalf("numbers = %+v", tr)
	}
	if !tr.Synchronised() || tr.Local() || tr.LeapState() != "normal" {
		t.Fatal("synced tracking not recognised")
	}
	if got := tr.RefTimeMS(); got != 1765191540123 {
		t.Fatalf("ref time = %d", got)
	}

	local, err := ParseTracking(fixture(t, "tracking_local.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if !local.Local() || local.Synchronised() || local.RefAddr != "" {
		t.Fatalf("local = %+v", local)
	}
	un, err := ParseTracking(fixture(t, "tracking_unsynced.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if un.Synchronised() || un.LeapState() != "unsynchronised" {
		t.Fatalf("unsynced = %+v", un)
	}
	if _, err := ParseTracking([]byte("506 Cannot talk to daemon\n")); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestParseSources(t *testing.T) {
	rows, err := ParseSources(fixture(t, "sources.csv"))
	if err != nil {
		t.Fatal(err)
	}
	if len(rows) != 4 {
		t.Fatalf("rows = %d", len(rows))
	}
	r := rows[0]
	if r.State != "*" || r.Address != "198.51.100.17" || r.Reach != 255 || r.LastRx != 33 || r.Poll != 10 {
		t.Fatalf("row 0 = %+v", r)
	}
	if r.SelectState() != "selected" || rows[1].SelectState() != "candidate" || rows[2].SelectState() != "outlier" {
		t.Fatal("states")
	}
	if rows[2].Reach != 0o17 {
		t.Fatalf("reach octal = %d", rows[2].Reach)
	}
	if rows[3].SelectState() != "unreachable" || rows[3].LastRx != Never {
		t.Fatalf("row 3 = %+v", rows[3])
	}
}

type fakeRunner map[string][]byte

func (f fakeRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	out, ok := f[strings.Join(args, " ")]
	if !ok {
		return nil, fmt.Errorf("no fixture for %q", args)
	}
	return out, nil
}

func TestClientSourcesMergesNames(t *testing.T) {
	c := Client{R: fakeRunner{"sources": fixture(t, "sources.csv"), "-N sources": fixture(t, "sources_names.csv")}}
	rows, err := c.Sources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rows[0].Name != "ptbtime1.ptb.de" || rows[0].Address != "198.51.100.17" || rows[3].Name != "de.pool.ntp.org" {
		t.Fatalf("merged = %+v", rows)
	}
}

func TestParseSourceStatsAuthClients(t *testing.T) {
	st, err := ParseSourceStats(fixture(t, "sourcestats.csv"))
	if err != nil || len(st) != 4 || st[0].Samples != 12 || st[0].StdDev != 0.000094 || st[1].Freq != -0.01 {
		t.Fatalf("sourcestats = %+v %v", st, err)
	}
	au, err := ParseAuthData(fixture(t, "authdata.csv"))
	if err != nil || len(au) != 4 || au[2].Mode != "NTS" || au[2].Cookies != 8 || au[2].KeyLength != 256 {
		t.Fatalf("authdata = %+v %v", au, err)
	}
	cl, err := ParseClients(fixture(t, "clients.csv"))
	if err != nil || len(cl) != 3 {
		t.Fatalf("clients = %+v %v", cl, err)
	}
	if cl[0].NTPHits != 1440 || cl[0].NTPInterval != 6 || cl[0].LastNTPAgo != 10 {
		t.Fatalf("client 0 = %+v", cl[0])
	}
	if cl[1].Address != "2001:db8:5:1::51" || cl[1].NTPDrops != 3 {
		t.Fatalf("client 1 = %+v", cl[1])
	}
	if cl[2].NTPInterval != 127 || cl[2].LastNTPAgo != Never {
		t.Fatalf("client 2 = %+v", cl[2])
	}
	// chronyc prints "-" for "no interval" in the human format; accept it too.
	if r, err := ParseClients([]byte("192.0.2.9,1,0,-,-,5,0,0,-,-\n")); err != nil || r[0].NTPInterval != 127 {
		t.Fatalf("dash = %+v %v", r, err)
	}
}

func TestParseMeasurements(t *testing.T) {
	res, ok := ParseMeasurements(fixture(t, "measurements.log"))
	if !ok {
		t.Fatal("no measurement")
	}
	if res.Address != "203.0.113.40" || res.Stratum != 3 || res.OffsetMS != 1.2 || res.DelayMS != 14.8 {
		t.Fatalf("result = %+v", res)
	}
	if _, ok := ParseMeasurements([]byte("")); ok {
		t.Fatal("empty log accepted")
	}
}

func TestLogLines(t *testing.T) {
	msg := StripLogTime("2026-12-08T10:00:00Z Could not open NTP socket on 192.0.2.123:123")
	if a, ok := ParseBindError(msg); !ok || a != "192.0.2.123" {
		t.Fatalf("v4 = %q %v", a, ok)
	}
	if a, ok := ParseBindError("Could not open NTP socket on [2001:db8:5:1::123]:123"); !ok || a != "2001:db8:5:1::123" {
		t.Fatalf("v6 = %q %v", a, ok)
	}
	if _, ok := ParseBindError("Could not open NTP sockets"); ok {
		t.Fatal("fatal line is not an address")
	}
	if v, ok := ParseVersionLine("chronyd version 4.6.1 starting (+CMDMON +NTP)"); !ok || v != "4.6.1" {
		t.Fatalf("version = %q", v)
	}
}

func TestRenderConf(t *testing.T) {
	p := NewPaths("/var/lib/pk95time", "/run/pk95time")
	client := RenderConf(ConfInput{Paths: p, Server: config.DefaultServer(), MinSources: 2})
	for _, want := range []string{"port 0\n", "cmdport 0\n", "bindcmdaddress /run/pk95time/chronyd.sock\n",
		"sourcedir /var/lib/pk95time/chrony/sources.d\n", "minsources 2\n"} {
		if !strings.Contains(client, want) {
			t.Fatalf("client conf misses %q:\n%s", want, client)
		}
	}
	if strings.Contains(client, "allow") || strings.Contains(client, "bindaddress") {
		t.Fatalf("client conf serves:\n%s", client)
	}

	srv := config.DefaultServer()
	srv.Deny = []string{"192.0.2.66/32"}
	conf := RenderConf(ConfInput{Paths: p, Serve: true, BindV4: "192.0.2.123", Server: srv, MinSources: 1,
		LeapList: LeapSecList})
	if strings.Contains(conf, "::1") || strings.Count(conf, "bindaddress ") != 1 {
		t.Fatalf("IPv4-only conf must not bind IPv6:\n%s", conf)
	}
	if a := Args(""); len(a) != 1 || a[0] != "-4" {
		t.Fatalf("Args(\"\") = %v, want [-4]", a)
	}
	if a := Args("2001:db8:5:1::123"); len(a) != 0 {
		t.Fatalf("Args(v6) = %v, want none", a)
	}
	for _, want := range []string{"port 123\n", "bindaddress 192.0.2.123\n",
		"allow 10.0.0.0/8\n", "allow fe80::/10\n", "deny 192.0.2.66/32\n", "ratelimit interval 3 burst 8 leak 2\n",
		"local stratum 10 orphan\n", "leapseclist " + LeapSecList + "\n"} {
		if !strings.Contains(conf, want) {
			t.Fatalf("server conf misses %q:\n%s", want, conf)
		}
	}
	v6 := RenderConf(ConfInput{Paths: p, Serve: true, BindV4: "192.0.2.123", BindV6: "2001:db8:5:1::123",
		Server: srv, MinSources: 1})
	if !strings.Contains(v6, "bindaddress 2001:db8:5:1::123\n") || strings.Contains(v6, "::1\n") {
		t.Fatalf("v6 conf:\n%s", v6)
	}
}

func TestRenderSources(t *testing.T) {
	srcs := []store.Source{
		{ID: 1, Kind: "preset", Preset: "pool-de", IBurst: true, MaxSources: 4, MinPoll: 6, MaxPoll: 10, Enabled: true},
		{ID: 2, Kind: "preset", Preset: "ptb", IBurst: true, Prefer: true, MinPoll: 6, MaxPoll: 10, Enabled: true},
		{ID: 3, Kind: "server", Address: "time.cloudflare.com", NTS: true, MinPoll: 4, MaxPoll: 8, Enabled: true},
		{ID: 4, Kind: "server", Address: "ntp.example.com", MinPoll: 6, MaxPoll: 10, Enabled: false},
	}
	got := RenderSources(srcs)
	for _, want := range []string{
		"pool de.pool.ntp.org iburst maxsources 4 minpoll 6 maxpoll 10\n",
		"server ptbtime1.ptb.de iburst prefer minpoll 6 maxpoll 10\n",
		"server ptbtime3.ptb.de iburst prefer minpoll 6 maxpoll 10\n",
		"server time.cloudflare.com nts minpoll 4 maxpoll 8\n",
	} {
		if !strings.Contains(got, want) {
			t.Fatalf("sources misses %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "ntp.example.com") {
		t.Fatal("disabled source rendered")
	}
	names := SourceNames(srcs)
	if names["ptbtime2.ptb.de"] != 2 || names["de.pool.ntp.org"] != 1 || names["time.cloudflare.com"] != 3 {
		t.Fatalf("names = %v", names)
	}
}

func TestChronycStatusLineIsError(t *testing.T) {
	dir := t.TempDir()
	script := filepath.Join(dir, "chronyc")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho '501 Not authorised'\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	_, err := Chronyc{Bin: script, Socket: "/nonexistent"}.Run(context.Background(), "clients")
	if err == nil || !strings.Contains(err.Error(), "501") {
		t.Fatalf("err = %v", err)
	}
}

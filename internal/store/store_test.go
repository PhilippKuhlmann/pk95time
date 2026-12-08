package store

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func openTest(t *testing.T) *Store {
	t.Helper()
	s, err := Open(filepath.Join(t.TempDir(), "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

// base is a fixed point in time aligned to a day (ms).
var base = time.Date(2026, 12, 8, 0, 0, 0, 0, time.UTC).UnixMilli()

func TestKV(t *testing.T) {
	s := openTest(t)
	var v struct{ A int }
	if ok, err := s.GetJSON("x", &v); ok || err != nil {
		t.Fatalf("missing = %v %v", ok, err)
	}
	if err := s.PutJSON("x", struct{ A int }{7}); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.GetJSON("x", &v); !ok || err != nil || v.A != 7 {
		t.Fatalf("get = %v %v %v", ok, err, v)
	}
	if err := s.DeleteKey("x"); err != nil {
		t.Fatal(err)
	}
	if ok, err := s.GetJSON("x", &v); ok || err != nil {
		t.Fatalf("deleted = %v %v", ok, err)
	}
	if err := s.DeleteKey("x"); err != nil {
		t.Fatalf("missing key: %v", err)
	}
	if err := s.Ping(); err != nil {
		t.Fatal(err)
	}
	if err := s.Checkpoint(); err != nil {
		t.Fatal(err)
	}
}

func TestSources(t *testing.T) {
	s := openTest(t)
	a, err := s.CreateSource(Source{Kind: "server", Address: "ntp.example.com", Name: "ntp.example.com", IBurst: true,
		MinPoll: 6, MaxPoll: 10, Enabled: true, CreatedAt: base, UpdatedAt: base})
	if err != nil || a.ID == 0 {
		t.Fatal(a, err)
	}
	b, err := s.CreateSource(Source{Kind: "preset", Preset: "ptb", Name: "PTB", MaxSources: 3, MinPoll: 6, MaxPoll: 10,
		Enabled: true, CreatedAt: base, UpdatedAt: base})
	if err != nil {
		t.Fatal(err)
	}
	a.Name, a.Prefer, a.UpdatedAt = "Intern", true, base+1
	if err := s.UpdateSource(a); err != nil {
		t.Fatal(err)
	}
	got, err := s.GetSource(a.ID)
	if err != nil || got != a {
		t.Fatalf("get = %+v %v", got, err)
	}
	list, _ := s.ListSources()
	if len(list) != 2 || list[1].ID != b.ID || list[1].Preset != "ptb" {
		t.Fatalf("list = %+v", list)
	}
	if err := s.DeleteSource(a.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := s.GetSource(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("deleted get = %v", err)
	}
	if err := s.DeleteSource(a.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("double delete = %v", err)
	}
	if err := s.UpdateSource(a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("update deleted = %v", err)
	}
}

func TestClients(t *testing.T) {
	s := openTest(t)
	min := int64(60 * 1000)
	t0 := base + 10*hourMS
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(s.RecordClients(t0, []ClientDelta{
		{Address: "192.0.2.50", Family: "ipv4", Requests: 10, IntervalLog: 6, LastSeenAt: t0 - 5000},
		{Address: "2001:db8:5:1::50", Family: "ipv6", Requests: 4, Dropped: 1, IntervalLog: 127, LastSeenAt: t0 - 1000},
	}))
	must(s.RecordClients(t0+min, []ClientDelta{
		{Address: "192.0.2.50", Family: "ipv4", Requests: 5, IntervalLog: 127, LastSeenAt: t0 + min},
		// Only seen before a reset: no hits, contact time updated.
		{Address: "2001:db8:5:1::50", Family: "ipv6", IntervalLog: 7, LastSeenAt: t0 + 30000},
	}))
	must(s.RecordClients(t0+min, nil))

	now := t0 + 2*min
	list, err := s.ListClients(now, dayMS)
	if err != nil || len(list) != 2 {
		t.Fatalf("list = %+v %v", list, err)
	}
	c := list[0]
	if c.Address != "192.0.2.50" || c.Requests != 15 || c.RequestsTotal != 15 || c.IntervalS != 64 ||
		c.FirstSeenAt != t0-5000 || c.LastSeenAt != t0+min || c.LastSeenS != 60 {
		t.Fatalf("v4 = %+v", c)
	}
	c = list[1]
	if c.Family != "ipv6" || c.Requests != 4 || c.Dropped != 1 || c.IntervalS != 128 || c.LastSeenAt != t0+30000 {
		t.Fatalf("v6 = %+v", c)
	}
	// The hourly table answers long windows.
	if long, _ := s.ListClients(now, 30*dayMS); len(long) != 2 || long[0].Requests != 15 {
		t.Fatalf("long = %+v", long)
	}
	tot, err := s.ClientWindowTotals(now, dayMS)
	if err != nil || tot.Active != 2 || tot.Requests != 19 || tot.Dropped != 1 {
		t.Fatalf("totals = %+v %v", tot, err)
	}
	// Outside the window.
	if l, _ := s.ListClients(now+2*dayMS, dayMS); len(l) != 0 {
		t.Fatalf("old = %+v", l)
	}

	_, reqs, err := s.Stats(now, Ranges["24h"])
	if err != nil || len(reqs) != 1 || reqs[0].Requests != 19 || reqs[0].Clients != 2 || reqs[0].At != t0 {
		t.Fatalf("stats reqs = %+v %v", reqs, err)
	}

	// 5-minute hits are kept 48 h, hourly hits and clients for the stats days.
	must(s.Prune(t0+49*hourMS, 90))
	if tot, _ := s.ClientWindowTotals(t0+2*min, dayMS); tot.Requests != 0 {
		t.Fatalf("5-minute hits not pruned: %+v", tot)
	}
	if l, _ := s.ListClients(t0+2*min, 30*dayMS); len(l) != 2 {
		t.Fatalf("pruned too much: %+v", l)
	}
	must(s.Prune(t0+91*dayMS, 90))
	if l, _ := s.ListClients(t0+91*dayMS, 365*dayMS); len(l) != 0 {
		t.Fatalf("clients not pruned: %+v", l)
	}

	must(s.RecordClients(t0, []ClientDelta{{Address: "192.0.2.51", Family: "ipv4", Requests: 1, LastSeenAt: t0}}))
	must(s.ClearClients())
	if l, _ := s.ListClients(t0, dayMS); len(l) != 0 {
		t.Fatalf("cleared = %+v", l)
	}
}

func TestSamplesStats(t *testing.T) {
	s := openTest(t)
	min := int64(60 * 1000)
	for i := int64(0); i < 10; i++ {
		st := "synced"
		if i == 7 {
			st = "unsynced"
		}
		if err := s.AddSample(Sample{At: base + i*min, OffsetMS: float64(i), RMSOffsetMS: 0.5, FrequencyPPM: -12.3456,
			Stratum: 2, StateRank: StateRank(st)}); err != nil {
			t.Fatal(err)
		}
	}
	now := base + 10*min
	off, _, err := s.Stats(now, Ranges["24h"])
	if err != nil || len(off) != 2 {
		t.Fatalf("24h = %+v %v", off, err)
	}
	// 0..4 and 5..9 averaged; the worst state wins.
	if off[0].At != base || off[0].OffsetMS != 2 || off[0].State != "synced" || off[0].FrequencyPPM != -12.346 {
		t.Fatalf("first = %+v", off[0])
	}
	if off[1].OffsetMS != 7 || off[1].State != "unsynced" {
		t.Fatalf("second = %+v", off[1])
	}
	day, _, _ := s.Stats(now, Ranges["90d"])
	if len(day) != 1 || day[0].At != base || day[0].OffsetMS != 4.5 {
		t.Fatalf("90d = %+v", day)
	}
	if err := s.Prune(base+91*dayMS, 90); err != nil {
		t.Fatal(err)
	}
	if off, _, _ := s.Stats(base+10*min, Ranges["24h"]); len(off) != 0 {
		t.Fatalf("not pruned: %+v", off)
	}
}

func TestStateRank(t *testing.T) {
	for _, n := range []string{"synced", "starting", "local", "unsynced"} {
		if StateName(StateRank(n)) != n {
			t.Errorf("%s round trip", n)
		}
	}
	if StateRank("bogus") != StateRank("unsynced") || StateName(-1) != "unsynced" || StateName(99) != "unsynced" {
		t.Error("fallback")
	}
	if Round3(1.23456) != 1.235 || !ContainsFold("Zeit.Muster.Internal", "muster") {
		t.Error("helpers")
	}
}

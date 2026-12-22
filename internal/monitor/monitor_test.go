package monitor

import (
	"context"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

// ---------------------------------------------------------------- fakes

type fakeNet struct {
	mu        sync.Mutex
	info      netcfg.Info
	present   map[netip.Addr]bool
	listening map[netip.Addr]bool
	conflict  map[netip.Addr]bool
	portFree  bool
	foreign   map[netip.Addr]bool // another process on a:123
	ours      map[netip.Addr]bool // sockets of our chronyd (fakeProc)
	ensured   []netip.Addr
	removed   []netip.Addr
	calls     []string      // "conflict <ip>" and "ensure <ip>" in order
	hold      time.Duration // how long a conflict check takes
	inFlight  int           // conflict checks running now
	parallel  int           // most conflict checks running at once
}

func newFakeNet() *fakeNet {
	return &fakeNet{
		info: netcfg.Info{Interface: "eth0", Own4: netip.MustParsePrefix("192.0.2.10/24"),
			Subnet4: netip.MustParsePrefix("192.0.2.0/24"), Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8:5:1::/64")},
			HostIPs: []netip.Addr{netip.MustParseAddr("192.0.2.10")}},
		present: map[netip.Addr]bool{}, listening: map[netip.Addr]bool{}, conflict: map[netip.Addr]bool{},
		foreign: map[netip.Addr]bool{}, ours: map[netip.Addr]bool{},
	}
}

func (f *fakeNet) Info() (netcfg.Info, error) { return f.info, nil }
func (f *fakeNet) Defaults(_ context.Context, defaultIP string, _ []netip.Addr, _ bool, _ []netip.Addr) netcfg.Defaults {
	return netcfg.Defaults{Interface: "eth0", IPv4: defaultIP}
}
func (f *fakeNet) Check(_ context.Context, ip, _ string, _ []netip.Addr) netcfg.CheckResult {
	return netcfg.CheckResult{IP: ip, OK: true}
}
func (f *fakeNet) Conflict(_ context.Context, _ string, a netip.Addr) (string, bool) {
	f.mu.Lock()
	f.calls = append(f.calls, "conflict "+a.String())
	f.inFlight++
	f.parallel = max(f.parallel, f.inFlight)
	hold := f.hold
	f.mu.Unlock()
	time.Sleep(hold)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.inFlight--
	if f.conflict[a] {
		return "bc:24:11:00:00:01", true
	}
	return "", false
}
func (f *fakeNet) Present(a netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.present[a]
}
func (f *fakeNet) Ensure(_ context.Context, _ string, a netip.Addr, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ensured = append(f.ensured, a)
	f.calls = append(f.calls, "ensure "+a.String())
	f.present[a] = true
	return nil
}
func (f *fakeNet) Remove(_ context.Context, _ string, a netip.Addr, _ int) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, a)
	delete(f.present, a)
	return nil
}
func (f *fakeNet) Listening(a netip.Addr) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.listening[a]
}
func (f *fakeNet) PortFree(netip.Addr) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.portFree, nil
}

// ForeignPort123 counts sockets like netcfg: what it says depends on the monitor knowing where its
// own chronyd is bound.
func (f *fakeNet) ForeignPort123(a netip.Addr, bound bool) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, there := range []bool{f.foreign[a], f.ours[a]} {
		if there {
			n++
		}
	}
	if bound {
		return n > 1
	}
	return n > 0
}
func (f *fakeNet) setForeign(a string, v bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.foreign[netip.MustParseAddr(a)] = v
}

type fakeProc struct {
	m        *Monitor
	state    string
	bind     chrony.BindState
	restarts int
}

func (p *fakeProc) Start() error  { p.state = "running"; return p.launch() }
func (p *fakeProc) Stop(s string) { p.state = s; p.sockets("") }

// launch is the supervisor's start: our old chronyd is gone, Prepare runs, the new one binds what
// the configuration says.
func (p *fakeProc) launch() error {
	p.sockets("")
	if err := p.m.Prepare(); err != nil {
		return err
	}
	conf, err := os.ReadFile(p.m.o.Paths.Conf)
	p.sockets(string(conf))
	return err
}

func (p *fakeProc) sockets(conf string) {
	n := p.m.o.Net.(*fakeNet)
	n.mu.Lock()
	defer n.mu.Unlock()
	clear(n.ours)
	for _, l := range strings.Split(conf, "\n") {
		if a, ok := strings.CutPrefix(l, "bindaddress "); ok {
			n.ours[netip.MustParseAddr(a)] = true
		}
	}
}

func (p *fakeProc) Restart() error {
	p.restarts++
	p.state = "running"
	p.bind = chrony.BindState{Errors: map[string]string{}}
	return p.launch()
}
func (p *fakeProc) Snapshot() (chrony.ProcState, chrony.BindState) {
	return chrony.ProcState{State: p.state, PID: 4242, Version: "4.6.1"}, p.bind
}
func (p *fakeProc) MarkReady() {}

type fakeRunner struct {
	mu  sync.Mutex
	out map[string][]byte
}

func (f *fakeRunner) Run(_ context.Context, args ...string) ([]byte, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	k := strings.Join(args, " ")
	if strings.HasPrefix(k, "-m ") || k == "reload sources" {
		return []byte("200 OK\n"), nil
	}
	out, ok := f.out[k]
	if !ok {
		return nil, fmt.Errorf("506 Cannot talk to daemon")
	}
	return out, nil
}

func (f *fakeRunner) set(k string, v []byte) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.out[k] = v
}

type sent struct{ typ, title string }

type recorder struct {
	mu  sync.Mutex
	evs []sent
}

func (r *recorder) Send(typ, title, _ string, _ map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.evs = append(r.evs, sent{typ, title})
}

func (r *recorder) count(typ string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, e := range r.evs {
		if e.typ == typ {
			n++
		}
	}
	return n
}

func fixture(t *testing.T, name string) []byte {
	t.Helper()
	b, err := os.ReadFile(filepath.Join("..", "chrony", "testdata", name))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

type harness struct {
	m      *Monitor
	net    *fakeNet
	proc   *fakeProc
	runner *fakeRunner
	ev     *recorder
	st     *store.Store
	now    time.Time
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "t.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	h := &harness{net: newFakeNet(), ev: &recorder{}, st: st, now: time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)}
	h.runner = &fakeRunner{out: map[string][]byte{
		"tracking":    fixture(t, "tracking_synced.csv"),
		"sources":     fixture(t, "sources.csv"),
		"-N sources":  fixture(t, "sources_names.csv"),
		"sourcestats": fixture(t, "sourcestats.csv"),
		"authdata":    fixture(t, "authdata.csv"),
		"clients -r":  fixture(t, "clients.csv"),
	}}
	m, err := New(Options{Store: st, Net: h.net, Chrony: chrony.Client{R: h.runner},
		Paths: chrony.NewPaths(dir, filepath.Join(dir, "run")), Events: h.ev,
		Now: func() time.Time { return h.now }, BackupHold: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	h.m = m
	h.proc = &fakeProc{m: m, state: "running", bind: chrony.BindState{Errors: map[string]string{}}}
	m.SetProc(h.proc)
	return h
}

func (h *harness) setup(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	if err := h.m.SetNetwork(ctx, config.Network{IPMode: "managed", IPv4: "192.0.2.123"}); err != nil {
		t.Fatal(err)
	}
	h.net.listening[netip.MustParseAddr("192.0.2.123")] = true
}

func (h *harness) poll(d time.Duration) Status {
	h.now = h.now.Add(d)
	h.m.Poll(context.Background())
	return h.m.Status()
}

// ---------------------------------------------------------------- tests

// Installations from before 1.0.1 have the PTB source as "PTB Braunschweig": renamed once at start;
// names the user chose stay, also the old name chosen again later.
func TestRenamesOldPTBName(t *testing.T) {
	h := newHarness(t)
	start := func() {
		t.Helper()
		if _, err := New(Options{Store: h.st, Net: h.net, Chrony: chrony.Client{R: h.runner}, Paths: h.m.o.Paths,
			Now: func() time.Time { return h.now }}); err != nil {
			t.Fatal(err)
		}
	}
	name := func(id int64) store.Source {
		t.Helper()
		s, err := h.st.GetSource(id)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	set := func(id int64, n string) {
		t.Helper()
		s := name(id)
		s.Name = n
		if err := h.st.UpdateSource(s); err != nil {
			t.Fatal(err)
		}
	}
	srcs, _ := h.st.ListSources()
	ptb := srcs[1].ID
	// A server source that happens to carry the old name is not the preset.
	server, err := h.st.CreateSource(store.Source{Kind: "server", Address: "ntp.example.com", Name: "PTB Braunschweig",
		IBurst: true, MinPoll: 6, MaxPoll: 10, Enabled: true})
	if err != nil {
		t.Fatal(err)
	}

	// State of a 1.0.0 installation: seeded with the old name, not yet renamed.
	set(ptb, "PTB Braunschweig")
	if err := h.st.DeleteKey(keyPTBRenamed); err != nil {
		t.Fatal(err)
	}
	h.now = h.now.Add(time.Hour)
	start()
	if s := name(ptb); s.Name != "PTB (amtliche Zeit Deutschlands)" || s.UpdatedAt != h.now.UnixMilli() {
		t.Fatalf("ptb = %+v", s)
	}
	if s := name(server.ID); s.Name != "PTB Braunschweig" {
		t.Fatalf("server source renamed: %+v", s)
	}

	// Only once: the old name chosen again by the user stays.
	set(ptb, "PTB Braunschweig")
	start()
	if s := name(ptb); s.Name != "PTB Braunschweig" {
		t.Fatalf("renamed twice: %+v", s)
	}
}

// A name the user gave the PTB source before 1.0.1 stays.
func TestKeepsOwnPTBName(t *testing.T) {
	h := newHarness(t)
	srcs, _ := h.st.ListSources()
	s := srcs[1]
	s.Name = "Amtliche Zeit"
	if err := h.st.UpdateSource(s); err != nil {
		t.Fatal(err)
	}
	if err := h.st.DeleteKey(keyPTBRenamed); err != nil {
		t.Fatal(err)
	}
	if _, err := New(Options{Store: h.st, Net: h.net, Chrony: chrony.Client{R: h.runner}, Paths: h.m.o.Paths,
		Now: func() time.Time { return h.now }}); err != nil {
		t.Fatal(err)
	}
	if got, _ := h.st.GetSource(s.ID); got.Name != "Amtliche Zeit" {
		t.Fatalf("own name changed: %+v", got)
	}
}

func TestSeedsDefaultSources(t *testing.T) {
	h := newHarness(t)
	srcs := h.m.Sources()
	if len(srcs) != 2 || srcs[0].Preset != "pool-de" || srcs[1].Preset != "ptb" || srcs[0].MaxSources != 4 ||
		srcs[0].Name != "NTP-Pool Deutschland" || srcs[1].Name != "PTB (amtliche Zeit Deutschlands)" {
		t.Fatalf("sources = %+v", srcs)
	}
	// A second start does not seed again.
	m2, err := New(Options{Store: h.st, Net: h.net, Chrony: chrony.Client{R: h.runner}, Paths: h.m.o.Paths,
		Now: func() time.Time { return h.now }})
	if err != nil || len(m2.Sources()) != 2 {
		t.Fatalf("second start: %v %d", err, len(m2.Sources()))
	}
}

// chronyd disables its command socket ("Wrong permissions") when the run directory is more open
// than 0770, e.g. after main created run/tmp with 0755 and the run directory along with it.
func TestPrepareFixesDirModes(t *testing.T) {
	h := newHarness(t)
	run := h.m.o.Paths.RunDir
	if err := os.MkdirAll(filepath.Join(run, "tmp"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(run, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := h.m.Prepare(); err != nil {
		t.Fatal(err)
	}
	for _, d := range h.m.o.Paths.Dirs() {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&^0o770 != 0 {
			t.Errorf("%s has mode %v", d, fi.Mode().Perm())
		}
	}
}

func TestUnconfiguredIsClientOnly(t *testing.T) {
	h := newHarness(t)
	if err := h.m.Prepare(); err != nil {
		t.Fatal(err)
	}
	conf, _ := os.ReadFile(h.m.o.Paths.Conf)
	if !strings.Contains(string(conf), "port 0\n") {
		t.Fatalf("conf:\n%s", conf)
	}
	st := h.poll(time.Second)
	if st.Server.State != "unconfigured" || st.Sync.State != "synced" || st.Sync.Reference != "ptbtime1.ptb.de" {
		t.Fatalf("status = %+v / %+v", st.Server, st.Sync)
	}
	src, _ := os.ReadFile(filepath.Join(h.m.o.Paths.SourcesDir(), chrony.SourceFile))
	if !strings.Contains(string(src), "pool de.pool.ntp.org") || !strings.Contains(string(src), "server ptbtime1.ptb.de") {
		t.Fatalf("sources file:\n%s", src)
	}
}

func TestServingStatus(t *testing.T) {
	h := newHarness(t)
	h.setup(t)
	if len(h.net.ensured) == 0 || h.proc.restarts != 1 {
		t.Fatalf("ensured %v restarts %d", h.net.ensured, h.proc.restarts)
	}
	conf, _ := os.ReadFile(h.m.o.Paths.Conf)
	if !strings.Contains(string(conf), "bindaddress 192.0.2.123\n") || !strings.Contains(string(conf), "port 123\n") {
		t.Fatalf("conf:\n%s", conf)
	}
	st := h.poll(time.Second)
	if st.Server.State != "serving" || !st.Server.IPv4.Listening || !st.Server.IPv4.Present || st.Server.IPv6 != nil {
		t.Fatalf("server = %+v %+v", st.Server, st.Server.IPv4)
	}
	s := st.Sync
	if s.State != "synced" || !s.Synchronized || s.Stratum != 2 || s.OffsetMS != 0.412 || s.ReferenceIP != "198.51.100.17" ||
		s.LastSyncAt != 1765191540123 || s.Leap != "normal" {
		t.Fatalf("sync = %+v", s)
	}
	if len(st.Sources) != 2 {
		t.Fatalf("sources = %+v", st.Sources)
	}
	pool, ptb := st.Sources[0], st.Sources[1]
	if ptb.State != "ok" || len(ptb.Servers) != 2 || ptb.Servers[0].State != "selected" ||
		ptb.Servers[0].OffsetMS != 0.218 || ptb.Servers[0].Samples != 12 || *ptb.Servers[0].LastRxS != 33 {
		t.Fatalf("ptb = %+v", ptb)
	}
	if pool.State != "ok" || len(pool.Servers) != 2 || pool.Servers[0].NTS == nil || pool.Servers[0].NTS.Cookies != 8 ||
		pool.Servers[1].LastRxS != nil || pool.Servers[1].State != "unreachable" {
		t.Fatalf("pool = %+v", pool)
	}
	if len(st.Warnings) != 0 {
		t.Fatalf("warnings = %+v", st.Warnings)
	}
	// Clients were recorded on the minute tick.
	cl, err := h.st.ListClients(h.now.UnixMilli(), 24*3600*1000)
	if err != nil || len(cl) != 2 {
		t.Fatalf("clients = %+v %v", cl, err)
	}
}

const heldMsg = "Auf 192.0.2.123 beantwortet schon ein anderer Dienst Port 123 (z. B. der Zeitdienst von PK95 AD). " +
	"PK95 Time braucht eine eigene Adresse."

func readConf(t *testing.T, h *harness) string {
	t.Helper()
	b, err := os.ReadFile(h.m.o.Paths.Conf)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Another chronyd already answers on the address (PK95 AD on the LXC's main address): chronyd
// would share the port without an error (SO_REUSEPORT), so it is not bound at all.
func TestHeldAddressIsNotBound(t *testing.T) {
	h := newHarness(t)
	h.net.setForeign("192.0.2.123", true)
	h.setup(t)
	if conf := readConf(t, h); !strings.Contains(conf, "port 0\n") || strings.Contains(conf, "bindaddress 192.0.2.123") {
		t.Fatalf("held address bound:\n%s", conf)
	}
	st := h.poll(time.Second)
	if st.Server.State != "port_in_use" || st.Server.IPv4.Error != heldMsg || st.Server.IPv4.Listening {
		t.Fatalf("server = %+v %+v", st.Server, st.Server.IPv4)
	}
	if len(st.Warnings) == 0 || st.Warnings[0].Code != "port_in_use" || !strings.HasPrefix(st.Warnings[0].Message, heldMsg) {
		t.Fatalf("warnings = %+v", st.Warnings)
	}
	h.poll(61 * time.Second)
	h.poll(61 * time.Second)
	if h.ev.count("time.port_in_use") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
	if st.Sync.State != "synced" {
		t.Fatal("sync must go on")
	}
}

// Our own chronyd's sockets are not foreign: no restart at the minute checks, also after the
// configuration was rewritten while chronyd runs, and its addresses pass network/check.
func TestOwnChronydIsNotForeign(t *testing.T) {
	h := newHarness(t)
	if err := h.m.SetNetwork(context.Background(),
		config.Network{IPMode: "managed", IPv4: "192.0.2.123", IPv6: "2001:db8:5:1::123"}); err != nil {
		t.Fatal(err)
	}
	for _, a := range []string{"192.0.2.123", "2001:db8:5:1::123"} {
		h.net.listening[netip.MustParseAddr(a)] = true
		if !h.net.ours[netip.MustParseAddr(a)] {
			t.Fatalf("chronyd not bound to %s:\n%s", a, readConf(t, h))
		}
	}
	restarts := h.proc.restarts
	for i := range 4 {
		if st := h.poll(61 * time.Second); st.Server.State != "serving" || h.proc.restarts != restarts {
			t.Fatalf("check %d: server %+v, restarts %d, want %d", i, st.Server, h.proc.restarts, restarts)
		}
		h.m.mu.Lock()
		err := h.m.writeConfigLocked()
		h.m.mu.Unlock()
		if err != nil {
			t.Fatal(err)
		}
	}
	for _, a := range []string{"192.0.2.123", "2001:db8:5:1::123"} {
		if res := h.m.CheckAddress(context.Background(), a, "managed"); !res.OK || res.PortInUse {
			t.Fatalf("own address %s = %+v", a, res)
		}
	}
	if h.ev.count("time.port_in_use") != 0 {
		t.Fatalf("events = %+v", h.ev.evs)
	}

	// After a move, what is left on the old address is foreign.
	if err := h.m.SetNetwork(context.Background(), config.Network{IPMode: "managed", IPv4: "192.0.2.124"}); err != nil {
		t.Fatal(err)
	}
	if res := h.m.CheckAddress(context.Background(), "192.0.2.123", "managed"); !res.OK {
		t.Fatalf("old address, free = %+v", res)
	}
	h.net.setForeign("192.0.2.123", true)
	if res := h.m.CheckAddress(context.Background(), "192.0.2.123", "managed"); res.OK || !res.PortInUse {
		t.Fatalf("old address, held = %+v", res)
	}
}

// The other daemon appears while PK95 Time serves: the minute check sees its socket (our own
// chronyd's sockets do not count) and withdraws the address; when it is gone, serving resumes.
func TestHeldAtRuntimeAndBack(t *testing.T) {
	h := newHarness(t)
	h.setup(t)
	st := h.poll(time.Second)
	if st.Server.State != "serving" {
		t.Fatalf("server = %+v", st.Server)
	}
	restarts := h.proc.restarts
	h.net.setForeign("192.0.2.123", true)
	st = h.poll(61 * time.Second)
	if h.proc.restarts != restarts+1 || !strings.Contains(readConf(t, h), "port 0\n") {
		t.Fatalf("not withdrawn: restarts %d\n%s", h.proc.restarts, readConf(t, h))
	}
	st = h.poll(10 * time.Second)
	if st.Server.State != "port_in_use" || st.Server.IPv4.Error != heldMsg || h.ev.count("time.port_in_use") != 1 {
		t.Fatalf("server = %+v %+v events %+v", st.Server, st.Server.IPv4, h.ev.evs)
	}
	h.poll(61 * time.Second)
	if h.proc.restarts != restarts+1 {
		t.Fatalf("restarted while held (%d)", h.proc.restarts)
	}

	h.net.setForeign("192.0.2.123", false)
	h.poll(61 * time.Second)
	if h.proc.restarts != restarts+2 || !strings.Contains(readConf(t, h), "bindaddress 192.0.2.123") {
		t.Fatalf("not resumed: restarts %d\n%s", h.proc.restarts, readConf(t, h))
	}
	st = h.poll(10 * time.Second)
	if st.Server.State != "serving" || h.ev.count("time.serving") != 1 {
		t.Fatalf("server = %+v events %+v", st.Server, h.ev.evs)
	}
}

// Only the IPv6 address is held: IPv4 keeps serving, chronyd restarts with -4 (no IPv6 socket).
func TestHeldIPv6Only(t *testing.T) {
	h := newHarness(t)
	if err := h.m.SetNetwork(context.Background(),
		config.Network{IPMode: "managed", IPv4: "192.0.2.123", IPv6: "2001:db8:5:1::123"}); err != nil {
		t.Fatal(err)
	}
	h.net.listening[netip.MustParseAddr("192.0.2.123")] = true
	h.net.listening[netip.MustParseAddr("2001:db8:5:1::123")] = true
	h.poll(time.Second)
	if a := h.m.ChronydArgs(); len(a) != 0 {
		t.Fatalf("with IPv6 chronyd needs no -4: %v", a)
	}
	h.net.setForeign("2001:db8:5:1::123", true)
	h.poll(61 * time.Second)
	conf := readConf(t, h)
	if !strings.Contains(conf, "bindaddress 192.0.2.123") || strings.Contains(conf, "::1") ||
		strings.Contains(conf, "bindaddress 2001:db8:5:1::123") {
		t.Fatalf("conf:\n%s", conf)
	}
	if a := h.m.ChronydArgs(); len(a) != 1 || a[0] != "-4" {
		t.Fatalf("without IPv6 chronyd must run with -4: %v", a)
	}
	st := h.poll(10 * time.Second)
	if st.Server.State != "port_in_use" || st.Server.IPv4.Error != "" || !st.Server.IPv4.Listening ||
		!strings.HasPrefix(st.Server.IPv6.Error, "Auf 2001:db8:5:1::123 beantwortet") || st.Server.IPv6.Listening {
		t.Fatalf("server = %+v v4 %+v v6 %+v", st.Server, st.Server.IPv4, st.Server.IPv6)
	}
}

func TestValidateAndCheckHeld(t *testing.T) {
	h := newHarness(t)
	h.setup(t)
	h.net.setForeign("192.0.2.124", true)
	h.net.setForeign("192.0.2.123", true)
	errs := h.m.ValidateNetwork(config.Network{IPMode: "managed", IPv4: "192.0.2.124"})
	if !strings.HasPrefix(errs["ipv4"], "Auf 192.0.2.124 beantwortet") {
		t.Fatalf("new held address: %v", errs)
	}
	// The current address stays valid (e.g. to change dns_name); the status reports it.
	if errs := h.m.ValidateNetwork(config.Network{IPMode: "managed", IPv4: "192.0.2.123", DNSName: "zeit.muster.internal"}); len(errs) != 0 {
		t.Fatalf("current address: %v", errs)
	}
	res := h.m.CheckAddress(context.Background(), "192.0.2.124", "managed")
	if res.OK || !res.PortInUse || !strings.HasPrefix(res.Message, "Auf 192.0.2.124 beantwortet") {
		t.Fatalf("check = %+v", res)
	}
	if res := h.m.CheckAddress(context.Background(), "192.0.2.125", "managed"); !res.OK || res.PortInUse {
		t.Fatalf("free = %+v", res)
	}
}

func TestPortInUseAndRecovery(t *testing.T) {
	h := newHarness(t)
	h.setup(t)
	h.poll(time.Second)
	// chronyd could not open any server socket and exited.
	h.m.OnExit(chrony.BindState{Fatal: true, Errors: map[string]string{"192.0.2.123": "x"}})
	if err := h.proc.launch(); err != nil { // the supervisor's restart
		t.Fatal(err)
	}
	conf, _ := os.ReadFile(h.m.o.Paths.Conf)
	if !strings.Contains(string(conf), "port 0\n") {
		t.Fatalf("not client only after the bind failure:\n%s", conf)
	}
	st := h.poll(10 * time.Second)
	if st.Server.State != "port_in_use" || st.Server.IPv4.Error != "Port 123 auf 192.0.2.123 ist belegt." {
		t.Fatalf("server = %+v %+v", st.Server, st.Server.IPv4)
	}
	if st.Sync.State != "synced" {
		t.Fatal("sync must go on while the port is taken")
	}
	h.poll(10 * time.Second)
	if h.ev.count("time.port_in_use") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
	if len(st.Warnings) == 0 || st.Warnings[0].Code != "port_in_use" {
		t.Fatalf("warnings = %+v", st.Warnings)
	}

	// Still held for a few minutes: checked every minute, no restart.
	restarts := h.proc.restarts
	for range 3 {
		h.poll(61 * time.Second)
	}
	if h.proc.restarts != restarts {
		t.Fatalf("restarted while the port is held (%d)", h.proc.restarts)
	}

	// The probe says free, but chronyd still cannot bind (nothing listens after the restart).
	h.net.portFree = true
	h.net.mu.Lock()
	h.net.listening[netip.MustParseAddr("192.0.2.123")] = false
	h.net.mu.Unlock()
	h.poll(61 * time.Second)
	if h.proc.restarts != restarts+1 {
		t.Fatalf("no restart (%d)", h.proc.restarts)
	}

	// chronyd exits fatally again: the next restart waits 2 minutes.
	h.m.OnExit(chrony.BindState{Fatal: true, Errors: map[string]string{"192.0.2.123": "x"}})
	if err := h.proc.launch(); err != nil {
		t.Fatal(err)
	}
	h.poll(61 * time.Second)
	if h.proc.restarts != restarts+1 {
		t.Fatalf("restarted again too early (%d)", h.proc.restarts)
	}
	h.net.mu.Lock()
	h.net.listening[netip.MustParseAddr("192.0.2.123")] = true
	h.net.mu.Unlock()
	h.poll(61 * time.Second)
	if h.proc.restarts != restarts+2 {
		t.Fatalf("no second restart (%d)", h.proc.restarts)
	}
	st = h.poll(10 * time.Second)
	if st.Server.State != "serving" || h.ev.count("time.serving") != 1 {
		t.Fatalf("server = %+v, events %+v", st.Server, h.ev.evs)
	}
}

func TestUnsyncedAndSyncedEvents(t *testing.T) {
	h := newHarness(t)
	h.runner.set("tracking", fixture(t, "tracking_unsynced.csv"))
	st := h.poll(time.Minute)
	if st.Sync.State != "starting" || h.ev.count("time.unsynced") != 0 {
		t.Fatalf("sync = %+v", st.Sync)
	}
	st = h.poll(5 * time.Minute)
	if st.Sync.State != "unsynced" || h.ev.count("time.unsynced") != 0 {
		t.Fatalf("too early: %+v %+v", st.Sync, h.ev.evs)
	}
	h.poll(4 * time.Minute) // 10 minutes after the start
	if h.ev.count("time.unsynced") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
	h.poll(time.Minute)
	if h.ev.count("time.unsynced") != 1 {
		t.Fatal("sent twice")
	}
	h.runner.set("tracking", fixture(t, "tracking_synced.csv"))
	h.poll(time.Minute)
	if h.ev.count("time.synced") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
}

func TestLocalState(t *testing.T) {
	h := newHarness(t)
	h.runner.set("tracking", fixture(t, "tracking_local.csv"))
	st := h.poll(6 * time.Minute)
	if st.Sync.State != "local" || st.Sync.Reference != "Lokale Uhr" {
		t.Fatalf("sync = %+v", st.Sync)
	}
	found := false
	for _, w := range st.Warnings {
		found = found || w.Code == "local"
	}
	if !found {
		t.Fatalf("warnings = %+v", st.Warnings)
	}
}

func TestSourceUnreachableEvents(t *testing.T) {
	h := newHarness(t)
	// The pool's servers do not answer.
	down := func(b []byte) []byte {
		return []byte(strings.Replace(string(b), ",17,12,", ",0,4294967295,", 1))
	}
	h.runner.set("sources", down(fixture(t, "sources.csv")))
	h.runner.set("-N sources", down(fixture(t, "sources_names.csv")))
	st := h.poll(time.Second)
	if st.Sources[0].State != "pending" {
		t.Fatalf("pool = %+v", st.Sources[0])
	}
	st = h.poll(6 * time.Minute)
	if st.Sources[0].State != "unreachable" || h.ev.count("time.source_unreachable") != 0 {
		t.Fatalf("pool = %+v", st.Sources[0])
	}
	h.poll(25 * time.Minute)
	if h.ev.count("time.source_unreachable") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
	h.runner.set("sources", fixture(t, "sources.csv"))
	h.runner.set("-N sources", fixture(t, "sources_names.csv"))
	h.poll(time.Minute)
	if h.ev.count("time.source_reachable") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
}

func TestOffsetHighEvent(t *testing.T) {
	h := newHarness(t)
	high := strings.Replace(string(fixture(t, "tracking_synced.csv")), "-0.000412000", "-0.250000000", 1)
	h.runner.set("tracking", []byte(high))
	for i := 0; i < 3; i++ {
		h.poll(time.Minute)
	}
	if h.ev.count("time.offset_high") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
	h.runner.set("tracking", fixture(t, "tracking_synced.csv"))
	h.poll(time.Minute)
	if h.ev.count("time.offset_ok") != 1 {
		t.Fatalf("events = %+v", h.ev.evs)
	}
}

func TestIPConflict(t *testing.T) {
	h := newHarness(t)
	h.setup(t)
	h.net.conflict[netip.MustParseAddr("192.0.2.123")] = true
	st := h.poll(time.Second)
	if st.Server.State != "ip_conflict" || h.ev.count("time.ip_conflict") != 1 {
		t.Fatalf("server = %+v, events %+v", st.Server, h.ev.evs)
	}
	if len(h.net.removed) == 0 {
		t.Fatal("conflicting address not removed")
	}
	conf, _ := os.ReadFile(h.m.o.Paths.Conf)
	if !strings.Contains(string(conf), "port 0\n") {
		t.Fatalf("still serving on a conflicting address:\n%s", conf)
	}
}

// A new address is only added (and announced) after the check for another device on it; one
// that is taken is not added at all, on saving as on start.
func TestAddressCheckedBeforeAdding(t *testing.T) {
	ctx := context.Background()
	taken := netip.MustParseAddr("192.0.2.124")
	for _, onStart := range []bool{false, true} {
		h := newHarness(t)
		if onStart {
			if err := h.st.PutJSON(keyNetwork, config.Network{IPMode: "managed", IPv4: taken.String()}); err != nil {
				t.Fatal(err)
			}
			m, err := New(h.m.o)
			if err != nil {
				t.Fatal(err)
			}
			h.m = m
		}
		h.net.conflict[taken] = true
		if onStart {
			stopped, cancel := context.WithCancel(ctx)
			cancel()
			h.m.Run(stopped)
		} else if err := h.m.SetNetwork(ctx, config.Network{IPMode: "managed", IPv4: taken.String()}); err != nil {
			t.Fatal(err)
		}
		if len(h.net.ensured) != 0 || len(h.net.calls) != 1 || h.net.calls[0] != "conflict 192.0.2.124" {
			t.Fatalf("start %v: taken address: %v", onStart, h.net.calls)
		}
		if st := h.poll(time.Second); st.Server.State != "ip_conflict" {
			t.Errorf("start %v: server = %+v", onStart, st.Server)
		}

		// once it is free it is checked first, then added
		h.net.conflict[taken] = false
		h.net.calls = nil
		h.poll(conflictEvery)
		if strings.Join(h.net.calls, ", ") != "conflict 192.0.2.124, ensure 192.0.2.124" {
			t.Errorf("start %v: free again: %v", onStart, h.net.calls)
		}
	}
}

// The checks of IPv4 and IPv6 run at the same time, so a restart waits for one; an address that
// is already there is not checked again; a check that cannot run does not stop the address.
func TestAddressCheckOnStart(t *testing.T) {
	h := newHarness(t)
	n := config.Network{IPMode: "managed", IPv4: "192.0.2.124", IPv6: "2001:db8:5:1::124"}
	if err := h.st.PutJSON(keyNetwork, n); err != nil {
		t.Fatal(err)
	}
	m, err := New(h.m.o)
	if err != nil {
		t.Fatal(err)
	}
	h.net.hold = 200 * time.Millisecond
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	m.Run(stopped)
	if h.net.parallel != 2 || len(h.net.ensured) != 2 {
		t.Fatalf("checks at once: %d, added %v", h.net.parallel, h.net.ensured)
	}
	h.net.calls = nil
	m.ensureAddresses(context.Background(), nil)
	for _, c := range h.net.calls {
		if strings.HasPrefix(c, "conflict ") {
			t.Errorf("present addresses checked again: %v", h.net.calls)
		}
	}
}

// A second backup within the pause of the first keeps chronyd stopped for its own full pause.
func TestBackupTwice(t *testing.T) {
	h := newHarness(t)
	if err := h.m.BackupPrepare(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(150 * time.Millisecond)
	if err := h.m.BackupPrepare(); err != nil {
		t.Fatal(err)
	}
	time.Sleep(250 * time.Millisecond) // the first pause is over, the second not
	h.m.mu.Lock()
	during := h.m.backup
	h.m.mu.Unlock()
	if !during {
		t.Fatal("the first backup's timer ended the second backup")
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		h.m.mu.Lock()
		done := !h.m.backup
		h.m.mu.Unlock()
		if done {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("chronyd not started after the second backup")
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestExistingMissingAddress(t *testing.T) {
	h := newHarness(t)
	if err := h.m.SetNetwork(context.Background(), config.Network{IPMode: "existing", IPv4: "192.0.2.124"}); err != nil {
		t.Fatal(err)
	}
	st := h.poll(time.Second)
	if st.Server.State != "ip_missing" || st.Server.Message != "Die Adresse 192.0.2.124 ist im LXC nicht vorhanden." {
		t.Fatalf("server = %+v", st.Server)
	}
	if len(h.net.ensured) != 0 {
		t.Fatal("existing mode must not add addresses")
	}
}

func TestStatsSamples(t *testing.T) {
	h := newHarness(t)
	for i := 0; i < 3; i++ {
		h.poll(time.Minute)
	}
	off, _, err := h.st.Stats(h.now.UnixMilli(), store.Ranges["24h"])
	if err != nil || len(off) == 0 || off[0].OffsetMS != 0.412 || off[0].State != "synced" {
		t.Fatalf("offset = %+v %v", off, err)
	}
}

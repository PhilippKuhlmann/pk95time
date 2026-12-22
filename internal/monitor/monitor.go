// Package monitor runs chronyd, polls it every 10 s and keeps the status snapshot the API serves,
// the server's own address and the events for PK95 Core.
package monitor

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/events"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

// Net is what the monitor needs from netcfg (a fake in tests).
type Net interface {
	Info() (netcfg.Info, error)
	Defaults(ctx context.Context, defaultIP string, own []netip.Addr, probe bool, bound []netip.Addr) netcfg.Defaults
	Check(ctx context.Context, ip, mode string, own []netip.Addr) netcfg.CheckResult
	Conflict(ctx context.Context, iface string, a netip.Addr) (string, bool)
	Present(a netip.Addr) bool
	Ensure(ctx context.Context, iface string, a netip.Addr, bits int) error
	Remove(ctx context.Context, iface string, a netip.Addr, bits int) error
	Listening(a netip.Addr) bool
	PortFree(a netip.Addr) (bool, error)
	// ForeignPort123 reports whether another process than our chronyd has a UDP socket bound to
	// exactly a:123. bound: our chronyd was started on a, so one socket there is its own.
	ForeignPort123(a netip.Addr, bound bool) bool
}

// Proc is the chronyd supervisor.
type Proc interface {
	Start() error
	Stop(state string)
	Restart() error
	Snapshot() (chrony.ProcState, chrony.BindState)
	MarkReady()
}

// Options are the monitor's collaborators.
type Options struct {
	Store     *store.Store
	Net       Net
	Chrony    chrony.Client
	Paths     chrony.Paths
	Events    events.Emitter
	DefaultIP string
	LeapList  string
	Chown     func(path string) error
	Now       func() time.Time
	Resolve   func(ctx context.Context, addr string) string // reverse DNS; nil uses net.DefaultResolver
	// BackupHold: how long chronyd pauses after a backup prepare; 0 = 10 minutes.
	BackupHold time.Duration
}

// KV keys.
const (
	keySettings = "settings"
	keyServer   = "server"
	keyNetwork  = "network"
	keySeeded   = "seeded"
	// keyPTBRenamed marks the one-time rename of the PTB preset's old default name (1.0.1).
	keyPTBRenamed = "ptb_renamed"
)

const (
	pollEvery      = 10 * time.Second
	startingWindow = 5 * time.Minute
	conflictEvery  = 5 * time.Minute
	minRetry       = time.Minute
	maxRetry       = 30 * time.Minute
)

// Monitor is the app's engine.
type Monitor struct {
	o    Options
	proc Proc

	mu       sync.Mutex
	settings config.Settings
	server   config.Server
	network  config.Network
	sources  []store.Source
	started  time.Time
	backup   bool
	// backupGen counts the backups; only the timer of the latest one ends the pause.
	backupGen int

	// what the running chronyd was configured with
	renderedServe bool
	renderedV4    string
	renderedV6    string
	// bound are the server addresses of the last chronyd start. Only Prepare sets it: the
	// configuration is also rewritten while chronyd runs, its sockets do not change then.
	bound []netip.Addr

	// server address state
	forceClientOnly bool              // chronyd could not open any server socket
	conflicts       map[string]string // address → MAC
	lastConflictAt  time.Time
	ensureErr       map[string]string // address → error of ip addr add
	held            map[string]bool   // address → another process answers port 123 there
	retryAt         time.Time
	retryDelay      time.Duration

	snap Status
	ev   evState

	defaults   netcfg.Defaults
	defaultsAt time.Time
	defaultsMu sync.Mutex

	names   map[string]nameEntry
	namesMu sync.Mutex

	lastMinute time.Time
	lastPrune  time.Time
}

type nameEntry struct {
	name string
	at   time.Time
}

type evState struct {
	unsyncedSince time.Time
	unsyncedSent  bool
	syncedSince   time.Time
	lastSyncAt    int64
	srcDown       map[int64]time.Time
	srcSent       map[int64]bool
	srcLastOK     map[int64]int64
	offsetCount   int
	offsetSent    bool
	portSent      map[string]bool
	conflictSent  map[string]bool
	problem       bool // a port/address problem was reported; time.serving follows when it is gone
}

// New loads the configuration, seeds the default sources on first start and returns the monitor.
func New(o Options) (*Monitor, error) {
	if o.Now == nil {
		o.Now = time.Now
	}
	if o.Events == nil {
		o.Events = events.Log{}
	}
	m := &Monitor{o: o, conflicts: map[string]string{}, ensureErr: map[string]string{}, held: map[string]bool{},
		names: map[string]nameEntry{}}
	m.started = o.Now()
	m.ev = evState{unsyncedSince: m.started, srcDown: map[int64]time.Time{}, srcSent: map[int64]bool{},
		srcLastOK: map[int64]int64{}, portSent: map[string]bool{}, conflictSent: map[string]bool{}}
	m.settings = config.DefaultSettings()
	m.server = config.DefaultServer()
	m.network = config.DefaultNetwork()
	if _, err := o.Store.GetJSON(keySettings, &m.settings); err != nil {
		return nil, err
	}
	if _, err := o.Store.GetJSON(keyServer, &m.server); err != nil {
		return nil, err
	}
	m.server.Normalize()
	if _, err := o.Store.GetJSON(keyNetwork, &m.network); err != nil {
		return nil, err
	}
	if err := m.seed(); err != nil {
		return nil, err
	}
	if err := m.renamePTB(); err != nil {
		return nil, err
	}
	srcs, err := o.Store.ListSources()
	if err != nil {
		return nil, err
	}
	m.sources = srcs
	m.snap = m.emptyStatus()
	return m, nil
}

// seed creates the default sources once (pool-de and ptb).
func (m *Monitor) seed() error {
	var seeded bool
	if ok, err := m.o.Store.GetJSON(keySeeded, &seeded); err != nil || ok {
		return err
	}
	now := m.o.Now().UnixMilli()
	for _, s := range []store.Source{
		{Kind: "preset", Preset: "pool-de", Name: presetName("pool-de"), IBurst: true, MaxSources: 4},
		{Kind: "preset", Preset: "ptb", Name: presetName("ptb"), IBurst: true},
	} {
		s.MinPoll, s.MaxPoll, s.Enabled, s.CreatedAt, s.UpdatedAt = 6, 10, true, now, now
		if _, err := m.o.Store.CreateSource(s); err != nil {
			return err
		}
	}
	return m.o.Store.PutJSON(keySeeded, true)
}

func presetName(id string) string {
	p, _ := config.PresetByID(id)
	return p.Name
}

// renamePTB gives PTB preset sources that still carry the pre-1.0.1 default name the new name,
// once per installation. Names the user chose stay as they are, also when chosen later.
func (m *Monitor) renamePTB() error {
	var done bool
	if ok, err := m.o.Store.GetJSON(keyPTBRenamed, &done); err != nil || ok {
		return err
	}
	srcs, err := m.o.Store.ListSources()
	if err != nil {
		return err
	}
	now := m.o.Now().UnixMilli()
	for _, s := range srcs {
		if s.Kind != "preset" || s.Preset != "ptb" || s.Name != config.OldPTBName {
			continue
		}
		s.Name, s.UpdatedAt = config.PTBName, now
		if err := m.o.Store.UpdateSource(s); err != nil {
			return err
		}
		slog.Info("renamed the PTB source", "id", s.ID, "name", s.Name)
	}
	return m.o.Store.PutJSON(keyPTBRenamed, true)
}

// Store keys the demo (internal/demo) seeds before New, so New neither seeds nor renames.
const (
	KeySettings   = keySettings
	KeyServer     = keyServer
	KeyNetwork    = keyNetwork
	KeySeeded     = keySeeded
	KeyPTBRenamed = keyPTBRenamed
)

// SetProc wires the supervisor (it calls back into Prepare and OnExit).
func (m *Monitor) SetProc(p Proc) { m.proc = p }

// ---------------------------------------------------------------- configuration

func parseAddr(s string) (netip.Addr, bool) {
	a, err := netip.ParseAddr(s)
	return a, err == nil
}

// serverAddrs returns the configured addresses (v4 first).
func (n netState) addrs() []netip.Addr {
	var out []netip.Addr
	if a, ok := parseAddr(n.network.IPv4); ok {
		out = append(out, a)
	}
	if a, ok := parseAddr(n.network.IPv6); ok {
		out = append(out, a)
	}
	return out
}

type netState struct{ network config.Network }

func (m *Monitor) ownAddrsLocked() []netip.Addr { return netState{m.network}.addrs() }

// usableLocked reports whether an address can be served right now.
func (m *Monitor) usableLocked(a netip.Addr) bool {
	k := a.String()
	if _, c := m.conflicts[k]; c {
		return false
	}
	if _, e := m.ensureErr[k]; e {
		return false
	}
	if m.held[k] {
		return false
	}
	return m.o.Net.Present(a)
}

// desiredLocked returns what chronyd should be configured with.
func (m *Monitor) desiredLocked() (serve bool, v4, v6 string) {
	if !m.network.Configured() || !m.server.Enabled || m.forceClientOnly {
		return false, "", ""
	}
	a4, ok := parseAddr(m.network.IPv4)
	if !ok || !m.usableLocked(a4) {
		return false, "", ""
	}
	if a6, ok := parseAddr(m.network.IPv6); ok && m.usableLocked(a6) {
		v6 = a6.String()
	}
	return true, a4.String(), v6
}

// Prepare writes chrony.conf and the sources file; the supervisor calls it before every start.
// Our chronyd is not running then, so every socket on a server address is foreign: an address
// another process answers port 123 on is left out of the bind before chronyd can share it.
func (m *Monitor) Prepare() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.bound = nil
	m.refreshHeldLocked()
	if err := m.writeConfigLocked(); err != nil {
		return err
	}
	if m.renderedServe {
		for _, s := range []string{m.renderedV4, m.renderedV6} {
			if a, ok := parseAddr(s); ok {
				m.bound = append(m.bound, a)
			}
		}
	}
	return nil
}

// foreignLocked reports whether another process answers port 123 on a.
func (m *Monitor) foreignLocked(a netip.Addr) bool {
	return m.o.Net.ForeignPort123(a, containsAddr(m.bound, a))
}

// refreshHeldLocked checks the server addresses for UDP port 123 sockets of other processes.
// chrony binds with SO_REUSEPORT, so a second daemon on the same address does not fail but takes
// part of the requests; for Windows domain members that must come signed from PK95 AD's chrony.
func (m *Monitor) refreshHeldLocked() {
	held := map[string]bool{}
	if m.network.Configured() && m.server.Enabled {
		for _, a := range m.ownAddrsLocked() {
			if m.foreignLocked(a) {
				held[a.String()] = true
			}
		}
	}
	for k := range held {
		if !m.held[k] {
			slog.Warn("another process answers port 123 on the server address; not serving there", "ip", k)
		}
	}
	for k := range m.held {
		if !held[k] {
			slog.Info("port 123 on the server address is free again", "ip", k)
		}
	}
	m.held = held
}

func (m *Monitor) writeConfigLocked() error {
	for _, d := range m.o.Paths.Dirs() {
		if err := os.MkdirAll(d, 0o750); err != nil {
			return err
		}
		// MkdirAll keeps the mode of an existing directory. chronyd refuses its command socket
		// when the socket's directory is more open than 0770 ("Wrong permissions").
		if err := os.Chmod(d, 0o750); err != nil {
			return err
		}
		if m.o.Chown != nil {
			if err := m.o.Chown(d); err != nil {
				return err
			}
		}
	}
	serve, v4, v6 := m.desiredLocked()
	conf := chrony.RenderConf(chrony.ConfInput{Paths: m.o.Paths, Serve: serve, BindV4: v4, BindV6: v6,
		Server: m.server, MinSources: m.settings.MinSources, LeapList: m.o.LeapList})
	if err := chrony.WriteFile(m.o.Paths.Conf, conf, 0o644); err != nil {
		return err
	}
	if err := chrony.WriteFile(filepath.Join(m.o.Paths.SourcesDir(), chrony.SourceFile),
		chrony.RenderSources(m.sources), 0o644); err != nil {
		return err
	}
	m.renderedServe, m.renderedV4, m.renderedV6 = serve, v4, v6
	return nil
}

// ChronydArgs returns the extra chronyd options for the configuration Prepare wrote last
// (-4 without an IPv6 server address). The supervisor calls it right after Prepare.
func (m *Monitor) ChronydArgs() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return chrony.Args(m.renderedV6)
}

// OnExit is called by the supervisor after chronyd exited unexpectedly.
func (m *Monitor) OnExit(bind chrony.BindState) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if bind.Fatal && m.renderedServe {
		// No server socket could be opened: keep syncing as a client and retry later.
		m.forceClientOnly = true
		m.backoffLocked(m.o.Now())
		slog.Warn("no NTP server socket could be opened; running as client only", "errors", bind.Errors)
	}
}

// Settings returns the settings.
func (m *Monitor) Settings() config.Settings {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.settings
}

// SetSettings stores new settings; a new min_sources restarts chronyd.
func (m *Monitor) SetSettings(s config.Settings) error {
	m.mu.Lock()
	restart := s.MinSources != m.settings.MinSources
	if err := m.o.Store.PutJSON(keySettings, s); err != nil {
		m.mu.Unlock()
		return err
	}
	m.settings = s
	m.mu.Unlock()
	if restart {
		return m.restart()
	}
	return nil
}

// Server returns the server part.
func (m *Monitor) Server() config.Server {
	m.mu.Lock()
	defer m.mu.Unlock()
	s := m.server
	s.Allow = append([]string{}, m.server.Allow...)
	s.Deny = append([]string{}, m.server.Deny...)
	return s
}

// SetServer stores the server part. allow/deny apply at runtime; the rest restarts chronyd.
func (m *Monitor) SetServer(ctx context.Context, s config.Server) (bool, error) {
	m.mu.Lock()
	old := m.server
	if err := m.o.Store.PutJSON(keyServer, s); err != nil {
		m.mu.Unlock()
		return false, err
	}
	m.server = s
	restart := old.Enabled != s.Enabled || old.RateLimit != s.RateLimit || old.Local != s.Local
	accessChanged := strings.Join(old.Allow, ",") != strings.Join(s.Allow, ",") ||
		strings.Join(old.Deny, ",") != strings.Join(s.Deny, ",")
	serving := m.renderedServe
	var err error
	if !restart {
		err = m.writeConfigLocked()
	}
	m.mu.Unlock()
	if err != nil {
		return false, err
	}
	if restart {
		return true, m.restart()
	}
	if accessChanged && serving {
		if err := m.o.Chrony.SetAccess(ctx, s.Allow, s.Deny); err != nil {
			slog.Warn("runtime allow/deny failed, restarting chronyd", "error", err)
			return true, m.restart()
		}
	}
	return false, nil
}

// Network returns the network configuration.
func (m *Monitor) Network() config.Network {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.network
}

// OwnAddrs returns the configured server addresses.
func (m *Monitor) OwnAddrs() []netip.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.ownAddrsLocked()
}

// Defaults returns the defaults of GET /api/network. The address suggestion (arping probes)
// is computed in the background and cached for 10 minutes.
func (m *Monitor) Defaults(ctx context.Context) netcfg.Defaults {
	own := m.OwnAddrs()
	m.defaultsMu.Lock()
	cached, at := m.defaults, m.defaultsAt
	m.defaultsMu.Unlock()
	d := m.o.Net.Defaults(ctx, m.o.DefaultIP, own, false, m.boundAddrs())
	if d.IPv4 != "" { // operator value
		return d
	}
	if !at.IsZero() {
		d.IPv4, d.IPv4Source = cached.IPv4, cached.IPv4Source
	}
	if at.IsZero() || m.o.Now().Sub(at) > 10*time.Minute {
		m.defaultsMu.Lock()
		if m.defaultsAt == at { // one refresh at a time
			m.defaultsAt = m.o.Now()
			if at.IsZero() {
				m.defaultsAt = m.o.Now().Add(-10*time.Minute + 30*time.Second)
			}
			go m.refreshDefaults(own)
		}
		m.defaultsMu.Unlock()
	}
	return d
}

func (m *Monitor) refreshDefaults(own []netip.Addr) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	d := m.o.Net.Defaults(ctx, m.o.DefaultIP, own, true, m.boundAddrs())
	m.defaultsMu.Lock()
	m.defaults, m.defaultsAt = d, m.o.Now()
	m.defaultsMu.Unlock()
}

// boundAddrs returns the server addresses our chronyd was started on.
func (m *Monitor) boundAddrs() []netip.Addr {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Clone(m.bound)
}

// foreign is foreignLocked for callers that do not hold m.mu.
func (m *Monitor) foreign(a netip.Addr) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.foreignLocked(a)
}

// CheckAddress runs GET /api/network/check. An address on which another process answers port
// 123 is not ok: chrony would share it (SO_REUSEPORT) instead of failing.
func (m *Monitor) CheckAddress(ctx context.Context, ip, mode string) netcfg.CheckResult {
	res := m.o.Net.Check(ctx, ip, mode, m.OwnAddrs())
	if a, err := netip.ParseAddr(res.IP); res.OK && err == nil && m.foreign(a) {
		res.OK, res.PortInUse, res.Message = false, true, netcfg.HeldMessage(a)
	}
	return res
}

// ValidateNetwork checks a network change without touching the network (arping is left to
// /api/network/check; here only the rules that would make chrony fail).
func (m *Monitor) ValidateNetwork(n config.Network) map[string]string {
	errs := map[string]string{}
	if n.IPMode != "managed" && n.IPMode != "existing" {
		errs["ip_mode"] = "Ungültige Auswahl."
		return errs
	}
	info, err := m.o.Net.Info()
	if err != nil {
		errs["ipv4"] = "Die Netzwerkschnittstellen lassen sich nicht lesen."
		return errs
	}
	own := m.OwnAddrs()
	// A new address on which another process answers port 123 is refused. The current address
	// stays editable (e.g. dns_name); the runtime check reports it as port_in_use.
	held := func(a netip.Addr) bool { return !containsAddr(own, a) && m.foreign(a) }
	a4, err := netip.ParseAddr(n.IPv4)
	switch {
	case n.IPv4 == "":
		errs["ipv4"] = "Pflichtfeld."
	case err != nil || !a4.Is4():
		errs["ipv4"] = "Keine gültige IPv4-Adresse."
	default:
		if msg := netcfg.Validate(info, a4, n.IPMode, own); msg != "" {
			errs["ipv4"] = msg
		} else if held(a4) {
			errs["ipv4"] = netcfg.HeldMessage(a4)
		}
	}
	if n.IPv6 != "" {
		a6, err := netip.ParseAddr(n.IPv6)
		if err != nil || !a6.Is6() || a6.Is4In6() || a6.Zone() != "" {
			errs["ipv6"] = "Keine gültige IPv6-Adresse."
		} else if msg := netcfg.Validate(info, a6, n.IPMode, own); msg != "" {
			errs["ipv6"] = msg
		} else if held(a6) {
			errs["ipv6"] = netcfg.HeldMessage(a6)
		}
	}
	if n.DNSName != "" && !config.ValidHostname(n.DNSName) {
		errs["dns_name"] = "Kein gültiger Name (z. B. zeit.muster.internal)."
	}
	return errs
}

// SetNetwork stores a new server address and restarts chronyd. Old managed addresses are removed.
func (m *Monitor) SetNetwork(ctx context.Context, n config.Network) error {
	if a, ok := parseAddr(n.IPv4); ok {
		n.IPv4 = a.String()
	}
	if a, ok := parseAddr(n.IPv6); ok {
		n.IPv6 = a.String()
	}
	m.mu.Lock()
	old := m.network
	addrsChanged := old.IPMode != n.IPMode || old.IPv4 != n.IPv4 || old.IPv6 != n.IPv6
	if err := m.o.Store.PutJSON(keyNetwork, n); err != nil {
		m.mu.Unlock()
		return err
	}
	m.network = n
	if addrsChanged {
		m.resetAddrStateLocked()
	}
	m.mu.Unlock()
	if !addrsChanged {
		return nil // only dns_name
	}
	if old.IPMode == "managed" {
		m.removeManaged(ctx, old, n)
	}
	m.ensureAddresses(ctx, nil)
	return m.restart()
}

// ClearNetwork goes back to unconfigured (client only).
func (m *Monitor) ClearNetwork(ctx context.Context) error {
	m.mu.Lock()
	old := m.network
	n := config.DefaultNetwork()
	if err := m.o.Store.PutJSON(keyNetwork, n); err != nil {
		m.mu.Unlock()
		return err
	}
	m.network = n
	m.resetAddrStateLocked()
	m.mu.Unlock()
	if old.IPMode == "managed" {
		m.removeManaged(ctx, old, n)
	}
	return m.restart()
}

func (m *Monitor) resetAddrStateLocked() {
	m.forceClientOnly = false
	m.conflicts = map[string]string{}
	m.ensureErr = map[string]string{}
	m.held = map[string]bool{}
	m.lastConflictAt = time.Time{}
	m.retryAt = time.Time{}
	m.retryDelay = 0
	m.ev.portSent = map[string]bool{}
	m.ev.conflictSent = map[string]bool{}
	m.ev.problem = false
}

// removeManaged deletes the old managed addresses that the new configuration does not use.
func (m *Monitor) removeManaged(ctx context.Context, old, next config.Network) {
	info, _ := m.o.Net.Info()
	keep := map[netip.Addr]bool{}
	if next.IPMode == "managed" {
		for _, a := range (netState{next}).addrs() {
			keep[a] = true
		}
	}
	for _, a := range (netState{old}).addrs() {
		if keep[a] {
			continue
		}
		if err := m.o.Net.Remove(ctx, info.Interface, a, bitsFor(info, a)); err != nil {
			slog.Warn("removing old server address failed", "ip", a, "error", err)
		}
	}
}

func bitsFor(info netcfg.Info, a netip.Addr) int {
	if a.Is4() {
		if info.Subnet4.IsValid() && info.Subnet4.Contains(a) {
			return info.Subnet4.Bits()
		}
		return 32
	}
	for _, p := range info.Prefixes6 {
		if p.Contains(a) {
			return p.Bits()
		}
	}
	return 64
}

// ensureAddresses adds the managed addresses that are missing and not in conflict. A missing
// address is first checked for another device on it (in parallel, so a restart waits for one
// check at most), unless checked says that was just done. A check that cannot run (no rights,
// tool missing) reports no conflict, so the address is added as before.
func (m *Monitor) ensureAddresses(ctx context.Context, checked map[netip.Addr]bool) {
	m.mu.Lock()
	n := m.network
	conflicts := make(map[string]bool, len(m.conflicts))
	for k := range m.conflicts {
		conflicts[k] = true
	}
	m.mu.Unlock()
	if n.IPMode != "managed" || !n.Configured() {
		return
	}
	info, err := m.o.Net.Info()
	if err != nil {
		return
	}
	var missing []netip.Addr
	for _, a := range (netState{n}).addrs() {
		if !conflicts[a.String()] && !checked[a] && !m.o.Net.Present(a) {
			missing = append(missing, a)
		}
	}
	found := make([]string, len(missing))
	taken := make([]bool, len(missing))
	var wg sync.WaitGroup
	for i, a := range missing {
		wg.Add(1)
		go func() {
			defer wg.Done()
			found[i], taken[i] = m.o.Net.Conflict(ctx, info.Interface, a)
		}()
	}
	wg.Wait()
	for i, a := range missing {
		if taken[i] {
			slog.Warn("address conflict, not added", "ip", a, "mac", found[i])
			m.mu.Lock()
			m.conflicts[a.String()] = found[i]
			m.mu.Unlock()
			conflicts[a.String()] = true
		}
	}
	for _, a := range (netState{n}).addrs() {
		if conflicts[a.String()] {
			continue
		}
		err := m.o.Net.Ensure(ctx, info.Interface, a, bitsFor(info, a))
		m.mu.Lock()
		if err != nil {
			m.ensureErr[a.String()] = fmt.Sprintf("Die Adresse %s ließ sich nicht einrichten: %s", a, err)
		} else {
			delete(m.ensureErr, a.String())
		}
		m.mu.Unlock()
	}
}

// Shutdown stops chronyd and removes managed addresses (clean stop of the container).
func (m *Monitor) Shutdown(ctx context.Context) {
	if m.proc != nil {
		m.proc.Stop("stopped")
	}
	m.mu.Lock()
	n := m.network
	m.mu.Unlock()
	if n.IPMode == "managed" && n.Configured() {
		m.removeManaged(ctx, n, config.DefaultNetwork())
	}
}

func (m *Monitor) restart() error {
	if m.proc == nil {
		return nil
	}
	m.mu.Lock()
	backup := m.backup
	m.mu.Unlock()
	if backup {
		return nil
	}
	return m.proc.Restart()
}

// ---------------------------------------------------------------- sources

// Sources returns the configured sources.
func (m *Monitor) Sources() []store.Source {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]store.Source(nil), m.sources...)
}

// ReloadSources re-reads the sources from the store, writes the sources file and lets chronyd
// reload it (no restart).
func (m *Monitor) ReloadSources(ctx context.Context) error {
	srcs, err := m.o.Store.ListSources()
	if err != nil {
		return err
	}
	m.mu.Lock()
	m.sources = srcs
	err = chrony.WriteFile(filepath.Join(m.o.Paths.SourcesDir(), chrony.SourceFile), chrony.RenderSources(srcs), 0o644)
	m.mu.Unlock()
	if err != nil {
		return err
	}
	if err := m.o.Chrony.ReloadSources(ctx); err != nil {
		slog.Warn("chronyc reload sources failed", "error", err)
	}
	return nil
}

// ---------------------------------------------------------------- backup

// backupHold is how long chronyd stays stopped after a backup prepare when Core does not stop
// the container; Options.BackupHold shortens it in tests.
func (m *Monitor) backupHold() time.Duration {
	if m.o.BackupHold > 0 {
		return m.o.BackupHold
	}
	return 10 * time.Minute
}

// BackupPrepare checkpoints the database and stops chronyd so it writes its drift file. chronyd
// starts again after 10 minutes if Core does not stop the container.
func (m *Monitor) BackupPrepare() error {
	if err := m.o.Store.Checkpoint(); err != nil {
		return err
	}
	m.mu.Lock()
	m.backup = true
	m.backupGen++ // a second backup within 10 minutes gets its own 10 minutes
	gen := m.backupGen
	m.mu.Unlock()
	if m.proc != nil {
		m.proc.Stop("backup")
	}
	time.AfterFunc(m.backupHold(), func() {
		m.mu.Lock()
		was := m.backup && m.backupGen == gen
		if was {
			m.backup = false
		}
		m.mu.Unlock()
		if was && m.proc != nil {
			_ = m.proc.Start()
		}
	})
	return nil
}

// ---------------------------------------------------------------- run loop

// Run ensures the address, starts chronyd and polls until ctx is done.
func (m *Monitor) Run(ctx context.Context) {
	m.ensureAddresses(ctx, nil)
	if m.proc != nil {
		if err := m.proc.Start(); err != nil {
			slog.Error("chronyd did not start", "error", err)
		}
	}
	t := time.NewTicker(pollEvery)
	defer t.Stop()
	// First poll after chronyd had a moment to open its socket.
	first := time.NewTimer(2 * time.Second)
	defer first.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-first.C:
			m.Poll(ctx)
		case <-t.C:
			m.Poll(ctx)
		}
	}
}

// Poll reads chronyd and updates the snapshot; once a minute it also records statistics and
// clients and checks the server address.
func (m *Monitor) Poll(ctx context.Context) {
	now := m.o.Now()
	m.mu.Lock()
	backup := m.backup
	m.mu.Unlock()
	if backup {
		return
	}
	minute := m.lastMinute.IsZero() || now.Sub(m.lastMinute) >= time.Minute-time.Second
	if minute {
		m.lastMinute = now
		m.checkAddresses(ctx, now)
	}

	var proc chrony.ProcState
	var bind chrony.BindState
	if m.proc != nil {
		proc, bind = m.proc.Snapshot()
	}
	live := liveData{}
	tr, err := m.o.Chrony.Tracking(ctx)
	if err == nil {
		live.ok = true
		live.tracking = tr
		if m.proc != nil {
			m.proc.MarkReady()
			if proc.State == "starting" {
				proc.State = "running"
			}
		}
		live.sources, _ = m.o.Chrony.Sources(ctx)
		live.stats, _ = m.o.Chrony.SourceStats(ctx)
		live.auth, _ = m.o.Chrony.AuthData(ctx)
	} else if proc.State == "running" {
		slog.Debug("chronyc", "error", err)
	}

	st := m.evaluate(now, proc, bind, live)
	m.mu.Lock()
	m.snap = st
	m.mu.Unlock()

	if minute {
		m.minuteWork(ctx, now, st, live.ok)
	}
}

type liveData struct {
	ok       bool
	tracking chrony.Tracking
	sources  []chrony.SourceRow
	stats    []chrony.SourceStatsRow
	auth     []chrony.AuthRow
}

// checkAddresses re-adds missing managed addresses, checks conflicts every 5 minutes and
// retries the server sockets after a port conflict.
func (m *Monitor) checkAddresses(ctx context.Context, now time.Time) {
	m.mu.Lock()
	n := m.network
	enabled := m.server.Enabled
	checkConflict := now.Sub(m.lastConflictAt) >= conflictEvery
	if checkConflict {
		m.lastConflictAt = now
	}
	m.mu.Unlock()
	if !n.Configured() || !enabled {
		return
	}
	info, _ := m.o.Net.Info()
	checked := map[netip.Addr]bool{}
	if n.IPMode == "managed" && checkConflict {
		for _, a := range (netState{n}).addrs() {
			mac, conflict := m.o.Net.Conflict(ctx, info.Interface, a)
			checked[a] = true
			m.mu.Lock()
			_, had := m.conflicts[a.String()]
			if conflict {
				m.conflicts[a.String()] = mac
			} else {
				delete(m.conflicts, a.String())
			}
			m.mu.Unlock()
			if conflict && !had {
				slog.Warn("address conflict", "ip", a, "mac", mac)
				_ = m.o.Net.Remove(ctx, info.Interface, a, bitsFor(info, a))
			}
		}
	}
	m.ensureAddresses(ctx, checked)

	// Snapshot before taking m.mu: the supervisor holds its lock while it calls Prepare, which
	// takes m.mu, so the opposite order could deadlock.
	var bind chrony.BindState
	if m.proc != nil {
		_, bind = m.proc.Snapshot()
	}

	// Restart chronyd when what it should serve differs from what it was started with, or a
	// port conflict may be gone.
	m.mu.Lock()
	m.refreshHeldLocked()
	restart := false
	serve, _, v6 := m.desiredLocked()
	if m.forceClientOnly && !now.Before(m.retryAt) {
		free := true
		for _, a := range m.ownAddrsLocked() {
			// The test bind succeeds next to a chronyd (SO_REUSEPORT); /proc shows it.
			if ok, _ := m.o.Net.PortFree(a); (!ok || m.foreignLocked(a)) && a.Is4() {
				free = false
			}
		}
		if free {
			m.forceClientOnly = false
			restart = true
		} else {
			m.retryAt = now.Add(minRetry)
		}
	} else if !m.forceClientOnly && (serve != m.renderedServe || v6 != m.renderedV6) {
		restart = true
	}
	if m.proc != nil && !restart && m.renderedServe {
		// Partial failure (e.g. the IPv6 address): retry when the port looks free.
		for addr := range bind.Errors {
			a, ok := parseAddr(addr)
			if !ok || !containsAddr(m.ownAddrsLocked(), a) || now.Before(m.retryAt) {
				continue
			}
			if free, _ := m.o.Net.PortFree(a); free {
				restart = true
				m.backoffLocked(now)
				break
			}
			m.retryAt = now.Add(minRetry)
		}
	}
	m.mu.Unlock()
	if restart {
		slog.Info("restarting chronyd for the server address")
		if err := m.restart(); err != nil {
			slog.Warn("restart failed", "error", err)
		}
	}
}

// backoffLocked schedules the next restart attempt after a bind failure. The bind probe runs every
// minute while the port is held (docs/api.md → time.port_in_use); when the probe said free but
// chronyd still could not bind, the next attempt backs off from 1 to 30 minutes.
func (m *Monitor) backoffLocked(now time.Time) {
	m.retryDelay = min(max(m.retryDelay*2, minRetry), maxRetry)
	m.retryAt = now.Add(m.retryDelay)
}

func containsAddr(list []netip.Addr, a netip.Addr) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

// minuteWork records the sample and the client counters, checks the offset and prunes hourly.
func (m *Monitor) minuteWork(ctx context.Context, now time.Time, st Status, chronyOK bool) {
	ms := now.UnixMilli()
	if chronyOK {
		if err := m.o.Store.AddSample(store.Sample{At: ms - ms%60000, OffsetMS: st.Sync.OffsetMS,
			RMSOffsetMS: st.Sync.RMSOffsetMS, FrequencyPPM: st.Sync.FrequencyPPM, Stratum: st.Sync.Stratum,
			StateRank: store.StateRank(st.Sync.State)}); err != nil {
			slog.Warn("store sample", "error", err)
		}
		m.offsetCheck(st)
		if st.Server.State != "unconfigured" && st.Server.State != "disabled" {
			m.recordClients(ctx, now)
		}
	}
	if now.Sub(m.lastPrune) >= time.Hour {
		m.lastPrune = now
		if err := m.o.Store.Prune(ms, m.Settings().StatsDays); err != nil {
			slog.Warn("prune", "error", err)
		}
	}
}

func (m *Monitor) recordClients(ctx context.Context, now time.Time) {
	rows, err := m.o.Chrony.Clients(ctx)
	if err != nil {
		slog.Debug("chronyc clients", "error", err)
		return
	}
	ms := now.UnixMilli()
	var deltas []store.ClientDelta
	for _, r := range rows {
		a, err := netip.ParseAddr(r.Address)
		if err != nil {
			continue
		}
		if r.NTPHits == 0 && r.NTPDrops == 0 && r.LastNTPAgo >= chrony.Never {
			continue // only command or NTS-KE traffic
		}
		fam := "ipv4"
		if a.Is6() && !a.Is4In6() {
			fam = "ipv6"
		}
		seen := ms
		if r.LastNTPAgo < chrony.Never {
			seen = ms - r.LastNTPAgo*1000
		}
		deltas = append(deltas, store.ClientDelta{Address: a.Unmap().String(), Family: fam, Requests: r.NTPHits,
			Dropped: r.NTPDrops, IntervalLog: r.NTPInterval, LastSeenAt: seen})
	}
	if err := m.o.Store.RecordClients(ms, deltas); err != nil {
		slog.Warn("store clients", "error", err)
	}
	if m.Settings().ResolveClientNames {
		m.resolveNames(ctx, deltas, now)
	}
}

func (m *Monitor) resolveNames(ctx context.Context, deltas []store.ClientDelta, now time.Time) {
	resolve := m.o.Resolve
	if resolve == nil {
		resolve = func(ctx context.Context, addr string) string {
			ctx, cancel := context.WithTimeout(ctx, time.Second)
			defer cancel()
			names, err := net.DefaultResolver.LookupAddr(ctx, addr)
			if err != nil || len(names) == 0 {
				return ""
			}
			return strings.TrimSuffix(names[0], ".")
		}
	}
	done := 0
	for _, d := range deltas {
		m.namesMu.Lock()
		e, ok := m.names[d.Address]
		m.namesMu.Unlock()
		if ok && now.Sub(e.at) < time.Hour {
			continue
		}
		if done >= 50 {
			break
		}
		done++
		name := resolve(ctx, d.Address)
		m.namesMu.Lock()
		m.names[d.Address] = nameEntry{name: name, at: now}
		m.namesMu.Unlock()
	}
}

// ClientName returns the cached reverse DNS name ("" if unknown or switched off).
func (m *Monitor) ClientName(addr string) string {
	if !m.Settings().ResolveClientNames {
		return ""
	}
	m.namesMu.Lock()
	defer m.namesMu.Unlock()
	return m.names[addr].name
}

func (m *Monitor) offsetCheck(st Status) {
	if st.Sync.State != "synced" {
		return
	}
	set := m.Settings()
	warn := float64(set.OffsetWarnMS)
	off := math.Abs(st.Sync.OffsetMS)
	m.mu.Lock()
	defer m.mu.Unlock()
	switch {
	case off > warn:
		m.ev.offsetCount++
		if m.ev.offsetCount >= 3 && !m.ev.offsetSent {
			m.ev.offsetSent = true
			m.o.Events.Send(events.OffsetHigh,
				fmt.Sprintf("Zeitserver: Uhr weicht um %s ab", fmtMS(st.Sync.OffsetMS)),
				fmt.Sprintf("Die Uhr des Proxmox-Hosts weicht um %s von %s ab (Grenze %d ms). Bitte die Zeitquellen des Hosts prüfen.",
					fmtMS(st.Sync.OffsetMS), st.Sync.Reference, set.OffsetWarnMS),
				map[string]any{"offset_ms": st.Sync.OffsetMS, "threshold_ms": set.OffsetWarnMS, "reference": st.Sync.Reference})
		}
	case off < 0.8*warn:
		m.ev.offsetCount = 0
		if m.ev.offsetSent {
			m.ev.offsetSent = false
			m.o.Events.Send(events.OffsetOK, "Zeitserver: Abweichung wieder normal",
				fmt.Sprintf("Die Uhr weicht nur noch um %s ab.", fmtMS(st.Sync.OffsetMS)),
				map[string]any{"offset_ms": st.Sync.OffsetMS})
		}
	}
}

func fmtMS(v float64) string {
	if math.Abs(v) >= 1000 {
		return strings.Replace(fmt.Sprintf("%.1f s", v/1000), ".", ",", 1)
	}
	return strings.Replace(fmt.Sprintf("%.1f ms", v), ".", ",", 1)
}

// ---------------------------------------------------------------- snapshot access

// Status returns the last snapshot.
func (m *Monitor) Status() Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	st := m.snap
	st.Warnings = append([]Warning{}, m.snap.Warnings...)
	return st
}

// Started returns when the app started.
func (m *Monitor) Started() time.Time { return m.started }

// sortSources orders the live servers by state, then name.
func sortServers(list []ServerLive) {
	rank := map[string]int{"selected": 0, "candidate": 1, "outlier": 2, "falseticker": 3, "unusable": 4, "unreachable": 5}
	sort.SliceStable(list, func(i, j int) bool {
		if rank[list[i].State] != rank[list[j].State] {
			return rank[list[i].State] < rank[list[j].State]
		}
		return list[i].Name < list[j].Name
	})
}

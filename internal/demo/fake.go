package demo

import (
	"context"
	"fmt"
	"hash/fnv"
	"math"
	"net/netip"
	"sort"
	"strings"
	"sync"
	"time"

	"pk95time/internal/chrony"
	"pk95time/internal/config"
	"pk95time/internal/netcfg"
	"pk95time/internal/store"
)

// ---------------------------------------------------------------- chronyc

// Chronyc answers chronyc's commands from the sample data and the sources in the store, so
// sources a visitor adds, switches off or deletes show up as with a real chronyd.
type Chronyc struct {
	Store *store.Store
	Start time.Time
	Now   func() time.Time

	mu      sync.Mutex
	lastRun time.Time          // last `clients -r`
	carry   map[string]float64 // requests not yet whole, per client
	lastHit map[string]time.Time
}

// row is one time server in chronyc's view.
type row struct {
	name   string // the configured name (-N)
	server server
	nts    bool
}

func (c *Chronyc) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// Run implements chrony.Runner.
func (c *Chronyc) Run(_ context.Context, args ...string) ([]byte, error) {
	switch strings.Join(args, " ") {
	case "tracking":
		return c.tracking()
	case "sources":
		return c.sources(false)
	case "-N sources":
		return c.sources(true)
	case "sourcestats":
		return c.sourceStats()
	case "authdata":
		return c.authData()
	case "clients -r":
		return c.clients(), nil
	}
	// reload sources, -m deny all / allow / deny …: nothing to do without a chronyd
	return nil, nil
}

// rows lists the servers of the enabled sources, the selected one marked with "*".
func (c *Chronyc) rows() ([]row, error) {
	srcs, err := c.Store.ListSources()
	if err != nil {
		return nil, err
	}
	known := map[string][]server{}
	for _, s := range sources(c.Start) {
		known[seedKey(s.src)] = s.servers
	}
	elapsed := int(c.now().Sub(c.Start).Seconds())
	var out []row
	for _, s := range srcs {
		if !s.Enabled {
			continue
		}
		servers, ok := known[seedKey(s)]
		if !ok {
			servers = invent(s)
		}
		for _, sv := range servers {
			if sv.lastRx >= 0 {
				sv.lastRx = (sv.lastRx + elapsed) % 1024
			}
			out = append(out, row{name: sv.name, server: sv, nts: s.NTS})
		}
	}
	// The selected server is PTB's first while it runs; without it the best candidate takes over.
	selected := -1
	for i, r := range out {
		if r.server.state == "*" {
			selected = i
		}
	}
	if selected < 0 {
		for i, r := range out {
			if r.server.state == "+" && (selected < 0 || r.server.stratum < out[selected].server.stratum) {
				selected = i
			}
		}
		if selected >= 0 {
			out[selected].server.state = "*"
		}
	}
	return out, nil
}

func seedKey(s store.Source) string {
	if s.Kind == "preset" {
		return "preset " + s.Preset
	}
	return "server " + strings.ToLower(s.Address)
}

// invent makes up the servers of a source the visitor added: a plausible answer from a
// documentation address.
func invent(s store.Source) []server {
	var names []string
	pool := s.Kind == "pool"
	if s.Kind == "preset" {
		if p, ok := config.PresetByID(s.Preset); ok {
			names, pool = p.Servers, p.Pool
		}
	} else {
		names = []string{s.Address}
	}
	if pool && len(names) == 1 {
		n := s.MaxSources
		if n <= 0 || n > 4 {
			n = 4
		}
		names = []string{names[0], names[0], names[0], names[0]}[:n]
	}
	var out []server
	for i, n := range names {
		key := fmt.Sprintf("%s %d", n, i)
		addr := n
		if _, err := netip.ParseAddr(n); err != nil {
			addr = fmt.Sprintf("203.0.113.%d", 100+hash(key)%50)
		}
		out = append(out, server{name: n, addr: addr, state: "+", stratum: 1 + int(hash(key)%2), reach: 0377,
			lastRx: int(hash(key) % 900), offsetMS: math.Round(noise(key)*800) / 1000})
	}
	return out
}

func hash(s string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(s))
	return h.Sum64()
}

// offsetAt is the clock offset in ms at t: 0.412 at the start, then around 0.35 ms.
func (c *Chronyc) offsetAt(t time.Time) float64 {
	m := int64(t.Sub(c.Start) / time.Minute)
	if m <= 0 {
		return 0.412
	}
	return math.Round((0.35+0.35*noise(fmt.Sprintf("live %d", m)))*1000) / 1000
}

func (c *Chronyc) tracking() ([]byte, error) {
	rows, err := c.rows()
	if err != nil {
		return nil, err
	}
	now := c.now()
	for _, r := range rows {
		if r.server.state != "*" {
			continue
		}
		a, _ := netip.ParseAddr(r.server.addr)
		refID := "7F000001"
		if a.Is4() {
			b := a.As4()
			refID = fmt.Sprintf("%02X%02X%02X%02X", b[0], b[1], b[2], b[3])
		}
		if r.server.addr == "198.51.100.17" {
			refID = "C6336411" // as in TimeDemo
		}
		refTime := float64(now.Add(-time.Duration(r.server.lastRx)*time.Second).UnixMilli()) / 1000
		return fmt.Appendf(nil, "%s,%s,%d,%.3f,%.9f,%.9f,%.9f,%.3f,%.3f,%.3f,%.9f,%.9f,%.1f,Normal\n",
			refID, r.server.addr, r.server.stratum+1, refTime, -c.offsetAt(now)/1000, 0.000038, 0.000121,
			-12.304, 0.002, 0.041, 0.0182, 0.0009, 1031.4), nil
	}
	// no source: chronyd serves its own clock (local stratum 10, orphan)
	return fmt.Appendf(nil, "%s,127.127.1.1,10,%.3f,0.000000000,0.000000000,0.000000000,-12.304,0.000,0.041,0.000000000,0.000100000,0.0,Normal\n",
		chrony.LocalRefID, float64(now.UnixMilli())/1000), nil
}

func (c *Chronyc) sources(named bool) ([]byte, error) {
	rows, err := c.rows()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, r := range rows {
		s := r.server
		addr := s.addr
		if named {
			addr = r.name
		}
		lastRx := int64(s.lastRx)
		if s.lastRx < 0 {
			lastRx = chrony.Never
		}
		poll := 10
		if s.reach == 0 {
			poll = 6
		}
		off := -s.offsetMS / 1000 // chronyc: positive when the local clock is ahead
		errS := (math.Abs(s.offsetMS)/4 + 2.4) / 1000
		if s.reach == 0 {
			off, errS = 0, 0
		}
		fmt.Fprintf(&b, "^,%s,%s,%d,%d,%o,%d,%.9f,%.9f,%.9f\n", s.state, addr, s.stratum, poll, s.reach, lastRx,
			off, off, errS)
	}
	return []byte(b.String()), nil
}

func (c *Chronyc) sourceStats() ([]byte, error) {
	rows, err := c.rows()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, r := range rows {
		s := r.server
		if s.reach == 0 {
			fmt.Fprintf(&b, "%s,0,0,0,0.000,0.000,0.000000000,0.000000000\n", s.addr)
			continue
		}
		fmt.Fprintf(&b, "%s,12,7,11000,0.003,0.021,%.9f,0.000094000\n", s.addr, -s.offsetMS/1000)
	}
	return []byte(b.String()), nil
}

func (c *Chronyc) authData() ([]byte, error) {
	rows, err := c.rows()
	if err != nil {
		return nil, err
	}
	var b strings.Builder
	for _, r := range rows {
		if r.nts {
			fmt.Fprintf(&b, "%s,NTS,1,15,256,%d,0,0,8,64\n", r.server.addr, 600+r.server.lastRx)
		} else {
			fmt.Fprintf(&b, "%s,-,0,0,0,0,0,0,0,0\n", r.server.addr)
		}
	}
	return []byte(b.String()), nil
}

// clients is `clients -r`: the requests since the last call (only clients that are online ask).
func (c *Chronyc) clients() []byte {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := c.now()
	if c.carry == nil {
		c.carry, c.lastHit = map[string]float64{}, map[string]time.Time{}
		c.lastRun = c.Start
		for _, cl := range clients {
			c.lastHit[cl.addr] = c.Start.Add(-cl.seenAgo)
		}
	}
	since := now.Sub(c.lastRun)
	c.lastRun = now
	var b strings.Builder
	list := append([]client(nil), clients...)
	sort.Slice(list, func(i, j int) bool { return list[i].addr < list[j].addr })
	for _, cl := range list {
		// chronyd keeps every client in its table; the ones that went quiet report no new requests
		var n int64
		if cl.online() {
			weight := 1.0
			if cl.desktop() && !workHours(now) {
				weight = 0.15
			}
			c.carry[cl.addr] += since.Seconds() / cl.interval().Seconds() * weight
			n = int64(c.carry[cl.addr])
			c.carry[cl.addr] -= float64(n)
		}
		if n > 0 {
			c.lastHit[cl.addr] = now
		}
		d := int64(math.Round(float64(n) * cl.dropShare()))
		ago := int64(now.Sub(c.lastHit[cl.addr]).Seconds())
		fmt.Fprintf(&b, "%s,%d,%d,%d,0,%d,0,0,127,%d\n", cl.addr, n, d, cl.pollLog, ago, uint32(chrony.Never))
	}
	return []byte(b.String())
}

// ---------------------------------------------------------------- chronyd

// Proc stands in for the chronyd supervisor: chronyd "runs" since 3 days and 7 hours.
type Proc struct {
	Began   time.Time // the demo's start
	Now     func() time.Time
	Prepare func() error // the monitor writes chrony.conf (into the temporary directory)

	mu    sync.Mutex
	state chrony.ProcState
}

func (p *Proc) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Start implements monitor.Proc.
func (p *Proc) Start() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.state.State == "running" {
		return nil
	}
	return p.startLocked()
}

func (p *Proc) startLocked() error {
	if p.Prepare != nil {
		if err := p.Prepare(); err != nil {
			p.state.State, p.state.LastExit = "stopped", "Konfiguration: "+err.Error()
			return err
		}
	}
	since, pid := p.now(), p.state.PID+1
	if p.state.Since == 0 {
		since, pid = p.Began.Add(-chronyAge), 41 // as in TimeDemo
	}
	p.state = chrony.ProcState{State: "running", PID: pid, Since: since.UnixMilli(), Version: "4.6.1"}
	return nil
}

// Stop implements monitor.Proc.
func (p *Proc) Stop(state string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.state.State = state
}

// Restart implements monitor.Proc.
func (p *Proc) Restart() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.startLocked()
}

// Snapshot implements monitor.Proc.
func (p *Proc) Snapshot() (chrony.ProcState, chrony.BindState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.state, chrony.BindState{Errors: map[string]string{}}
}

// MarkReady implements monitor.Proc.
func (p *Proc) MarkReady() {}

// ---------------------------------------------------------------- network

// Net stands in for the LXC's network: eth0 in 192.168.10.0/24 and 2001:db8:4711:10::/64, the
// devices of TimeDemo answer ARP. Adding an address only marks it present.
type Net struct {
	mu      sync.Mutex
	present map[netip.Addr]bool
}

// NewNet returns the demo network with the server addresses already in place.
func NewNet() *Net {
	n := &Net{present: map[netip.Addr]bool{}}
	for _, a := range append([]string{ipv4, ipv6}, hostIPs...) {
		n.present[netip.MustParseAddr(a)] = true
	}
	return n
}

func (n *Net) info() netcfg.Info {
	i := netcfg.Info{Interface: iface, Own4: netip.MustParsePrefix(hostIPs[0] + "/24"),
		Subnet4: netip.MustParsePrefix("192.168.10.0/24"), Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8:4711:10::/64")}}
	for _, h := range hostIPs {
		i.HostIPs = append(i.HostIPs, netip.MustParseAddr(h))
	}
	return i
}

// Info implements monitor.Net.
func (n *Net) Info() (netcfg.Info, error) { return n.info(), nil }

// Defaults implements monitor.Net.
func (n *Net) Defaults(context.Context, string, []netip.Addr, bool, []netip.Addr) netcfg.Defaults {
	return netcfg.Defaults{Interface: iface, Subnet4: "192.168.10.0/24", Prefixes6: []string{"2001:db8:4711:10::/64"},
		HostIPs: append([]string(nil), hostIPs...), IPv4: ipv4, IPv4Source: "env"}
}

// Check implements monitor.Net with the real validation and the demo's taken addresses.
func (n *Net) Check(ctx context.Context, ip, mode string, own []netip.Addr) netcfg.CheckResult {
	res := netcfg.CheckResult{IP: ip}
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || a.Zone() != "" || a.Is4In6() {
		res.Message = "Keine gültige IP-Adresse."
		return res
	}
	res.IP = a.String()
	if msg := netcfg.Validate(n.info(), a, mode, own); msg != "" {
		res.Message = msg
		return res
	}
	if mode == "managed" && !containsAddr(own, a) {
		if mac, conflict := n.Conflict(ctx, iface, a); conflict {
			res.Message = fmt.Sprintf("Die Adresse %s ist im Netz bereits vergeben (MAC %s).", a, mac)
			return res
		}
	}
	res.OK = true
	return res
}

func containsAddr(list []netip.Addr, a netip.Addr) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

// Conflict implements monitor.Net: the devices of the demo LAN.
func (n *Net) Conflict(_ context.Context, _ string, a netip.Addr) (string, bool) {
	mac, ok := taken[a.String()]
	return mac, ok
}

// Present implements monitor.Net.
func (n *Net) Present(a netip.Addr) bool {
	n.mu.Lock()
	defer n.mu.Unlock()
	return n.present[a]
}

// Ensure implements monitor.Net.
func (n *Net) Ensure(_ context.Context, _ string, a netip.Addr, _ int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.present[a] = true
	return nil
}

// Remove implements monitor.Net.
func (n *Net) Remove(_ context.Context, _ string, a netip.Addr, _ int) error {
	n.mu.Lock()
	defer n.mu.Unlock()
	if !containsAddr(n.info().HostIPs, a) {
		delete(n.present, a)
	}
	return nil
}

// Listening implements monitor.Net.
func (n *Net) Listening(a netip.Addr) bool { return n.Present(a) }

// PortFree implements monitor.Net.
func (n *Net) PortFree(netip.Addr) (bool, error) { return true, nil }

// ForeignPort123 implements monitor.Net.
func (n *Net) ForeignPort123(netip.Addr, bool) bool { return false }

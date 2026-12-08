// Package netcfg manages the server's own LAN address: what the LXC has, whether an address is
// free (arping -D / neighbour solicitation), adding and removing it (ip_mode managed), and
// whether 123/udp on it can be bound.
package netcfg

import (
	"bufio"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Defaults is the defaults object of GET /api/network.
type Defaults struct {
	Interface  string   `json:"interface"`
	Subnet4    string   `json:"subnet4"`
	Prefixes6  []string `json:"prefixes6"`
	HostIPs    []string `json:"host_ips"` // the LXC's main address (default route) last
	IPv4       string   `json:"ipv4"`
	IPv4Source string   `json:"ipv4_source"`
	// ExistingIPv4 is the suggestion for ip_mode "existing": the first IPv4 address of the LXC
	// that is not its main address and on which no other process holds UDP port 123; "" if none.
	ExistingIPv4 string `json:"existing_ipv4"`
}

// Info is what the LXC has right now.
type Info struct {
	Interface string
	Own4      netip.Prefix   // the LXC's primary IPv4 address with its prefix length
	Subnet4   netip.Prefix   // masked
	Prefixes6 []netip.Prefix // on-link global/ULA prefixes of Interface
	HostIPs   []netip.Addr   // all addresses of the LXC (no loopback, no link-local)
}

// HasHostIP reports whether a is one of the LXC's addresses.
func (i Info) HasHostIP(a netip.Addr) bool {
	for _, h := range i.HostIPs {
		if h == a {
			return true
		}
	}
	return false
}

// CheckResult is the answer of GET /api/network/check.
type CheckResult struct {
	IP        string `json:"ip"`
	OK        bool   `json:"ok"`
	PortInUse bool   `json:"port_in_use"`
	Message   string `json:"message"`
}

// Runner executes a command; it returns the combined output and the exit code (-1: not run).
type Runner func(ctx context.Context, name string, args ...string) (string, int, error)

// ExecRunner runs real commands.
func ExecRunner(ctx context.Context, name string, args ...string) (string, int, error) {
	out, err := exec.CommandContext(ctx, name, args...).CombinedOutput()
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return string(out), ee.ExitCode(), nil
	}
	if err != nil {
		return string(out), -1, err
	}
	return string(out), 0, nil
}

// System is the Linux implementation.
type System struct {
	Proc  string // "/proc"
	Run   Runner
	Addrs func() (map[string][]netip.Prefix, error) // interface → addresses
	// BindProbe binds ip:123/udp like chronyd (SO_REUSEADDR, freebind) and closes it again.
	BindProbe func(ip netip.Addr) error
}

// NewSystem returns the real system.
func NewSystem() *System {
	return &System{Proc: "/proc", Run: ExecRunner, Addrs: interfaceAddrs, BindProbe: bindProbe}
}

func interfaceAddrs() (map[string][]netip.Prefix, error) {
	ifs, err := net.Interfaces()
	if err != nil {
		return nil, err
	}
	m := map[string][]netip.Prefix{}
	for _, ifc := range ifs {
		if ifc.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := ifc.Addrs()
		if err != nil {
			continue
		}
		for _, a := range addrs {
			ipn, ok := a.(*net.IPNet)
			if !ok {
				continue
			}
			ip, ok := netip.AddrFromSlice(ipn.IP)
			if !ok {
				continue
			}
			ones, _ := ipn.Mask.Size()
			m[ifc.Name] = append(m[ifc.Name], netip.PrefixFrom(ip.Unmap(), ones))
		}
	}
	return m, nil
}

// DefaultInterface reads the interface of the IPv4 default route from /proc/net/route.
func (s *System) DefaultInterface() string {
	f, err := os.Open(filepath.Join(s.Proc, "net", "route"))
	if err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fl := strings.Fields(sc.Text())
			if len(fl) >= 2 && fl[1] == "00000000" && fl[0] != "Iface" {
				return fl[0]
			}
		}
	}
	return "eth0"
}

// Addr6 is one line of /proc/net/if_inet6.
type Addr6 struct {
	Addr      netip.Addr
	PrefixLen int
	Scope     int
	Flags     int
	Iface     string
}

// Flags of /proc/net/if_inet6.
const (
	FlagTemporary  = 0x01
	FlagDADFailed  = 0x08
	FlagDeprecated = 0x20
	FlagTentative  = 0x40
)

// Inet6 reads /proc/net/if_inet6.
func (s *System) Inet6() []Addr6 {
	b, err := os.ReadFile(filepath.Join(s.Proc, "net", "if_inet6"))
	if err != nil {
		return nil
	}
	var out []Addr6
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 6 || len(f[0]) != 32 {
			continue
		}
		raw, err := hex.DecodeString(f[0])
		if err != nil {
			continue
		}
		a := netip.AddrFrom16([16]byte(raw))
		pl, _ := strconv.ParseInt(f[2], 16, 32)
		sc, _ := strconv.ParseInt(f[3], 16, 32)
		fl, _ := strconv.ParseInt(f[4], 16, 32)
		out = append(out, Addr6{Addr: a, PrefixLen: int(pl), Scope: int(sc), Flags: int(fl), Iface: f[5]})
	}
	return out
}

// Info collects the LXC's addresses.
func (s *System) Info() (Info, error) {
	info := Info{Interface: s.DefaultInterface()}
	addrs, err := s.Addrs()
	if err != nil {
		return info, err
	}
	for _, ps := range addrs {
		for _, p := range ps {
			a := p.Addr()
			if a.IsLoopback() || a.IsLinkLocalUnicast() {
				continue
			}
			info.HostIPs = append(info.HostIPs, a)
		}
	}
	for _, p := range addrs[info.Interface] {
		if p.Addr().Is4() {
			info.Own4 = p
			info.Subnet4 = p.Masked()
			break
		}
	}
	seen := map[netip.Prefix]bool{}
	for _, a := range s.Inet6() {
		if a.Iface != info.Interface || a.Scope != 0 || a.Flags&(FlagTemporary|FlagDeprecated) != 0 {
			continue
		}
		p := netip.PrefixFrom(a.Addr, a.PrefixLen).Masked()
		if a.PrefixLen == 128 || seen[p] {
			continue
		}
		seen[p] = true
		info.Prefixes6 = append(info.Prefixes6, p)
	}
	sort.Slice(info.HostIPs, func(i, j int) bool { return info.HostIPs[i].Less(info.HostIPs[j]) })
	return info, nil
}

// Defaults builds the defaults object. defaultIP is PK95TIME_DEFAULT_IP; without it the next
// 10 addresses after the LXC's own are probed with arping -D (skipped when probe is false). pid
// is our chronyd (0: not running), whose sockets do not count as foreign.
func (s *System) Defaults(ctx context.Context, defaultIP string, own []netip.Addr, probe bool, pid int) Defaults {
	info, _ := s.Info()
	d := Defaults{Interface: info.Interface, Prefixes6: []string{}, HostIPs: []string{}}
	if info.Subnet4.IsValid() {
		d.Subnet4 = info.Subnet4.String()
	}
	for _, p := range info.Prefixes6 {
		d.Prefixes6 = append(d.Prefixes6, p.String())
	}
	// The main address usually carries the LXC's other services (PK95 AD's time service binds
	// port 123 there), so it goes last and is never the suggestion for "existing".
	var main netip.Addr
	if info.Own4.IsValid() {
		main = info.Own4.Addr()
	}
	for _, a := range info.HostIPs {
		if a != main {
			d.HostIPs = append(d.HostIPs, a.String())
		}
	}
	if info.HasHostIP(main) {
		d.HostIPs = append(d.HostIPs, main.String())
	}
	for _, a := range info.HostIPs {
		if a.Is4() && a != main && !s.ForeignPort123(a, pid) {
			d.ExistingIPv4 = a.String()
			break
		}
	}
	if a, err := netip.ParseAddr(defaultIP); err == nil && a.Is4() {
		d.IPv4, d.IPv4Source = a.String(), "env"
		return d
	}
	if !probe || !info.Own4.IsValid() {
		return d
	}
	a := info.Own4.Addr()
	for i := 0; i < 10; i++ {
		a = a.Next()
		if !info.Subnet4.Contains(a) || isBroadcast(info.Subnet4, a) {
			break
		}
		if info.HasHostIP(a) || contains(own, a) {
			continue
		}
		if _, conflict := s.arpingDAD(ctx, info.Interface, a); !conflict {
			d.IPv4, d.IPv4Source = a.String(), "probe"
			break
		}
	}
	return d
}

func contains(list []netip.Addr, a netip.Addr) bool {
	for _, x := range list {
		if x == a {
			return true
		}
	}
	return false
}

func isBroadcast(p netip.Prefix, a netip.Addr) bool {
	if !a.Is4() {
		return false
	}
	b := a.As4()
	host := 32 - p.Bits()
	if host <= 1 {
		return false
	}
	v := uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])
	mask := uint32(1)<<host - 1
	return v&mask == mask
}

func isNetwork(p netip.Prefix, a netip.Addr) bool {
	return p.Bits() < p.Addr().BitLen()-1 && p.Masked().Addr() == a
}

// Check validates an address for the given mode (docs/api.md → network/check). own are the
// addresses the app uses now (they count as free).
func (s *System) Check(ctx context.Context, ip, mode string, own []netip.Addr) CheckResult {
	res := CheckResult{IP: ip}
	a, err := netip.ParseAddr(strings.TrimSpace(ip))
	if err != nil || a.Zone() != "" || a.Is4In6() {
		res.Message = "Keine gültige IP-Adresse."
		return res
	}
	res.IP = a.String()
	info, err := s.Info()
	if err != nil {
		res.Message = "Die Netzwerkschnittstellen lassen sich nicht lesen."
		return res
	}
	if msg := Validate(info, a, mode, own); msg != "" {
		res.Message = msg
		return res
	}
	if mode == "managed" && !contains(own, a) {
		if mac, conflict := s.Conflict(ctx, info.Interface, a); conflict {
			res.Message = fmt.Sprintf("Die Adresse %s ist im Netz bereits vergeben%s.", a, macSuffix(mac))
			return res
		}
	}
	res.OK = true
	if !contains(own, a) {
		if err := s.BindProbe(a); err != nil && errors.Is(err, errAddrInUse) {
			res.PortInUse = true
			res.Message = fmt.Sprintf("Port 123 auf %s ist belegt.", a)
		}
	}
	return res
}

func macSuffix(mac string) string {
	if mac == "" {
		return ""
	}
	return " (MAC " + mac + ")"
}

// Validate checks an address against the LXC's networks without touching the network.
func Validate(info Info, a netip.Addr, mode string, own []netip.Addr) string {
	switch mode {
	case "existing":
		if !info.HasHostIP(a) {
			return fmt.Sprintf("Die Adresse %s ist im LXC nicht vorhanden.", a)
		}
		return ""
	case "managed":
	default:
		return "Unbekannter Modus."
	}
	if a.IsLoopback() || a.IsMulticast() || a.IsUnspecified() || a.IsLinkLocalUnicast() {
		return "Diese Adresse ist nicht erlaubt."
	}
	if info.HasHostIP(a) && !contains(own, a) {
		return fmt.Sprintf("Die Adresse %s hat das LXC schon. Dafür den Modus „vorhanden“ wählen.", a)
	}
	if a.Is4() {
		if !info.Subnet4.IsValid() {
			return "Das LXC hat keine IPv4-Adresse."
		}
		if !info.Subnet4.Contains(a) {
			return fmt.Sprintf("Die Adresse liegt nicht im Netz %s.", info.Subnet4)
		}
		if isNetwork(info.Subnet4, a) || isBroadcast(info.Subnet4, a) {
			return "Netz- und Broadcast-Adresse sind nicht erlaubt."
		}
		return ""
	}
	for _, p := range info.Prefixes6 {
		if p.Contains(a) {
			if p.Bits() < 128 && p.Masked().Addr() == a {
				return "Die Subnet-Router-Anycast-Adresse ist nicht erlaubt."
			}
			return ""
		}
	}
	if len(info.Prefixes6) == 0 {
		return "Das LXC hat kein IPv6-Präfix."
	}
	return "Die Adresse liegt in keinem IPv6-Präfix des LXC."
}

var macRE = regexp.MustCompile(`(?i)([0-9a-f]{2}(:[0-9a-f]{2}){5})`)

func (s *System) arpingDAD(ctx context.Context, iface string, a netip.Addr) (string, bool) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, code, err := s.Run(ctx, "arping", "-D", "-c", "2", "-w", "2", "-I", iface, a.String())
	if err != nil || code < 0 {
		return "", false // arping missing: cannot tell
	}
	if code == 0 {
		return "", false
	}
	if m := macRE.FindString(out); m != "" {
		return strings.ToLower(m), true
	}
	return "", strings.Contains(strings.ToLower(out), "reply from")
}

// Conflict reports whether another host answers for a (ARP for IPv4, neighbour solicitation
// for IPv6) and its MAC if known.
func (s *System) Conflict(ctx context.Context, iface string, a netip.Addr) (string, bool) {
	if a.Is4() {
		return s.arpingDAD(ctx, iface, a)
	}
	// The kernel's own DAD marks the address dadfailed once it is configured.
	for _, x := range s.Inet6() {
		if x.Addr == a && x.Flags&FlagDADFailed != 0 {
			return "", true
		}
	}
	if s.Present(a) {
		return "", false
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	out, code, err := s.Run(ctx, "ndisc6", "-1", "-r", "2", "-w", "1000", a.String(), iface)
	if err != nil || code != 0 {
		return "", false
	}
	return strings.ToLower(macRE.FindString(out)), true
}

// Present reports whether a is configured on an interface.
func (s *System) Present(a netip.Addr) bool {
	addrs, err := s.Addrs()
	if err != nil {
		return false
	}
	for _, ps := range addrs {
		for _, p := range ps {
			if p.Addr() == a {
				return true
			}
		}
	}
	return false
}

// Ensure adds a to iface (managed mode) and announces it.
func (s *System) Ensure(ctx context.Context, iface string, a netip.Addr, bits int) error {
	fam := "-4"
	if a.Is6() {
		fam = "-6"
	}
	pfx := netip.PrefixFrom(a, bits).String()
	if !s.Present(a) {
		out, code, err := s.Run(ctx, "ip", fam, "addr", "replace", pfx, "dev", iface)
		if err != nil {
			return err
		}
		if code != 0 {
			return fmt.Errorf("ip addr replace %s: %s", pfx, strings.TrimSpace(out))
		}
	}
	if a.Is4() {
		// Gratuitous ARP so neighbours learn the address at once.
		_, _, _ = s.Run(ctx, "arping", "-U", "-c", "2", "-I", iface, "-s", a.String(), a.String())
	}
	return nil
}

// Remove deletes a from iface (managed mode, on stop or change).
func (s *System) Remove(ctx context.Context, iface string, a netip.Addr, bits int) error {
	if !s.Present(a) {
		return nil
	}
	fam := "-4"
	if a.Is6() {
		fam = "-6"
	}
	pfx := netip.PrefixFrom(a, bits).String()
	out, code, err := s.Run(ctx, "ip", fam, "addr", "del", pfx, "dev", iface)
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("ip addr del %s: %s", pfx, strings.TrimSpace(out))
	}
	return nil
}

// Listening reports whether a socket is bound to a:123 (/proc/net/udp and udp6).
func (s *System) Listening(a netip.Addr) bool {
	file := "udp"
	if a.Is6() {
		file = "udp6"
	}
	b, err := os.ReadFile(filepath.Join(s.Proc, "net", file))
	if err != nil {
		return false
	}
	for _, l := range strings.Split(string(b), "\n") {
		f := strings.Fields(l)
		if len(f) < 2 {
			continue
		}
		addr, port, ok := ParseProcAddr(f[1])
		if ok && port == 123 && addr == a {
			return true
		}
	}
	return false
}

// HeldMessage is the German text for an address on which another process answers port 123.
func HeldMessage(a netip.Addr) string {
	return fmt.Sprintf("Auf %s beantwortet schon ein anderer Dienst Port 123 (z. B. der Zeitdienst von PK95 AD). "+
		"PK95 Time braucht eine eigene Adresse.", a)
}

// udpSocket is one line of /proc/net/udp or udp6.
type udpSocket struct {
	addr  netip.Addr
	port  int
	inode uint64
}

func (s *System) udpSockets() []udpSocket {
	var out []udpSocket
	for _, file := range []string{"udp", "udp6"} {
		b, err := os.ReadFile(filepath.Join(s.Proc, "net", file))
		if err != nil {
			continue
		}
		for _, l := range strings.Split(string(b), "\n") {
			f := strings.Fields(l)
			if len(f) < 10 {
				continue
			}
			addr, port, ok := ParseProcAddr(f[1])
			if !ok {
				continue
			}
			inode, err := strconv.ParseUint(f[9], 10, 64)
			if err != nil {
				continue
			}
			out = append(out, udpSocket{addr: addr, port: port, inode: inode})
		}
	}
	return out
}

// socketInodes returns the inodes of the sockets process pid has open; false if its file
// descriptors cannot be read.
func (s *System) socketInodes(pid int) (map[uint64]bool, bool) {
	out := map[uint64]bool{}
	if pid <= 0 {
		return out, true
	}
	dir := filepath.Join(s.Proc, strconv.Itoa(pid), "fd")
	ents, err := os.ReadDir(dir)
	if err != nil {
		return nil, false
	}
	for _, e := range ents {
		l, err := os.Readlink(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		if v, ok := strings.CutPrefix(l, "socket:["); ok {
			if n, err := strconv.ParseUint(strings.TrimSuffix(v, "]"), 10, 64); err == nil {
				out[n] = true
			}
		}
	}
	return out, true
}

// ForeignPort123 reports whether a UDP socket of another process is bound to exactly a:123. pid
// is our chronyd (0: not running); its sockets do not count. chrony sets SO_REUSEPORT on Linux,
// so a second chronyd binds the same address without an error and the kernel splits the
// requests between both: a test bind cannot see that, /proc/net/udp can. Sockets on the
// wildcard address do not count (the kernel prefers the specific bind). When our chronyd's
// sockets cannot be read, nothing counts as foreign.
func (s *System) ForeignPort123(a netip.Addr, pid int) bool {
	var own map[uint64]bool
	for _, so := range s.udpSockets() {
		if so.port != 123 || so.addr != a {
			continue
		}
		if own == nil {
			var ok bool
			if own, ok = s.socketInodes(pid); !ok {
				return false
			}
		}
		if !own[so.inode] {
			return true
		}
	}
	return false
}

// ParseProcAddr decodes a local_address of /proc/net/udp(6) ("7B0200C0:007B"); the address words
// are in host byte order (little-endian on amd64 and arm64).
func ParseProcAddr(s string) (netip.Addr, int, bool) {
	h, p, ok := strings.Cut(s, ":")
	if !ok {
		return netip.Addr{}, 0, false
	}
	port, err := strconv.ParseUint(p, 16, 16)
	if err != nil {
		return netip.Addr{}, 0, false
	}
	raw, err := hex.DecodeString(h)
	if err != nil || (len(raw) != 4 && len(raw) != 16) {
		return netip.Addr{}, 0, false
	}
	for i := 0; i+4 <= len(raw); i += 4 {
		raw[i], raw[i+1], raw[i+2], raw[i+3] = raw[i+3], raw[i+2], raw[i+1], raw[i]
	}
	a, _ := netip.AddrFromSlice(raw)
	return a.Unmap(), int(port), true
}

// PortFree tries to bind a:123 like chronyd does.
func (s *System) PortFree(a netip.Addr) (bool, error) {
	err := s.BindProbe(a)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, errAddrInUse) {
		return false, nil
	}
	return false, err
}

package netcfg

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

func mp(s string) netip.Prefix { return netip.MustParsePrefix(s) }
func ma(s string) netip.Addr   { return netip.MustParseAddr(s) }

func TestParseProcAddr(t *testing.T) {
	for _, tc := range []struct {
		in   string
		addr string
		port int
	}{
		{"7B0200C0:007B", "192.0.2.123", 123},
		{"00000000:007B", "0.0.0.0", 123},
		{"B80D0120000000000000000023010000:007B", "2001:db8::123", 123},
		{"0000000000000000FFFF00007B0200C0:0035", "192.0.2.123", 53},
	} {
		a, p, ok := ParseProcAddr(tc.in)
		if !ok || a != ma(tc.addr) || p != tc.port {
			t.Errorf("%s = %v %d %v", tc.in, a, p, ok)
		}
	}
	for _, bad := range []string{"", "7B0200C0", "7B02:007B", "ZZ0200C0:007B", "7B0200C0:XYZ"} {
		if _, _, ok := ParseProcAddr(bad); ok {
			t.Errorf("%q accepted", bad)
		}
	}
}

func fakeProc(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "net"), 0o755); err != nil {
		t.Fatal(err)
	}
	for name, body := range files {
		if err := os.WriteFile(filepath.Join(dir, "net", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

const routeFile = `Iface	Destination	Gateway 	Flags	RefCnt	Use	Metric	Mask		MTU	Window	IRTT
eth0	00000000	010200C0	0003	0	0	0	00000000	0	0	0
eth0	000200C0	00000000	0001	0	0	0	00FFFFFF	0	0	0
`

const inet6File = `20010db8000500010000000000000010 02 40 00 80     eth0
20010db800050001aaaa000000000099 02 40 00 01     eth0
20010db8000500020000000000000010 02 40 00 20     eth0
20010db8000900000000000000000001 03 40 00 80     eth1
fe80000000000000021122fffe334455 02 40 20 80     eth0
20010db8000500010000000000000123 02 80 00 80     eth0
00000000000000000000000000000001 01 80 10 80       lo
`

type call struct {
	name string
	args []string
}

func newTestSystem(t *testing.T, addrs map[string][]netip.Prefix, run Runner) *System {
	return &System{
		Proc: fakeProc(t, map[string]string{"route": routeFile, "if_inet6": inet6File,
			"udp":  "  sl  local_address rem_address\n   0: 7B0200C0:007B 00000000:0000 07\n   1: 0100007F:0143 00000000:0000 07\n",
			"udp6": "  sl  local_address rem_address\n   0: B80D0120010005000000000023010000:007B 00000000000000000000000000000000:0000 07\n"}),
		Run:       run,
		Addrs:     func() (map[string][]netip.Prefix, error) { return addrs, nil },
		BindProbe: func(netip.Addr) error { return nil },
	}
}

func defaultAddrs() map[string][]netip.Prefix {
	return map[string][]netip.Prefix{
		"eth0": {mp("192.0.2.10/24"), mp("2001:db8:5:1::10/64"), mp("fe80::211:22ff:fe33:4455/64")},
		"eth1": {mp("198.51.100.7/24")},
	}
}

func TestInfo(t *testing.T) {
	s := newTestSystem(t, defaultAddrs(), nil)
	info, err := s.Info()
	if err != nil {
		t.Fatal(err)
	}
	if info.Interface != "eth0" || info.Own4 != mp("192.0.2.10/24") || info.Subnet4 != mp("192.0.2.0/24") {
		t.Fatalf("info = %+v", info)
	}
	// Temporary and deprecated addresses, other interfaces, link-local and /128 are skipped.
	if len(info.Prefixes6) != 1 || info.Prefixes6[0] != mp("2001:db8:5:1::/64") {
		t.Fatalf("prefixes6 = %v", info.Prefixes6)
	}
	want := []netip.Addr{ma("192.0.2.10"), ma("198.51.100.7"), ma("2001:db8:5:1::10")}
	if len(info.HostIPs) != len(want) {
		t.Fatalf("host ips = %v", info.HostIPs)
	}
	for i := range want {
		if info.HostIPs[i] != want[i] {
			t.Fatalf("host ips = %v", info.HostIPs)
		}
	}
	a6 := s.Inet6()
	if len(a6) != 7 || a6[1].Flags&FlagTemporary == 0 || a6[2].Flags&FlagDeprecated == 0 {
		t.Fatalf("inet6 = %+v", a6)
	}
}

func TestDefaultInterfaceFallback(t *testing.T) {
	s := &System{Proc: t.TempDir()}
	if got := s.DefaultInterface(); got != "eth0" {
		t.Fatalf("fallback = %q", got)
	}
}

func TestValidate(t *testing.T) {
	info := Info{Interface: "eth0", Own4: mp("192.0.2.10/24"), Subnet4: mp("192.0.2.0/24"),
		Prefixes6: []netip.Prefix{mp("2001:db8:5:1::/64")}, HostIPs: []netip.Addr{ma("192.0.2.10"), ma("192.0.2.20")}}
	for _, tc := range []struct {
		addr, mode string
		own        []netip.Addr
		want       string // substring, "" = ok
	}{
		{"192.0.2.123", "managed", nil, ""},
		{"192.0.2.20", "managed", []netip.Addr{ma("192.0.2.20")}, ""},
		{"192.0.2.20", "managed", nil, "hat das LXC schon"},
		{"198.51.100.5", "managed", nil, "nicht im Netz 192.0.2.0/24"},
		{"192.0.2.0", "managed", nil, "Broadcast"},
		{"192.0.2.255", "managed", nil, "Broadcast"},
		{"127.0.0.1", "managed", nil, "nicht erlaubt"},
		{"224.0.0.1", "managed", nil, "nicht erlaubt"},
		{"2001:db8:5:1::123", "managed", nil, ""},
		{"2001:db8:5:1::", "managed", nil, "Anycast"},
		{"2001:db8:9::1", "managed", nil, "keinem IPv6-Präfix"},
		{"fe80::1", "managed", nil, "nicht erlaubt"},
		{"192.0.2.20", "existing", nil, ""},
		{"192.0.2.123", "existing", nil, "nicht vorhanden"},
		{"192.0.2.123", "magic", nil, "Unbekannter Modus"},
	} {
		got := Validate(info, ma(tc.addr), tc.mode, tc.own)
		if (tc.want == "") != (got == "") || !strings.Contains(got, tc.want) {
			t.Errorf("%s %s: %q, want %q", tc.addr, tc.mode, got, tc.want)
		}
	}
	if msg := Validate(Info{}, ma("2001:db8::1"), "managed", nil); !strings.Contains(msg, "kein IPv6-Präfix") {
		t.Errorf("no prefix: %q", msg)
	}
	if msg := Validate(Info{}, ma("192.0.2.1"), "managed", nil); !strings.Contains(msg, "keine IPv4-Adresse") {
		t.Errorf("no v4: %q", msg)
	}
}

func TestCheck(t *testing.T) {
	var calls []call
	conflictMAC := ""
	run := func(_ context.Context, name string, args ...string) (string, int, error) {
		calls = append(calls, call{name, args})
		if name == "arping" && conflictMAC != "" {
			return "Unicast reply from 192.0.2.124 [" + conflictMAC + "]  0.8ms\nReceived 1 response(s)\n", 1, nil
		}
		if name == "ndisc6" {
			return "", 2, nil // timeout: nobody answers
		}
		return "", 0, nil
	}
	s := newTestSystem(t, defaultAddrs(), run)
	ctx := context.Background()

	if r := s.Check(ctx, "not-an-ip", "managed", nil); r.OK || r.Message != "Keine gültige IP-Adresse." {
		t.Fatalf("invalid = %+v", r)
	}
	if r := s.Check(ctx, " 192.0.2.124 ", "managed", nil); !r.OK || r.IP != "192.0.2.124" || r.PortInUse {
		t.Fatalf("free = %+v", r)
	}
	if len(calls) != 1 || calls[0].name != "arping" || strings.Join(calls[0].args, " ") != "-D -c 2 -w 2 -I eth0 192.0.2.124" {
		t.Fatalf("calls = %+v", calls)
	}
	conflictMAC = "AA:BB:CC:00:11:22"
	if r := s.Check(ctx, "192.0.2.124", "managed", nil); r.OK || !strings.Contains(r.Message, "(MAC aa:bb:cc:00:11:22)") {
		t.Fatalf("conflict = %+v", r)
	}
	// Our own address is not checked for conflicts or port use.
	calls = nil
	if r := s.Check(ctx, "192.0.2.124", "managed", []netip.Addr{ma("192.0.2.124")}); !r.OK || len(calls) != 0 {
		t.Fatalf("own = %+v %v", r, calls)
	}
	conflictMAC = ""
	s.BindProbe = func(netip.Addr) error { return &os.SyscallError{Syscall: "bind", Err: syscall.EADDRINUSE} }
	if r := s.Check(ctx, "192.0.2.124", "managed", nil); !r.OK || !r.PortInUse || !strings.Contains(r.Message, "belegt") {
		t.Fatalf("port in use = %+v", r)
	}
	if free, err := s.PortFree(ma("192.0.2.124")); free || err != nil {
		t.Fatalf("port free = %v %v", free, err)
	}
	s.BindProbe = func(netip.Addr) error { return errors.New("other") }
	if free, err := s.PortFree(ma("192.0.2.124")); free || err == nil {
		t.Fatalf("port free other = %v %v", free, err)
	}
	if r := s.Check(ctx, "2001:db8:5:1::124", "managed", nil); !r.OK {
		t.Fatalf("v6 = %+v", r)
	}
	if r := s.Check(ctx, "192.0.2.10", "existing", nil); !r.OK {
		t.Fatalf("existing = %+v", r)
	}
}

// Without the rights or the programs for the check there is no conflict: the address is used.
func TestConflictCannotCheck(t *testing.T) {
	for _, r := range []struct {
		out  string
		code int
		err  error
	}{
		{"arping: socket: Operation not permitted\n", 2, nil},
		{"", -1, errors.New(`exec: "arping": executable file not found in $PATH`)},
	} {
		run := func(context.Context, string, ...string) (string, int, error) { return r.out, r.code, r.err }
		s := newTestSystem(t, defaultAddrs(), run)
		for _, a := range []string{"192.0.2.124", "2001:db8:5:1::124"} {
			if mac, c := s.Conflict(context.Background(), "eth0", ma(a)); c {
				t.Errorf("%s with %q: conflict %s", a, r.out, mac)
			}
		}
	}
}

func TestConflictV6DADFailed(t *testing.T) {
	s := newTestSystem(t, defaultAddrs(), nil)
	if err := os.WriteFile(filepath.Join(s.Proc, "net", "if_inet6"),
		[]byte("20010db8000500010000000000000123 02 40 00 88     eth0\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, c := s.Conflict(context.Background(), "eth0", ma("2001:db8:5:1::123")); !c {
		t.Fatal("dadfailed not reported")
	}
}

func TestEnsureRemove(t *testing.T) {
	var calls []string
	run := func(_ context.Context, name string, args ...string) (string, int, error) {
		calls = append(calls, name+" "+strings.Join(args, " "))
		return "", 0, nil
	}
	addrs := defaultAddrs()
	s := newTestSystem(t, addrs, run)
	ctx := context.Background()
	if err := s.Ensure(ctx, "eth0", ma("192.0.2.123"), 24); err != nil {
		t.Fatal(err)
	}
	if err := s.Ensure(ctx, "eth0", ma("2001:db8:5:1::123"), 64); err != nil {
		t.Fatal(err)
	}
	want := []string{
		"ip -4 addr replace 192.0.2.123/24 dev eth0",
		"arping -U -c 2 -I eth0 -s 192.0.2.123 192.0.2.123",
		"ip -6 addr replace 2001:db8:5:1::123/64 dev eth0",
	}
	if strings.Join(calls, "\n") != strings.Join(want, "\n") {
		t.Fatalf("ensure calls:\n%s", strings.Join(calls, "\n"))
	}
	// Not present → nothing to remove.
	calls = nil
	if err := s.Remove(ctx, "eth0", ma("192.0.2.123"), 24); err != nil || len(calls) != 0 {
		t.Fatalf("remove absent: %v %v", err, calls)
	}
	addrs["eth0"] = append(addrs["eth0"], mp("192.0.2.123/24"))
	if err := s.Remove(ctx, "eth0", ma("192.0.2.123"), 24); err != nil || len(calls) != 1 ||
		calls[0] != "ip -4 addr del 192.0.2.123/24 dev eth0" {
		t.Fatalf("remove: %v %v", err, calls)
	}
	// Present → no ip call, only the announcement.
	calls = nil
	if err := s.Ensure(ctx, "eth0", ma("192.0.2.123"), 24); err != nil || len(calls) != 1 || !strings.HasPrefix(calls[0], "arping -U") {
		t.Fatalf("ensure present: %v %v", err, calls)
	}
	fail := func(_ context.Context, name string, args ...string) (string, int, error) {
		return "RTNETLINK answers: Operation not permitted\n", 2, nil
	}
	s.Run = fail
	if err := s.Ensure(ctx, "eth0", ma("192.0.2.124"), 24); err == nil || !strings.Contains(err.Error(), "not permitted") {
		t.Fatalf("ensure fail = %v", err)
	}
}

func TestListening(t *testing.T) {
	s := newTestSystem(t, defaultAddrs(), nil)
	if !s.Listening(ma("192.0.2.123")) {
		t.Fatal("v4 not listening")
	}
	if s.Listening(ma("192.0.2.124")) || s.Listening(ma("127.0.0.1")) {
		t.Fatal("wrong v4 listening")
	}
	if !s.Listening(ma("2001:db8:5:1::123")) {
		t.Fatal("v6 not listening")
	}
	if !s.Present(ma("198.51.100.7")) || s.Present(ma("198.51.100.8")) {
		t.Fatal("present")
	}
}

// udpLine is a /proc/net/udp line; the inode is the tenth field.
func udpLine(local string, inode int) string {
	return "   0: " + local + " 00000000:0000 07 00000000:00000000 00:00000000 00000000   101        0 " +
		strconv.Itoa(inode) + " 2 0000000000000000 0\n"
}

const udpHeader = "  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops\n"

func withSockets(t *testing.T, s *System, udp, udp6 string) {
	t.Helper()
	for name, body := range map[string]string{"udp": udpHeader + udp, "udp6": udpHeader + udp6} {
		if err := os.WriteFile(filepath.Join(s.Proc, "net", name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

// There is no /proc/<pid> here on purpose: in the container the descriptors of chronyd (which
// dropped its privileges) are unreadable without CAP_SYS_PTRACE, so nothing may depend on them.
func TestForeignPort123(t *testing.T) {
	s := newTestSystem(t, defaultAddrs(), nil)
	withSockets(t, s,
		udpLine("7B0200C0:007B", 1001)+ // 192.0.2.123:123, one socket
			udpLine("7C0200C0:007B", 1002)+ // 192.0.2.124:123, two sockets (SO_REUSEPORT)
			udpLine("7C0200C0:007B", 2002)+
			udpLine("7D0200C0:007B", 1003)+ // 192.0.2.125:123, one socket listed twice
			udpLine("7D0200C0:007B", 1003)+
			udpLine("00000000:007B", 3003)+ // 0.0.0.0:123
			udpLine("320200C0:0035", 4004), // 192.0.2.50:53
		udpLine("B80D0120010005000000000023010000:007B", 5005)+ // 2001:db8:5:1::123
			udpLine("B80D0120010005000000000024010000:007B", 5006)+ // 2001:db8:5:1::124, two sockets
			udpLine("B80D0120010005000000000024010000:007B", 5007)+
			udpLine("0000000000000000FFFF00004D0200C0:007B", 6006)+ // ::ffff:192.0.2.77
			udpLine("0000000000000000FFFF00007B0200C0:0035", 6007)) // ::ffff:192.0.2.123, port 53
	for _, tc := range []struct {
		addr  string
		bound bool
		want  bool
	}{
		{"192.0.2.123", true, false}, // only our own socket
		{"192.0.2.123", false, true}, // our chronyd is not bound there
		{"192.0.2.124", true, true},  // a second chronyd next to ours
		{"192.0.2.125", true, false}, // the same socket twice
		{"192.0.2.126", true, false}, // ours not open (yet); the wildcard socket does not count
		{"192.0.2.126", false, false},
		{"192.0.2.50", false, false}, // other port
		{"2001:db8:5:1::123", true, false},
		{"2001:db8:5:1::123", false, true},
		{"2001:db8:5:1::124", true, true},
		{"192.0.2.77", false, true}, // v4-mapped in udp6
	} {
		if got := s.ForeignPort123(ma(tc.addr), tc.bound); got != tc.want {
			t.Errorf("%s bound %v = %v", tc.addr, tc.bound, got)
		}
	}
}

func TestDefaultsMainAddressLast(t *testing.T) {
	s := newTestSystem(t, defaultAddrs(), nil)
	withSockets(t, s, udpLine("0A0200C0:007B", 2002), "")
	d := s.Defaults(context.Background(), "", nil, false, nil)
	if strings.Join(d.HostIPs, " ") != "198.51.100.7 2001:db8:5:1::10 192.0.2.10" || d.ExistingIPv4 != "198.51.100.7" {
		t.Fatalf("defaults = %+v", d)
	}
	// The only other IPv4 address is held on port 123 too: no suggestion.
	withSockets(t, s, udpLine("0A0200C0:007B", 2002)+udpLine("076433C6:007B", 7007), "")
	if d := s.Defaults(context.Background(), "", nil, false, nil); d.ExistingIPv4 != "" {
		t.Fatalf("held suggestion = %+v", d)
	}
	// The socket there is our own chronyd's: the address in use stays the suggestion.
	if d := s.Defaults(context.Background(), "", nil, false, []netip.Addr{ma("198.51.100.7")}); d.ExistingIPv4 != "198.51.100.7" {
		t.Fatalf("own address = %+v", d)
	}
	// Only the main address: nothing to suggest for "existing".
	one := newTestSystem(t, map[string][]netip.Prefix{"eth0": {mp("192.0.2.10/24")}}, nil)
	if d := one.Defaults(context.Background(), "", nil, false, nil); d.ExistingIPv4 != "" || strings.Join(d.HostIPs, " ") != "192.0.2.10" {
		t.Fatalf("main only = %+v", d)
	}
}

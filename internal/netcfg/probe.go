package netcfg

import (
	"context"
	"net"
	"net/netip"
	"strconv"
	"syscall"
)

var errAddrInUse = syscall.EADDRINUSE

// bindProbe binds ip:123/udp with SO_REUSEADDR (as chronyd does, so another chronyd that also
// set it does not count as a conflict) and freebind (the managed address may not exist yet),
// then closes the socket.
func bindProbe(ip netip.Addr) error {
	lc := net.ListenConfig{Control: func(_, _ string, c syscall.RawConn) error {
		var serr error
		err := c.Control(func(fd uintptr) {
			serr = syscall.SetsockoptInt(int(fd), syscall.SOL_SOCKET, syscall.SO_REUSEADDR, 1)
			if serr == nil {
				setFreebind(int(fd), ip.Is6())
			}
		})
		if err != nil {
			return err
		}
		return serr
	}}
	network := "udp4"
	if ip.Is6() {
		network = "udp6"
	}
	pc, err := lc.ListenPacket(context.Background(), network, net.JoinHostPort(ip.String(), strconv.Itoa(123)))
	if err != nil {
		return err
	}
	return pc.Close()
}

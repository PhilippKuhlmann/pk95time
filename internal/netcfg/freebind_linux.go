package netcfg

import "syscall"

// Linux socket options (include/uapi/linux/in.h, in6.h).
const (
	ipFreebind   = 15
	ipv6Freebind = 78
)

func setFreebind(fd int, v6 bool) {
	if v6 {
		_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_IPV6, ipv6Freebind, 1)
		return
	}
	_ = syscall.SetsockoptInt(fd, syscall.IPPROTO_IP, ipFreebind, 1)
}

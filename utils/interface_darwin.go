package utils

import (
	"context"
	"fmt"
	"net"
	"syscall"
	"time"
)

// Bind before connect. A source address alone does not override a TUN route.
func InterfaceDialer(name string) (DialFunc, error) {
	nic, err := net.InterfaceByName(name)
	if err != nil {
		return nil, err
	}
	if nic.Flags&net.FlagUp == 0 {
		return nil, fmt.Errorf("网卡 %s 未启用", name)
	}
	d := net.Dialer{Timeout: 10 * time.Second, Control: func(_, _ string, c syscall.RawConn) error {
		var bindErr error
		err := c.Control(func(fd uintptr) {
			bindErr = syscall.SetsockoptInt(int(fd), syscall.IPPROTO_IP, syscall.IP_BOUND_IF, nic.Index)
		})
		if err != nil {
			return err
		}
		return bindErr
	}}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		// Keep the URL hostname for TLS. Never fall back to the system resolver.
		if host == "dns.alidns.com" {
			host = "223.5.5.5"
		}
		ip := net.ParseIP(host).To4()
		if ip == nil {
			return nil, fmt.Errorf("绑定网卡时需要 IPv4 地址，无法解析 %q", host)
		}
		return d.DialContext(ctx, "tcp4", net.JoinHostPort(ip.String(), port))
	}, nil
}

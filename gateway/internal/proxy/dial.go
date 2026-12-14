package proxy

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"time"
)

// The gateway's egress proxy dials from its own network namespace. That
// namespace can reach the cloud metadata service, the Docker host, and every
// container on the gateway's bridges. A request must therefore never be dialed
// by name alone: the name is resolved once, every answer is checked, and the
// connection is pinned to the checked address. This closes both the
// "hostname resolves private" and the "hostname resolves public then private"
// (DNS rebinding) attacks.

// resolveFunc resolves a hostname to addresses. It is a variable so tests can
// substitute a resolver without touching the network.
type resolveFunc func(ctx context.Context, host string) ([]netip.Addr, error)

// resolveHost is the resolver the egress transport uses. Tests replace it.
var resolveHost resolveFunc = defaultResolveHost

func defaultResolveHost(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// blockedIP reports whether an address is internal, metadata, or otherwise
// unsafe for the gateway to dial on a worker's behalf.
func blockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	if ip.Is4In6() {
		ip = ip.Unmap()
	}
	if ip.IsLoopback() ||
		ip.IsPrivate() ||
		ip.IsLinkLocalUnicast() ||
		ip.IsLinkLocalMulticast() ||
		ip.IsMulticast() ||
		ip.IsUnspecified() {
		return true
	}
	return inCGNAT(ip)
}

// inCGNAT reports whether ip is in 100.64.0.0/10 (RFC 6598 carrier-grade NAT).
func inCGNAT(ip netip.Addr) bool {
	if !ip.Is4() {
		return false
	}
	b := ip.As4()
	return b[0] == 100 && b[1]&0xc0 == 0x40
}

// checkInternalHost resolves host and returns an error if any answer is
// internal. It is the fast pre-check for CONNECT; the dialer repeats it so a
// name that changes between the check and the dial is still caught.
func checkInternalHost(ctx context.Context, host string) error {
	addrs, err := resolveAddr(ctx, host)
	if err != nil {
		return fmt.Errorf("resolution failed: %w", err)
	}
	for _, ip := range addrs {
		if blockedIP(ip) {
			return fmt.Errorf("internal target %s denied", ip)
		}
	}
	return nil
}

// resolveAddr returns the addresses for host, honoring an IP literal without a
// lookup.
func resolveAddr(ctx context.Context, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	return resolveHost(ctx, host)
}

// dialFunc is the shape net.Dialer.DialContext exposes, so tests can inject a
// dialer without a network.
type dialFunc func(ctx context.Context, network, addr string) (net.Conn, error)

// safeDialContext returns a DialContext that resolves the name once, rejects
// any internal answer, and dials the checked address. The transport still uses
// the original name for SNI and the Host header, so TLS is unchanged.
func safeDialContext(resolve resolveFunc, dial dialFunc) dialFunc {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		addrs, err := resolveAddrs(ctx, resolve, host)
		if err != nil {
			return nil, err
		}
		for _, ip := range addrs {
			if blockedIP(ip) {
				return nil, fmt.Errorf("egress: internal target %s denied", ip)
			}
		}
		var firstErr error
		for _, ip := range addrs {
			conn, err := dial(ctx, network, net.JoinHostPort(ip.String(), port))
			if err == nil {
				return conn, nil
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		if firstErr == nil {
			firstErr = fmt.Errorf("egress: no address for %s", host)
		}
		return nil, firstErr
	}
}

func resolveAddrs(ctx context.Context, resolve resolveFunc, host string) ([]netip.Addr, error) {
	if ip, err := netip.ParseAddr(host); err == nil {
		return []netip.Addr{ip}, nil
	}
	return resolve(ctx, host)
}

// newEgressDialer builds the dialer the proxy transport uses.
func newEgressDialer() dialFunc {
	base := &net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}
	return safeDialContext(func(ctx context.Context, host string) ([]netip.Addr, error) {
		return resolveHost(ctx, host)
	}, base.DialContext)
}

package coolify

import (
	"net"
	"strings"
)

// IsPublicIPv4 reports whether s is a globally routable IPv4 literal. It is
// false for loopback, link-local, and the private ranges, because those must
// never become a DNS target.
func IsPublicIPv4(s string) bool {
	ip := net.ParseIP(strings.TrimSpace(s))
	if ip == nil || ip.To4() == nil {
		return false
	}
	return !ip.IsPrivate() && !ip.IsLoopback() && !ip.IsLinkLocalUnicast() && !ip.IsUnspecified()
}

// ServerHost returns s as a hostname when it is a stable name rather than an IP
// literal. A private-network server is often reached by a public name (for
// example a primary server whose ip is its dashboard domain), and that name is
// a valid CNAME target.
func ServerHost(s string) string {
	s = strings.TrimSpace(s)
	if s == "" || net.ParseIP(s) != nil {
		return ""
	}
	if strings.ContainsAny(s, " /:?#") || !strings.Contains(s, ".") {
		return ""
	}
	lower := strings.ToLower(s)
	if lower == "localhost" || lower == "host.docker.internal" {
		return ""
	}
	// Reject the reserved and container-internal top-level labels: they are not
	// publicly resolvable, so they must never become a DNS target.
	switch lower[strings.LastIndexByte(lower, '.')+1:] {
	case "local", "internal", "localhost", "test", "invalid", "example":
		return ""
	}
	return s
}

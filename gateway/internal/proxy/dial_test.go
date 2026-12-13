package proxy

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"testing"
)

func TestBlockedIP(t *testing.T) {
	blocked := []string{
		"127.0.0.1", "::1", "10.0.0.1", "172.16.0.1", "192.168.1.1",
		"169.254.169.254", "100.64.0.1", "100.127.255.254", "0.0.0.0",
		"fc00::1", "fe80::1", "224.0.0.1", "::ffff:127.0.0.1",
	}
	for _, s := range blocked {
		if !blockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should be blocked", s)
		}
	}
	allowed := []string{"8.8.8.8", "1.1.1.1", "93.184.216.34", "2606:4700::1111", "100.63.255.255", "100.128.0.0"}
	for _, s := range allowed {
		if blockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s should be allowed", s)
		}
	}
}

func TestCheckInternalHostRejectsMetadata(t *testing.T) {
	old := resolveHost
	resolveHost = func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	}
	t.Cleanup(func() { resolveHost = old })
	if err := checkInternalHost(context.Background(), "metadata.attacker.test"); err == nil {
		t.Fatal("metadata address must be refused")
	}
}

func TestSafeDialContextPinsCheckedAddress(t *testing.T) {
	resolve := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
	}
	var got string
	dial := func(_ context.Context, _, addr string) (net.Conn, error) {
		got = addr
		a, b := net.Pipe()
		_ = b.Close()
		return a, nil
	}
	conn, err := safeDialContext(resolve, dial)(context.Background(), "tcp", "origin.example.test:443")
	if err != nil {
		t.Fatal(err)
	}
	_ = conn.Close()
	if got != "93.184.216.34:443" {
		t.Fatalf("dialed %q, want the resolved IP", got)
	}
}

func TestSafeDialContextRejectsInternal(t *testing.T) {
	resolve := func(context.Context, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("10.0.0.5")}, nil
	}
	dialed := false
	dial := func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, errors.New("must not dial")
	}
	if _, err := safeDialContext(resolve, dial)(context.Background(), "tcp", "internal.test:80"); err == nil {
		t.Fatal("internal address must be refused")
	}
	if dialed {
		t.Fatal("must not dial an internal address")
	}
}

// TestSafeDialContextRebinding proves the dial-time check closes the window
// between the CONNECT pre-check and the actual dial: a name that answers public
// first and private second is refused.
func TestSafeDialContextRebinding(t *testing.T) {
	calls := 0
	resolve := func(context.Context, string) ([]netip.Addr, error) {
		calls++
		if calls == 1 {
			return []netip.Addr{netip.MustParseAddr("93.184.216.34")}, nil
		}
		return []netip.Addr{netip.MustParseAddr("169.254.169.254")}, nil
	}
	old := resolveHost
	resolveHost = resolve
	t.Cleanup(func() { resolveHost = old })

	if err := checkInternalHost(context.Background(), "rebind.test"); err != nil {
		t.Fatalf("first lookup should pass: %v", err)
	}
	dialed := false
	dial := func(context.Context, string, string) (net.Conn, error) {
		dialed = true
		return nil, nil
	}
	if _, err := safeDialContext(resolve, dial)(context.Background(), "tcp", "rebind.test:443"); err == nil {
		t.Fatal("second lookup must be refused")
	}
	if dialed {
		t.Fatal("must not dial after the address changed")
	}
}

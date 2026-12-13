package pisoconfig

import (
	"fmt"
	"net"
	"os"
	"path/filepath"
	"testing"
)

func TestDashboardURLOmitsPort443(t *testing.T) {
	t.Setenv("PISO_DATA", t.TempDir())
	t.Setenv("PISO_GATEWAY", "")
	if err := saveHostPorts(HostPorts{Proxy: 8080, Control: 80, Ingress: 8082, WebTLS: 443}); err != nil {
		t.Fatal(err)
	}
	if got := DashboardURL(); got != "https://piso.local" {
		t.Fatalf("DashboardURL() = %q", got)
	}
}

func TestDashboardURLIncludesNonDefaultPort(t *testing.T) {
	t.Setenv("PISO_DATA", t.TempDir())
	t.Setenv("PISO_GATEWAY", "")
	if err := saveHostPorts(HostPorts{Proxy: 8080, Control: 8081, Ingress: 8082, WebTLS: 8443}); err != nil {
		t.Fatal(err)
	}
	if got := DashboardURL(); got != "https://piso.local:8443" {
		t.Fatalf("DashboardURL() = %q", got)
	}
}

func TestAdjustFrontProxyTLSPortLeavesNonDefault(t *testing.T) {
	t.Setenv("PISO_DASHBOARD_HOST", "")
	t.Setenv("GATEWAY_DOMAIN", "")
	got, adj := adjustFrontProxyTLSPort(HostPorts{WebTLS: 8093}, false)
	if got.WebTLS != 8093 || adj != nil {
		t.Fatalf("WebTLS = %d adj = %+v, want 8093 and no adjustment", got.WebTLS, adj)
	}
}

func TestAdjustFrontProxyTLSPortMovesOffBusy443(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:443")
	if err != nil {
		t.Skipf("cannot bind 443 to simulate a front proxy: %v", err)
	}
	defer ln.Close()
	t.Setenv("PISO_DASHBOARD_HOST", "dashboard.example")
	got, adj := adjustFrontProxyTLSPort(HostPorts{WebTLS: 443}, false)
	if got.WebTLS == 443 || adj == nil {
		t.Fatalf("a busy 443 with a configured dashboard host must move, got %d adj=%+v", got.WebTLS, adj)
	}
	if adj.From != 443 || adj.To != got.WebTLS {
		t.Fatalf("adjustment report %+v does not match %d", adj, got.WebTLS)
	}
	if !portFree(got.WebTLS) {
		t.Fatalf("picked port %d is not free", got.WebTLS)
	}
}

func TestAdjustFrontProxyTLSPortHonorsExplicit443(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:443")
	if err != nil {
		t.Skipf("cannot bind 443 to simulate a front proxy: %v", err)
	}
	defer ln.Close()
	t.Setenv("PISO_DASHBOARD_HOST", "dashboard.example")
	got, adj := adjustFrontProxyTLSPort(HostPorts{WebTLS: 443}, true)
	if got.WebTLS != 443 || adj != nil {
		t.Fatalf("an explicit 443 must not be overridden, got %d adj=%+v", got.WebTLS, adj)
	}
}

func TestPortInUseDetectsListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	defer ln.Close()
	if !portInUse(port) {
		t.Fatalf("port %d has a listener but portInUse is false", port)
	}
}

func TestCheckPortFreeRejectsLiveListener(t *testing.T) {
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	port := ln.Addr().(*net.TCPAddr).Port
	defer ln.Close()
	if err := checkPortFree(port); err == nil {
		t.Fatalf("checkPortFree(%d) = nil with a live listener", port)
	}
}

func TestFreeHostPortBindable(t *testing.T) {
	p, err := freeHostPort(8093)
	if err != nil {
		t.Fatal(err)
	}
	if !portFree(p) {
		t.Fatalf("freeHostPort returned %d, which is not free", p)
	}
}

func TestResolveHostPortsCLIOverridesPersist(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PISO_DATA", dir)
	t.Setenv("PISO_PROXY_PORT", "")
	t.Setenv("PISO_CTRL_PORT", "")
	t.Setenv("PISO_INGRESS_PORT", "")
	t.Setenv("PISO_WEB_TLS_PORT", "")
	got, err := ResolveHostPorts(HostPorts{Control: 9091})
	if err != nil {
		t.Fatal(err)
	}
	if got.Control != 9091 || got.Proxy != DefaultProxyPort {
		t.Fatalf("got %+v", got)
	}
	again := LoadHostPorts()
	if again.Control != 9091 {
		t.Fatalf("persist failed: %+v", again)
	}
	if _, err := os.Stat(filepath.Join(dir, "ports.json")); err != nil {
		t.Fatal(err)
	}
}

func TestValidatePortsRejectsCollision(t *testing.T) {
	err := validatePorts(HostPorts{Proxy: 8080, Control: 8080, Ingress: 8082, WebTLS: 443})
	if err == nil {
		t.Fatal("expected collision error")
	}
}

func TestIsUnprobeablePermissionDenied(t *testing.T) {
	err := fmt.Errorf("listen tcp4 127.0.0.1:80: bind: permission denied")
	if !isUnprobeable(err) {
		t.Fatal("permission denied must be unprobeable")
	}
	inUse := fmt.Errorf("listen tcp4 127.0.0.1:80: bind: address already in use")
	if isUnprobeable(inUse) {
		t.Fatal("address already in use must still fail the probe")
	}
}

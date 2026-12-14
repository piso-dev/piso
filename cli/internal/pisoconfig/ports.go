package pisoconfig

import (
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// Default host-published ports. Control defaults to 80 as the plain-HTTP
// control listener for the CLI and health checks; the browser reaches the
// dashboard over TLS (default 443), so it is https://piso.local (no port).
// In-container listen ports stay 8080/8081/8082
// so the worker's upstream MITM stays gateway:8080. Workers dial it through
// a local retry forwarder; that listen port is not this host publish port.
const (
	DefaultProxyPort          = 8080
	DefaultControlPort        = 80
	DefaultControlPortWindows = 8081
	DefaultIngressPort        = 8082
)

// DashboardHost is the browser hostname for the control-plane UI.
const DashboardHost = "piso.local"

// HostPorts are the localhost publish ports for the gateway.
type HostPorts struct {
	Proxy   int `json:"proxyPort"`
	Control int `json:"ctrlPort"`
	Ingress int `json:"ingressPort"`
	// WebTLS is the host port for the TLS dashboard/ingress listener. 443 keeps
	// https://piso.local portless.
	WebTLS int `json:"webTlsPort"`
}

// DefaultHostPorts returns the built-in mapping. Control is 80 everywhere
// except Windows, where 80 is often reserved (IIS / Hyper-V excluded ranges).
func DefaultHostPorts() HostPorts {
	ctrl := DefaultControlPort
	if runtime.GOOS == "windows" {
		ctrl = DefaultControlPortWindows
	}
	return HostPorts{Proxy: DefaultProxyPort, Control: ctrl, Ingress: DefaultIngressPort, WebTLS: 443}
}

// ResolveHostPorts merges, in order: defaults, ~/.piso/ports.json, process
// env (PISO_*_PORT), then any non-zero CLI overrides. The result is persisted.
func ResolveHostPorts(cli HostPorts) (HostPorts, error) {
	out, _, err := ResolveHostPortsReport(cli)
	return out, err
}

// ResolveHostPortsReport is ResolveHostPorts plus the port it had to move (nil
// when nothing moved), so the caller can print a warning and the pin.
func ResolveHostPortsReport(cli HostPorts) (HostPorts, *PortAdjustment, error) {
	out := DefaultHostPorts()
	if saved, err := loadHostPorts(); err == nil {
		out = mergePorts(out, saved)
	}
	explicit := cli.WebTLS != 0 || portsFromEnv().WebTLS != 0
	out = mergePorts(out, portsFromEnv())
	out = mergePorts(out, cli)
	var adj *PortAdjustment
	out, adj = adjustFrontProxyTLSPort(out, explicit)
	if err := validatePorts(out); err != nil {
		return HostPorts{}, nil, err
	}
	if err := saveHostPorts(out); err != nil {
		return HostPorts{}, nil, err
	}
	return out, adj, nil
}

// LoadHostPorts returns persisted ports, or defaults if the file is missing.
func LoadHostPorts() HostPorts {
	if saved, err := loadHostPorts(); err == nil {
		return mergePorts(DefaultHostPorts(), saved)
	}
	return mergePorts(DefaultHostPorts(), portsFromEnv())
}

// ControlAPIURL is what the CLI uses to talk to the control plane (loopback,
// so it works even before /etc/hosts has piso.local).
func ControlAPIURL() string {
	if v := os.Getenv("PISO_GATEWAY"); v != "" {
		return stringsTrimRightSlash(v)
	}
	return fmt.Sprintf("http://127.0.0.1:%d", LoadHostPorts().Control)
}

// DashboardURL is the browser URL: https://piso.local when the web TLS port is
// 443, otherwise https://piso.local:<port>. The TLS listener gives the browser
// a secure context, which NIP-07 signers require.
func DashboardURL() string {
	if v := os.Getenv("PISO_GATEWAY"); v != "" {
		return stringsTrimRightSlash(v)
	}
	p := LoadHostPorts().WebTLS
	if p == 443 || p == 0 {
		return "https://" + DashboardHost
	}
	return fmt.Sprintf("https://%s:%d", DashboardHost, p)
}

// GatewayURL is an alias of ControlAPIURL (CLI/API, not the pretty hostname).
func GatewayURL() string {
	return ControlAPIURL()
}

// PortInUseError is returned when a chosen host port is already bound.
type PortInUseError struct {
	Name string
	Port int
	Flag string
	Env  string
	Err  error
}

func (e PortInUseError) Error() string {
	hint := fmt.Sprintf("Set piso up %s <port>", e.Flag)
	if e.Env != "" {
		hint += " (or " + e.Env + ")"
	}
	return fmt.Sprintf("%s port %d is not available (%v). %s", e.Name, e.Port, e.Err, hint)
}

func (e PortInUseError) Unwrap() error { return e.Err }

// CheckHostPortsFree listens on each host port and closes immediately.
// Permission errors are ignored: unprivileged processes cannot bind ports
// below 1024, but Docker Desktop / OrbStack still can publish them.
func CheckHostPortsFree(p HostPorts) error {
	checks := []struct {
		name string
		port int
		flag string
		env  string
	}{
		{"proxy", p.Proxy, "--proxy-port", "PISO_PROXY_PORT"},
		{"control", p.Control, "--ctrl-port", "PISO_CTRL_PORT"},
		{"ingress", p.Ingress, "--ingress-port", "PISO_INGRESS_PORT"},
		{"web-tls", p.WebTLS, "--web-tls-port", "PISO_WEB_TLS_PORT"},
	}
	for _, c := range checks {
		if err := probePort(c.port); err != nil {
			return PortInUseError{Name: c.name, Port: c.port, Flag: c.flag, Env: c.env, Err: err}
		}
	}
	return nil
}

// portInUse probes a loopback port for a live listener. A successful
// connection means something is bound; a refusal, timeout, or unreachable port
// is not evidence of use. This catches a front proxy on a privileged port that
// the current (unprivileged) user cannot bind to test.
func portInUse(port int) bool {
	c, err := net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)), 300*time.Millisecond)
	if err == nil {
		_ = c.Close()
		return true
	}
	return false
}

// checkPortFree reports whether a loopback host port can be bound, falling back
// to a connect probe when the bind is refused for lack of privilege.
func checkPortFree(port int) error {
	if err := tryListen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(port))); err != nil {
		if !isUnprobeable(err) {
			return err
		}
		if portInUse(port) {
			return fmt.Errorf("port %d is already in use", port)
		}
		return nil
	}
	err := tryListen("tcp6", net.JoinHostPort("::1", strconv.Itoa(port)))
	if err == nil || isUnusableIPv6(err) || isUnprobeable(err) {
		return nil
	}
	return err
}

func probePort(port int) error { return checkPortFree(port) }

func tryListen(network, addr string) error {
	ln, err := net.Listen(network, addr)
	if err != nil {
		return err
	}
	return ln.Close()
}

// portFree reports whether a loopback host port can be bound.
func portFree(port int) bool { return checkPortFree(port) == nil }

// freeHostPort scans upward from start for a bindable loopback port.
func freeHostPort(start int) (int, error) {
	for p := start; p < start+200 && p <= 65535; p++ {
		if portFree(p) {
			return p, nil
		}
	}
	return 0, fmt.Errorf("no free host port in %d..%d", start, start+200)
}

// dashboardHostConfigured reports a configured public dashboard name, which
// implies a front proxy owns 443.
func dashboardHostConfigured() bool {
	return strings.TrimSpace(os.Getenv("PISO_DASHBOARD_HOST")) != "" ||
		strings.TrimSpace(os.Getenv("GATEWAY_DOMAIN")) != ""
}

// PortAdjustment records a host port the resolver moved to avoid a conflict,
// so the CLI can tell the operator and name the pin.
type PortAdjustment struct {
	From, To int
	Reason   string
}

// adjustFrontProxyTLSPort moves the gateway's own TLS publish off 443 when a
// front proxy already owns it. A standalone gateway (or one with a configured
// public dashboard host) is fronted by Caddy, which holds 443; the gateway's
// TLS listener is unused there, so any free port works. A plain local gateway
// keeps 443 so https://piso.local stays portless, and an explicit 443 is never
// overridden. It returns the adjusted ports and, when it moved one, a report.
func adjustFrontProxyTLSPort(p HostPorts, explicit bool) (HostPorts, *PortAdjustment) {
	if p.WebTLS != 443 {
		return p, nil
	}
	if !IsStandaloneGatewayHost() && !dashboardHostConfigured() {
		return p, nil
	}
	if portFree(443) {
		return p, nil
	}
	if explicit {
		// The operator asked for 443 by name; let CheckHostPortsFree report it
		// rather than silently overriding the choice.
		return p, nil
	}
	free, err := freeHostPort(8093)
	if err != nil {
		return p, nil
	}
	adj := &PortAdjustment{From: p.WebTLS, To: free, Reason: "host port 443 is in use (front proxy); the gateway's own TLS listener moved"}
	p.WebTLS = free
	return p, adj
}

// isUnprobeable reports a bind the current process is not allowed to make
// (EACCES/EPERM). That is not "port in use": Docker may still publish it.
func isUnprobeable(err error) bool {
	if err == nil {
		return false
	}
	if os.IsPermission(err) {
		return true
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "permission denied") ||
		strings.Contains(s, "operation not permitted")
}

// isUnusableIPv6 reports a machine that cannot bind ::1 at all (not "in use").
func isUnusableIPv6(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	return strings.Contains(s, "cannot assign") ||
		strings.Contains(s, "protocol not available") ||
		strings.Contains(s, "address family") ||
		strings.Contains(s, "family not supported")
}

func mergePorts(base, over HostPorts) HostPorts {
	if over.Proxy != 0 {
		base.Proxy = over.Proxy
	}
	if over.Control != 0 {
		base.Control = over.Control
	}
	if over.Ingress != 0 {
		base.Ingress = over.Ingress
	}
	if over.WebTLS != 0 {
		base.WebTLS = over.WebTLS
	}
	return base
}

func portsFromEnv() HostPorts {
	return HostPorts{
		Proxy:   envInt("PISO_PROXY_PORT"),
		Control: envInt("PISO_CTRL_PORT"),
		Ingress: envInt("PISO_INGRESS_PORT"),
		WebTLS:  envInt("PISO_WEB_TLS_PORT"),
	}
}

func envInt(key string) int {
	v := os.Getenv(key)
	if v == "" {
		return 0
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0
	}
	return n
}

func validatePorts(p HostPorts) error {
	seen := map[int]string{}
	for name, port := range map[string]int{"proxy": p.Proxy, "control": p.Control, "ingress": p.Ingress, "web-tls": p.WebTLS} {
		if port < 1 || port > 65535 {
			return fmt.Errorf("%s port %d is out of range", name, port)
		}
		if other, ok := seen[port]; ok {
			return fmt.Errorf("%s and %s cannot share host port %d", other, name, port)
		}
		seen[port] = name
	}
	return nil
}

func portsPath() (string, error) {
	dir, err := DataDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(dir, "ports.json"), nil
}

func loadHostPorts() (HostPorts, error) {
	path, err := portsPath()
	if err != nil {
		return HostPorts{}, err
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return HostPorts{}, err
	}
	var p HostPorts
	if err := json.Unmarshal(b, &p); err != nil {
		return HostPorts{}, err
	}
	return p, nil
}

func saveHostPorts(p HostPorts) error {
	path, err := portsPath()
	if err != nil {
		return err
	}
	b, err := json.MarshalIndent(p, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(b, '\n'), 0o600)
}

func stringsTrimRightSlash(s string) string {
	for len(s) > 0 && s[len(s)-1] == '/' {
		s = s[:len(s)-1]
	}
	return s
}

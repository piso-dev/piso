package mcp

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"piso/gateway/internal/observability"
)

// The fixtures below mirror the live series exactly as they were read from the
// metrics store: three Coolify servers, the host label differing from the
// Coolify name for the main server, free ranges split at the used ports, and a
// separate ephemeral block above 60000.

func metricSeries(name string, labels map[string]string) observability.MetricSeries {
	l := map[string]string{"__name__": name}
	for k, v := range labels {
		l[k] = v
	}
	return observability.MetricSeries{Labels: l, Value: "1"}
}

func portSeries(name, server, proto, port string) observability.MetricSeries {
	return metricSeries(name, map[string]string{"coolify_server": server, "proto": proto, "port": port})
}

func freeSeries(server, start, end string) observability.MetricSeries {
	return metricSeries("host_free_port_range", map[string]string{"coolify_server": server, "proto": "tcp", "start": start, "end": end})
}

func ipSeries(server, addr string) observability.MetricSeries {
	return metricSeries("host_interface_ip_info", map[string]string{"coolify_server": server, "interface": "wg0", "family": "ipv4", "addr": addr})
}

// publicIPSeries is the external-lookup metric. It has no interface label: the
// address is on no local interface.
func publicIPSeries(server, addr string) observability.MetricSeries {
	return metricSeries("host_public_ip_info", map[string]string{"coolify_server": server, "family": "ipv4", "addr": addr})
}

const (
	mainServer = "a0pxsf7vne1fhjc73jhk3tw5"
	appServer  = "g1aktzovbug0tpho0pnukat5"
	dbServer   = "h4vrkxkiv0ej3wcszwsrhuc9"
)

func liveFixture() observability.MetricResult {
	series := []observability.MetricSeries{
		ipSeries(mainServer, "10.10.0.1"),
		ipSeries(appServer, "10.10.0.3"),
		ipSeries(dbServer, "10.10.0.2"),

		// The public address comes from the sidecar's external lookup, a distinct
		// metric with no interface label.
		publicIPSeries(mainServer, "203.0.113.1"),
		publicIPSeries(appServer, "203.0.113.3"),
		publicIPSeries(dbServer, "203.0.113.2"),
		// A misconfigured lookup that returns a private address must be rejected.
		publicIPSeries(mainServer, "10.0.0.9"),

		// main: allocatable blocks and the ephemeral block, plus listeners and
		// docker publishers. 22, 53 and 51820 fall outside the band.
		freeSeries(mainServer, "1024", "3099"),
		freeSeries(mainServer, "3101", "6000"),
		freeSeries(mainServer, "6003", "7999"),
		freeSeries(mainServer, "8001", "8427"),
		freeSeries(mainServer, "8429", "22221"),
		freeSeries(mainServer, "22223", "32767"),
		freeSeries(mainServer, "61000", "65535"),
		portSeries("host_listening_port", mainServer, "tcp", "22"),
		portSeries("host_listening_port", mainServer, "tcp", "53"),
		portSeries("host_listening_port", mainServer, "tcp", "3100"),
		portSeries("host_listening_port", mainServer, "tcp", "6001"),
		portSeries("host_listening_port", mainServer, "tcp", "6002"),
		portSeries("host_listening_port", mainServer, "tcp", "8000"),
		portSeries("host_listening_port", mainServer, "tcp", "22222"),
		portSeries("host_listening_port", mainServer, "tcp", "51820"),
		portSeries("host_listening_port", mainServer, "udp", "51820"),
		portSeries("host_docker_published_port", mainServer, "tcp", "80"),
		portSeries("host_docker_published_port", mainServer, "tcp", "443"),
		portSeries("host_docker_published_port", mainServer, "udp", "443"),
		portSeries("host_docker_published_port", mainServer, "tcp", "3100"),
		portSeries("host_docker_published_port", mainServer, "tcp", "6001"),
		portSeries("host_docker_published_port", mainServer, "tcp", "6002"),
		portSeries("host_docker_published_port", mainServer, "tcp", "8000"),
		portSeries("host_docker_published_port", mainServer, "tcp", "8428"),
		portSeries("host_docker_published_port", mainServer, "tcp", "22222"),

		// application-1: docker covers every gap.
		freeSeries(appServer, "1024", "2221"),
		freeSeries(appServer, "2223", "3079"),
		freeSeries(appServer, "3081", "3999"),
		freeSeries(appServer, "4001", "8072"),
		freeSeries(appServer, "8075", "8230"),
		freeSeries(appServer, "8232", "18299"),
		freeSeries(appServer, "18303", "32767"),
		freeSeries(appServer, "61000", "65535"),
		portSeries("host_listening_port", appServer, "tcp", "2222"),
		portSeries("host_docker_published_port", appServer, "tcp", "2222"),
		portSeries("host_listening_port", appServer, "tcp", "3080"),
		portSeries("host_docker_published_port", appServer, "tcp", "3080"),
		portSeries("host_listening_port", appServer, "tcp", "4000"),
		portSeries("host_docker_published_port", appServer, "tcp", "4000"),
		portSeries("host_listening_port", appServer, "tcp", "8073"),
		portSeries("host_docker_published_port", appServer, "tcp", "8073"),
		portSeries("host_listening_port", appServer, "tcp", "8074"),
		portSeries("host_docker_published_port", appServer, "tcp", "8074"),
		portSeries("host_listening_port", appServer, "tcp", "8231"),
		portSeries("host_docker_published_port", appServer, "tcp", "8231"),
		portSeries("host_listening_port", appServer, "tcp", "18300"),
		portSeries("host_docker_published_port", appServer, "tcp", "18300"),
		portSeries("host_listening_port", appServer, "tcp", "18301"),
		portSeries("host_docker_published_port", appServer, "tcp", "18301"),
		portSeries("host_listening_port", appServer, "tcp", "18302"),
		portSeries("host_docker_published_port", appServer, "tcp", "18302"),

		// database-1: the only gap, 2019, is a listener and not a docker
		// publisher. 65000 is a TCP listener inside the dropped ephemeral block.
		freeSeries(dbServer, "1024", "2018"),
		freeSeries(dbServer, "2020", "32767"),
		freeSeries(dbServer, "61000", "65535"),
		portSeries("host_listening_port", dbServer, "tcp", "22"),
		portSeries("host_listening_port", dbServer, "tcp", "53"),
		portSeries("host_listening_port", dbServer, "tcp", "2019"),
		portSeries("host_listening_port", dbServer, "tcp", "65000"),
		portSeries("host_listening_port", dbServer, "udp", "5000"),
	}
	return observability.MetricResult{ResultType: "vector", Series: series}
}

func wantedServers() map[string]bool {
	return map[string]bool{mainServer: true, appServer: true, dbServer: true}
}

func TestParseHostMetricsLiveShape(t *testing.T) {
	got := parseHostMetrics(liveFixture(), wantedServers())
	if len(got) != 3 {
		t.Fatalf("servers: got %d, want 3", len(got))
	}

	main := got[mainServer]
	if main.WireguardIP != "10.10.0.1" {
		t.Errorf("main ip: got %q", main.WireguardIP)
	}
	if main.PublicIP != "203.0.113.1" {
		t.Errorf("main public ip: got %q", main.PublicIP)
	}
	wantMainFree := []string{"1024-3099", "3101-6000", "6003-7999", "8001-8427", "8429-22221", "22223-32767"}
	assertStrings(t, "main free", main.FreeRanges, wantMainFree)
	assertHostPorts(t, "main used", main.UsedPorts, []int{3100, 6001, 6002, 8000, 8428, 22222})
	if main.Range != "1024-32767" {
		t.Errorf("main range: got %q", main.Range)
	}

	app := got[appServer]
	if app.WireguardIP != "10.10.0.3" {
		t.Errorf("application-1 ip: got %q", app.WireguardIP)
	}
	if app.PublicIP != "203.0.113.3" {
		t.Errorf("application-1 public ip: got %q", app.PublicIP)
	}
	assertHostPorts(t, "application-1 used", app.UsedPorts, []int{2222, 3080, 4000, 8073, 8074, 8231, 18300, 18301, 18302})

	db := got[dbServer]
	if db.WireguardIP != "10.10.0.2" {
		t.Errorf("database-1 ip: got %q", db.WireguardIP)
	}
	if db.PublicIP != "203.0.113.2" {
		t.Errorf("database-1 public ip: got %q", db.PublicIP)
	}
	assertStrings(t, "database-1 free", db.FreeRanges, []string{"1024-2018", "2020-32767"})
	assertHostPorts(t, "database-1 used", db.UsedPorts, []int{2019})
	if db.Range != "1024-32767" {
		t.Errorf("database-1 range: got %q", db.Range)
	}

	for id, m := range got {
		assertPortConsistency(t, id, m)
	}
}

// TestParseHostMetricsPublicIPFromLookup proves the public IP is taken from
// host_public_ip_info, not from a local interface, that a private address is
// rejected, and that the lowest address wins when a lookup reports more than
// one.
func TestParseHostMetricsPublicIPFromLookup(t *testing.T) {
	result := observability.MetricResult{Series: []observability.MetricSeries{
		ipSeries(mainServer, "10.10.0.1"),
		publicIPSeries(mainServer, "203.0.113.9"),
		publicIPSeries(mainServer, "203.0.113.7"),
		publicIPSeries(mainServer, "10.0.0.9"),
	}}
	got := parseHostMetrics(result, map[string]bool{mainServer: true})
	m := got[mainServer]
	if m.WireguardIP != "10.10.0.1" {
		t.Errorf("wireguard ip: got %q", m.WireguardIP)
	}
	if m.PublicIP != "203.0.113.7" {
		t.Errorf("public ip: got %q", m.PublicIP)
	}
}

// TestParseHostMetricsEphemeralDropped proves the block above 60000 is not
// treated as allocatable, and a TCP listener inside it is not reported as used.
func TestParseHostMetricsEphemeralDropped(t *testing.T) {
	got := parseHostMetrics(liveFixture(), wantedServers())
	for _, m := range got {
		for _, r := range m.FreeRanges {
			if strings.HasPrefix(r, "61000") {
				t.Fatalf("ephemeral block reported as free: %s", r)
			}
		}
		for _, u := range m.UsedPorts {
			if u.HostPort >= hostMetricsAllocatableMax {
				t.Fatalf("ephemeral port %d reported as used", u.HostPort)
			}
		}
	}
}

// TestParseHostMetricsUDPIgnored proves a UDP-only listener is not a used TCP
// port: database-1 has a UDP listener at 5000 inside a free block.
func TestParseHostMetricsUDPIgnored(t *testing.T) {
	got := parseHostMetrics(liveFixture(), wantedServers())
	for _, u := range got[dbServer].UsedPorts {
		if u.HostPort == 5000 {
			t.Fatalf("udp port 5000 reported as a used TCP port")
		}
	}
}

// TestParseHostMetricsIgnoresUnknownServer proves a series for a server the
// caller did not ask about is not returned.
func TestParseHostMetricsIgnoresUnknownServer(t *testing.T) {
	result := observability.MetricResult{Series: []observability.MetricSeries{
		ipSeries("stranger", "10.10.0.9"),
		freeSeries("stranger", "1024", "2048"),
	}}
	got := parseHostMetrics(result, wantedServers())
	if len(got) != 0 {
		t.Fatalf("unknown server leaked into the result: %+v", got)
	}
}

// TestParseHostMetricsAbsentIsNotAnError proves a successful empty query yields
// an empty map. The caller distinguishes this from a query failure by the error.
func TestParseHostMetricsAbsentIsNotAnError(t *testing.T) {
	got := parseHostMetrics(observability.MetricResult{}, wantedServers())
	if got == nil || len(got) != 0 {
		t.Fatalf("empty result: got %#v", got)
	}
}

// TestParseHostMetricsMergesContiguousBlocks proves adjacent blocks are joined,
// so a reader sees one range rather than two.
func TestParseHostMetricsMergesContiguousBlocks(t *testing.T) {
	result := observability.MetricResult{Series: []observability.MetricSeries{
		ipSeries(mainServer, "10.10.0.1"),
		freeSeries(mainServer, "2000", "2999"),
		freeSeries(mainServer, "1000", "1999"),
		freeSeries(mainServer, "3000", "3000"),
	}}
	got := parseHostMetrics(result, map[string]bool{mainServer: true})
	assertStrings(t, "merged", got[mainServer].FreeRanges, []string{"1000-3000"})
	if got[mainServer].Range != "1000-3000" {
		t.Fatalf("merged range: got %q", got[mainServer].Range)
	}
}

// TestFetchHostMetricsNoServers returns before any query, so a nil session is
// safe. It is the guard for a connection with no servers.
func TestFetchHostMetricsNoServers(t *testing.T) {
	got, err := fetchHostMetrics(context.Background(), nil, nil)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(got) != 0 {
		t.Fatalf("got %d servers, want 0", len(got))
	}
}

func assertStrings(t *testing.T, name string, got, want []string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("%s: got %v, want %v", name, got, want)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", name, got, want)
		}
	}
}

func assertHostPorts(t *testing.T, name string, got []coolifyUsedPort, want []int) {
	t.Helper()
	ports := make([]int, 0, len(got))
	for _, u := range got {
		ports = append(ports, u.HostPort)
	}
	if len(ports) != len(want) {
		t.Fatalf("%s: got %v, want %v", name, ports, want)
	}
	for i := range want {
		if ports[i] != want[i] {
			t.Fatalf("%s: got %v, want %v", name, ports, want)
		}
	}
}

// assertPortConsistency checks the invariants the live store satisfied: no used
// port sits inside a free block, every gap between two blocks is a used port,
// and every used port is inside the band the blocks span.
func assertPortConsistency(t *testing.T, name string, m hostMetrics) {
	t.Helper()
	free := map[int]bool{}
	blocks := [][2]int{}
	for _, r := range m.FreeRanges {
		lo, hi := parseTestRange(t, r)
		for p := lo; p <= hi; p++ {
			free[p] = true
		}
		blocks = append(blocks, [2]int{lo, hi})
	}
	used := map[int]bool{}
	for _, u := range m.UsedPorts {
		used[u.HostPort] = true
		if free[u.HostPort] {
			t.Fatalf("%s: used port %d is inside a free block", name, u.HostPort)
		}
	}
	for i := 1; i < len(blocks); i++ {
		for p := blocks[i-1][1] + 1; p < blocks[i][0]; p++ {
			if !used[p] {
				t.Fatalf("%s: free gap %d is not reported as used", name, p)
			}
		}
	}
	if len(blocks) > 0 {
		lo, hi := blocks[0][0], blocks[len(blocks)-1][1]
		for _, u := range m.UsedPorts {
			if u.HostPort < lo || u.HostPort > hi {
				t.Fatalf("%s: used port %d is outside the band %d-%d", name, u.HostPort, lo, hi)
			}
		}
	}
}

func parseTestRange(t *testing.T, r string) (int, int) {
	t.Helper()
	parts := strings.SplitN(r, "-", 2)
	lo, err := strconv.Atoi(parts[0])
	if err != nil {
		t.Fatalf("bad range %q", r)
	}
	if len(parts) == 1 {
		return lo, lo
	}
	hi, err := strconv.Atoi(parts[1])
	if err != nil {
		t.Fatalf("bad range %q", r)
	}
	return lo, hi
}

package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

// overlayStore seeds one Coolify connection and, when grafanaConns is
// non-zero, that many Grafana connections scoped to demo. The Coolify topology
// declares a port range that differs from the metrics fixture, so a test can
// tell a metrics-sourced result from the Coolify fallback.
func overlayStore(t *testing.T, grafanaConns int) *store.Store {
	t.Helper()
	st := activityStore(t)
	cfg, err := (coolify.Config{
		BaseURL: "https://coolify.example.com",
		Servers: []coolify.ServerConfig{{
			UUID: "srv-app", PortRange: "8000-8002",
			Roles: []coolify.RoleConfig{{Name: "application", Description: "web"}},
		}},
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(store.SecretRec{
		ID: "conn", Kind: coolify.Kind, Coolify: &cfg, Value: "real-token",
		Workers: []string{"demo"}, GatewayOnly: true, AllowedHosts: []string{"coolify.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < grafanaConns; i++ {
		id := "g1"
		if i > 0 {
			id = "g2"
		}
		seedObservability(t, st, id, observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	}
	return st
}

// overlayCoolify returns the Coolify-side fake for one application on srv-app.
func overlayCoolify(t *testing.T, apps string) *http.Client {
	t.Helper()
	var seen []string
	return coolifyTransport(t, map[string]string{
		// Coolify's settings report a different address than the host metrics,
		// so a test can prove only the metrics one is used.
		"/api/v1/servers":                   `[{"uuid":"srv-app","name":"application-1","ip":"10.0.0.3","settings":{"public_ipv4":"198.51.100.9"}}]`,
		"/api/v1/servers/srv-app/resources": `[{"uuid":"app1","name":"api","type":"application","status":"running"}]`,
		"/api/v1/projects":                  `[{"uuid":"proj-1","name":"acme"}]`,
		"/api/v1/applications":              apps,
	}, &seen)
}

// vectorReply renders the Prometheus instant-query envelope for the given
// label sets.
func vectorReply(metrics ...map[string]string) string {
	rows := make([]string, 0, len(metrics))
	for _, m := range metrics {
		labels, _ := json.Marshal(m)
		rows = append(rows, `{"metric":`+string(labels)+`,"value":[1700000000,"1"]}`)
	}
	return `{"status":"success","data":{"resultType":"vector","result":[` + strings.Join(rows, ",") + `]}}`
}

func callServersList(t *testing.T, h *Handler) *coolifyServersListing {
	t.Helper()
	result, rpcErr := h.tools["coolify_servers_list"].Call(
		store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	return result.(*coolifyServersListing)
}

// TestCoolifyServersListOverlaysHostMetrics is the end-to-end overlay: the
// wireguard IP, the live free set and the used ports come from the metrics
// series, and the application mapping fills the container side of a used port.
func TestCoolifyServersListOverlaysHostMetrics(t *testing.T) {
	st := overlayStore(t, 1)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = overlayCoolify(t, `[{"uuid":"app1","name":"api","server_id":"srv-app","ports_mappings":"9080:80","ports_exposes":"80"}]`)
	var query string
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.HasSuffix(r.URL.Path, "/api/v1/query") {
			t.Fatalf("unexpected metrics path %s", r.URL.Path)
		}
		query = r.URL.Query().Get("query")
		return obsReply(vectorReply(
			map[string]string{"__name__": "host_interface_ip_info", "coolify_server": "srv-app", "interface": "wg0", "family": "ipv4", "addr": "10.10.0.3"},
			map[string]string{"__name__": "host_public_ip_info", "coolify_server": "srv-app", "family": "ipv4", "addr": "203.0.113.7"},
			map[string]string{"__name__": "host_free_port_range", "coolify_server": "srv-app", "proto": "tcp", "start": "9000", "end": "9079"},
			map[string]string{"__name__": "host_free_port_range", "coolify_server": "srv-app", "proto": "tcp", "start": "9081", "end": "9100"},
			map[string]string{"__name__": "host_docker_published_port", "coolify_server": "srv-app", "proto": "tcp", "port": "9080"},
		)), nil
	})}

	listing := callServersList(t, h)
	if !listing.Complete {
		t.Fatalf("a metrics read must not make the Coolify listing incomplete: %+v", listing)
	}
	if listing.Metrics == nil || listing.Metrics.ConnectionID != "g1" || listing.Metrics.Error != "" {
		t.Fatalf("metrics status = %+v", listing.Metrics)
	}
	srv := listing.Connections[0].Servers[0]
	if srv.WireguardIP != "10.10.0.3" || srv.WireguardIPSource != "metrics" {
		t.Fatalf("wireguard ip = %q source %q", srv.WireguardIP, srv.WireguardIPSource)
	}
	if srv.PortsSource != "metrics" {
		t.Fatalf("portsSource = %q", srv.PortsSource)
	}
	if srv.Ports.Range != "9000-9100" || len(srv.Ports.Free) != 2 || srv.Ports.Free[0] != "9000-9079" || srv.Ports.Free[1] != "9081-9100" {
		t.Fatalf("free ports = %+v", srv.Ports)
	}
	if len(srv.Ports.Used) != 1 || srv.Ports.Used[0].HostPort != 9080 || srv.Ports.Used[0].ContainerPort != 80 || srv.Ports.Used[0].Resource != "api" {
		t.Fatalf("used ports = %+v", srv.Ports.Used)
	}
	if !strings.Contains(query, `coolify_server=~".+"`) {
		t.Fatalf("selector lost the join key: %q", query)
	}
	if strings.Contains(query, "job=") {
		t.Fatalf("selector must not filter on job, which is integrations/unix: %q", query)
	}
	// The host-metrics public IP and the internal wireguard IP are both
	// returned, and they are distinct addresses. Coolify's settings.public_ipv4
	// is ignored.
	if srv.PublicIP != "203.0.113.7" || srv.PublicIPSource != "metrics" {
		t.Fatalf("public ip = %q source %q", srv.PublicIP, srv.PublicIPSource)
	}
	if srv.CoolifyIP != "10.0.0.3" {
		t.Fatalf("coolify ip = %q", srv.CoolifyIP)
	}
	if srv.WireguardIP == srv.PublicIP {
		t.Fatal("public and internal addresses must be distinct")
	}
}

// TestCoolifyServersListFallsBackWhenMetricsFail: a metrics read error is
// reported in the metrics field, the tool still succeeds, and the ports fall
// back to the declared range.
func TestCoolifyServersListFallsBackWhenMetricsFail(t *testing.T) {
	st := overlayStore(t, 1)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = overlayCoolify(t, `[{"uuid":"app1","name":"api","server_id":"srv-app","ports_mappings":"8000:8080","ports_exposes":"8080"}]`)
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 502,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`{"message":"upstream down"}`)),
		}, nil
	})}

	listing := callServersList(t, h)
	if !listing.Complete {
		t.Fatal("a metrics failure must not mark the Coolify reads incomplete")
	}
	if listing.Metrics == nil || !strings.Contains(listing.Metrics.Error, "could not be read") {
		t.Fatalf("metrics status = %+v", listing.Metrics)
	}
	srv := listing.Connections[0].Servers[0]
	if srv.WireguardIP != "" || srv.PublicIP != "" || srv.PortsSource != "coolify" {
		t.Fatalf("fallback not applied: %+v", srv)
	}
	if srv.Ports.Range != "8000-8002" || len(srv.Ports.Free) != 1 || srv.Ports.Free[0] != "8001-8002" {
		t.Fatalf("fallback ports = %+v", srv.Ports)
	}
	if len(srv.Ports.Used) != 1 || srv.Ports.Used[0].HostPort != 8000 || srv.Ports.Used[0].ContainerPort != 8080 {
		t.Fatalf("fallback used = %+v", srv.Ports.Used)
	}
}

// TestCoolifyServersListReportsAbsentSeries: a successful query that mentions
// no series is not an error. The IP is marked absent and the ports fall back.
func TestCoolifyServersListReportsAbsentSeries(t *testing.T) {
	st := overlayStore(t, 1)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = overlayCoolify(t, `[]`)
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return obsReply(`{"status":"success","data":{"resultType":"vector","result":[]}}`), nil
	})}

	listing := callServersList(t, h)
	if listing.Metrics == nil || listing.Metrics.Error != "" {
		t.Fatalf("an empty result is not an error: %+v", listing.Metrics)
	}
	srv := listing.Connections[0].Servers[0]
	if srv.WireguardIP != "" || srv.WireguardIPSource != "absent" {
		t.Fatalf("absent IP not marked: %+v", srv)
	}
	if srv.PublicIP != "" || srv.PublicIPSource != "absent" {
		t.Fatalf("absent public IP not marked: %+v", srv)
	}
	if srv.PortsSource != "coolify" {
		t.Fatalf("ports should fall back for a server with no series: %q", srv.PortsSource)
	}
}

// TestCoolifyServersListReportsNoMetricsConnection: no Grafana connection is a
// degradation, not a failure.
func TestCoolifyServersListReportsNoMetricsConnection(t *testing.T) {
	st := overlayStore(t, 0)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = overlayCoolify(t, `[]`)

	listing := callServersList(t, h)
	if !listing.Complete {
		t.Fatal("no Grafana connection must not mark the Coolify reads incomplete")
	}
	if listing.Metrics == nil || !strings.Contains(listing.Metrics.Error, "no Grafana connection") {
		t.Fatalf("metrics status = %+v", listing.Metrics)
	}
	if listing.Metrics.ConnectionID != "" {
		t.Fatalf("no connection id should be reported: %+v", listing.Metrics)
	}
}

// TestCoolifyServersListReportsAmbiguousMetricsConnection: two Grafana
// connections are skipped rather than guessed, and the tool still succeeds.
func TestCoolifyServersListReportsAmbiguousMetricsConnection(t *testing.T) {
	st := overlayStore(t, 2)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = overlayCoolify(t, `[]`)
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("an ambiguous metrics connection must not be queried")
		return nil, nil
	})}

	listing := callServersList(t, h)
	if !listing.Complete {
		t.Fatal("an ambiguous Grafana connection must not mark the Coolify reads incomplete")
	}
	if listing.Metrics == nil || !strings.Contains(listing.Metrics.Error, "more than one Grafana connection") {
		t.Fatalf("metrics status = %+v", listing.Metrics)
	}
}

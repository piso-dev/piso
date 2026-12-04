package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

func saveObservabilityForTest(t *testing.T, s *Server) observabilityConnection {
	t.Helper()
	return saveObservabilityWith(t, s, observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana.internal"})
}

func saveObservabilityWith(t *testing.T, s *Server, cfg observability.Config) observabilityConnection {
	t.Helper()
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability", map[string]any{
		"name": cfg.Provider.Label(), "token": "test-real-token",
		"confirmHost": true, "config": cfg,
	})
	if w.Code != 201 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("credential leaked in the save response")
	}
	var connection observabilityConnection
	if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
		t.Fatal(err)
	}
	return connection
}

func TestObservabilityProbeChecksAnOriginBeforeSaving(t *testing.T) {
	s := testServer(t)
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/health":
			w.Write([]byte(`{"commit":"abc"}`))
		case "/api/search":
			if r.Header.Get("Authorization") != "Bearer tok" {
				t.Errorf("read probe authorization = %q", r.Header.Get("Authorization"))
			}
			w.Write([]byte(`[]`))
		default:
			w.WriteHeader(404)
		}
	}))
	defer backend.Close()

	// A token is never sent before the operator confirms the destination.
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/probe", map[string]any{
		"provider": "grafana", "baseURL": backend.URL, "token": "tok", "confirmHost": false,
	})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "confirm the credential destination") {
		t.Fatalf("unconfirmed probe: %d %s", w.Code, w.Body.String())
	}

	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/probe", map[string]any{
		"provider": "grafana", "baseURL": backend.URL, "token": "tok", "confirmHost": true,
	})
	if w.Code != 200 {
		t.Fatalf("probe: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Host, State, Proof string
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.State != "ok" || out.Proof == "" || out.Host == "" {
		t.Fatalf("probe result: %+v", out)
	}
	if strings.Contains(w.Body.String(), "tok") {
		t.Fatal("the credential leaked in the probe response")
	}

	// A URL that is not the backend is reported, not saved as a working link.
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/probe", map[string]any{
		"provider": "grafana", "baseURL": backend.URL + "/nope", "confirmHost": true,
	})
	if w.Code != 200 || !strings.Contains(w.Body.String(), "unexpected") {
		t.Fatalf("wrong backend: %d %s", w.Code, w.Body.String())
	}
}

func TestObservabilityConnectionSaveAndList(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityForTest(t, s)
	if connection.ID == "" || connection.Config.Provider != observability.ProviderGrafana {
		t.Fatalf("unexpected connection: %+v", connection)
	}
	if !strings.HasPrefix(connection.ID, "sec_") {
		t.Fatalf("connection id not minted: %q", connection.ID)
	}
	rec, ok := s.Store.SecretByID(connection.ID)
	if !ok {
		t.Fatal("connection not stored")
	}
	if rec.Kind != observability.Kind || rec.Observability == nil || rec.Value != "test-real-token" {
		t.Fatalf("stored record wrong: %+v", rec)
	}
	// The credential is gateway-only: no env key, no placeholder, and the
	// substitution path must not see it, while scope alone still resolves it.
	if !rec.GatewayOnly || rec.EnvKey != "" || rec.Placeholder != "" {
		t.Fatalf("not gateway-only: %+v", rec)
	}
	if s.Store.SecretVisibleToWorker(rec, "demo") {
		t.Fatal("a gateway-only credential became visible for substitution")
	}
	if !s.Store.SecretAssignedToWorker(rec, "demo") {
		t.Fatal("the connection lost its worker scope")
	}
	if len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "grafana.internal" {
		t.Fatalf("destination pin wrong: %v", rec.AllowedHosts)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/observability", nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("credential leaked in the list response")
	}
	var listed []observabilityConnection
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != connection.ID {
		t.Fatalf("unexpected listing: %+v", listed)
	}
}

func TestObservabilityConnectionRejectsBadConfig(t *testing.T) {
	s := testServer(t)
	for _, body := range []map[string]any{
		{"name": "x", "token": "t", "confirmHost": true, "config": observability.Config{Provider: "prometheus", BaseURL: "https://x.internal"}},
		{"name": "x", "token": "t", "confirmHost": true, "config": observability.Config{Provider: observability.ProviderGrafana, BaseURL: "not a url"}},
		{"name": "x", "token": "t", "confirmHost": true, "config": observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://u:p@x.internal"}},
		{"name": "x", "token": "t", "config": observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://x.internal"}},
		{"name": "x", "token": "", "confirmHost": true, "config": observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://x.internal"}},
		{"name": "x", "token": "t", "confirmHost": true, "config": observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: "https://x.internal", MetricsDatasource: "abc"}},
	} {
		if w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability", body); w.Code != 400 {
			t.Fatalf("accepted %v: %d %s", body, w.Code, w.Body.String())
		}
	}
	if len(s.Store.Secrets()) != 0 {
		t.Fatal("a rejected connection was stored")
	}
}

func TestObservabilityConnectionAllowsNoAuth(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityWith(t, s, observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana.internal", Auth: observability.AuthNone})
	rec, _ := s.Store.SecretByID(connection.ID)
	if rec.Value != "test-real-token" {
		t.Fatalf("value = %q", rec.Value)
	}
	if rec.Observability.Auth != observability.AuthNone {
		t.Fatalf("auth = %q", rec.Observability.Auth)
	}
	if !rec.GatewayOnly {
		t.Fatal("a no-auth connection is still gateway-only")
	}
}

func TestObservabilityConnectionEditKeepsTheToken(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityForTest(t, s)
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/observability/"+connection.ID, map[string]any{
		"name": "Grafana renamed", "token": "", "confirmHost": true,
		"config": observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana2.internal", Org: "acme"},
	})
	if w.Code != 200 {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	if rec.Value != "test-real-token" || rec.Name != "Grafana renamed" {
		t.Fatalf("edit changed the wrong fields: %+v", rec)
	}
	if rec.Observability.Org != "acme" || len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "grafana2.internal" {
		t.Fatalf("edit did not apply the config: %+v", rec)
	}
	if !rec.GatewayOnly || rec.EnvKey != "" || rec.Placeholder != "" {
		t.Fatalf("the edit stopped being gateway-only: %+v", rec)
	}
}

func TestObservabilityConnectionVerify(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityForTest(t, s)
	s.HTTP = &http.Client{Transport: observabilityTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "grafana.internal" {
			t.Fatalf("probe left the pinned endpoint: %s", r.URL)
		}
		if r.Header.Get("Authorization") != "Bearer test-real-token" {
			t.Fatalf("probe did not send the credential")
		}
		switch r.URL.Path {
		case "/api/search":
			return observabilityJSON(200, `[]`), nil
		case "/api/frontend/settings":
			return observabilityJSON(200, `{"datasources":{"VM":{"uid":"vm-uid","type":"prometheus","name":"VM"}}}`), nil
		}
		t.Fatalf("probe reached an unexpected path: %s", r.URL.Path)
		return observabilityJSON(404, `{}`), nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/"+connection.ID+"/verify", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"ok":true`) {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "vm-uid") {
		t.Fatalf("verify should report the datasources the credential can reach: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("the credential leaked in a probe response")
	}
}

// A pinned uid the credential cannot query fails at test time, not on the first
// worker query that needs it.
func TestObservabilityConnectionVerifyRejectsAnUnreachablePinnedDatasource(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityWith(t, s, observability.Config{
		Provider: observability.ProviderGrafana, BaseURL: "https://grafana.internal",
		MetricsDatasource: "made-up-uid",
	})
	s.HTTP = &http.Client{Transport: observabilityTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/frontend/settings" {
			return observabilityJSON(200, `{"datasources":{"VM":{"uid":"vm-uid","type":"prometheus","name":"VM"}}}`), nil
		}
		return observabilityJSON(200, `[]`), nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/"+connection.ID+"/verify", nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "not one this credential can query") {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
}

func TestObservabilityConnectionVerifyReportsAFailure(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityForTest(t, s)
	s.HTTP = &http.Client{Transport: observabilityTransport(func(*http.Request) (*http.Response, error) {
		return observabilityJSON(401, `{"message":"invalid token"}`), nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/observability/"+connection.ID+"/verify", nil)
	if w.Code != 502 || !strings.Contains(w.Body.String(), "invalid token") {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
}

func TestObservabilityConnectionDelete(t *testing.T) {
	s := testServer(t)
	connection := saveObservabilityForTest(t, s)
	if w := doJSON(t, s.ControlHandler(), "DELETE", "/api/v1/observability/"+connection.ID, nil); w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/observability", nil); strings.Contains(w.Body.String(), connection.ID) {
		t.Fatal("the deleted connection is still listed")
	}
}

func TestObservabilityConnectionAppearsInConnections(t *testing.T) {
	s := testServer(t)
	saveObservabilityWith(t, s, observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana.internal"})
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/connections", nil)
	var out struct {
		Connections []connectionView `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range out.Connections {
		if c.ID == "grafana" {
			found = true
			if c.Status != "ok" || !strings.Contains(c.Detail, "1 connection") {
				t.Fatalf("unexpected connection view: %+v", c)
			}
		}
	}
	if !found {
		t.Fatalf("grafana connection missing: %+v", out.Connections)
	}
}

// A connection saved by an older build names a provider this build no longer
// speaks to. It stays in the store but is not listed, because no tool can use it.
func TestObservabilityHidesRetiredProviders(t *testing.T) {
	s := testServer(t)
	retired := observability.Config{Provider: "victoriametrics", BaseURL: "https://vm.internal"}
	if err := s.Store.AddSecret(store.SecretRec{
		ID: "sec_retired", Name: "VictoriaMetrics", Kind: observability.Kind,
		Observability: &retired, Value: "old-token", GatewayOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	saveObservabilityForTest(t, s)
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/observability", nil)
	var listed []observabilityConnection
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].Config.Provider != observability.ProviderGrafana {
		t.Fatalf("retired connections should be hidden, got %+v", listed)
	}
	if _, ok := s.Store.SecretByID("sec_retired"); !ok {
		t.Fatal("the retired record was deleted; it should be left in the store")
	}
}

// observabilityTransport is a local copy so this package's tests do not depend
// on the mcp package's helper.
type observabilityTransport func(*http.Request) (*http.Response, error)

func (f observabilityTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func observabilityJSON(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}
}

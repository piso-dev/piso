package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
)

func saveCoolifyWithWorkers(t *testing.T, s *Server, workers []string) coolifyConnection {
	t.Helper()
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "test-real-token", "workers": workers, "confirmHost": true,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 201 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in save response")
	}
	var connection coolifyConnection
	if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
		t.Fatal(err)
	}
	return connection
}

func TestCoolifyConnectionSaveAndList(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	if connection.ID == "" || connection.Config.BaseURL != "https://coolify.example.com" {
		t.Fatalf("unexpected connection: %+v", connection)
	}
	rec, ok := s.Store.SecretByID(connection.ID)
	if !ok {
		t.Fatal("connection not stored")
	}
	if rec.Kind != coolify.Kind || rec.Coolify == nil || rec.Value != "test-real-token" {
		t.Fatalf("stored record wrong: %+v", rec)
	}
	if !rec.GatewayOnly {
		t.Fatal("Coolify token must be gateway-only; it should never reach a worker environment")
	}
	// A gateway-only credential has no worker-facing material, so it must be
	// usable with an empty env key and placeholder.
	if rec.EnvKey != "" || rec.Placeholder != "" {
		t.Fatalf("gateway-only connection carries worker-facing material: envKey=%q placeholder=%q", rec.EnvKey, rec.Placeholder)
	}
	if !s.Store.SecretAssignedToWorker(rec, "demo") {
		t.Fatal("a scoped gateway-only connection is not assigned to its worker")
	}
	if len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "coolify.example.com" {
		t.Fatalf("destination binding wrong: %v", rec.AllowedHosts)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify", nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in list response")
	}
	var listed []coolifyConnection
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != connection.ID {
		t.Fatalf("unexpected listing: %+v", listed)
	}
}

func TestCoolifySaveRejectsMissingConfirmationAndBadConfig(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "k", "confirmHost": false,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 400 {
		t.Fatalf("missing confirmation should be rejected: %d %s", w.Code, w.Body.String())
	}
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "k", "confirmHost": true,
		"config": coolify.Config{BaseURL: "http://coolify.example.com"},
	})
	if w.Code != 400 {
		t.Fatalf("plain-http instance should be rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyTestEndpointUsesTheToken(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	var sawAuth bool
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "coolify.example.com" || r.URL.Path != "/api/v1/applications" {
			t.Fatalf("call left the pinned origin: %s%s", r.URL.Host, r.URL.Path)
		}
		sawAuth = r.Header.Get("Authorization") == "Bearer test-real-token"
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`[{"uuid":"app1","name":"web"}]`)),
		}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/test", nil)
	if w.Code != 200 {
		t.Fatalf("test: %d %s", w.Code, w.Body.String())
	}
	if !sawAuth {
		t.Fatal("token was not sent as a bearer token")
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in test response")
	}
	if !strings.Contains(w.Body.String(), `"applications":1`) {
		t.Fatalf("unexpected test response: %s", w.Body.String())
	}
}

func TestCoolifyDeleteRemovesConnection(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	w := doJSON(t, s.ControlHandler(), "DELETE", "/api/v1/coolify/"+connection.ID, nil)
	if w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, ok := s.Store.SecretByID(connection.ID); ok {
		t.Fatal("connection still present after delete")
	}
}

type coolifyTestTransport func(*http.Request) (*http.Response, error)

func (f coolifyTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoolifyProbeValidatesTheInstance(t *testing.T) {
	s := testServer(t)
	var auth []string
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		auth = append(auth, r.Header.Get("Authorization"))
		body := "OK"
		if r.URL.Path == "/api/v1/version" {
			body = "v4.0.0"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	// Shape check only: no token is sent.
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com"})
	if w.Code != 200 {
		t.Fatalf("probe: %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["state"] != "ok" {
		t.Fatalf("unexpected probe result: %s", w.Body.String())
	}
	if _, ok := out["version"]; ok {
		t.Fatal("a tokenless probe returned a version")
	}
	if len(auth) != 1 || auth[0] != "" {
		t.Fatalf("the tokenless probe sent an authorization header: %v", auth)
	}

	// A token without confirmation is refused before any request goes out.
	auth = nil
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com", "token": "tok", "confirmHost": false})
	if w.Code != 400 {
		t.Fatalf("unconfirmed token probe: %d %s", w.Code, w.Body.String())
	}
	if len(auth) != 0 {
		t.Fatal("an unconfirmed probe made a request")
	}

	// Confirmed: the version probe carries the token.
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com", "token": "tok", "confirmHost": true})
	if w.Code != 200 {
		t.Fatalf("confirmed probe: %d %s", w.Code, w.Body.String())
	}
	out = map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &out)
	if out["version"] != "v4.0.0" {
		t.Fatalf("unexpected confirmed probe: %s", w.Body.String())
	}
	if len(auth) != 2 || auth[1] != "Bearer tok" {
		t.Fatalf("the confirmed probe did not send the token: %v", auth)
	}
}

func TestCoolifyServerTopologyStoresRolesWithDescriptions(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{
			"uuid":  "srv-1",
			"roles": []map[string]any{{"name": "database", "description": " primary DB "}, {"name": "database", "description": "dup"}},
		}},
	})
	if w.Code != 200 {
		t.Fatalf("topology: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	topo, ok := rec.Coolify.ServerTopology("srv-1")
	if !ok || len(topo.Roles) != 1 || topo.Roles[0].Name != "database" || topo.Roles[0].Description != "primary DB" {
		t.Fatalf("topology not stored: %+v", rec.Coolify.Servers)
	}
	// A role with no name is a mistake, not an empty role.
	w = doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-1", "roles": []map[string]any{{"name": "  "}}}},
	})
	if w.Code != 400 {
		t.Fatalf("a nameless role must be refused: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyEditPreservesTopology(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-1", "roles": []map[string]any{{"name": "database", "description": "primary"}}}},
	})
	// The connection wizard sends only the URL and hints. A token rotation
	// must not erase the topology that has its own section.
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID, map[string]any{
		"name": "Coolify", "token": "rotated", "confirmHost": true,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 200 {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	if rec.Value != "rotated" {
		t.Fatal("token was not rotated")
	}
	if len(rec.Coolify.Servers) != 1 || rec.Coolify.Servers[0].Roles[0].Description != "primary" {
		t.Fatalf("topology lost on token rotation: %+v", rec.Coolify)
	}
}

func jsonHTTP(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestCoolifyProbeRejectsABadURL(t *testing.T) {
	s := testServer(t)
	for _, bad := range []string{"", "http://coolify.example.com", "https://user:pass@coolify.example.com", "https://coolify.example.com/webhooks"} {
		w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": bad})
		if w.Code != 400 {
			t.Fatalf("probe %q: %d %s", bad, w.Code, w.Body.String())
		}
	}
}

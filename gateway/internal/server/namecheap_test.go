package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/namecheap"
)

func saveNamecheapForTest(t *testing.T, s *Server) namecheapConnection {
	t.Helper()
	return saveNamecheapWithWorkers(t, s, []string{"demo"})
}

// saveNamecheapWithWorkers saves a connection whose scope the test controls.
// An empty scope means every worker on the gateway, which is also what makes
// the dashboard listing show it on a gateway with no registered workers.
func saveNamecheapWithWorkers(t *testing.T, s *Server, workers []string) namecheapConnection {
	t.Helper()
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap", map[string]any{
		"name": "Namecheap", "apiKey": "test-real-key", "workers": workers, "confirmHost": true,
		"config": namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpDNSWrite}},
	})
	if w.Code != 201 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-key") {
		t.Fatal("API key leaked in save response")
	}
	var connection namecheapConnection
	if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
		t.Fatal(err)
	}
	return connection
}

func TestNamecheapConnectionSaveAndList(t *testing.T) {
	s := testServer(t)
	connection := saveNamecheapWithWorkers(t, s, nil)
	if connection.ID == "" || connection.Config.ApiUser != "acct" || connection.Config.ClientIP != "203.0.113.10" {
		t.Fatalf("unexpected connection: %+v", connection)
	}
	rec, ok := s.Store.SecretByID(connection.ID)
	if !ok {
		t.Fatal("connection not stored")
	}
	if rec.Kind != namecheap.Kind || rec.Namecheap == nil || rec.Value != "test-real-key" {
		t.Fatalf("stored record wrong: %+v", rec)
	}
	// The key is gateway-only, so there is no worker-facing material to mint.
	if !rec.GatewayOnly || rec.EnvKey != "" || rec.Placeholder != "" {
		t.Fatalf("record should be gateway-only with no worker material: %+v", rec)
	}
	if len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "api.namecheap.com" {
		t.Fatalf("destination binding wrong: %v", rec.AllowedHosts)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/namecheap", nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-key") {
		t.Fatal("API key leaked in list response")
	}
	var listed []namecheapConnection
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != connection.ID {
		t.Fatalf("unexpected listing: %+v", listed)
	}
}

func TestNamecheapSandboxBindsToItsOwnHost(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap", map[string]any{
		"name": "Sandbox", "apiKey": "k", "confirmHost": true,
		"config": namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Sandbox: true},
	})
	if w.Code != 201 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	var connection namecheapConnection
	if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
		t.Fatal(err)
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	if len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "api.sandbox.namecheap.com" {
		t.Fatalf("sandbox should bind to its own host: %v", rec.AllowedHosts)
	}
}

func TestNamecheapSaveRejectsMissingConfirmationAndBadConfig(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap", map[string]any{
		"name": "Namecheap", "apiKey": "k", "confirmHost": false,
		"config": namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"},
	})
	if w.Code != 400 {
		t.Fatalf("missing confirmation should be rejected: %d %s", w.Code, w.Body.String())
	}
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap", map[string]any{
		"name": "Namecheap", "apiKey": "k", "confirmHost": true,
		"config": namecheap.Config{ApiUser: "acct", ClientIP: "not-an-ip"},
	})
	if w.Code != 400 {
		t.Fatalf("bad client IP should be rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestNamecheapDomainsEndpointUsesTheKey(t *testing.T) {
	s := testServer(t)
	connection := saveNamecheapForTest(t, s)
	var sawKey bool
	s.HTTP = &http.Client{Transport: namecheapTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.namecheap.com" {
			t.Fatalf("call left the pinned endpoint: %s", r.URL.Host)
		}
		body, _ := io.ReadAll(r.Body)
		sawKey = strings.Contains(string(body), "ApiKey=test-real-key")
		return &http.Response{
			StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(`<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.domains.getList">
    <DomainGetListResult>
      <Domain ID="1" Name="example.com" Expires="01/01/2027" IsExpired="false" IsLocked="true" AutoRenew="true" IsOurDNS="true" />
    </DomainGetListResult>
  </CommandResponse>
</ApiResponse>`)),
			Header: http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/"+connection.ID+"/domains", nil)
	if w.Code != 200 {
		t.Fatalf("domains: %d %s", w.Code, w.Body.String())
	}
	if !sawKey {
		t.Fatal("API key was not sent as a form field")
	}
	var domains []namecheap.Domain
	if err := json.Unmarshal(w.Body.Bytes(), &domains); err != nil {
		t.Fatal(err)
	}
	if len(domains) != 1 || domains[0].Name != "example.com" {
		t.Fatalf("unexpected domains: %+v", domains)
	}
}

type namecheapTestTransport func(*http.Request) (*http.Response, error)

func (f namecheapTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestNamecheapProbeChecksTheKeyOnlyAfterConfirmation(t *testing.T) {
	s := testServer(t)
	var sent int
	s.HTTP = &http.Client{Transport: namecheapTestTransport(func(r *http.Request) (*http.Response, error) {
		sent++
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "Command=namecheap.users.getBalances") {
			t.Fatalf("probe should read the balance, got %s", body)
		}
		return &http.Response{
			StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(`<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.users.getBalances">
    <UserGetBalancesResult Currency="USD" AvailableBalance="12.34" AccountBalance="12.34" />
  </CommandResponse>
</ApiResponse>`)),
			Header: http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	})}
	probe := func(confirm bool) map[string]any {
		return map[string]any{
			"apiKey": "probe-key", "confirmHost": confirm,
			"config": namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"},
		}
	}
	// An unconfirmed probe must not send the key anywhere.
	if w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/probe", probe(false)); w.Code != 400 {
		t.Fatalf("unconfirmed probe should be rejected: %d %s", w.Code, w.Body.String())
	}
	if sent != 0 {
		t.Fatalf("unconfirmed probe contacted Namecheap %d times", sent)
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/probe", probe(true))
	if w.Code != 200 {
		t.Fatalf("probe: %d %s", w.Code, w.Body.String())
	}
	if sent != 1 {
		t.Fatalf("confirmed probe should call once, called %d times", sent)
	}
	if strings.Contains(w.Body.String(), "probe-key") {
		t.Fatal("probe echoed the API key")
	}
	var out struct {
		Host    string            `json:"host"`
		State   string            `json:"state"`
		Balance namecheap.Balance `json:"balance"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Host != "api.namecheap.com" || out.State != "ok" || out.Balance.Available != "12.34" {
		t.Fatalf("unexpected probe result: %+v", out)
	}
}

func TestNamecheapVerifyChecksASavedConnection(t *testing.T) {
	s := testServer(t)
	connection := saveNamecheapForTest(t, s)
	s.HTTP = &http.Client{Transport: namecheapTestTransport(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "ApiKey=test-real-key") {
			t.Fatalf("verify should send the stored key: %s", body)
		}
		return &http.Response{
			StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(`<?xml version="1.0"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.users.getBalances">
    <UserGetBalancesResult Currency="USD" AvailableBalance="1.00" AccountBalance="1.00" />
  </CommandResponse>
</ApiResponse>`)),
			Header: http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/"+connection.ID+"/verify", nil)
	if w.Code != 200 {
		t.Fatalf("verify: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-key") {
		t.Fatal("verify echoed the API key")
	}
	var out struct {
		Host  string `json:"host"`
		State string `json:"state"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Host != "api.namecheap.com" || out.State != "ok" {
		t.Fatalf("unexpected verify result: %+v", out)
	}
	if w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/namecheap/sec_missing/verify", nil); w.Code != 404 {
		t.Fatalf("unknown connection should be 404, got %d", w.Code)
	}
}

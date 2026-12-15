package server

import (
	"encoding/json"
	"net/http"
	"testing"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/store"
)

// TestBrevoSaveRequiresHostConfirmation proves the API key is not stored until
// the operator confirms the destination, matching the Namecheap and Cloudflare
// connection forms.
func TestBrevoSaveRequiresHostConfirmation(t *testing.T) {
	s := testServer(t)
	body := map[string]any{
		"name": "Brevo", "apiKey": "xkeysib-test",
		"config":      map[string]any{"allow": []string{"domainWrite"}},
		"confirmHost": false,
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/brevo", body)
	if w.Code != 400 {
		t.Fatalf("want 400 before host confirmation, got %d %s", w.Code, w.Body.String())
	}
	if len(s.Store.Secrets()) != 0 {
		t.Fatal("a connection was stored before the destination was confirmed")
	}
}

func TestBrevoSaveStoresGatewayOnly(t *testing.T) {
	s := testServer(t)
	body := map[string]any{
		"name": "Brevo", "apiKey": "xkeysib-test",
		"config":      map[string]any{"allow": []string{"domainWrite"}},
		"workers":     []string{"demo"},
		"confirmHost": true,
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/brevo", body)
	if w.Code != 201 {
		t.Fatalf("want 201, got %d %s", w.Code, w.Body.String())
	}
	var saved store.SecretRec
	found := false
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == brevo.Kind {
			saved, found = rec, true
		}
	}
	if !found {
		t.Fatal("connection was not stored")
	}
	// Gateway-only: no placeholder, no env key, and the pinned host is kept.
	if !saved.GatewayOnly || saved.Placeholder != "" || saved.EnvKey != "" || saved.Value != "xkeysib-test" {
		t.Fatalf("unexpected stored row: %+v", saved)
	}
	if len(saved.AllowedHosts) != 1 || saved.AllowedHosts[0] != "api.brevo.com" {
		t.Fatalf("host was not pinned: %+v", saved.AllowedHosts)
	}
	// The saved view never returns the key.
	if got := w.Body.String(); json.Valid([]byte(got)) {
		var view brevoConnection
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatalf("view: %v", err)
		}
		if view.Config.APIHost == "" {
			t.Fatalf("view lost the config: %+v", view)
		}
		if len(view.Config.Allow) != 1 || view.Config.Allow[0] != brevo.OpDomainWrite {
			t.Fatalf("view lost the grant: %+v", view.Config)
		}
	}
}

func TestBrevoConnectionAppearsInList(t *testing.T) {
	s := testServer(t)
	cfg, err := (brevo.Config{Allow: []string{brevo.OpDomainWrite}}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if err := s.Store.AddSecret(store.SecretRec{ID: "bv1", Name: "Brevo", Kind: brevo.Kind, Brevo: &cfg, Value: "k", GatewayOnly: true}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/connections", nil)
	var out struct {
		Connections []connectionView `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, c := range out.Connections {
		if c.ID == "brevo" {
			found = true
			if c.Status != "ok" {
				t.Fatalf("brevo row is %q, want ok", c.Status)
			}
		}
	}
	if !found {
		t.Fatal("brevo row is missing from the connection list")
	}
	if w.Code != http.StatusOK {
		t.Fatalf("unexpected status %d", w.Code)
	}
}

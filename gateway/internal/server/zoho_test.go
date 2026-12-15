package server

import (
	"encoding/json"
	"testing"

	"piso/gateway/internal/store"
	"piso/gateway/internal/zohomail"
)

func TestZohoExchangeRequiresConfirmation(t *testing.T) {
	s := testServer(t)
	body := map[string]any{
		"config":       map[string]any{"clientId": "1000.test", "dataCenter": "com", "orgId": "699103332"},
		"clientSecret": "cs", "code": "code-1", "confirmHost": false,
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/zoho/exchange", body)
	if w.Code != 400 {
		t.Fatalf("want 400 before confirmation, got %d %s", w.Code, w.Body.String())
	}
}

func TestZohoSaveRequiresHostConfirmation(t *testing.T) {
	s := testServer(t)
	body := map[string]any{
		"name": "Zoho", "clientSecret": "cs", "refreshToken": "rt",
		"config":      map[string]any{"clientId": "1000.test", "dataCenter": "com", "orgId": "699103332"},
		"confirmHost": false,
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/zoho", body)
	if w.Code != 400 {
		t.Fatalf("want 400 before host confirmation, got %d %s", w.Code, w.Body.String())
	}
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == zohomail.Kind {
			t.Fatal("a Zoho connection was stored before the destination was confirmed")
		}
	}
}

func TestZohoSaveStoresGatewayOnly(t *testing.T) {
	s := testServer(t)
	body := map[string]any{
		"name": "Zoho", "clientSecret": "cs", "refreshToken": "rt",
		"config":      map[string]any{"clientId": "1000.test", "dataCenter": "com", "orgId": "699103332", "allow": []string{"domainWrite"}},
		"workers":     []string{"demo"},
		"confirmHost": true,
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/zoho", body)
	if w.Code != 201 {
		t.Fatalf("want 201, got %d %s", w.Code, w.Body.String())
	}
	var saved store.SecretRec
	found := false
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == zohomail.Kind {
			saved, found = rec, true
		}
	}
	if !found {
		t.Fatal("connection was not stored")
	}
	if !saved.GatewayOnly || saved.Placeholder != "" || saved.EnvKey != "" {
		t.Fatalf("the connection is not gateway-only: %+v", saved)
	}
	if len(saved.AllowedHosts) != 2 {
		t.Fatalf("want both the mail and accounts hosts, got %v", saved.AllowedHosts)
	}
	cred, err := zohomail.DecodeCredential(saved.Value)
	if err != nil || cred.ClientSecret != "cs" || cred.RefreshToken != "rt" {
		t.Fatalf("credential was not stored correctly: %+v (%v)", cred, err)
	}
	// The view never returns the credential.
	if json.Valid(w.Body.Bytes()) {
		var view zohoConnection
		if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
			t.Fatalf("view: %v", err)
		}
		if view.Config.OrgID != "699103332" || len(view.Config.Allow) != 1 {
			t.Fatalf("view lost the config: %+v", view.Config)
		}
	}
}

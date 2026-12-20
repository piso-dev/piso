package server

import (
	"encoding/json"
	"testing"

	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
)

func TestConnectionsListsServices(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/connections", nil)
	if w.Code != 200 {
		t.Fatalf("%d %s", w.Code, w.Body.String())
	}
	var out struct {
		Connections []connectionView `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	// Compare ids in rail order rather than a count, so adding an adapter row
	// does not make this test wrong about every other entry.
	want := []string{"git", "namecheap", "cloudflare", "brevo", "umami", "zoho", "ai-boost", "grafana", "glitchtip", "coolify", "hammerspace"}
	if len(out.Connections) != len(want) {
		t.Fatalf("got %d connections, want %d: %+v", len(out.Connections), len(want), out.Connections)
	}
	for i, id := range want {
		if out.Connections[i].ID != id {
			t.Fatalf("connection %d is %q, want %q", i, out.Connections[i].ID, id)
		}
		if out.Connections[i].Status != "none" {
			t.Fatalf("connection %q starts as %q, want none", id, out.Connections[i].Status)
		}
	}
}

func TestConnectionsGitOK(t *testing.T) {
	s := testServer(t)
	if err := s.Store.AddSecret(store.SecretRec{ID: "git1", Name: "Git", Kind: gitaccess.Kind, Placeholder: "piso_git1", Value: "token", Git: &gitaccess.Config{Provider: "github", BaseURL: "https://github.com", TokenType: "user"}}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/connections", nil)
	var out struct {
		Connections []connectionView `json:"connections"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out.Connections[0].Status != "ok" {
		t.Fatalf("%+v", out.Connections[0])
	}
}

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
)

// Reproduce the dashboard "Edit / replace token" path on a coordinator-synced
// Git connection (ID tc_<resourceID>, PublishedHash set, ContentVersion set).
func TestGitTokenEditUpdatesDiscoveryCredential(t *testing.T) {
	s := testServer(t)
	cfg := gitaccess.Config{Provider: "gitea", TokenType: "user", BaseURL: "https://git.example.test"}
	if err := s.Store.AddSecret(store.SecretRec{
		ID: "tc_rid-1", Name: "Gitea", Kind: gitaccess.Kind, Git: &cfg,
		Placeholder: "piso_git_x", EnvKey: "TEA_TOKEN", Workers: []string{"demo"},
		Value: "old-token", TechnocoreID: "rid-1",
		PublishedHash: "deadbeef", ContentVersion: 3, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/git/tc_rid-1", map[string]any{
		"name": "Gitea", "token": "new-token", "envKey": "TEA_TOKEN",
		"workers": []string{"demo"}, "confirmHost": true,
		"config": gitaccess.Config{Provider: "gitea", TokenType: "user", BaseURL: "https://git.example.test"},
	})
	if w.Code != 200 {
		t.Fatalf("edit status %d: %s", w.Code, w.Body.String())
	}
	rec, ok := s.Store.SecretByID("tc_rid-1")
	if !ok {
		t.Fatal("row vanished")
	}
	if rec.Value != "new-token" {
		t.Fatalf("EDIT PATH BROKEN: stored %q, want %q", rec.Value, "new-token")
	}
	// And the response body must not echo the token.
	var out gitConnection
	json.Unmarshal(w.Body.Bytes(), &out)
	if out.ID != "tc_rid-1" {
		t.Fatalf("unexpected view: %+v", out)
	}
	if strings.Contains(w.Body.String(), "new-token") {
		t.Fatal("replacement leaked in save response")
	}
	calls := 0
	s.HTTP = &http.Client{Transport: gitTestTransport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Header.Get("Authorization") != "Bearer new-token" {
			t.Error("discovery sent old token")
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`[]`))}, nil
	})}
	listed := doJSON(t, s.ControlHandler(), "POST", "/api/v1/git/tc_rid-1/repositories", map[string]any{})
	if listed.Code != 200 || calls != 1 {
		t.Fatal("discovery did not use saved connection")
	}
}

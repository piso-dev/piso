package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
	"strings"
	"testing"
)

func TestGitActionsSecretListToolNamesOnly(t *testing.T) {
	st := activityStore(t)
	config := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	if err := st.AddSecret(store.SecretRec{
		ID: "conn", Kind: gitaccess.Kind, Git: &config, Value: "real-token",
		Workers: []string{"demo"}, Placeholder: "piso_git_conn", EnvKey: "TEA_TOKEN",
	}); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, t.TempDir())
	h.GitHTTPClient = &http.Client{Transport: gitTransport(func(r *http.Request) (*http.Response, error) {
		body := `{"secrets":[{"name":"NPM_TOKEN"}]}`
		if strings.Contains(r.URL.Path, "/orgs/") {
			body = `{"secrets":[{"name":"ORG_LEVEL"}]}`
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	tool, ok := h.tools["git_actions_secret_list"]
	if !ok || tool.Write {
		t.Fatal("the git secret list tool is not registered as read-only")
	}
	result, rpcErr := tool.Call(caller, json.RawMessage(`{"repository":"acme/app"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(*gitActionsSecretListing)
	if !listing.Complete || len(listing.Connections) != 1 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	conn := listing.Connections[0]
	if len(conn.RepositorySecrets) != 1 || conn.RepositorySecrets[0] != "NPM_TOKEN" {
		t.Fatalf("repository secrets wrong: %+v", conn)
	}
	if len(conn.OrganizationSecrets) != 1 || conn.OrganizationSecrets[0] != "ORG_LEVEL" {
		t.Fatalf("organization secrets wrong: %+v", conn)
	}
	if conn.Organization != "acme" {
		t.Fatalf("organization should default to the repository owner: %+v", conn)
	}
	encoded, _ := json.Marshal(listing)
	if strings.Contains(string(encoded), "real-token") {
		t.Fatal("a secret value leaked into the listing")
	}
}

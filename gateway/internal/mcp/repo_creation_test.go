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

func TestRepoCreationToolPolicyScopeAndIdempotency(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		t.Run(map[bool]string{false: "approval", true: "automatic"}[automatic], func(t *testing.T) {
			st := activityStore(t)
			config := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test", AllowRepoCreationWithoutApproval: automatic}
			if err := st.AddSecret(store.SecretRec{ID: "conn", Kind: gitaccess.Kind, Git: &config, Value: "secret", Workers: []string{"demo"}, Placeholder: "piso_git_conn", EnvKey: "TEA_TOKEN"}); err != nil {
				t.Fatal(err)
			}
			h := New(st, nil, t.TempDir())
			posts := 0
			h.GitHTTPClient = &http.Client{Transport: gitTransport(func(r *http.Request) (*http.Response, error) {
				code := 404
				body := `{}`
				if r.Method == "POST" {
					posts++
					code = 201
					body = `{"full_name":"acme/new","private":true}`
				}
				return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
			args := json.RawMessage(`{"requestId":"req","connectionId":"conn","owner":"acme","ownerType":"organization","name":"new","visibility":"private","rationale":"New app"}`)
			tool, ok := h.tools["propose_git_repo_creation"]
			if !ok || !tool.Write {
				t.Fatal("write tool not registered")
			}
			for i := 0; i < 2; i++ {
				result, err := tool.Call(caller, args)
				if err != nil {
					t.Fatal(err)
				}
				r := result.(store.RepoCreationRec)
				if automatic && r.Status != "created" || !automatic && r.Status != "proposed" {
					t.Fatal(r)
				}
			}
			want := 0
			if automatic {
				want = 1
			}
			if posts != want || len(st.RepoCreations()) != 1 {
				t.Fatalf("posts %d requests %d", posts, len(st.RepoCreations()))
			}
			different := json.RawMessage(strings.Replace(string(args), `"name":"new"`, `"name":"other"`, 1))
			if _, err := tool.Call(caller, different); err == nil {
				t.Fatal("key accepted different payload")
			}
			for _, worker := range []store.WorkerRec{{Name: "other", Slug: "other"}, {Name: "offline", Slug: "demo", InternetDisabled: true}} {
				if _, err := tool.Call(worker, args); err == nil {
					t.Fatal("unauthorized worker allowed")
				}
			}
			for _, raw := range []string{`null`, `[]`, string(args) + ` {}`, strings.TrimSuffix(string(args), "}") + `,"approved":true}`} {
				if _, err := tool.Call(caller, json.RawMessage(raw)); err == nil {
					t.Fatalf("accepted %s", raw)
				}
			}
			id := st.RepoCreations()[0].ID
			statusArgs := json.RawMessage(`{"id":"` + id + `"}`)
			if _, err := h.tools["git_repo_creation_status"].Call(caller, statusArgs); err != nil {
				t.Fatal(err)
			}
			if _, err := h.tools["git_repo_creation_status"].Call(store.WorkerRec{Name: "other"}, statusArgs); err == nil {
				t.Fatal("other worker read request")
			}
		})
	}
}

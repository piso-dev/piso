package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
)

// A cloud ship has no gateway on its host, so nothing there can rewrite
// /etc/piso/placeholders.env: it keeps the header-only bootstrap copy and every
// consumer reads an empty env. The worker API has to hand the ship the same
// bytes a colocated worker reads off disk -- placeholders only, never a value.
func TestWorkerPlaceholdersServesRenderedEnv(t *testing.T) {
	s := testServer(t)
	const real = "real-git-token-must-not-appear"
	if err := s.Store.AddSecret(store.SecretRec{
		ID: "sec_git", Name: "Git", Kind: gitaccess.Kind, EnvKey: "TEA_TOKEN",
		Placeholder: "piso_git_one", Value: real,
		Git: &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.example.test", TokenType: "user"},
	}); err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.handleWorkerGetPlaceholders(rec, httptest.NewRequest(http.MethodGet, "/api/v1/worker/placeholders?worker=piso-worker-demo", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d body %s", rec.Code, rec.Body.String())
	}
	var got workerPlaceholdersView
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(got.Env, real) {
		t.Fatalf("response leaked the secret: %s", got.Env)
	}
	if !strings.Contains(got.Env, "TEA_TOKEN=piso_git_one") {
		t.Fatalf("placeholder missing: %s", got.Env)
	}
	if !strings.Contains(got.Env, "PISO_GIT_CONNECTIONS=") {
		t.Fatalf("Git connections missing; an HTTPS clone on the ship would still fail: %s", got.Env)
	}
}

// The worker must be named (the slug names the file) and must be the one the
// caller's source IP belongs to.
func TestWorkerPlaceholdersRequiresWorkerAndIdentity(t *testing.T) {
	s := testServer(t)
	rec := httptest.NewRecorder()
	s.handleWorkerGetPlaceholders(rec, httptest.NewRequest(http.MethodGet, "/api/v1/worker/placeholders", nil))
	if rec.Code != 400 {
		t.Fatalf("missing worker: status %d body %s", rec.Code, rec.Body.String())
	}
	rec = httptest.NewRecorder()
	s.handleWorkerGetPlaceholders(rec, httptest.NewRequest(http.MethodGet, "/api/v1/worker/placeholders?worker=../../etc", nil))
	if rec.Code != 400 {
		t.Fatalf("bad worker: status %d body %s", rec.Code, rec.Body.String())
	}
	// httptest.NewRequest's source IP is 192.0.2.1; a worker registered there
	// may not claim a different name.
	if _, err := s.Store.UpsertWorker(store.WorkerRec{Name: "piso-worker-other", Slug: "other", IPs: []string{"192.0.2.1"}}); err != nil {
		t.Fatal(err)
	}
	rec = httptest.NewRecorder()
	s.handleWorkerGetPlaceholders(rec, httptest.NewRequest(http.MethodGet, "/api/v1/worker/placeholders?worker=piso-worker-demo", nil))
	if rec.Code != 403 {
		t.Fatalf("identity mismatch: status %d body %s", rec.Code, rec.Body.String())
	}
}

package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"piso/gateway/internal/observability"
)

func glitchtipSecret(t *testing.T, baseURL, token string) SecretRec {
	t.Helper()
	cfg := observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: baseURL}
	return SecretRec{Kind: observability.Kind, Value: token, Observability: &cfg}
}

func TestGlitchtipProjectCreateReusesExisting(t *testing.T) {
	posts := 0
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/teams/acme/web/projects/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `[{"id":"1","slug":"my-app","name":"my-app"}]`)
			return
		}
		posts++
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"2","slug":"my-app","name":"my-app"}`)
	})
	mux.HandleFunc("/api/0/projects/acme/my-app/keys/", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"id":"k1","dsn":{"public":"https://pub@example.test/1"}}]`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := glitchtipProjectCreateProvider{}
	target := json.RawMessage(`{"org":"acme","team":"web","name":"my-app"}`)
	if err := p.Validate(target); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	rec := ExternalActionRec{Provider: ProviderGlitchTip, Action: ActionCreateProject, Target: target, ConnectionID: "c1"}
	out, err := p.Execute(context.Background(), srv.Client(), glitchtipSecret(t, srv.URL, "tok"), rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got["reused"] != true {
		t.Fatalf("reused = %v (want true)", got["reused"])
	}
	if got["slug"] != "my-app" || got["dsn"] != "https://pub@example.test/1" {
		t.Fatalf("result = %v", got)
	}
	if posts != 0 {
		t.Fatalf("create was called %d times; want 0", posts)
	}
}

func TestGlitchtipProjectCreateCreatesMissing(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/teams/acme/web/projects/", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			io.WriteString(w, `[]`)
			return
		}
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, `{"id":"2","slug":"fresh","name":"Fresh App"}`)
	})
	mux.HandleFunc("/api/0/projects/acme/fresh/keys/", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `[{"id":"k1","dsn":{"public":"https://key@example.test/2"}}]`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	p := glitchtipProjectCreateProvider{}
	target := json.RawMessage(`{"org":"acme","team":"web","name":"Fresh App","platform":"node"}`)
	rec := ExternalActionRec{Provider: ProviderGlitchTip, Action: ActionCreateProject, Target: target, ConnectionID: "c1"}
	out, err := p.Execute(context.Background(), srv.Client(), glitchtipSecret(t, srv.URL, "tok"), rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode result: %v", err)
	}
	if got["reused"] != false || got["slug"] != "fresh" {
		t.Fatalf("result = %v", got)
	}
}

func TestGlitchtipProjectOrgDefaultsFromConnection(t *testing.T) {
	var seenPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seenPaths = append(seenPaths, r.URL.Path)
		switch {
		case strings.HasSuffix(r.URL.Path, "/projects/") && r.Method == http.MethodGet:
			io.WriteString(w, `[{"id":"1","slug":"my-app","name":"my-app"}]`)
		case strings.HasSuffix(r.URL.Path, "/keys/"):
			io.WriteString(w, `[{"id":"k1","dsn":{"public":"https://pub@example.test/1"}}]`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	cfg := observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: srv.URL, Org: "acme"}
	secret := SecretRec{Kind: observability.Kind, Value: "tok", Observability: &cfg}
	p := glitchtipProjectCreateProvider{}
	target := json.RawMessage(`{"team":"web","name":"my-app"}`)
	rec := ExternalActionRec{Provider: ProviderGlitchTip, Action: ActionCreateProject, Target: target, ConnectionID: "c1"}
	if _, err := p.Execute(context.Background(), srv.Client(), secret, rec, nil); err != nil {
		t.Fatalf("Execute: %v", err)
	}
	found := false
	for _, p := range seenPaths {
		if strings.Contains(p, "/teams/acme/") {
			found = true
		}
	}
	if !found {
		t.Fatalf("org was not taken from the connection; paths %v", seenPaths)
	}
}

func TestGlitchtipProjectValidate(t *testing.T) {
	p := glitchtipProjectCreateProvider{}
	if err := p.Validate(json.RawMessage(`{"name":"x"}`)); err == nil {
		t.Fatal("expected a missing team to be refused")
	}
	if err := p.Validate(json.RawMessage(`{"team":"web"}`)); err == nil {
		t.Fatal("expected a missing name to be refused")
	}
	if err := p.Validate(json.RawMessage(`{"team":"web","name":"x"}`)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

func TestGlitchtipProjectReadyRejectsOtherProviders(t *testing.T) {
	grafana := observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana.test"}
	secret := SecretRec{Kind: observability.Kind, Observability: &grafana}
	if ok, reason := glitchtipConnectionReady(secret); ok {
		t.Fatalf("expected refusal, got ok with reason %q", reason)
	}
	wrongKind := SecretRec{Kind: "coolify"}
	if ok, _ := glitchtipConnectionReady(wrongKind); ok {
		t.Fatal("expected a non-observability connection to be refused")
	}
}

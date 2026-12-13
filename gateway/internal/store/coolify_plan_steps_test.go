package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
)

func coolifyStepFixture(t *testing.T) SecretRec {
	t.Helper()
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	secret := SecretRec{Kind: coolify.Kind, Coolify: &cfg, Value: "tok"}
	return secret
}

func jsonHTTP(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
}

func TestCoolifyProjectCreateReusesByName(t *testing.T) {
	secret := coolifyStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			return jsonHTTP(200, `[{"uuid":"p1","name":"Acme"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects":
			created = true
			return jsonHTTP(201, `{"uuid":"p2","name":"acme"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"name":"acme"}`)}
	result, err := coolifyProjectCreateProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if created {
		t.Fatal("a matching project was created instead of reused")
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "p1" || got["reused"] != true {
		t.Fatalf("reused project wrong: %v", got)
	}
}

func TestCoolifyProjectCreateCreatesWhenAbsent(t *testing.T) {
	secret := coolifyStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/projects":
			return jsonHTTP(200, `[{"uuid":"p1","name":"other"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/projects":
			created = true
			// Coolify returns only the uuid; the name must fall back to the one
			// the caller supplied.
			return jsonHTTP(201, `{"uuid":"p2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"name":"acme"}`)}
	result, err := coolifyProjectCreateProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil || !created {
		t.Fatalf("execute created=%v err=%v", created, err)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "p2" || got["reused"] != nil {
		t.Fatalf("created project wrong: %v", got)
	}
	if got["name"] != "acme" {
		t.Fatalf("created project name must fall back to the requested name: %v", got)
	}
}

func TestCoolifyComposeCreateReusesByName(t *testing.T) {
	secret := coolifyStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[{"uuid":"a1","name":"web","project_uuid":"p1"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			created = true
			return jsonHTTP(201, `{"uuid":"a2","name":"web"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","dockerComposeRaw":"services: {}"}`)}
	result, err := coolifyComposeCreateProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if created {
		t.Fatal("a matching compose application was created instead of reused")
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "a1" {
		t.Fatalf("reused compose application wrong: %v", got)
	}
}

func TestCoolifyComposeCreateDifferentProjectIsNotReused(t *testing.T) {
	secret := coolifyStepFixture(t)
	var created bool
	var createBody []byte
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[{"uuid":"a1","name":"web","project_uuid":"other"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			created = true
			createBody, _ = io.ReadAll(r.Body)
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
			return jsonHTTP(200, `{"uuid":"a2","name":"web","build_pack":"dockercompose","config_hash":"h"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","dockerComposeRaw":"services: {}"}`)}
	result, err := coolifyComposeCreateProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil || !created {
		t.Fatalf("execute created=%v err=%v", created, err)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "a2" || got["name"] != "web" {
		t.Fatalf("created compose application wrong: %v", got)
	}
	if !strings.Contains(string(createBody), `"build_pack":"dockercompose"`) {
		t.Fatalf("the create body must use the dockercompose build pack: %s", createBody)
	}
	if !strings.Contains(string(createBody), `"environment_name":"production"`) {
		t.Fatalf("the create body must default the environment: %s", createBody)
	}
	// Coolify's public create requires a repository and branch; without a
	// caller-supplied one the client uses a placeholder URL, because the rule
	// refuses a bare owner/name.
	if !strings.Contains(string(createBody), `"git_repository":"https://github.com/coollabsio/coolify.git"`) || !strings.Contains(string(createBody), `"git_branch":"main"`) {
		t.Fatalf("the create body must carry a repository URL and branch: %s", createBody)
	}
}

func TestCoolifyComposeCreateCarriesACallerSuppliedRepository(t *testing.T) {
	// Both the camelCase field and Coolify's underscored spelling are accepted,
	// because a worker may copy either.
	for name, target := range map[string]string{
		"camelCase":  `{"projectUuid":"p1","serverUuid":"s1","name":"web","dockerComposeRaw":"services: {}","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main"}`,
		"snake_case": `{"projectUuid":"p1","serverUuid":"s1","name":"web","dockerComposeRaw":"services: {}","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","git_branch":"main"}`,
	} {
		t.Run(name, func(t *testing.T) {
			secret := coolifyStepFixture(t)
			var createBody []byte
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
					return jsonHTTP(200, `[]`), nil
				case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
					createBody, _ = io.ReadAll(r.Body)
					return jsonHTTP(201, `{"uuid":"a2"}`), nil
				case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
					return jsonHTTP(200, `{"uuid":"a2","name":"web"}`), nil
				}
				return jsonHTTP(404, `{}`), nil
			})}
			rec := ExternalActionRec{Target: json.RawMessage(target)}
			if _, err := (coolifyComposeCreateProvider{}).Execute(context.Background(), client, secret, rec, nil); err != nil {
				t.Fatalf("execute: %v", err)
			}
			if !strings.Contains(string(createBody), `"git_repository":"https://git.example.com/ns23-dev/v1-mono.git"`) || !strings.Contains(string(createBody), `"git_branch":"main"`) {
				t.Fatalf("the caller's repository and branch must reach Coolify: %s", createBody)
			}
		})
	}
}

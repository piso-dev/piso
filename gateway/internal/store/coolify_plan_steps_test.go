package store

import (
	"context"
	"encoding/json"
	"errors"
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
	var patched bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[{"uuid":"a1","name":"web","project_uuid":"p1"}]`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/a1":
			patched = true
			return jsonHTTP(200, `{}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a1":
			return jsonHTTP(200, `{"uuid":"a1","name":"web","build_pack":"dockercompose","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","git_https_username":"oauth2"}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			t.Fatal("a matching application was created instead of reused")
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(connectionID, repoURL string) (string, bool) {
		if connectionID != "git-1" || repoURL != "https://git.example.com/ns23-dev/v1-mono.git" {
			t.Fatalf("resolver got %q %q", connectionID, repoURL)
		}
		return "gitea-token", true
	})
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !patched {
		t.Fatal("the reused application's credential was not refreshed")
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "a1" {
		t.Fatalf("reused compose application wrong: %v", got)
	}
}

func TestCoolifyComposeCreateCreatesGitBackedApp(t *testing.T) {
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
			return jsonHTTP(200, `{"uuid":"a2","name":"web","build_pack":"dockercompose","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","docker_compose_location":"deploy/docker-compose.yaml","git_https_username":"oauth2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","dockerComposeLocation":"deploy/docker-compose.yaml"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (string, bool) { return "gitea-token", true })
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "a2" || got["name"] != "web" {
		t.Fatalf("created compose application wrong: %v", got)
	}
	body := string(createBody)
	if !strings.Contains(body, `"build_pack":"dockercompose"`) {
		t.Fatalf("build pack missing: %s", body)
	}
	if !strings.Contains(body, `"git_repository":"https://git.example.com/ns23-dev/v1-mono.git"`) || !strings.Contains(body, `"git_branch":"main"`) {
		t.Fatalf("repository/branch missing: %s", body)
	}
	if !strings.Contains(body, `"docker_compose_location":"/deploy/docker-compose.yaml"`) {
		t.Fatalf("compose location missing: %s", body)
	}
	if !strings.Contains(body, `"git_https_username":"oauth2"`) || !strings.Contains(body, `"git_https_password":"gitea-token"`) {
		t.Fatalf("credential missing: %s", body)
	}
	if strings.Contains(body, "docker_compose_raw") {
		t.Fatalf("a git-backed create must not send docker_compose_raw: %s", body)
	}
}

func TestCoolifyComposeCreateDifferentProjectIsNotReused(t *testing.T) {
	secret := coolifyStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[{"uuid":"a1","name":"web","project_uuid":"other"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			created = true
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
			return jsonHTTP(200, `{"uuid":"a2","name":"web","build_pack":"dockercompose","git_https_username":"oauth2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (string, bool) { return "gitea-token", true })
	if err != nil || !created {
		t.Fatalf("execute created=%v err=%v", created, err)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["uuid"] != "a2" {
		t.Fatalf("wrong application: %v", got)
	}
}

func TestCoolifyComposeCreateAcceptsSnakeCaseFields(t *testing.T) {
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
			return jsonHTTP(200, `{"uuid":"a2","name":"web","build_pack":"dockercompose","git_https_username":"oauth2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","git_connection_id":"git-1","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","git_branch":"main"}`)}
	if _, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (string, bool) { return "gitea-token", true }); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(createBody), `"git_repository":"https://git.example.com/ns23-dev/v1-mono.git"`) {
		t.Fatalf("the underscored repository must reach Coolify: %s", createBody)
	}
}

// A resolver failure means the connection is missing, out of scope, or does
// not cover the repository host. A later run may succeed, so the step is
// retryable.
func TestCoolifyComposeCreateMissingCredentialIsRetryable(t *testing.T) {
	secret := coolifyStepFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("no provider call is expected when the credential is unavailable: %s", r.URL.Path)
		return nil, nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main"}`)}
	_, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (string, bool) { return "", false })
	var ae *ActionError
	if !errors.As(err, &ae) || !ae.Retryable {
		t.Fatalf("expected a retryable ActionError, got %v", err)
	}
}

// Coolify forces ports_exposes to 80 on a dockercompose create, so the provider
// writes the plan-declared port with a follow-up PATCH.
func TestCoolifyComposeCreateAppliesPortsExposes(t *testing.T) {
	secret := coolifyStepFixture(t)
	var patchedBody []byte
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/a2":
			patchedBody, _ = io.ReadAll(r.Body)
			return jsonHTTP(200, `{}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
			return jsonHTTP(200, `{"uuid":"a2","name":"web","build_pack":"dockercompose","git_https_username":"oauth2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","portsExposes":"3000"}`)}
	if _, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (string, bool) { return "gitea-token", true }); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(patchedBody), `"ports_exposes":"3000"`) {
		t.Fatalf("the ports PATCH was not applied: %s", patchedBody)
	}
}

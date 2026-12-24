package store

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/gitaccess"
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
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/ns23-dev/v1-mono/contents/"):
			return jsonHTTP(200, prefixedComposeJSON), nil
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(connectionID, repoURL string) (GitCredential, bool) {
		if connectionID != "git-1" || repoURL != "https://git.example.com/ns23-dev/v1-mono.git" {
			t.Fatalf("resolver got %q %q", connectionID, repoURL)
		}
		return gitCredForTests(), true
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
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/ns23-dev/v1-mono/contents/"):
			return jsonHTTP(200, prefixedComposeJSON), nil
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker","dockerComposeLocation":"deploy/docker-compose.yaml"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return gitCredForTests(), true })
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
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/ns23-dev/v1-mono/contents/"):
			return jsonHTTP(200, prefixedComposeJSON), nil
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker"}`)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return gitCredForTests(), true })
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
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/ns23-dev/v1-mono/contents/"):
			return jsonHTTP(200, prefixedComposeJSON), nil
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","git_connection_id":"git-1","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","git_branch":"main","service_prefix":"signaltracker"}`)}
	if _, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return gitCredForTests(), true }); err != nil {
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker"}`)}
	_, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return GitCredential{}, false })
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
		case strings.HasPrefix(r.URL.Path, "/api/v1/repos/ns23-dev/v1-mono/contents/"):
			return jsonHTTP(200, prefixedComposeJSON), nil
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
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker","portsExposes":"3000"}`)}
	if _, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return gitCredForTests(), true }); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(patchedBody), `"ports_exposes":"3000"`) {
		t.Fatalf("the ports PATCH was not applied: %s", patchedBody)
	}
}

func gitCredForTests() GitCredential {
	cfg, _, _ := (gitaccess.Config{Provider: "gitea", BaseURL: "https://git.example.com"}).Normalize()
	return GitCredential{Config: cfg, Token: "gitea-token"}
}

func gitStepFixture(t *testing.T) (gitaccess.Config, GitCredential) {
	t.Helper()
	cfg, _, err := (gitaccess.Config{Provider: "gitea", BaseURL: "https://git.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg, GitCredential{Config: cfg, Token: "gitea-token"}
}

func b64(s string) string { return base64.StdEncoding.EncodeToString([]byte(s)) }

var prefixedComposeJSON = `{"content":"` + b64("services:\n  signaltracker-api:\n    image: x\n") + `","encoding":"base64"}`

const composeTargetWithPrefix = `{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"signaltracker","dockerComposeLocation":"docker-compose.yaml","servicePrefix":"signaltracker"}`

func TestComposePrefixProblems(t *testing.T) {
	if got := composePrefixProblems([]string{"signaltracker-api", "signaltracker-worker"}, "signaltracker"); len(got) != 0 {
		t.Fatalf("prefixed services flagged: %v", got)
	}
	got := composePrefixProblems([]string{"api", "signaltracker-worker"}, "signaltracker")
	if len(got) != 1 || got[0] != "api" {
		t.Fatalf("expected only api flagged, got %v", got)
	}
	if got := composePrefixProblems(nil, "signaltracker"); got != nil {
		t.Fatalf("an unreadable document must not flag: %v", got)
	}
	if got := composePrefixProblems([]string{"api"}, ""); got != nil {
		t.Fatalf("an empty prefix must not flag: %v", got)
	}
	if got := composePrefixProblems([]string{"SIGNALTRACKER-API"}, "signaltracker"); len(got) != 0 {
		t.Fatalf("matching must be case-insensitive: %v", got)
	}
	// A name that only shares the prefix text is not a match.
	if got := composePrefixProblems([]string{"signaltrackerx"}, "signaltracker"); len(got) != 1 {
		t.Fatalf("signaltrackerx must not match signaltracker: %v", got)
	}
}

func TestRepoOwnerName(t *testing.T) {
	owner, name, ok := repoOwnerName("https://git.example.com/ns23-dev/v1-mono.git")
	if !ok || owner != "ns23-dev" || name != "v1-mono" {
		t.Fatalf("clone URL split wrong: %q %q %v", owner, name, ok)
	}
	owner, name, ok = repoOwnerName("ns23-dev/v1-mono")
	if !ok || owner != "ns23-dev" || name != "v1-mono" {
		t.Fatalf("owner/name split wrong: %q %q %v", owner, name, ok)
	}
	if _, _, ok := repoOwnerName("https://git.example.com/a/b/c.git"); ok {
		t.Fatal("a nested path was accepted")
	}
}

func TestCoolifyComposeCreateRejectsUnprefixedServices(t *testing.T) {
	secret := coolifyStepFixture(t)
	_, cred := gitStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/ns23-dev/v1-mono/contents/docker-compose.yaml":
			return jsonHTTP(200, `{"content":"`+b64("services:\n  api:\n    image: x\n")+`","encoding":"base64"}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			created = true
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(composeTargetWithPrefix)}
	_, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return cred, true })
	if err == nil || !strings.Contains(err.Error(), "api") || !strings.Contains(err.Error(), "signaltracker") {
		t.Fatalf("expected a prefix refusal naming api and signaltracker, got %v", err)
	}
	if created {
		t.Fatal("the application was created despite an unprefixed compose")
	}
}

func TestCoolifyComposeCreateMissingComposeFile(t *testing.T) {
	secret := coolifyStepFixture(t)
	_, cred := gitStepFixture(t)
	var created bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public" {
			created = true
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(composeTargetWithPrefix)}
	_, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return cred, true })
	if err == nil || !strings.Contains(err.Error(), "was not found") {
		t.Fatalf("expected a missing-file error, got %v", err)
	}
	if created {
		t.Fatal("the application was created despite a missing compose file")
	}
}

func TestCoolifyComposeCreateUnreadableComposeDoesNotFail(t *testing.T) {
	secret := coolifyStepFixture(t)
	_, cred := gitStepFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/ns23-dev/v1-mono/contents/docker-compose.yaml":
			return jsonHTTP(200, `{"content":"`+b64("version: \"3\"\n")+`","encoding":"base64"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
			return jsonHTTP(200, `{"uuid":"a2","build_pack":"dockercompose","git_https_username":"oauth2"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(composeTargetWithPrefix)}
	if _, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return cred, true }); err != nil {
		t.Fatalf("an unreadable compose document must not fail the step: %v", err)
	}
}

func TestCoolifyComposeCreateAddsAdvisoryNamingWarnings(t *testing.T) {
	secret := coolifyStepFixture(t)
	_, cred := gitStepFixture(t)
	createCompose := "services:\n  signaltracker-api:\n    image: x\n"
	liveCompose := `{"uuid":"a2","build_pack":"dockercompose","git_https_username":"oauth2","docker_compose_raw":"services:\n  api:\n    image: x\n","docker_compose_domains":{}}`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/repos/ns23-dev/v1-mono/contents/docker-compose.yaml":
			return jsonHTTP(200, `{"content":"`+b64(createCompose)+`","encoding":"base64"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/public":
			return jsonHTTP(201, `{"uuid":"a2"}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a2":
			return jsonHTTP(200, liveCompose), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(composeTargetWithPrefix)}
	result, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return cred, true })
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	var got struct {
		UUID           string   `json:"uuid"`
		NamingWarnings []string `json:"namingWarnings"`
	}
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got.UUID != "a2" {
		t.Fatalf("application result wrong: %s", result)
	}
	if len(got.NamingWarnings) != 1 || got.NamingWarnings[0] != "api" {
		t.Fatalf("expected one advisory warning for api, got %v", got.NamingWarnings)
	}
}

// A create step without servicePrefix is refused at execute, so a record that
// predates the field cannot skip the naming gate.
func TestCoolifyComposeCreateWithoutPrefixFailsClosed(t *testing.T) {
	secret := coolifyStepFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("no call is expected when servicePrefix is missing: %s", r.URL.Path)
		return nil, nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"web","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main"}`)}
	_, err := (coolifyComposeCreateProvider{}).ExecuteWithGitCredential(context.Background(), client, secret, rec, nil, func(string, string) (GitCredential, bool) { return gitCredForTests(), true })
	var ae *ActionError
	if !errors.As(err, &ae) || ae.Retryable {
		t.Fatalf("expected a non-retryable ActionError, got %v", err)
	}
	if !strings.Contains(err.Error(), "servicePrefix") {
		t.Fatalf("the error must name servicePrefix: %v", err)
	}
}

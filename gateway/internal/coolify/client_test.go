package coolify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := Config{BaseURL: "https://coolify.example.com"}.Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func transport(f func(*http.Request) (*http.Response, error)) *http.Client {
	return &http.Client{Transport: roundTripFunc(f)}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestConfigNormalize(t *testing.T) {
	good := []string{
		"https://coolify.example.com",
		"https://coolify.example.com/",
		"https://coolify.example.com/api",
		"https://coolify.example.com/api/v1",
		"https://coolify.example.com:8443",
	}
	for _, raw := range good {
		cfg, err := Config{BaseURL: raw}.Normalize()
		if err != nil {
			t.Fatalf("%s: %v", raw, err)
		}
		if cfg.Endpoint() != "https://coolify.example.com:8443/api/v1" && cfg.Endpoint() != "https://coolify.example.com/api/v1" {
			t.Fatalf("%s: unexpected endpoint %q", raw, cfg.Endpoint())
		}
		if cfg.AllowedHost() == "" {
			t.Fatalf("%s: no allowed host", raw)
		}
	}
	bad := []string{
		"",
		"http://coolify.example.com",
		"https://user:pass@coolify.example.com",
		"https://coolify.example.com?x=1",
		"https://coolify.example.com#frag",
		"https://coolify.example.com/webhooks",
		"https://*.example.com",
		"coolify.example.com",
	}
	for _, raw := range bad {
		if _, err := (Config{BaseURL: raw}).Normalize(); err == nil {
			t.Fatalf("%s: expected an error", raw)
		}
	}
}

func TestHintsAreValidated(t *testing.T) {
	if _, err := (Config{BaseURL: "https://coolify.example.com", Hints: map[string]string{"root": "allowed"}}).Normalize(); err == nil {
		t.Fatal("unknown hint accepted")
	}
	cfg, err := (Config{BaseURL: "https://coolify.example.com", Hints: map[string]string{"read": "allowed"}}).Normalize()
	if err != nil || cfg.Hints["read"] != "allowed" {
		t.Fatal("known hint rejected")
	}
}

func TestListApplicationsWhitelistsFields(t *testing.T) {
	var sawAuth string
	client := transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/applications" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		sawAuth = r.Header.Get("Authorization")
		return jsonResponse(200, `[{"uuid":"app-1","name":"web","status":"running:healthy","fqdn":"https://web.example.com","git_repository":"https://git.example.com/org/web.git","git_branch":"main","git_commit_sha":"abc123","build_pack":"nixpacks","updated_at":"2026-11-27T00:00:00Z","config_hash":"cfg1","environment_variables":[{"key":"SECRET","value":"hunter2"}]}]`), nil
	})
	apps, err := ListApplications(context.Background(), client, testConfig(t), "tok")
	if err != nil {
		t.Fatal(err)
	}
	if sawAuth != "Bearer tok" {
		t.Fatalf("token not sent as a bearer header: %q", sawAuth)
	}
	if len(apps) != 1 {
		t.Fatalf("unexpected applications: %+v", apps)
	}
	a := apps[0]
	if a.UUID != "app-1" || a.GitCommitSHA != "abc123" || a.Revision == "" {
		t.Fatalf("unexpected application: %+v", a)
	}
	if strings.Contains(strings.ToLower(a.Name+a.FQDN+a.GitRepository), "hunter2") {
		t.Fatal("environment value leaked into the whitelisted view")
	}
}

func TestListServersReadsPublicIPsFromSettings(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(200, `[{"uuid":"s1","name":"main","ip":"10.0.0.1","settings":{"public_ipv4":"203.0.113.9","public_ipv6":"2001:db8::1","wildcard_domain":"https://*.example.com","is_cloudflare_tunnel":true}}]`), nil
	})
	servers, err := ListServers(context.Background(), client, testConfig(t), "tok")
	if err != nil || len(servers) != 1 {
		t.Fatalf("servers=%+v err=%v", servers, err)
	}
	s := servers[0]
	if s.PublicIPv4 != "203.0.113.9" || s.PublicIPv6 != "2001:db8::1" || s.IP != "10.0.0.1" {
		t.Fatalf("addresses wrong: %+v", s)
	}
	if !s.IsCloudflareTunnel || s.WildcardDomain != "https://*.example.com" {
		t.Fatalf("settings wrong: %+v", s)
	}
}

// The history endpoint answers {count, deployments}, not a bare array.
func TestApplicationDeploymentsDecodesTheEnvelope(t *testing.T) {
	var path, query string
	client := transport(func(r *http.Request) (*http.Response, error) {
		path, query = r.URL.Path, r.URL.RawQuery
		return jsonResponse(200, `{"count":1,"deployments":[{"deployment_uuid":"dep-1","status":"finished","commit":"abc123","application_id":"app-1"}]}`), nil
	})
	deps, err := ApplicationDeployments(context.Background(), client, testConfig(t), "tok", "app-1", 0, 5)
	if err != nil || len(deps) != 1 || deps[0].DeploymentUUID != "dep-1" || deps[0].Commit != "abc123" {
		t.Fatalf("deps=%+v err=%v", deps, err)
	}
	if path != "/api/v1/deployments/applications/app-1" || !strings.Contains(query, "take=5") {
		t.Fatalf("path=%q query=%q", path, query)
	}
}

func TestRevisionChangesWithTheDeployedCommit(t *testing.T) {
	base := Application{UUID: "app-1", GitRepository: "r", GitBranch: "main", GitCommitSHA: "abc", BuildPack: "nixpacks", FQDN: "https://web.example.com"}
	if Revision(base, "cfg") != Revision(base, "cfg") {
		t.Fatal("revision is not stable")
	}
	moved := base
	moved.GitCommitSHA = "def"
	if Revision(base, "cfg") == Revision(moved, "cfg") {
		t.Fatal("revision ignored a commit change")
	}
	if Revision(base, "cfg") == Revision(base, "cfg2") {
		t.Fatal("revision ignored a configuration change")
	}
}

func TestRedirectsAreNotFollowed(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://evil.example.com/collect"}}, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	if _, err := ListApplications(context.Background(), client, testConfig(t), "tok"); err == nil {
		t.Fatal("redirect was followed")
	}
}

func TestUpstreamMessageIncludesValidationDetail(t *testing.T) {
	raw := []byte(`{"message":"Validation failed.","errors":{"docker_compose_raw":["The docker_compose_raw field must be a string."],"name":"Invalid name."}}`)
	got := upstreamMessage(raw)
	for _, want := range []string{"Validation failed.", "docker_compose_raw: The docker_compose_raw field must be a string.", "name: Invalid name."} {
		if !strings.Contains(got, want) {
			t.Fatalf("message missing %q: %s", want, got)
		}
	}
	if got := upstreamMessage([]byte(`{"message":"Not found."}`)); got != "Not found." {
		t.Fatalf("plain message = %q", got)
	}
	if got := upstreamMessage([]byte(`<html>oops</html>`)); got != "request was rejected" {
		t.Fatalf("non-json = %q", got)
	}
}

func TestErrorsDoNotLeakTokenOrBody(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(401, `{"message":"Unauthenticated","token":"tok-secret-value"}`), nil
	})
	_, err := ListApplications(context.Background(), client, testConfig(t), "tok-secret-value")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "tok-secret-value") {
		t.Fatalf("error leaked the token: %v", err)
	}
	if !strings.Contains(err.Error(), "Unauthenticated") {
		t.Fatalf("error dropped the upstream message: %v", err)
	}
}

func TestDeployRefusesAStaleRevision(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			t.Fatal("deploy was called despite a stale revision")
		}
		return jsonResponse(200, `{"uuid":"app-1","name":"web","git_commit_sha":"new","config_hash":"c"}`), nil
	})
	_, err := Deploy(context.Background(), client, testConfig(t), "tok", "app-1", "stale-revision", false)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("expected a revision conflict, got %v", err)
	}
}

func TestDeployRequiresABaseRevision(t *testing.T) {
	if _, err := Deploy(context.Background(), nil, testConfig(t), "tok", "app-1", "", false); err == nil {
		t.Fatal("deploy without a base revision was accepted")
	}
}

func TestDeployReturnsAHandle(t *testing.T) {
	live := `{"uuid":"app-1","name":"web","git_commit_sha":"abc","config_hash":"c"}`
	apps, err := ListApplications(context.Background(), transport(func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, "["+live+"]"), nil
	}), testConfig(t), "tok")
	if err != nil {
		t.Fatal(err)
	}
	client := transport(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			if r.URL.Path != "/api/v1/deploy" || r.URL.Query().Get("uuid") != "app-1" {
				t.Fatalf("unexpected deploy request %s?%s", r.URL.Path, r.URL.RawQuery)
			}
			return jsonResponse(200, `{"deployments":[{"message":"queued","resource_uuid":"app-1","deployment_uuid":"dep-1"}]}`), nil
		}
		return jsonResponse(200, live), nil
	})
	handle, err := Deploy(context.Background(), client, testConfig(t), "tok", "app-1", apps[0].Revision, false)
	if err != nil {
		t.Fatal(err)
	}
	if handle.DeploymentUUID != "dep-1" || handle.ResourceUUID != "app-1" {
		t.Fatalf("unexpected handle: %+v", handle)
	}
}

func TestApplicationLogsAreBoundedAndRedacted(t *testing.T) {
	var sawLines string
	client := transport(func(r *http.Request) (*http.Response, error) {
		sawLines = r.URL.Query().Get("lines")
		return jsonResponse(200, `{"logs":"Authorization: Bearer abc123\npassword=hunter2\nGET / 200"}`), nil
	})
	logs, err := ApplicationLogs(context.Background(), client, testConfig(t), "tok", "app-1", 5000)
	if err != nil {
		t.Fatal(err)
	}
	if sawLines != "1000" {
		t.Fatalf("line count not clamped: %q", sawLines)
	}
	if strings.Contains(logs.Logs, "abc123") || strings.Contains(logs.Logs, "hunter2") {
		t.Fatalf("logs were not redacted: %q", logs.Logs)
	}
	if !logs.Redacted {
		t.Fatal("redaction was not reported")
	}
	if !strings.Contains(logs.Logs, "GET / 200") {
		t.Fatal("redaction removed ordinary log text")
	}
	if logs.Lines != 3 {
		t.Fatalf("line count = %d, want the 3 lines actually returned", logs.Lines)
	}
}

func TestSafeSegmentRejectsTraversal(t *testing.T) {
	for _, bad := range []string{"", ".", "..", "a/b", "a?b", "a#b", "a%2f", "a..b"} {
		if _, err := safeSegment(bad); err == nil {
			t.Fatalf("%q accepted", bad)
		}
	}
	if seg, err := safeSegment(" app-1 "); err != nil || seg != "app-1" {
		t.Fatalf("valid uuid rejected: %q %v", seg, err)
	}
}

// A per-key PATCH is update-only and 404s on a new key, so the write must use
// the bulk upsert endpoint with a data array.
func TestSetEnvsUpsertsThroughTheBulkEndpoint(t *testing.T) {
	var method, path string
	var body []byte
	client := transport(func(r *http.Request) (*http.Response, error) {
		method, path = r.Method, r.URL.Path
		body, _ = io.ReadAll(r.Body)
		return jsonResponse(201, `[]`), nil
	})
	vars := []EnvVar{{Key: "DATABASE_URL", Value: "postgres://db/app"}, {Key: "REF", Value: "x"}}
	if err := SetEnvs(context.Background(), client, testConfig(t), "tok", "app-1", vars, false); err != nil {
		t.Fatal(err)
	}
	if method != http.MethodPatch || path != "/api/v1/applications/app-1/envs/bulk" {
		t.Fatalf("unexpected request %s %s", method, path)
	}
	var payload struct {
		Data []map[string]any `json:"data"`
	}
	if err := json.Unmarshal(body, &payload); err != nil {
		t.Fatalf("invalid body: %v (%s)", err, body)
	}
	if len(payload.Data) != 2 || payload.Data[0]["key"] != "DATABASE_URL" || payload.Data[1]["value"] != "x" {
		t.Fatalf("unexpected bulk payload: %s", body)
	}
}

func TestSetEnvUsesTheBulkUpsert(t *testing.T) {
	var path string
	client := transport(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return jsonResponse(201, `[]`), nil
	})
	if err := SetEnv(context.Background(), client, testConfig(t), "tok", "app-1", "K", "v", true); err != nil {
		t.Fatal(err)
	}
	if path != "/api/v1/applications/app-1/envs/bulk" {
		t.Fatalf("unexpected path %s", path)
	}
}

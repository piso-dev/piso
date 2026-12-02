package coolify

import (
	"context"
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

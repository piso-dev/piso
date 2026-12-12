package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/gitaccess"
)

func ciResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestGitWaitCIGate(t *testing.T) {
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &cfg, Value: "tok"}
	rec := ExternalActionRec{
		Provider: ProviderGit, Action: ActionWaitCI,
		Target: json.RawMessage(`{"repository":"org/app","commit":"abc","workflow":"release.yml"}`),
	}
	p := gitWaitCIProvider{}
	if !p.Gate() {
		t.Fatal("the CI gate must mark itself a gate")
	}
	if err := p.Validate(rec.Target); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	conclusion := ""
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/actions/runs"):
			if conclusion == "" {
				return ciResponse(200, `{"total_count":0,"workflow_runs":[]}`), nil
			}
			return ciResponse(200, `{"total_count":1,"workflow_runs":[{"id":7,"path":".gitea/workflows/release.yml","status":"completed","conclusion":"`+conclusion+`","head_sha":"abc"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			return ciResponse(200, `{"total_count":1,"jobs":[{"id":3,"name":"build","status":"completed","conclusion":"failure"}]}`), nil
		case strings.HasSuffix(r.URL.Path, "/logs"):
			return ciResponse(200, `"step failed: cannot pull image"`), nil
		}
		return ciResponse(404, ""), nil
	})}
	ctx := context.Background()
	handle, err := p.Submit(ctx, client, secret, rec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	state, err := p.Poll(ctx, client, secret, rec, handle)
	if err != nil || !state.Running {
		t.Fatalf("no run yet must keep waiting: %+v err=%v", state, err)
	}
	conclusion = "success"
	state, err = p.Poll(ctx, client, secret, rec, handle)
	if err != nil || state.Running || state.Failed {
		t.Fatalf("a green run must succeed: %+v err=%v", state, err)
	}
	var result map[string]any
	if err := json.Unmarshal(state.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result["conclusion"] != "success" || result["commit"] != "abc" {
		t.Fatalf("result wrong: %v", result)
	}
	conclusion = "failure"
	state, err = p.Poll(ctx, client, secret, rec, handle)
	if err != nil || !state.Failed {
		t.Fatalf("a failed run must fail the gate: %+v err=%v", state, err)
	}
	if !strings.Contains(state.Detail, "cannot pull image") {
		t.Fatalf("the failure detail must carry the log tail: %q", state.Detail)
	}
}

func TestGitWaitCIGateFailsAtDeadline(t *testing.T) {
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &cfg, Value: "tok"}
	rec := ExternalActionRec{Provider: ProviderGit, Action: ActionWaitCI}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return ciResponse(200, `{"total_count":0,"workflow_runs":[]}`), nil
	})}
	past, _ := json.Marshal(gitWaitCIHandle{
		Repository: "org/app", Commit: "abc", Event: "push",
		Deadline: time.Now().Add(-time.Minute),
	})
	state, err := (gitWaitCIProvider{}).Poll(context.Background(), client, secret, rec, past)
	if err != nil || state.Running || !state.Failed {
		t.Fatalf("a past deadline must fail the gate: %+v err=%v", state, err)
	}
}

func TestGitActionsVariablesProvider(t *testing.T) {
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &cfg, Value: "tok"}
	p := gitActionsVariablesProvider{}
	target := json.RawMessage(`{"repository":"org/app","variables":[{"name":"IMAGE_REPO","value":"git.test/org/app"}]}`)
	if err := p.Validate(target); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	if err := p.Validate(json.RawMessage(`{"repository":"org/app","variables":[]}`)); err == nil {
		t.Fatal("an empty variable list was accepted")
	}
	if err := p.Revalidate(secret, ExternalActionRec{}, true); err == nil {
		t.Fatal("the connection grant was not required")
	}
	cfg.AllowActionsVariables = true
	secret.Git = &cfg
	if err := p.Revalidate(secret, ExternalActionRec{}, true); err != nil {
		t.Fatalf("a granted connection was refused: %v", err)
	}
	if err := p.Revalidate(secret, ExternalActionRec{}, false); err == nil {
		t.Fatal("an unapproved write was allowed")
	}
	created := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return ciResponse(200, `[]`), nil
		}
		created = true
		return ciResponse(201, `{}`), nil
	})}
	result, err := p.Execute(context.Background(), client, secret, ExternalActionRec{Target: target}, nil)
	if err != nil || !created {
		t.Fatalf("execute created=%v err=%v", created, err)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["repository"] != "org/app" {
		t.Fatalf("result wrong: %v", got)
	}
}

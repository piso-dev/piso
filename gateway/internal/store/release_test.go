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

func imageGateFixture(t *testing.T) (gitWaitImageProvider, SecretRec, ExternalActionRec) {
	t.Helper()
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &cfg, Value: "tok"}
	rec := ExternalActionRec{
		Provider: ProviderGit,
		Action:   ActionWaitImage,
		Target:   json.RawMessage(`{"owner":"acme","package":"web","version":"sha1"}`),
	}
	return gitWaitImageProvider{}, secret, rec
}

func TestGitWaitImageGatePollsUntilPublished(t *testing.T) {
	p, secret, rec := imageGateFixture(t)
	if !p.Gate() {
		t.Fatal("the image gate must mark itself a gate")
	}
	if err := p.Validate(rec.Target); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	published := false
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if published {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"web"}`)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	ctx := context.Background()
	handle, err := p.Submit(ctx, client, secret, rec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	state, err := p.Poll(ctx, client, secret, rec, handle)
	if err != nil || !state.Running {
		t.Fatalf("unpublished image must keep waiting: %+v err=%v", state, err)
	}
	published = true
	state, err = p.Poll(ctx, client, secret, rec, handle)
	if err != nil || state.Running || state.Failed {
		t.Fatalf("published image must succeed: %+v err=%v", state, err)
	}
	var result map[string]any
	if err := json.Unmarshal(state.Result, &result); err != nil {
		t.Fatal(err)
	}
	if result["version"] != "sha1" || result["published"] != true {
		t.Fatalf("result missing the published version: %v", result)
	}
}

func TestGitWaitImageGateFailsAtDeadline(t *testing.T) {
	p, secret, rec := imageGateFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	past, _ := json.Marshal(gitWaitImageHandle{
		Owner: "acme", Package: "web", Version: "sha1", Type: "container",
		Deadline: time.Now().Add(-time.Minute),
	})
	state, err := p.Poll(context.Background(), client, secret, rec, past)
	if err != nil || state.Running || !state.Failed {
		t.Fatalf("a past deadline must fail the gate: %+v err=%v", state, err)
	}
}

func TestCoolifyAppReadReturnsRevision(t *testing.T) {
	secret := coolifyStepFixture(t)
	var path string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return jsonHTTP(200, `{"uuid":"app1","name":"web","fqdn":"https://web.example.com","status":"running","git_commit_sha":"abc","config_hash":"h1"}`), nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"applicationUuid":"app1"}`)}
	result, err := coolifyAppReadProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if path != "/api/v1/applications/app1" {
		t.Fatalf("path=%q", path)
	}
	var got map[string]any
	if err := json.Unmarshal(result, &got); err != nil {
		t.Fatal(err)
	}
	if got["commit"] != "abc" || got["fqdn"] != "https://web.example.com" {
		t.Fatalf("read result wrong: %v", got)
	}
	if rev, _ := got["revision"].(string); rev == "" {
		t.Fatalf("read result must carry a revision: %v", got)
	}
}

// The merge acts as standing approval for a release deploy: a plan-approved
// step is marked Approved, and the deploy provider accepts it without a second
// human gate. An unapproved deploy is still refused.
func TestCoolifyDeployStandingApproval(t *testing.T) {
	secret := coolifyStepFixture(t)
	approved := ExternalActionRec{Approved: true}
	if err := (coolifyDeployProvider{}).Revalidate(secret, approved, false); err != nil {
		t.Fatalf("an approved release deploy was refused: %v", err)
	}
	if err := (coolifyDeployProvider{}).Revalidate(secret, ExternalActionRec{}, false); err == nil {
		t.Fatal("an unapproved deploy was allowed")
	}
}

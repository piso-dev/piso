package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A redeploy applies the approved environment and commit, reads the
// application back, and deploys the revision it just read. This is the
// one-step form of set_env + read_app + deploy.
func TestCoolifyRedeployAppliesEnvCommitAndDeploys(t *testing.T) {
	secret := coolifyStepFixture(t)
	var envBody, commitBody []byte
	var deployed bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/a1/envs/bulk":
			envBody, _ = io.ReadAll(r.Body)
			return jsonHTTP(200, `{}`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/a1":
			commitBody, _ = io.ReadAll(r.Body)
			return jsonHTTP(200, `{}`), nil
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/a1":
			return jsonHTTP(200, `{"uuid":"a1","git_repository":"https://git.example.com/ns23-dev/v1-mono.git","git_branch":"main","git_commit_sha":"b44a859","build_pack":"dockercompose"}`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/deploy":
			deployed = true
			return jsonHTTP(200, `{"deployments":[{"deployment_uuid":"d1","resource_uuid":"a1","message":"queued"}]}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	target := json.RawMessage(`{"applicationUuid":"a1","envs":[{"key":"APP_TAG","value":"b44a859"}],"commit":"b44a859"}`)
	handle, err := coolifyRedeployProvider{}.Submit(context.Background(), client, secret, ExternalActionRec{Target: target})
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	if !deployed {
		t.Fatal("the redeploy did not start a deployment")
	}
	if !strings.Contains(string(envBody), `"key":"APP_TAG"`) || !strings.Contains(string(envBody), `"value":"b44a859"`) {
		t.Fatalf("the environment was not set before the deploy: %s", envBody)
	}
	if !strings.Contains(string(commitBody), `"git_commit_sha":"b44a859"`) {
		t.Fatalf("the commit was not set before the deploy: %s", commitBody)
	}
	var got map[string]any
	if err := json.Unmarshal(handle, &got); err != nil {
		t.Fatal(err)
	}
	if got["deploymentUuid"] != "d1" {
		t.Fatalf("wrong deployment handle: %s", handle)
	}
}

// The combined action must be reachable as a plan step; an unregistered
// provider would make deployment_plan_step_add silently accept then fail.
func TestCoolifyRedeployIsRegistered(t *testing.T) {
	if _, ok := lookupActionProvider(ProviderCoolify, ActionRedeploy); !ok {
		t.Fatal("coolify/redeploy is not registered")
	}
}

func TestCoolifyRedeployValidate(t *testing.T) {
	p := coolifyRedeployProvider{}
	if err := p.Validate(json.RawMessage(`{"applicationUuid":""}`)); err == nil {
		t.Fatal("an empty applicationUuid must be refused")
	}
	if err := p.Validate(json.RawMessage(`{"applicationUuid":"a1","envs":[{"key":"A"},{"key":"A"}]}`)); err == nil {
		t.Fatal("a duplicate environment key must be refused")
	}
	if err := p.Validate(json.RawMessage(`{"applicationUuid":"a1","envs":[{"key":"A","value":"x"}],"commit":"c","healthUrl":"ftp://x"}`)); err == nil {
		t.Fatal("a non-http healthUrl must be refused")
	}
	if err := p.Validate(json.RawMessage(`{"applicationUuid":"a1","envs":[{"key":"A","value":"x"}],"commit":"c","tag":"t","stabilitySeconds":10}`)); err != nil {
		t.Fatalf("a valid target was refused: %v", err)
	}
}

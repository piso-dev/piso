package store

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/coolify"
)

func deployHealthFixture(t *testing.T, target string) (SecretRec, ExternalActionRec, json.RawMessage) {
	t.Helper()
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	secret := SecretRec{Kind: coolify.Kind, Coolify: &cfg, Value: "tok"}
	rec := ExternalActionRec{Target: json.RawMessage(target)}
	handle, _ := json.Marshal(coolify.DeploymentHandle{DeploymentUUID: "dep-1", ResourceUUID: "app-1"})
	return secret, rec, handle
}

func finishedDeployment(updated string) string {
	return `{"deployment_uuid":"dep-1","status":"finished","updated_at":"` + updated + `"}`
}

func TestCoolifyDeployHealthGatePasses(t *testing.T) {
	secret, rec, handle := deployHealthFixture(t, `{"applicationUuid":"app-1","commit":"abc","revision":"r","healthPath":"/health","tag":"abc","stabilitySeconds":10}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/v1/deployments/dep-1":
			return jsonHTTP(200, finishedDeployment(time.Now().UTC().Format(time.RFC3339))), nil
		case r.URL.Path == "/api/v1/applications/app-1":
			return jsonHTTP(200, `{"uuid":"app-1","fqdn":"https://app.example.com"}`), nil
		case r.URL.Host == "app.example.com":
			return jsonHTTP(200, `{"tag":"abc","startedAt":"2026-01-01T00:00:00Z","uptimeSeconds":30}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	state, err := (coolifyDeployProvider{}).Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatal(err)
	}
	if state.Running || state.Failed {
		t.Fatalf("state = %+v", state)
	}
	if !json.Valid(state.Result) || !strings.Contains(string(state.Result), `"healthProbed":true`) {
		t.Fatalf("result = %s", state.Result)
	}
}

func TestCoolifyDeployHealthGateTagMismatchFails(t *testing.T) {
	secret, rec, handle := deployHealthFixture(t, `{"applicationUuid":"app-1","commit":"abc","revision":"r","healthUrl":"https://app.example.com/health","tag":"abc"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/v1/deployments/dep-1":
			return jsonHTTP(200, finishedDeployment(time.Now().UTC().Format(time.RFC3339))), nil
		case r.URL.Host == "app.example.com":
			return jsonHTTP(200, `{"tag":"old","uptimeSeconds":300}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	state, err := (coolifyDeployProvider{}).Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Failed || !strings.Contains(state.Detail, "does not match") {
		t.Fatalf("state = %+v", state)
	}
}

func TestCoolifyDeployHealthGateSkipsWithoutURL(t *testing.T) {
	// No healthPath and no healthUrl: Coolify's deployment status is the gate.
	secret, rec, handle := deployHealthFixture(t, `{"applicationUuid":"app-1","commit":"abc","revision":"r"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/v1/deployments/dep-1" {
			return jsonHTTP(200, finishedDeployment(time.Now().UTC().Format(time.RFC3339))), nil
		}
		t.Fatalf("unexpected call %s", r.URL.Path)
		return nil, nil
	})}
	state, err := (coolifyDeployProvider{}).Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatal(err)
	}
	if state.Running || state.Failed {
		t.Fatalf("state = %+v", state)
	}
	if !strings.Contains(string(state.Result), `"healthProbed":false`) || !strings.Contains(string(state.Result), "no healthPath") {
		t.Fatalf("result = %s", state.Result)
	}
	if !strings.Contains(string(state.Result), `"applicationUuid":"app-1"`) {
		t.Fatalf("the deploy result must carry the application identity: %s", state.Result)
	}
}

func TestCoolifyDeployHealthGateSkipsWhenComposeAppHasNoFQDN(t *testing.T) {
	secret, rec, handle := deployHealthFixture(t, `{"applicationUuid":"app-1","commit":"abc","revision":"r","healthPath":"/health","tag":"abc"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/v1/deployments/dep-1":
			return jsonHTTP(200, finishedDeployment(time.Now().UTC().Format(time.RFC3339))), nil
		case r.URL.Path == "/api/v1/applications/app-1":
			return jsonHTTP(200, `{"uuid":"app-1"}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	state, err := (coolifyDeployProvider{}).Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatal(err)
	}
	if state.Running || state.Failed {
		t.Fatalf("state = %+v", state)
	}
	if !strings.Contains(string(state.Result), "no routed FQDN") {
		t.Fatalf("result = %s", state.Result)
	}
}

func TestCoolifyDeployHealthGateTimesOutUnhealthy(t *testing.T) {
	// The deployment finished two hours ago, so the default 120s health window
	// has already passed and an unhealthy probe must fail rather than run on.
	secret, rec, handle := deployHealthFixture(t, `{"applicationUuid":"app-1","commit":"abc","revision":"r","healthUrl":"https://app.example.com/health","tag":"abc"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.URL.Path == "/api/v1/deployments/dep-1":
			return jsonHTTP(200, finishedDeployment(time.Now().Add(-2*time.Hour).UTC().Format(time.RFC3339))), nil
		case r.URL.Host == "app.example.com":
			return jsonHTTP(503, `{}`), nil
		}
		return jsonHTTP(404, `{}`), nil
	})}
	state, err := (coolifyDeployProvider{}).Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatal(err)
	}
	if !state.Failed || !strings.Contains(state.Detail, "did not pass") {
		t.Fatalf("state = %+v", state)
	}
}

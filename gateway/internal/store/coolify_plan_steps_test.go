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
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/dockercompose":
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
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications":
			return jsonHTTP(200, `[{"uuid":"a1","name":"web","project_uuid":"other"}]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/applications/dockercompose":
			created = true
			return jsonHTTP(201, `{"uuid":"a2","name":"web"}`), nil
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
	if got["uuid"] != "a2" {
		t.Fatalf("created compose application wrong: %v", got)
	}
}

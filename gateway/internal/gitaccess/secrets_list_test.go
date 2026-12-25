package gitaccess

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestListRepositoryActionsSecretsNamesOnly(t *testing.T) {
	var seen string
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		seen = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("token missing")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"secrets":[{"name":"NPM_TOKEN"},{"name":"DEPLOY_KEY"}]}`)), Header: http.Header{}}, nil
	})}
	names, err := ListRepositoryActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "org/app")
	if err != nil || len(names) != 2 || names[0] != "NPM_TOKEN" || names[1] != "DEPLOY_KEY" {
		t.Fatalf("names=%v err=%v", names, err)
	}
	if seen != "/api/v1/repos/org/app/actions/secrets" {
		t.Fatalf("path=%q", seen)
	}
}

func TestListOrgActionsSecretsDenied(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("secret rejected")), Header: http.Header{}}, nil
	})}
	_, err := ListOrgActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "acme")
	if err == nil || strings.Contains(err.Error(), "secret rejected") {
		t.Fatalf("error=%v", err)
	}
}

// Gitea answers with a bare array, not GitHub's envelope. The listing must
// accept both, or a working token looks like a malformed response.
func TestListRepositoryActionsSecretsAcceptsGiteaBareArray(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[{"name":"NEXT_PUBLIC_SENTRY_DSN"},{"name":"NEXT_PUBLIC_UMAMI_WEBSITE_ID"}]`)), Header: http.Header{}}, nil
	})}
	names, err := ListRepositoryActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "ns23-dev/v1-mono")
	if err != nil || len(names) != 2 || names[0] != "NEXT_PUBLIC_SENTRY_DSN" || names[1] != "NEXT_PUBLIC_UMAMI_WEBSITE_ID" {
		t.Fatalf("names=%v err=%v", names, err)
	}
}

func TestListOrgActionsSecretsRejectsBadOrg(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatal("no request should be made for an invalid organization")
		return nil, nil
	})}
	if _, err := ListOrgActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "s", "bad org"); err == nil {
		t.Fatal("an invalid organization was accepted")
	}
}

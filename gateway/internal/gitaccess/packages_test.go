package gitaccess

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestPackageVersionExists(t *testing.T) {
	var path string
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("token missing")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"web"}`)), Header: http.Header{}}, nil
	})}
	exists, err := PackageVersionExists(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "acme", "container", "web", "sha1")
	if err != nil || !exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
	if path != "/api/v1/packages/acme/container/web/sha1" {
		t.Fatalf("path=%q", path)
	}
}

func TestPackageVersionMissingIsNotAnError(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	exists, err := PackageVersionExists(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "acme", "container", "web", "sha1")
	if err != nil || exists {
		t.Fatalf("exists=%v err=%v", exists, err)
	}
}

func TestPackageVersionDeniedNamesScope(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("rejected")), Header: http.Header{}}, nil
	})}
	_, err := PackageVersionExists(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "acme", "container", "web", "sha1")
	if err == nil || !strings.Contains(err.Error(), "package read") {
		t.Fatalf("err=%v", err)
	}
}

func TestPackageVersionRejectsBadRefs(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatal("no request should be made for an invalid reference")
		return nil, nil
	})}
	if _, err := PackageVersionExists(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "s", "acme", "container", "web", "bad/version"); err == nil {
		t.Fatal("a version with a slash was accepted")
	}
	if _, err := PackageVersionExists(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "s", "acme", "container", "", "sha1"); err == nil {
		t.Fatal("an empty package name was accepted")
	}
}

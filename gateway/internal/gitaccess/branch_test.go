package gitaccess

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestGetBranchReadsCommit(t *testing.T) {
	var path string
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("token missing")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"name":"main","commit":{"id":"abc123"}}`)), Header: http.Header{}}, nil
	})}
	sha, err := GetBranch(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "org/app", "main")
	if err != nil || sha != "abc123" {
		t.Fatalf("sha=%q err=%v", sha, err)
	}
	if path != "/api/v1/repos/org/app/branches/main" {
		t.Fatalf("path=%q", path)
	}
}

func TestGetBranchGitHubReadsSha(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"commit":{"sha":"deadbeef"}}`)), Header: http.Header{}}, nil
	})}
	sha, err := GetBranch(context.Background(), client, Config{Provider: "github"}, "secret", "org/app", "main")
	if err != nil || sha != "deadbeef" {
		t.Fatalf("sha=%q err=%v", sha, err)
	}
}

func TestGetBranchMissingIsSentinel(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	_, err := GetBranch(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "org/app", "main")
	if !errors.Is(err, ErrBranchNotFound) {
		t.Fatalf("err=%v", err)
	}
}

func TestGetBranchRejectsBadRefs(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatal("no request should be made for an invalid reference")
		return nil, nil
	})}
	if _, err := GetBranch(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "s", "not-a-repo", "main"); err == nil {
		t.Fatal("a bare repository name was accepted")
	}
	if _, err := GetBranch(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "s", "org/app", "bad branch"); err == nil {
		t.Fatal("a branch with a space was accepted")
	}
}

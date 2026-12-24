package gitaccess

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

type readTransport func(*http.Request) (*http.Response, error)

func (f readTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func readJSON(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{"Content-Type": []string{"application/json"}}}
}

func TestReadFileDecodesBase64(t *testing.T) {
	cfg, _, err := (Config{Provider: "gitea", BaseURL: "https://git.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	content := "services:\n  api:\n    image: x\n"
	client := &http.Client{Transport: readTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/repos/ns23-dev/v1-mono/contents/docker-compose.yaml" || r.URL.Query().Get("ref") != "main" {
			t.Fatalf("unexpected request %s", r.URL.String())
		}
		return readJSON(200, `{"content":"`+base64.StdEncoding.EncodeToString([]byte(content))+`","encoding":"base64"}`), nil
	})}
	got, err := ReadFile(context.Background(), client, cfg, "tok", "ns23-dev/v1-mono", "main", "docker-compose.yaml")
	if err != nil || string(got) != content {
		t.Fatalf("got %q err %v", got, err)
	}
}

func TestReadFileNotFound(t *testing.T) {
	cfg, _, _ := (Config{Provider: "gitea", BaseURL: "https://git.example.com"}).Normalize()
	client := &http.Client{Transport: readTransport(func(r *http.Request) (*http.Response, error) {
		return readJSON(404, `{}`), nil
	})}
	if _, err := ReadFile(context.Background(), client, cfg, "tok", "ns23-dev/v1-mono", "main", "missing.yaml"); !errors.Is(err, ErrFileNotFound) {
		t.Fatalf("expected ErrFileNotFound, got %v", err)
	}
}

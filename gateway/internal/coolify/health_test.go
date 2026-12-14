package coolify

import (
	"context"
	"net/http"
	"testing"
)

func TestProbeApplicationHealthDecodesContract(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != "https://app.example.com/health/" {
			t.Fatalf("unexpected url %s", r.URL)
		}
		return jsonResponse(200, `{"tag":"abc","startedAt":"2026-01-01T00:00:00Z","uptimeSeconds":12}`), nil
	})
	got, err := ProbeApplicationHealth(context.Background(), client, "https://app.example.com/health/")
	if err != nil || got.Tag != "abc" || got.UptimeSeconds != 12 {
		t.Fatalf("got %+v err %v", got, err)
	}
}

func TestProbeApplicationHealthRejectsBadReplies(t *testing.T) {
	down := transport(func(*http.Request) (*http.Response, error) { return jsonResponse(503, `{}`), nil })
	if _, err := ProbeApplicationHealth(context.Background(), down, "https://app.example.com/health"); err == nil {
		t.Fatal("a 503 was accepted")
	}
	redirect := transport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 302, Header: http.Header{"Location": []string{"https://evil.example.com"}}, Body: http.NoBody}, nil
	})
	if _, err := ProbeApplicationHealth(context.Background(), redirect, "https://app.example.com/health"); err == nil {
		t.Fatal("a redirect was followed")
	}
	if _, err := ProbeApplicationHealth(context.Background(), down, "ftp://app.example.com/health"); err == nil {
		t.Fatal("a non-http scheme was accepted")
	}
}

func TestApplicationHealthURL(t *testing.T) {
	client := transport(func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"uuid":"app-1","fqdn":"https://app.example.com, https://app2.example.com"}`), nil
	})
	u, skip := ApplicationHealthURL(context.Background(), client, testConfig(t), "tok", "app-1", "", "/health")
	if u != "https://app.example.com/health" || skip != "" {
		t.Fatalf("u=%q skip=%q", u, skip)
	}
	// An explicit override wins without reading the application.
	u, skip = ApplicationHealthURL(context.Background(), client, testConfig(t), "tok", "app-1", "https://override.example.com/h", "/health")
	if u != "https://override.example.com/h" || skip != "" {
		t.Fatalf("override u=%q skip=%q", u, skip)
	}
	// No path is a skip, and the application is not read.
	if _, skip := ApplicationHealthURL(context.Background(), client, testConfig(t), "tok", "app-1", "", ""); skip != "no healthPath" {
		t.Fatalf("skip=%q", skip)
	}
	// A compose application often has no top-level FQDN.
	empty := transport(func(*http.Request) (*http.Response, error) { return jsonResponse(200, `{"uuid":"app-1"}`), nil })
	if _, skip := ApplicationHealthURL(context.Background(), empty, testConfig(t), "tok", "app-1", "", "/health"); skip != "no routed FQDN" {
		t.Fatalf("skip=%q", skip)
	}
}

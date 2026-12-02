package coolify

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
)

func textResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"text/html"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestProbeHealthStates(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   string
	}{
		{"coolify", 200, "OK", "ok"},
		{"coolify with whitespace", 200, "\n OK \n", "ok"},
		{"migrating", 503, "Database migrations are not finished yet.", "migrating"},
		{"wrong path", 404, "Not Found", "other"},
		{"not the health reply", 200, "<html>hello</html>", "other"},
		{"proxy auth", 401, "Unauthenticated.", "other"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := transport(func(r *http.Request) (*http.Response, error) {
				if r.URL.Path != "/api/v1/health" {
					t.Fatalf("probe path = %s", r.URL.Path)
				}
				if r.Header.Get("Authorization") != "" {
					t.Fatal("the unauthenticated health probe sent a token")
				}
				return textResponse(tc.status, tc.body), nil
			})
			health, err := ProbeHealth(context.Background(), client, testConfig(t))
			if err != nil {
				t.Fatal(err)
			}
			if health.State != tc.want {
				t.Fatalf("state = %q, want %q (message: %s)", health.State, tc.want, health.Message)
			}
			if health.State != "ok" && health.Message == "" {
				t.Fatal("a non-ok state carries no explanation")
			}
			if health.Host != "coolify.example.com" {
				t.Fatalf("host = %q", health.Host)
			}
		})
	}
}

func TestProbeHealthUnreachable(t *testing.T) {
	client := transport(func(*http.Request) (*http.Response, error) {
		return nil, &net.DNSError{Err: "no such host", Name: "coolify.example.com"}
	})
	health, err := ProbeHealth(context.Background(), client, testConfig(t))
	if err != nil {
		t.Fatal(err)
	}
	if health.State != "unreachable" || health.Message != "host not found" {
		t.Fatalf("unreachable probe = %+v", health)
	}
}

func TestProbeHealthRejectsABadURL(t *testing.T) {
	if _, err := ProbeHealth(context.Background(), nil, Config{BaseURL: "http://coolify.example.com"}); err == nil {
		t.Fatal("a plain-http URL was probed")
	}
}

func TestProbeVersion(t *testing.T) {
	for _, body := range []string{"v4.0.0", `"v4.0.0"`, "  v4.0.0  "} {
		client := transport(func(r *http.Request) (*http.Response, error) {
			if r.URL.Path != "/api/v1/version" {
				t.Fatalf("version path = %s", r.URL.Path)
			}
			if r.Header.Get("Authorization") != "Bearer tok" {
				t.Fatalf("authorization = %q", r.Header.Get("Authorization"))
			}
			return textResponse(200, body), nil
		})
		got, err := ProbeVersion(context.Background(), client, testConfig(t), "tok")
		if err != nil {
			t.Fatal(err)
		}
		if got != "v4.0.0" {
			t.Fatalf("version(%q) = %q", body, got)
		}
	}
}

func TestProbeVersionSurfacesAuthFailure(t *testing.T) {
	client := transport(func(*http.Request) (*http.Response, error) {
		return jsonResponse(401, `{"message":"Unauthenticated."}`), nil
	})
	_, err := ProbeVersion(context.Background(), client, testConfig(t), "bad")
	if err == nil || !strings.Contains(err.Error(), "Unauthenticated") {
		t.Fatalf("version error = %v", err)
	}
}

func TestProbeVersionNeedsAToken(t *testing.T) {
	if _, err := ProbeVersion(context.Background(), nil, testConfig(t), "  "); err == nil {
		t.Fatal("a tokenless version probe was accepted")
	}
}

func TestTransportMessageClassifiesFailures(t *testing.T) {
	cases := []struct {
		err  error
		want string
	}{
		{&net.DNSError{Err: "no such host"}, "host not found"},
		{context.DeadlineExceeded, "the instance did not respond in time"},
		{&net.OpError{Op: "dial", Err: io.EOF}, "the connection was refused or dropped"},
		{io.ErrUnexpectedEOF, "the instance could not be reached"},
	}
	for _, tc := range cases {
		if got := TransportMessage(tc.err); got != tc.want {
			t.Errorf("TransportMessage(%v) = %q, want %q", tc.err, got, tc.want)
		}
	}
}

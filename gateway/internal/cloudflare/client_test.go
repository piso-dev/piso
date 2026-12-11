package cloudflare

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTripFunc serves canned responses without touching the network, so the
// tests prove the client stays on the pinned endpoint and picks the right
// verify path.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// apiPath drops the /client/v4 base so a test can assert the endpoint path.
func apiPath(r *http.Request) string { return strings.TrimPrefix(r.URL.Path, "/client/v4") }

func jsonReply(status int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

const activeTokenReply = `{"success":true,"result":{"id":"tok_1","status":"active"},"errors":[],"messages":[]}`
const invalidTokenReply = `{"success":false,"result":null,"errors":[{"code":1000,"message":"Invalid API Token"}],"messages":[]}`

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := (Config{AccountID: "d8802cf43f48b1c9ef2e89005f7f11c5"}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return cfg
}

func TestVerifyTokenUsesAccountEndpoint(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, apiPath(r))
		return jsonReply(200, activeTokenReply)(r)
	})}
	status, err := VerifyToken(context.Background(), client, testConfig(t), "piso_token")
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if status.Status != "active" || status.ID != "tok_1" {
		t.Fatalf("unexpected status: %+v", status)
	}
	want := "/accounts/d8802cf43f48b1c9ef2e89005f7f11c5/tokens/verify"
	if len(paths) != 1 || paths[0] != want {
		t.Fatalf("want one call to %s, got %v", want, paths)
	}
}

func TestVerifyTokenFallsBackToUserEndpoint(t *testing.T) {
	var paths []string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, apiPath(r))
		if strings.HasPrefix(apiPath(r), "/accounts/") {
			return jsonReply(400, invalidTokenReply)(r)
		}
		return jsonReply(200, activeTokenReply)(r)
	})}
	status, err := VerifyToken(context.Background(), client, testConfig(t), "piso_token")
	if err != nil {
		t.Fatalf("VerifyToken: %v", err)
	}
	if status.Status != "active" {
		t.Fatalf("unexpected status: %+v", status)
	}
	if len(paths) != 2 || paths[1] != "/user/tokens/verify" {
		t.Fatalf("want the account endpoint then the user endpoint, got %v", paths)
	}
}

func TestProbeTokenVerifiesAgainstAccount(t *testing.T) {
	var path string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path = apiPath(r)
		return jsonReply(200, activeTokenReply)(r)
	})}
	if _, err := ProbeToken(context.Background(), client, "d8802cf43f48b1c9ef2e89005f7f11c5", "piso_token"); err != nil {
		t.Fatalf("ProbeToken: %v", err)
	}
	if want := "/accounts/d8802cf43f48b1c9ef2e89005f7f11c5/tokens/verify"; path != want {
		t.Fatalf("want %s, got %s", want, path)
	}
}

func TestProbeTokenRejectsBadAccountID(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("no request should be made for a malformed account id")
		return nil, nil
	})}
	if _, err := ProbeToken(context.Background(), client, "not-an-account", "piso_token"); err == nil {
		t.Fatal("want an error for a malformed account id")
	}
}

func TestVerifyTokenInvalidDoesNotLeakToken(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonReply(400, invalidTokenReply)(r)
	})}
	_, err := VerifyToken(context.Background(), client, testConfig(t), "piso_secret_value")
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "piso_secret_value") {
		t.Fatalf("error leaked the token: %v", err)
	}
	if !strings.Contains(err.Error(), "/accounts/") {
		t.Fatalf("error should name the account endpoint: %v", err)
	}
}

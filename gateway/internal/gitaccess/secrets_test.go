package gitaccess

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"

	"golang.org/x/crypto/nacl/box"
)

func TestSetActionsSecretsEncryptsAndPuts(t *testing.T) {
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	paths := []string{}
	var roundTrip string
	client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("missing gateway credential")
		}
		switch {
		case r.Method == "GET" && strings.HasSuffix(r.URL.Path, "/actions/secrets/public-key"):
			return creationResponse(200, `{"key_id":"k1","key":"`+base64.StdEncoding.EncodeToString(pub[:])+`"}`), nil
		case r.Method == "PUT" && strings.HasSuffix(r.URL.Path, "/actions/secrets/NPM_TOKEN"):
			var body struct {
				EncryptedValue string `json:"encrypted_value"`
				KeyID          string `json:"key_id"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.KeyID != "k1" {
				t.Fatal("unsafe payload")
			}
			sealed, err := base64.StdEncoding.DecodeString(body.EncryptedValue)
			if err != nil {
				t.Fatal(err)
			}
			plain, ok := box.OpenAnonymous(nil, sealed, pub, priv)
			if !ok {
				t.Fatal("sealed box did not open")
			}
			roundTrip = string(plain)
			return creationResponse(204, ``), nil
		default:
			t.Fatalf("unexpected call %s", paths[len(paths)-1])
			return nil, nil
		}
	})}
	err = SetActionsSecrets(context.Background(), client, Config{Provider: "github", BaseURL: "https://git.test"}, "secret", "conn", "acme/app", []SecretSpec{{Name: "NPM_TOKEN", Value: "s3cr3t-value"}})
	if err != nil {
		t.Fatal(err)
	}
	if roundTrip != "s3cr3t-value" {
		t.Fatalf("round trip = %q", roundTrip)
	}
	want := []string{
		"GET /api/v3/repos/acme/app/actions/secrets/public-key",
		"PUT /api/v3/repos/acme/app/actions/secrets/NPM_TOKEN",
	}
	if len(paths) != len(want) || paths[0] != want[0] || paths[1] != want[1] {
		t.Fatal(paths)
	}
}

// Gitea has no public-key endpoint and takes the value in plaintext under data.
// Sending the GitHub encrypted_value shape fails the required data binding.
func TestSetActionsSecretsGiteaSendsDataField(t *testing.T) {
	var paths []string
	var body map[string]string
	client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.Method+" "+r.URL.Path)
		if r.Header.Get("Authorization") != "Bearer secret" {
			t.Fatal("missing gateway credential")
		}
		if r.Method != "PUT" || !strings.HasSuffix(r.URL.Path, "/actions/secrets/NPM_TOKEN") {
			t.Fatalf("unexpected call %s", paths[len(paths)-1])
		}
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["data"] != "s3cr3t-value" {
			t.Fatalf("body = %v", body)
		}
		if _, ok := body["encrypted_value"]; ok {
			t.Fatal("Gitea must not receive the GitHub encrypted_value shape")
		}
		return creationResponse(201, ``), nil
	})}
	err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "conn", "acme/app", []SecretSpec{{Name: "NPM_TOKEN", Value: "s3cr3t-value"}})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{"PUT /api/v1/repos/acme/app/actions/secrets/NPM_TOKEN"}
	if len(paths) != 1 || paths[0] != want[0] {
		t.Fatal(paths)
	}
}

func TestSetActionsSecretsErrorClassification(t *testing.T) {
	client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
		return creationResponse(403, `{"message":"forbidden"}`), nil
	})}
	err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret-token", "conn", "acme/app", []SecretSpec{{Name: "K", Value: "top-secret"}})
	var se *SecretError
	if !errors.As(err, &se) || !se.Retryable || se.Ambiguous {
		t.Fatalf("%v", err)
	}
	if strings.Contains(err.Error(), "secret-token") || strings.Contains(err.Error(), "top-secret") || strings.Contains(err.Error(), "forbidden") {
		t.Fatal("a credential, value, or provider body leaked into the error")
	}
}

func TestSetActionsSecretsLostResponseIsRetryable(t *testing.T) {
	pub, _, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
		if r.Method == "GET" {
			return creationResponse(200, `{"key_id":"k","key":"`+base64.StdEncoding.EncodeToString(pub[:])+`"}`), nil
		}
		return nil, errors.New("network down")
	})}
	err = SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "secret", "conn", "acme/app", []SecretSpec{{Name: "K", Value: "v"}})
	var se *SecretError
	// A PUT is an idempotent upsert, so an unknown outcome is safe to repeat.
	if !errors.As(err, &se) || !se.Retryable || se.Ambiguous {
		t.Fatalf("%v", err)
	}
}

func TestSetActionsSecretsRefusesBadInput(t *testing.T) {
	client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
		t.Fatal("no request should be made for invalid input")
		return nil, nil
	})}
	for _, repo := range []string{"app", "a/b/c", "../x", "a/.."} {
		if err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "t", "c", repo, []SecretSpec{{Name: "K", Value: "v"}}); err == nil {
			t.Fatalf("repository %q was accepted", repo)
		}
	}
	if err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "t", "c", "a/b", nil); err == nil {
		t.Fatal("an empty secret list was accepted")
	}
	if err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "t", "c", "a/b", []SecretSpec{{Name: "K", Value: "v"}, {Name: "K", Value: "v"}}); err == nil {
		t.Fatal("a duplicate secret name was accepted")
	}
	if err := SetActionsSecrets(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "t", "c", "a/b", []SecretSpec{{Name: "1BAD", Value: "v"}}); err == nil {
		t.Fatal("an invalid secret name was accepted")
	}
}

package store

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"piso/gateway/internal/gitaccess"
)

func TestGitTokenPrefersAdminAndFallsBack(t *testing.T) {
	rec := SecretRec{Value: "user-token", AdminValue: "admin-token"}
	if got := rec.GitToken(false); got != "user-token" {
		t.Fatalf("default token = %q", got)
	}
	if got := rec.GitToken(true); got != "admin-token" {
		t.Fatalf("admin token = %q", got)
	}
	rec.AdminValue = ""
	if got := rec.GitToken(true); got != "user-token" {
		t.Fatalf("fallback token = %q", got)
	}
}

func TestSetActionsSecretsUsesTheAdminToken(t *testing.T) {
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	for _, tc := range []struct{ name, admin, want string }{
		{"admin token", "admin-token", "Bearer admin-token"},
		{"fallback", "", "Bearer user-token"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var auth string
			client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
				auth = r.Header.Get("Authorization")
				return jsonHTTP(201, `{}`), nil
			})}
			secret := SecretRec{ID: "conn", Kind: gitaccess.Kind, Git: &cfg, Value: "user-token", AdminValue: tc.admin}
			rec := ExternalActionRec{
				ID: "s1", Provider: ProviderGit, Action: ActionSetActionsSecrets, ConnectionID: "conn",
				Target: json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"K","value":"v"}]}`),
			}
			if _, err := (gitActionsSecretsProvider{}).Execute(context.Background(), client, secret, rec, nil); err != nil {
				t.Fatalf("Execute: %v", err)
			}
			if auth != tc.want {
				t.Fatalf("Authorization = %q, want %q", auth, tc.want)
			}
		})
	}
}

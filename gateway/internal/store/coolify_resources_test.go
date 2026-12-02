package store

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

func TestCoolifyResourceProviderValidation(t *testing.T) {
	cases := []struct {
		name     string
		provider ActionProvider
		target   string
		ok       bool
	}{
		{"set env", coolifySetEnvProvider{}, `{"applicationUuid":"a","key":"K"}`, true},
		{"set env needs key", coolifySetEnvProvider{}, `{"applicationUuid":"a"}`, false},
		{"set env rejects both value sources", coolifySetEnvProvider{}, `{"applicationUuid":"a","key":"K","secretRef":"s","value":"v"}`, false},
		{"delete env", coolifyDeleteEnvProvider{}, `{"applicationUuid":"a","envUuid":"e"}`, true},
		{"delete env needs env uuid", coolifyDeleteEnvProvider{}, `{"applicationUuid":"a"}`, false},
		{"create app", coolifyCreateAppProvider{}, `{"projectUuid":"p","serverUuid":"s","gitRepository":"r","gitBranch":"main","buildPack":"nixpacks"}`, true},
		{"create app needs build pack", coolifyCreateAppProvider{}, `{"projectUuid":"p","serverUuid":"s","gitRepository":"r","gitBranch":"main"}`, false},
		{"delete app", coolifyDeleteAppProvider{}, `{"applicationUuid":"a"}`, true},
		{"delete app needs uuid", coolifyDeleteAppProvider{}, `{}`, false},
		{"create db", coolifyCreateDBProvider{}, `{"engine":"postgresql","projectUuid":"p","serverUuid":"s"}`, true},
		{"create db needs engine", coolifyCreateDBProvider{}, `{"projectUuid":"p","serverUuid":"s"}`, false},
		{"delete db", coolifyDeleteDBProvider{}, `{"databaseUuid":"d"}`, true},
		{"delete db needs uuid", coolifyDeleteDBProvider{}, `{}`, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.provider.Validate(json.RawMessage(tc.target))
			if tc.ok && err != nil {
				t.Fatalf("expected valid, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Fatal("expected an error")
			}
		})
	}
}

func TestResolveSecretValueHidesUnusableCredentials(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	secrets := []SecretRec{
		{ID: "usable", Value: "s3cret", Placeholder: "p", EnvKey: "K", Workers: []string{"demo"}},
		{ID: "revoked", Value: "s3cret", Revoked: true},
		{ID: "empty", Value: ""},
		{ID: "unresolved", Value: "s3cret", ScopeUnresolved: true},
	}
	for i := range secrets {
		if err := st.AddSecret(secrets[i]); err != nil {
			t.Fatal(err)
		}
	}
	if v, ok := st.ResolveSecretValue("usable", "demo"); !ok || v != "s3cret" {
		t.Fatalf("usable secret not resolved: %q %v", v, ok)
	}
	if v, ok := st.ResolveSecretValue("usable", "other"); ok {
		t.Fatalf("a secret outside the worker's scope resolved to %q", v)
	}
	for _, id := range []string{"revoked", "empty", "unresolved", "missing"} {
		if v, ok := st.ResolveSecretValue(id, "demo"); ok {
			t.Fatalf("%s resolved to %q", id, v)
		}
	}
}

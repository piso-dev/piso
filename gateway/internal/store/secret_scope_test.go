package store

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestScopeCheckpointAndConcurrentRotation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s, err := New(path, "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	for _, slug := range []string{"alpha", "beta"} {
		if err := os.MkdirAll(filepath.Dir(WorkerPlaceholdersEnvPath(path, slug)), 0700); err != nil {
			t.Fatal(err)
		}
	}
	rec := SecretRec{ID: "scope", Name: "credential", EnvKey: "CUSTOM_KEY", Value: "original-private-value", Placeholder: "piso_scope_checkpoint", AllowedHosts: []string{"api.test"}, Workers: []string{"alpha", "offline"}}
	if err := s.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	check := func(slug string, want bool) {
		t.Helper()
		b, e := os.ReadFile(WorkerPlaceholdersEnvPath(path, slug))
		if e != nil {
			t.Fatal(e)
		}
		if strings.Contains(string(b), "private-value") {
			t.Fatal("value leaked")
		}
		if strings.Contains(string(b), "CUSTOM_KEY=piso_scope_checkpoint") != want {
			t.Fatal(slug, string(b))
		}
	}
	check("alpha", true)
	check("beta", false)
	granted, err := s.UpdateSecretScope(rec.ID, SecretScopeRevision(rec), "selected", []string{"alpha", "offline", "beta"})
	if err != nil {
		t.Fatal(err)
	}
	check("alpha", true)
	check("beta", true)
	// Both operations can start from the same public scope snapshot. Rotation
	// must survive, or the stale full-record write must receive a conflict.
	rotated := granted
	rotated.Value = "rotated-private-value"
	var wg sync.WaitGroup
	wg.Add(2)
	var rotationErr, scopeErr error
	go func() { defer wg.Done(); rotationErr = s.ReplaceSecretIfUnchanged(granted, rotated) }()
	go func() {
		defer wg.Done()
		_, scopeErr = s.UpdateSecretScope(rec.ID, SecretScopeRevision(granted), "selected", []string{"offline"})
	}()
	wg.Wait()
	if scopeErr != nil {
		t.Fatal(scopeErr)
	}
	if rotationErr != nil && !errors.Is(rotationErr, ErrSecretConflict) {
		t.Fatal(rotationErr)
	}
	current, _ := s.SecretByID(rec.ID)
	if rotationErr == nil && current.Value != rotated.Value {
		t.Fatal("scope update overwrote rotation")
	}
	if current.EnvKey != "CUSTOM_KEY" || current.Placeholder != rec.Placeholder || strings.Join(current.Workers, ",") != "offline" {
		t.Fatal("scope or configuration lost")
	}
	check("alpha", false)
	check("beta", false)
	gateway, err := s.UpdateSecretScope(rec.ID, SecretScopeRevision(current), "gateway", nil)
	if err != nil {
		t.Fatal(err)
	}
	if s.SecretVisibleToWorker(gateway, "offline") {
		t.Fatal("last grant not removed")
	}
	if err := s.RevokeSecret(rec.ID, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := s.UpdateSecretScope(rec.ID, SecretScopeRevision(gateway), "all", nil); !errors.Is(err, ErrSecretNotFound) {
		t.Fatal("revoked secret regranted", err)
	}
}

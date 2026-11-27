package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

func TestScopeRecoveryMigrationDoesNotGrantLegacySecrets(t *testing.T) {
	for _, version := range []int{12, 13} {
		st := State{Version: version, Secrets: []SecretRec{
			{ID: "unresolved", TechnocoreID: "resource", ScopeVersion: 1, ScopeUnresolved: version == 13, Workers: []string{"bkind"}},
			{ID: "revoked", TechnocoreID: "revoked", ScopeVersion: 1, Revoked: true},
		}}
		if !applyMigrations(&st) || st.Version != CurrentStateVersion {
			t.Fatal("migration not applied")
		}
		if !st.Secrets[0].ScopeUnresolved || st.Secrets[0].ScopePending {
			t.Fatal("migration inferred legacy authorization")
		}
		if st.Secrets[1].ScopePending || !st.Secrets[1].Revoked {
			t.Fatal("migration resurrected revoked secret")
		}
		if applyMigrations(&st) {
			t.Fatal("migration is not idempotent")
		}
	}
	st := State{Version: 13, Secrets: []SecretRec{{ID: "confirmed", TechnocoreID: "resource", ScopeVersion: 1}}}
	applyMigrations(&st)
	if !st.Secrets[0].ScopePending || st.Secrets[0].ScopeUnresolved {
		t.Fatal("confirmed scope was not scheduled for publication")
	}
}

func TestConfirmedScopePersistsAcrossRestart(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	// Reproduce an already-upgraded gateway rather than relying on AddSecret.
	raw, err := json.Marshal(State{Version: 13, GatewayID: "local", Secrets: []SecretRec{{ID: "s", TechnocoreID: "resource", ScopeVersion: 1, ScopeUnresolved: true, Value: "retained", EnvKey: "KEY", Placeholder: "piso_scope", AllowedHosts: []string{"api.test"}}}})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0600); err != nil {
		t.Fatal(err)
	}
	open := func() *Store {
		t.Helper()
		st, err := New(path, filepath.Join(dir, "log"), filepath.Join(dir, "patterns"), "", 20)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	st := open()
	before, _ := st.SecretByID("s")
	if st.SecretVisibleToWorker(before, "bkind") {
		t.Fatal("legacy secret not blocked")
	}
	if _, err := st.UpdateSecretScope("s", SecretScopeRevision(before), "selected", []string{"bkind"}); err != nil {
		t.Fatal(err)
	}
	st = open()
	got, _ := st.SecretByID("s")
	if !got.ScopePending || got.ScopeUnresolved || got.Value != "retained" || !st.SecretVisibleToWorker(got, "bkind") || st.SecretVisibleToWorker(got, "other") {
		t.Fatal("confirmed private scope did not survive restart")
	}
	// Gateway-qualified grants cannot authorize a same-named remote identity.
	if secretMatchesWorker(got, "other", nil, "") {
		t.Fatal("scope escaped its gateway")
	}
}

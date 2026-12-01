package store

import (
	"path/filepath"
	"strings"
	"testing"
)

func TestGatewayOnlySecretNeverPublished(t *testing.T) {
	var nilStore *Store // gateway-only visibility never resolves secret links
	for _, workers := range [][]string{nil, {"*"}, {"alpha"}} {
		sec := SecretRec{ID: "s", EnvKey: "GH_TOKEN", Placeholder: "piso_test", Value: "real-token", GatewayOnly: true, Workers: workers}
		for _, slug := range []string{"alpha", "beta", ""} {
			if nilStore.SecretVisibleToWorker(sec, slug) {
				t.Fatal("gateway secret visible")
			}
			if strings.Contains(RenderPlaceholdersEnvForWorker(nil, []SecretRec{sec}, slug), "piso_test") {
				t.Fatal("worker env leak")
			}
		}
		if strings.Contains(RenderPlaceholdersEnv([]SecretRec{sec}), "piso_test") {
			t.Fatal("legacy env leak")
		}
		st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
		if err != nil {
			t.Fatal(err)
		}
		if err = st.AddSecret(sec); err != nil {
			t.Fatal(err)
		}
		if err = st.AddRule(RuleRec{ID: "r", SecretID: "s", Placeholder: "piso_test", Host: "*"}); err != nil {
			t.Fatal(err)
		}
		if err = st.SyncRulesForSecret(sec); err != nil {
			t.Fatal(err)
		}
		if len(st.Rules()) != 0 {
			t.Fatal("gateway secret has substitution rules")
		}
	}
}

// A gateway-only credential has no env key and no placeholder: nothing is
// rendered for a worker. Assignment is scope alone, so a tool acting for a
// worker can still resolve the connection.
func TestSecretAssignedToWorkerIgnoresEnvMaterial(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	scoped := SecretRec{ID: "s", Value: "real-token", GatewayOnly: true, Workers: []string{"alpha"}}
	if !st.SecretAssignedToWorker(scoped, "alpha") {
		t.Fatal("an assigned worker was not recognized")
	}
	if st.SecretAssignedToWorker(scoped, "beta") {
		t.Fatal("an unassigned worker was allowed")
	}
	if !st.SecretAssignedToWorker(SecretRec{ID: "s", Value: "v", GatewayOnly: true}, "anyone") {
		t.Fatal("an empty scope should reach every worker")
	}
	for _, rec := range []SecretRec{
		{ID: "s", Value: "v", GatewayOnly: true, Revoked: true},
		{ID: "s", Value: "v", GatewayOnly: true, ScopeUnresolved: true},
	} {
		if st.SecretAssignedToWorker(rec, "alpha") {
			t.Fatal("a revoked or unresolved secret was still assigned")
		}
	}
	var nilStore *Store
	if !nilStore.SecretAssignedToWorker(scoped, "alpha") {
		t.Fatal("nil store dropped an assigned worker")
	}
	// The substitution/env path still requires the worker-facing material.
	if st.SecretVisibleToWorker(SecretRec{ID: "s", Value: "v", Workers: []string{"alpha"}}, "alpha") {
		t.Fatal("an env-less secret became visible for substitution")
	}
}

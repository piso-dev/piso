package store

import (
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/model"
)

// A stored group assignment must make the group secret override a global one
// with the same env key for a member worker.
func TestGroupSecretOverridesGlobalAfterAssignment(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureSecretSharing("gw1", "gw1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWorker(WorkerRec{Name: "piso-worker-alpha", Slug: "alpha", PrincipalID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "g", Name: "Global", EnvKey: "OPENROUTER_API_KEY", Placeholder: "piso_openrouter", Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "s", Name: "Signal", EnvKey: "OPENROUTER_API_KEY", Placeholder: "piso_signal", Value: "v", TechnocoreID: "res-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplySecretGroups([]model.SecretGroup{{
		ID:        "grp",
		Name:      "signaltracker",
		Members:   []model.SecretGroupMember{{GatewayID: "gw1", WorkerID: "p1", WorkerLabel: "alpha"}},
		SecretIDs: []string{"res-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	if gid := st.WorkerSecretGroup("alpha"); gid != "grp" {
		t.Fatalf("worker group = %q, want grp", gid)
	}
	rec, _ := st.SecretByID("s")
	if rec.GroupID != "grp" {
		t.Fatalf("group secret GroupID = %q, want grp (apply did not stamp it)", rec.GroupID)
	}
	got := RenderPlaceholdersEnvForWorker(st, st.Secrets(), "alpha")
	if !strings.Contains(got, "OPENROUTER_API_KEY=piso_signal") || strings.Contains(got, "piso_openrouter") {
		t.Fatalf("group secret should override global:\n%s", got)
	}
	// The capabilities list must agree with the env file: only the winner.
	placeholders := st.VisiblePlaceholdersForWorker("alpha")
	if len(placeholders) != 1 || placeholders[0] != "piso_signal" {
		t.Fatalf("capabilities placeholders = %v, want [piso_signal]", placeholders)
	}
}

// An interrupted stage-then-activate leaves a credential in the group but still
// gateway-only. The coordinator assignment is the authoritative grant, so
// applying the snapshot must clear the stale block instead of hiding it.
func TestGroupMembershipClearsStaleGatewayOnly(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureSecretSharing("gw1", "gw1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWorker(WorkerRec{Name: "piso-worker-alpha", Slug: "alpha", PrincipalID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "s", Name: "Signal", EnvKey: "KEY", Placeholder: "piso_signal", Value: "v", GatewayOnly: true, TechnocoreID: "res-1"}); err != nil {
		t.Fatal(err)
	}
	staged, _ := st.SecretByID("s")
	if st.SecretVisibleToWorker(staged, "alpha") {
		t.Fatal("a staged gateway-only credential must be hidden before assignment")
	}
	if err := st.ApplySecretGroups([]model.SecretGroup{{
		ID:        "grp",
		Name:      "signaltracker",
		Members:   []model.SecretGroupMember{{GatewayID: "gw1", WorkerID: "p1", WorkerLabel: "alpha"}},
		SecretIDs: []string{"res-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.SecretByID("s")
	if rec.GatewayOnly {
		t.Fatal("group membership must clear the stale gateway-only flag")
	}
	if !st.SecretVisibleToWorker(rec, "alpha") {
		t.Fatal("group member should see the assigned credential")
	}
}

// An application sidecar resolves access as its project worker: same direct
// grants, same group secrets, same globals.
func TestApplicationInheritsWorkerAccess(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureSecretSharing("gw1", "gw1", nil); err != nil {
		t.Fatal(err)
	}
	if _, err := st.UpsertWorker(WorkerRec{Name: "piso-worker-news", Slug: "news", PrincipalID: "p1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.EnsureApplication("piso-app-news-app", "news-app", "/tmp/news", strings.Repeat("a", 64)); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "g", EnvKey: "GLOBAL_KEY", Placeholder: "piso_global", Value: "v"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "w", EnvKey: "WORKER_KEY", Placeholder: "piso_worker", Value: "v", Workers: []string{"news"}}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{ID: "s", EnvKey: "GROUP_KEY", Placeholder: "piso_group", Value: "v", TechnocoreID: "res-1"}); err != nil {
		t.Fatal(err)
	}
	if err := st.ApplySecretGroups([]model.SecretGroup{{
		ID:        "grp",
		Members:   []model.SecretGroupMember{{GatewayID: "gw1", WorkerID: "p1", WorkerLabel: "news"}},
		SecretIDs: []string{"res-1"},
	}}); err != nil {
		t.Fatal(err)
	}
	got := RenderPlaceholdersEnvForWorker(st, st.Secrets(), "news-app")
	for _, want := range []string{"GLOBAL_KEY=piso_global", "WORKER_KEY=piso_worker", "GROUP_KEY=piso_group"} {
		if !strings.Contains(got, want) {
			t.Fatalf("app env missing %q:\n%s", want, got)
		}
	}
	// An unrelated worker does not inherit the worker grant or the group.
	other := RenderPlaceholdersEnvForWorker(st, st.Secrets(), "other")
	if strings.Contains(other, "WORKER_KEY") || strings.Contains(other, "GROUP_KEY") {
		t.Fatalf("scope leaked to an unrelated worker:\n%s", other)
	}
}

package store

import (
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/observability"
)

func planConnectionStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

func coolifyPlanSecret(t *testing.T, id string, workers []string) SecretRec {
	t.Helper()
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return SecretRec{ID: id, Kind: coolify.Kind, Coolify: &cfg, Value: "token", Workers: workers}
}

func observabilityPlanSecret(t *testing.T, id string, provider observability.Provider, workers []string) SecretRec {
	t.Helper()
	cfg := observability.Config{Provider: provider, BaseURL: "https://obs.example.com"}
	if _, err := cfg.Normalize(); err != nil {
		t.Fatal(err)
	}
	return SecretRec{ID: id, Kind: observability.Kind, Observability: &cfg, Value: "token", Workers: workers}
}

func TestPlanStepConnectionResolvesSingleAssignedConnection(t *testing.T) {
	st := planConnectionStore(t)
	if err := st.AddSecret(coolifyPlanSecret(t, "coolify-1", []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	got, err := st.PlanStepConnection(WorkerRec{Slug: "demo"}, ProviderCoolify, ActionCreateProject, "")
	if err != nil {
		t.Fatalf("PlanStepConnection = %q, %v", got, err)
	}
	if got != "coolify-1" {
		t.Fatalf("resolved %q, want coolify-1", got)
	}
}

func TestPlanStepConnectionRejectsAmbiguousKind(t *testing.T) {
	st := planConnectionStore(t)
	if err := st.AddSecret(coolifyPlanSecret(t, "coolify-a", []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(coolifyPlanSecret(t, "coolify-b", []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	_, err := st.PlanStepConnection(WorkerRec{Slug: "demo"}, ProviderCoolify, ActionCreateProject, "")
	if err == nil {
		t.Fatal("an ambiguous kind was accepted")
	}
	if !strings.Contains(err.Error(), "coolify-a") || !strings.Contains(err.Error(), "coolify-b") {
		t.Fatalf("error does not name both connections: %v", err)
	}
}

func TestPlanStepConnectionRejectsUnknownExplicitID(t *testing.T) {
	st := planConnectionStore(t)
	if err := st.AddSecret(coolifyPlanSecret(t, "coolify-1", []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	_, err := st.PlanStepConnection(WorkerRec{Slug: "demo"}, ProviderCoolify, ActionCreateProject, "nope")
	if err == nil || !strings.Contains(err.Error(), "no coolify connection with that id") {
		t.Fatalf("err = %v", err)
	}
}

// Grafana and GlitchTip share the observability connection kind. A GlitchTip
// step must default to the GlitchTip connection, not the Grafana one.
func TestPlanStepConnectionNarrowsSharedKind(t *testing.T) {
	st := planConnectionStore(t)
	if err := st.AddSecret(observabilityPlanSecret(t, "grafana-1", observability.ProviderGrafana, []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(observabilityPlanSecret(t, "glitchtip-1", observability.ProviderGlitchTip, []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	got, err := st.PlanStepConnection(WorkerRec{Slug: "demo"}, ProviderGlitchTip, ActionCreateProject, "")
	if err != nil {
		t.Fatalf("PlanStepConnection = %q, %v", got, err)
	}
	if got != "glitchtip-1" {
		t.Fatalf("resolved %q, want glitchtip-1", got)
	}
}

func TestPlanStepConnectionExcludesForeignSharedKind(t *testing.T) {
	st := planConnectionStore(t)
	if err := st.AddSecret(observabilityPlanSecret(t, "grafana-1", observability.ProviderGrafana, []string{"demo"})); err != nil {
		t.Fatal(err)
	}
	_, err := st.PlanStepConnection(WorkerRec{Slug: "demo"}, ProviderGlitchTip, ActionCreateProject, "")
	if err == nil || !strings.Contains(err.Error(), "no glitchtip connection is assigned") {
		t.Fatalf("err = %v", err)
	}
}

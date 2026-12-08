package store

import (
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
)

func planStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "conn", Kind: coolify.Kind, Coolify: &cfg, Value: "real-token",
		Workers: []string{"demo"}, GatewayOnly: true, AllowedHosts: []string{"coolify.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestDeploymentPlanCreateIsIdempotentByRequestID(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, created, err := st.ProposeDeploymentPlan(caller, "conn", "r1", "acme-shop", "")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if rec.Version != 1 || rec.Status != PlanStatusDraft || !strings.HasPrefix(rec.ID, "plan_") {
		t.Fatalf("unexpected plan: %+v", rec)
	}
	again, created, err := st.ProposeDeploymentPlan(caller, "conn", "r1", "acme-shop", "")
	if err != nil || created || again.ID != rec.ID {
		t.Fatalf("retry created=%v id=%q err=%v", created, again.ID, err)
	}
	if _, _, err := st.ProposeDeploymentPlan(caller, "conn", "r1", "other", ""); err == nil {
		t.Fatal("a changed payload under the same requestId was accepted")
	}
}

func TestDeploymentPlanEditIsVersionFenced(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, _, err := st.ProposeDeploymentPlan(caller, "conn", "r2", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}
	// A stale version returns the current record with conflict=true and does
	// not change the plan.
	stale, conflict, err := st.DeploymentPlanEnvSet(caller, rec.ID, rec.Version+1, []coolify.PlanEnvVar{{Name: "X"}})
	if err != nil || !conflict {
		t.Fatalf("conflict=%v err=%v", conflict, err)
	}
	if stale.Version != rec.Version || len(stale.Plan.EnvVars) != 0 {
		t.Fatalf("a stale write changed the plan: %+v", stale)
	}

	updated, conflict, err := st.DeploymentPlanEnvSet(caller, rec.ID, rec.Version, []coolify.PlanEnvVar{{Name: "LOG_LEVEL", Description: "level"}})
	if err != nil || conflict {
		t.Fatalf("conflict=%v err=%v", conflict, err)
	}
	if updated.Version != 2 || len(updated.Plan.EnvVars) != 1 {
		t.Fatalf("unexpected update: %+v", updated)
	}
}

func TestDeploymentPlanLocksAfterSubmit(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, _, err := st.ProposeDeploymentPlan(caller, "conn", "r3", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}
	submitted, conflict, err := st.DeploymentPlanSubmit(caller, rec.ID, rec.Version)
	if err != nil || conflict {
		t.Fatalf("conflict=%v err=%v", conflict, err)
	}
	if submitted.Status != PlanStatusSubmitted {
		t.Fatalf("status = %s", submitted.Status)
	}
	if _, _, err := st.DeploymentPlanResourceAdd(caller, rec.ID, submitted.Version, coolify.PlanResource{Name: "api"}); err == nil {
		t.Fatal("a submitted plan was edited")
	}
	// A human can decide only a submitted plan, and a stale decision conflicts.
	if _, conflict, err := st.DeploymentPlanDecision(rec.ID, submitted.Version+1, true); err != nil || !conflict {
		t.Fatalf("stale decision conflict=%v err=%v", conflict, err)
	}
	decided, conflict, err := st.DeploymentPlanDecision(rec.ID, submitted.Version, true)
	if err != nil || conflict || decided.Status != PlanStatusApproved {
		t.Fatalf("decision: %+v conflict=%v err=%v", decided, conflict, err)
	}
}

func TestDeploymentPlanIsWorkerScoped(t *testing.T) {
	st := planStore(t)
	owner := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, _, err := st.ProposeDeploymentPlan(owner, "conn", "r4", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}
	intruder := WorkerRec{Name: "piso-worker-other", Slug: "other"}
	if _, _, err := st.DeploymentPlanEnvSet(intruder, rec.ID, 1, nil); err == nil {
		t.Fatal("a worker outside the plan's owner edited it")
	}
	// An unassigned worker cannot create a plan on the connection.
	if _, _, err := st.ProposeDeploymentPlan(intruder, "conn", "r5", "acme-shop", ""); err == nil {
		t.Fatal("a worker outside the connection scope created a plan")
	}
}

func TestDeploymentPlanResourceUpsertsByName(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, _, _ := st.ProposeDeploymentPlan(caller, "conn", "r6", "acme-shop", "")
	first, _, err := st.DeploymentPlanResourceAdd(caller, rec.ID, 1, coolify.PlanResource{Name: "api", Server: "s1", Compose: "a"})
	if err != nil {
		t.Fatal(err)
	}
	second, _, err := st.DeploymentPlanResourceAdd(caller, rec.ID, first.Version, coolify.PlanResource{Name: "api", Server: "s2", Compose: "b"})
	if err != nil {
		t.Fatal(err)
	}
	if len(second.Plan.Resources) != 1 || second.Plan.Resources[0].Server != "s2" {
		t.Fatalf("upsert did not replace in place: %+v", second.Plan.Resources)
	}
}

package store

import (
	"encoding/json"
	"strings"
	"testing"
)

// One smoke test for the generic plan: a step reference resolves from an
// earlier step's result, and the plan can be submitted. The full matrix is
// deferred.
func TestPlanStepReferenceAndSubmit(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, created, err := st.ProposePlan(caller, "p1")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	plan, step, conflict, err := st.PlanAddStep(caller, plan.ID, plan.Version,
		ProviderCoolify, ActionCreateProject, "conn", "Create project",
		json.RawMessage(`{"name":"acme"}`), "test step", nil, nil)
	if err != nil || conflict {
		t.Fatalf("add conflict=%v err=%v", conflict, err)
	}
	if step.PlanID != plan.ID || step.PlanOrder != 0 || step.Automatic {
		t.Fatalf("step not attached: %+v", step)
	}

	// Simulate the project step finishing.
	st.mu.Lock()
	if j := st.actionIndexLocked(step.ID); j >= 0 {
		st.state.ExternalActions[j].Status = "project_created"
		st.state.ExternalActions[j].Result = json.RawMessage(`{"uuid":"proj-9"}`)
	}
	st.mu.Unlock()

	rec := ExternalActionRec{ID: "s2", PlanID: plan.ID, PlanOrder: 1,
		Provider: ProviderCoolify, Action: ActionCreateComposeApp,
		Target: json.RawMessage(`{"projectUuid":"$step:` + step.ID + `.uuid","serverUuid":"srv","dockerComposeRaw":"services: {}"}`)}
	resolved := st.resolvePlanAction(rec)
	var got map[string]any
	if err := json.Unmarshal(resolved.Target, &got); err != nil {
		t.Fatal(err)
	}
	if got["projectUuid"] != "proj-9" {
		t.Fatalf("reference not resolved: %v", got["projectUuid"])
	}

	submitted, conflict, err := st.PlanSubmit(caller, plan.ID, plan.Version)
	if err != nil || conflict || submitted.Status != PlanStatusSubmitted {
		t.Fatalf("submit=%+v conflict=%v err=%v", submitted, conflict, err)
	}
}

func TestR2CredentialsValidate(t *testing.T) {
	p := r2CredentialsProvider{}
	ok := json.RawMessage(`{"accountId":"4793d734c0b8e484dfc37ec392b5fa8a","bucket":"my-bucket"}`)
	if err := p.Validate(ok); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	bad := json.RawMessage(`{"accountId":"","bucket":"my-bucket"}`)
	if err := p.Validate(bad); err == nil {
		t.Fatal("an empty account id was accepted")
	}
}

func TestRedactStepResultRemovesSecretOutputs(t *testing.T) {
	raw := json.RawMessage(`{"endpoint":"https://x","secretOutputs":{"accessKeyId":"A","secretAccessKey":"S"}}`)
	red := RedactStepResult(raw)
	if strings.Contains(string(red), "secretAccessKey") {
		t.Fatal("a secret output leaked from a read")
	}
	if !strings.Contains(string(red), "endpoint") {
		t.Fatal("a non-secret field was dropped")
	}
}

func TestSetEnvManyValidate(t *testing.T) {
	p := coolifyEnvManyProvider{}
	ok := json.RawMessage(`{"applications":["$step:a.applicationUuid"],"envs":[{"key":"DATABASE_URL","value":"x"}]}`)
	if err := p.Validate(ok); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	dup := json.RawMessage(`{"applications":["a"],"envs":[{"key":"K"},{"key":"K"}]}`)
	if err := p.Validate(dup); err == nil {
		t.Fatal("a duplicate key was accepted")
	}
	noApps := json.RawMessage(`{"applications":[],"envs":[{"key":"K"}]}`)
	if err := p.Validate(noApps); err == nil {
		t.Fatal("an empty application list was accepted")
	}
}

func TestPlanInputReferenceResolves(t *testing.T) {
	st := planStore(t)
	st.SetPlanInputs("plan_x", map[string]string{"DB": "postgres://example"})
	rec := ExternalActionRec{ID: "s", PlanID: "plan_x", Target: json.RawMessage(`{"value":"$input:DB"}`)}
	var got map[string]any
	if err := json.Unmarshal(st.resolvePlanAction(rec).Target, &got); err != nil {
		t.Fatal(err)
	}
	if got["value"] != "postgres://example" {
		t.Fatalf("input not resolved: %v", got["value"])
	}
}

package mcp

import (
	"encoding/json"
	"testing"

	"piso/gateway/internal/store"
)

func TestPlanURLUsesWebBase(t *testing.T) {
	h := &Handler{WebBaseURL: func() string { return "https://piso.local/" }}
	if got := h.planURL("plan-1"); got != "https://piso.local/#/deployments/plan-1" {
		t.Fatalf("planURL = %q", got)
	}
	if got := (&Handler{}).planURL("plan-1"); got != "" {
		t.Fatalf("nil base = %q", got)
	}
	h2 := &Handler{WebBaseURL: func() string { return "https://gateway.example.com" }}
	if got := h2.planURL("a b"); got != "https://gateway.example.com/#/deployments/a%20b" {
		t.Fatalf("escaped = %q", got)
	}
}

// A step may omit connectionId when exactly one connection of the provider's
// kind is assigned. The tool must resolve it and store it on the step.
func TestPlanStepAddDefaultsSingleConnection(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := h.Store.ProposePlan(caller, "mcp-conn-default", "", "Deploy acme")
	if err != nil {
		t.Fatal(err)
	}
	args, _ := json.Marshal(map[string]any{
		"id": plan.ID, "expectedVersion": plan.Version,
		"provider": store.ProviderCoolify, "action": store.ActionCreateProject,
		"title": "create", "target": map[string]any{"name": "acme"},
		"rationale": "default connection test",
	})
	result, rpcErr := h.tools["deployment_plan_step_add"].Call(caller, args)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	m, ok := result.(map[string]any)
	if !ok || m["ok"] != true {
		t.Fatalf("result: %#v", result)
	}
	steps := h.Store.ExternalActionsForPlan(plan.ID)
	if len(steps) != 1 || steps[0].ConnectionID != "conn" {
		t.Fatalf("connection not defaulted: %+v", steps)
	}
}

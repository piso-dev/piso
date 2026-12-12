package server

import (
	"encoding/json"
	"strings"
	"testing"

	"piso/gateway/internal/store"
)

// The plan page shows a step's authored payload, so the view must carry the
// target. A literal value under a sensitive key is shown as authored; a compose
// document is kept whole.
func TestPlanViewCarriesLiteralTarget(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-target", "", "Show the compose")
	if err != nil {
		t.Fatal(err)
	}
	target := json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"db","dockerComposeRaw":"services:\n  db:\n    image: postgres:16","envs":[{"key":"DB_URL","value":"postgres://user:pw@db/app"}]}`)
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionCreateComposeApp, connection.ID, "Create db", target, "test step", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if !strings.Contains(body, `"title":"Show the compose"`) {
		t.Fatalf("plan title missing: %s", body)
	}
	if !strings.Contains(body, "dockerComposeRaw") || !strings.Contains(body, "postgres:16") {
		t.Fatalf("compose target missing: %s", body)
	}
	if !strings.Contains(body, "postgres://user:pw@db/app") {
		t.Fatalf("the literal env value is missing: %s", body)
	}
}

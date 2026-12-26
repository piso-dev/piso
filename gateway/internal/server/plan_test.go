package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/store"
)

// waitFor polls a condition until it holds or the deadline passes. A run is
// asynchronous, so a test must wait for the background step to finish.
func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition was not met before the deadline")
}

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
	target := json.RawMessage(`{"projectUuid":"p1","serverUuid":"s1","name":"db","gitConnectionId":"git-1","gitRepository":"https://git.example.com/ns23-dev/v1-mono.git","gitBranch":"main","servicePrefix":"db","dockerComposeLocation":"deploy/docker-compose.yaml","envs":[{"key":"DB_URL","value":"postgres://user:pw@db/app"}]}`)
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
	if !strings.Contains(body, "gitRepository") || !strings.Contains(body, "v1-mono.git") {
		t.Fatalf("compose target missing: %s", body)
	}
	if !strings.Contains(body, "postgres://user:pw@db/app") {
		t.Fatalf("the literal env value is missing: %s", body)
	}
}

// A resolved secret literal is masked on the plan page, while an ordinary env
// literal is shown. Only the value beside a declared secret input is hidden.
func TestPlanViewMasksSecretsAndShowsPlainValues(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-secret", "", "Show secrets")
	if err != nil {
		t.Fatal(err)
	}
	target := json.RawMessage(`{"applications":["app-1"],"envs":[{"key":"POSTGRES_DB","value":"technocore"},{"key":"POSTGRES_PASSWORD","value":"resolved-secret"}]}`)
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionSetEnvMany, connection.ID, "Set env", target, "test",
		[]store.PlanStepInput{{Name: "POSTGRES_PASSWORD", Kind: "secret", Required: true}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	if strings.Contains(body, "resolved-secret") {
		t.Fatalf("a declared secret leaked from the plan view: %s", body)
	}
	if !strings.Contains(body, "technocore") {
		t.Fatalf("a plain env value was masked: %s", body)
	}
}

// A failed step offers a Retry button to a human even when the failure was not
// automatically retryable, and retrying it in a Run-all plan resumes the plan.
func TestFailedPlanStepShowsRetryAndResumesRunAll(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-retry", "", "Retry a step")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRestart, connection.ID, "Restart api",
		json.RawMessage(`{"applicationUuid":"app-1"}`), "retry test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	steps := s.Store.ExternalActionsForPlan(plan.ID)
	if len(steps) != 1 {
		t.Fatalf("steps = %d", len(steps))
	}
	step := steps[0]
	if _, err := s.Store.PlanSetRunning(plan.ID); err != nil {
		t.Fatal(err)
	}
	// Fail the step non-retryably: a plain 500 has no automatic retry.
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"boom"}`))}, nil
	})}
	if _, err := s.Store.ApproveExternalAction(context.Background(), s.httpClient(), step.ID, step.Revision); err != nil {
		t.Fatalf("fail setup: %v", err)
	}
	// The runner would mark the plan failed when it cannot auto-retry; do it here.
	if _, err := s.Store.PlanSetStatus(plan.ID, store.PlanStatusFailed, "failed"); err != nil {
		t.Fatal(err)
	}

	view := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if view.Code != 200 || !strings.Contains(view.Body.String(), `"canRun":true`) {
		t.Fatalf("a failed step must offer a retry: %d %s", view.Code, view.Body.String())
	}

	// The cause is fixed; retry against a working client.
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/plans/"+plan.ID+"/step/"+step.ID+"/run", map[string]any{})
	if w.Code != 202 {
		t.Fatalf("retry: %d %s", w.Code, w.Body.String())
	}
	// The run is asynchronous; wait for the step to succeed, then the plan
	// resumes.
	waitFor(t, func() bool {
		for _, st := range s.Store.ExternalActionsForPlan(plan.ID) {
			if st.ID == step.ID && store.StepSucceeded(st) {
				return true
			}
		}
		return false
	})
	resumed := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if !strings.Contains(resumed.Body.String(), `"status":"running"`) {
		t.Fatalf("a Run-all plan must resume after a successful retry: %s", resumed.Body.String())
	}
}

// A terminal failure on a manual step run wakes the authoring session, the
// same as the background runner does for a Run-all plan.
func TestManualStepFailureNudgesThePlanSession(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	registerNudgeWorker(t, s, "piso-worker-demo")
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-nudge", "tg-7", "Nudge on failure")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRestart, connection.ID, "Restart api",
		json.RawMessage(`{"applicationUuid":"app-1"}`), "nudge test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	step := s.Store.ExternalActionsForPlan(plan.ID)[0]
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 500, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"message":"boom"}`))}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/plans/"+plan.ID+"/step/"+step.ID+"/run", map[string]any{})
	if w.Code != 202 {
		t.Fatalf("run: %d %s", w.Code, w.Body.String())
	}
	// The run is asynchronous; wait for the failure nudge.
	waitFor(t, func() bool { return len(s.Store.Nudges("piso-worker-demo")) == 1 })
	nudges := s.Store.Nudges("piso-worker-demo")
	if len(nudges) != 1 {
		t.Fatalf("a terminal manual failure must nudge the author: %+v", nudges)
	}
	if !strings.Contains(nudges[0].Text, "failed at step") || !strings.Contains(nudges[0].Text, "boom") {
		t.Fatalf("nudge text = %q", nudges[0].Text)
	}
}

// A succeeded step will not run again, so its declared input must not gate a
// later Run all. The dashboard drops the field for a finished step, so the
// value is no longer supplied with the request.
func TestMissingPlanInputsSkipsSucceededSteps(t *testing.T) {
	done := store.ExternalActionRec{
		ID: "s1", Provider: store.ProviderCoolify, Action: store.ActionRestart,
		Status: "restarted",
		StepInputs: []store.PlanStepInput{
			{Name: "OLD_SECRET", Kind: "secret", Required: true},
		},
	}
	pending := store.ExternalActionRec{
		ID: "s2", Provider: store.ProviderCoolify, Action: store.ActionRestart,
		Status: store.ActionStatusProposed,
		StepInputs: []store.PlanStepInput{
			{Name: "OLD_SECRET", Kind: "secret", Required: true},
		},
	}
	in := planRunInput{Values: map[string]string{"s2.OLD_SECRET": "x"}, Options: map[string]bool{}}
	if missing := missingPlanInputs([]store.ExternalActionRec{done, pending}, in, ""); len(missing) != 0 {
		t.Fatalf("a succeeded step must not gate the run: %v", missing)
	}
}

// A Run-all plan whose last step succeeds must move to complete; the runner
// used to drop out and leave it "running".
func TestRunPlanPassCompletesAPlanWhenAllStepsSucceed(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-complete", "", "Finish a plan")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRestart, connection.ID, "Restart api",
		json.RawMessage(`{"applicationUuid":"app-1"}`), "complete test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.PlanSetRunning(plan.ID); err != nil {
		t.Fatal(err)
	}
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(`{}`))}, nil
	})}
	// The first pass runs the step; the second sees every step succeeded.
	s.runPlanPass(context.Background())
	s.runPlanPass(context.Background())
	got, ok := s.Store.Plan(plan.ID)
	if !ok {
		t.Fatal("plan disappeared")
	}
	if got.Status != store.PlanStatusComplete {
		t.Fatalf("plan status = %q, want %q", got.Status, store.PlanStatusComplete)
	}
}

// A running plan must not offer a runnable step. The plan status is derived, and
// canRun folds that state in, so the page and the runner cannot disagree.
func TestRunningPlanViewHasNoRunnableStep(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-running", "", "Do not double-run")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRestart, connection.ID, "Restart api",
		json.RawMessage(`{"applicationUuid":"app-1"}`), "running test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.PlanSetRunning(plan.ID); err != nil {
		t.Fatal(err)
	}

	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if w.Code != 200 {
		t.Fatalf("get: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"status":"running"`) {
		t.Fatalf("a Run-all plan must read as running: %s", w.Body.String())
	}
	if strings.Contains(w.Body.String(), `"canRun":true`) {
		t.Fatalf("a running plan must not offer a runnable step: %s", w.Body.String())
	}
}

// A Run-all request is refused while a step is in flight, so a double-click
// cannot start a second run. An async step that is approved but not yet
// submitted is in flight; that is the window a second click would race.
func TestRunAllRefusedWhileAStepIsInFlight(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-inflight", "", "One at a time")
	if err != nil {
		t.Fatal(err)
	}
	plan, step, _, err := s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRedeploy, connection.ID, "Redeploy api",
		json.RawMessage(`{"applicationUuid":"a1"}`), "in-flight test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.PlanSetRunning(plan.ID); err != nil {
		t.Fatal(err)
	}
	// An async approval parks the step as approved without touching the
	// provider, so the step is in flight until the next pass submits it.
	approved, err := s.Store.ApproveExternalAction(context.Background(), s.httpClient(), step.ID, step.Revision)
	if err != nil {
		t.Fatalf("approve: %v", err)
	}
	if approved.Status != store.ActionStatusApproved {
		t.Fatalf("an async approval must park the step as approved, got %q", approved.Status)
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/plans/"+plan.ID+"/run-all", map[string]any{})
	if w.Code != 409 {
		t.Fatalf("run-all while a step is in flight: %d %s", w.Code, w.Body.String())
	}
	view := doJSON(t, s.ControlHandler(), "GET", "/api/v1/plans/"+plan.ID, nil)
	if strings.Contains(view.Body.String(), `"canRun":true`) {
		t.Fatalf("an in-flight plan must not offer a runnable step: %s", view.Body.String())
	}
}

// The re-check route is wired and refuses a step that has not failed.
func TestPlanStepRecheckRefusesANonFailedStep(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposePlan(caller, "req-recheck", "", "Re-check a step")
	if err != nil {
		t.Fatal(err)
	}
	plan, _, _, err = s.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionRestart, connection.ID, "Restart api",
		json.RawMessage(`{"applicationUuid":"app-1"}`), "recheck test", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	step := s.Store.ExternalActionsForPlan(plan.ID)[0]
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/plans/"+plan.ID+"/step/"+step.ID+"/recheck", map[string]any{})
	if w.Code != 409 {
		t.Fatalf("a proposed step must not be re-checkable: %d %s", w.Code, w.Body.String())
	}
}

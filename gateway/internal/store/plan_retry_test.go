package store

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"
)

// A step in a plan may be retried by a human after the operator fixes the
// cause, even when the failure was not marked automatically retryable. A
// standalone proposal keeps the old rule: a definite refusal must be
// re-proposed, not replayed.

func retryStep(id, planID string, retryable bool) ExternalActionRec {
	now := time.Now().UTC()
	return ExternalActionRec{
		ID: id, RequestID: "req-" + id, Worker: "piso-worker-demo", Slug: "demo",
		ConnectionID: "conn", Provider: ProviderCoolify, Action: ActionRestart, PlanID: planID,
		Status: ActionStatusFailed, Retryable: retryable, Revision: 1,
		Target:    json.RawMessage(`{"applicationUuid":"app-1"}`),
		CreatedAt: now, UpdatedAt: now,
	}
}

func retryClient() *http.Client {
	return &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonHTTP(200, `{}`), nil
	})}
}

func TestFailedPlanStepIsHumanRetryable(t *testing.T) {
	st := planStore(t)
	step := retryStep("step-plan", "plan-1", false)
	st.state.ExternalActions = append(st.state.ExternalActions, step)
	got, err := st.ApproveExternalAction(context.Background(), retryClient(), step.ID, step.Revision)
	if err != nil {
		t.Fatalf("a failed plan step must be retryable by a human: %v", err)
	}
	if got.Status != (coolifyRestartProvider{}).SuccessStatus() {
		t.Fatalf("status = %q", got.Status)
	}
}

func TestFailedStandaloneNonRetryableIsRefused(t *testing.T) {
	st := planStore(t)
	step := retryStep("step-alone", "", false)
	st.state.ExternalActions = append(st.state.ExternalActions, step)
	if _, err := st.ApproveExternalAction(context.Background(), retryClient(), step.ID, step.Revision); err == nil {
		t.Fatal("a definite standalone refusal must not be re-approved in place")
	}
}

func TestUnknownOutcomeIsNeverRetried(t *testing.T) {
	st := planStore(t)
	step := retryStep("step-unknown", "plan-1", true)
	step.Status = ActionStatusUnknown
	st.state.ExternalActions = append(st.state.ExternalActions, step)
	if _, err := st.ApproveExternalAction(context.Background(), retryClient(), step.ID, step.Revision); err == nil {
		t.Fatal("an unknown outcome must not be retried")
	}
}

// The provider gets a resolved target, but the record keeps the authored
// $input: reference. A resolved secret must never be written back: the plan
// page reads the stored target, so persisting it would show the plaintext and
// hide the inline input.
func TestResolvedPlanTargetIsNotPersisted(t *testing.T) {
	st := planStore(t)
	now := time.Now().UTC()
	step := ExternalActionRec{
		ID: "step-env", RequestID: "req-env", Worker: "piso-worker-demo", Slug: "demo",
		ConnectionID: "conn", Provider: ProviderCoolify, Action: ActionSetEnvMany,
		PlanID: "plan-env", Status: ActionStatusProposed, Revision: 1,
		Target:    json.RawMessage(`{"applications":["app-1"],"envs":[{"key":"SECRET","value":"$input:SECRET"}]}`),
		CreatedAt: now, UpdatedAt: now,
	}
	st.state.ExternalActions = append(st.state.ExternalActions, step)
	st.SetPlanInputs("plan-env", map[string]string{"step-env.SECRET": "hunter2"})
	client := &http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return jsonHTTP(201, `[]`), nil
	})}
	got, err := st.ApproveExternalAction(context.Background(), client, step.ID, step.Revision)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(got.Target), "hunter2") {
		t.Fatalf("the resolved secret was written back: %s", got.Target)
	}
	stored, _ := st.ExternalAction(step.ID)
	if strings.Contains(string(stored.Target), "hunter2") {
		t.Fatalf("the stored target leaked the secret: %s", stored.Target)
	}
	if !strings.Contains(string(stored.Target), "$input:SECRET") {
		t.Fatalf("the authored reference was not preserved: %s", stored.Target)
	}
}

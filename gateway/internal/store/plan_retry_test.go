package store

import (
	"context"
	"encoding/json"
	"net/http"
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

package store

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"
	"time"
)

// planStep builds a stored step for the plan-state tests.
func planStep(id, planID string, order int, status string) ExternalActionRec {
	now := time.Now().UTC()
	return ExternalActionRec{
		ID: id, RequestID: "req-" + id, Worker: "piso-worker-demo", Slug: "demo",
		ConnectionID: "conn", Provider: ProviderCoolify, Action: ActionRestart,
		PlanID: planID, PlanOrder: order, Status: status, Revision: 1,
		Target:    json.RawMessage(`{"applicationUuid":"app-1"}`),
		CreatedAt: now, UpdatedAt: now,
	}
}

// The plan state is derived, so a running plan and a running step cannot
// disagree. A step in flight makes the plan running, and no other step may be
// runnable under it.
func TestDerivePlanStateRunningWhileAStepIsInFlight(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-1", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusSubmitted}
	first := planStep("s1", plan.ID, 0, ActionStatusApproved)
	second := planStep("s2", plan.ID, 1, ActionStatusProposed)
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, first, second)

	state := st.DerivePlanState(plan)
	if state.Status != PlanStatusRunning {
		t.Fatalf("status = %q, want %q", state.Status, PlanStatusRunning)
	}
	if state.InFlightStepID != "s1" {
		t.Fatalf("in-flight step = %q, want s1", state.InFlightStepID)
	}
	if canRun, _ := st.PlanStepCanRun(plan, second); canRun {
		t.Fatal("a step must not be runnable while another step is in flight")
	}
}

func TestPlanStepCanRunWhileRunAllIsActive(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-2", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusRunning, RunAll: true}
	step := planStep("s1", plan.ID, 0, ActionStatusProposed)
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	if canRun, _ := st.PlanStepCanRun(plan, step); canRun {
		t.Fatal("a step must not be runnable while a Run-all is active")
	}
	if state := st.DerivePlanState(plan); state.Status != PlanStatusRunning {
		t.Fatalf("status = %q, want %q", state.Status, PlanStatusRunning)
	}
}

func TestFailedPlanStepRemainsHumanRunnable(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-3", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusFailed, RunAll: true}
	step := planStep("s1", plan.ID, 0, ActionStatusFailed)
	step.Retryable = false
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	if state := st.DerivePlanState(plan); state.Status != PlanStatusFailed {
		t.Fatalf("status = %q, want %q", state.Status, PlanStatusFailed)
	}
	if canRun, _ := st.PlanStepCanRun(plan, step); !canRun {
		t.Fatal("a failed step must stay runnable for a human retry")
	}
}

// A readback mismatch is not a plain failure and is not auto-retried: it reads
// as unverified, and a human confirms it with a re-check.
func TestMismatchStepReadsAsUnverified(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-4", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusRunning, RunAll: true}
	step := planStep("s1", plan.ID, 0, ActionStatusFailed)
	step.Retryable = false
	step.ErrorClass = ActionClassMismatch
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	if got := StepState(step); got != "unverified" {
		t.Fatalf("step state = %q, want unverified", got)
	}
	if state := st.DerivePlanState(plan); state.Status != PlanStatusFailed {
		t.Fatalf("status = %q, want %q", state.Status, PlanStatusFailed)
	}
	if canRun, _ := st.PlanStepCanRun(plan, step); !canRun {
		t.Fatal("an unverified step must stay runnable so a human can re-check it")
	}
}

// A blocked batch run keeps RunAll, so it resumes when the reason clears. The
// old code cleared it and stranded the plan.
func TestBlockedPlanKeepsRunAll(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-5", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusRunning, RunAll: true}
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, planStep("s1", plan.ID, 0, ActionStatusProposed))

	blocked, err := st.PlanSetBlocked(plan.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !blocked.RunAll {
		t.Fatal("a blocked Run-all plan must keep RunAll so it resumes when the reason clears")
	}
}

// A confirmation re-check records success without a second mutation.
type fakeVerifierProvider struct{ confirmed bool }

func (fakeVerifierProvider) Kind() string                   { return "faketest" }
func (fakeVerifierProvider) Action() string                 { return "verify" }
func (fakeVerifierProvider) ConnectionKind() string         { return "faketest" }
func (fakeVerifierProvider) Inline() bool                   { return true }
func (fakeVerifierProvider) Validate(json.RawMessage) error { return nil }
func (fakeVerifierProvider) Revalidate(SecretRec, ExternalActionRec, bool) error {
	return nil
}
func (fakeVerifierProvider) Execute(context.Context, *http.Client, SecretRec, ExternalActionRec, func(string) (string, bool)) (json.RawMessage, error) {
	return nil, nil
}
func (fakeVerifierProvider) Automatic(SecretRec) bool   { return false }
func (fakeVerifierProvider) InProgressStatus() string   { return "working" }
func (fakeVerifierProvider) SuccessStatus() string      { return "done" }
func (fakeVerifierProvider) MaxDuration() time.Duration { return 0 }
func (p fakeVerifierProvider) Verify(context.Context, *http.Client, SecretRec, ExternalActionRec) (bool, error) {
	return p.confirmed, nil
}

func TestPlanStepRecheckConfirmsAMismatch(t *testing.T) {
	st := planStore(t)
	registerActionProvider(fakeVerifierProvider{confirmed: true})
	plan := PlanRec{ID: "plan-6", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusFailed, RunAll: true}
	step := planStep("s1", plan.ID, 0, ActionStatusFailed)
	step.Provider = "faketest"
	step.Action = "verify"
	step.ErrorClass = ActionClassMismatch
	step.Error = "the write could not be confirmed"
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	updated, err := st.PlanStepRecheck(context.Background(), retryClient(), "s1")
	if err != nil {
		t.Fatalf("recheck: %v", err)
	}
	if updated.Status != "done" {
		t.Fatalf("status = %q, want done", updated.Status)
	}
	if updated.Error != "" || updated.ErrorClass != "" {
		t.Fatalf("a confirmed re-check must clear the failure: %+v", updated)
	}
}

func TestPlanStepRecheckRefusesAnUnconfirmedDesiredState(t *testing.T) {
	st := planStore(t)
	registerActionProvider(fakeVerifierProvider{confirmed: false})
	plan := PlanRec{ID: "plan-7", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusFailed, RunAll: true}
	step := planStep("s1", plan.ID, 0, ActionStatusFailed)
	step.Provider = "faketest"
	step.Action = "verify"
	step.ErrorClass = ActionClassMismatch
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	if _, err := st.PlanStepRecheck(context.Background(), retryClient(), "s1"); err == nil {
		t.Fatal("an unconfirmed desired state must not clear the step")
	}
}

// A failed plan may be amended in place when it has stopped and no later step
// has run, so a one-field correction does not force a full re-publish.
func TestFailedPlanCanAmendAStoppedStep(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan := PlanRec{ID: "plan-8", Worker: caller.Name, Slug: "demo", Status: PlanStatusFailed, Version: 3}
	first := planStep("s1", plan.ID, 0, ActionStatusFailed)
	second := planStep("s2", plan.ID, 1, ActionStatusProposed)
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, first, second)

	updated, step, _, err := st.PlanEditStep(caller, plan.ID, plan.Version, "s1", PlanStepPatch{Target: json.RawMessage(`{"applicationUuid":"app-2"}`)})
	if err != nil {
		t.Fatalf("amend: %v", err)
	}
	if updated.LastAction.Action != "step_amend" {
		t.Fatalf("action = %q, want step_amend", updated.LastAction.Action)
	}
	if step.Status != ActionStatusProposed || step.Error != "" {
		t.Fatalf("the amended step must be re-armed: %+v", step)
	}
}

// A later step that already ran makes the earlier step's inputs load-bearing, so
// an amendment must be refused rather than silently invalidating them.
func TestFailedPlanCannotAmendPastALaterStep(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan := PlanRec{ID: "plan-9", Worker: caller.Name, Slug: "demo", Status: PlanStatusFailed, Version: 1}
	first := planStep("s1", plan.ID, 0, ActionStatusFailed)
	second := planStep("s2", plan.ID, 1, ActionStatusFailed)
	second.Status = (coolifyRestartProvider{}).SuccessStatus()
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, first, second)

	if _, _, _, err := st.PlanEditStep(caller, plan.ID, plan.Version, "s1", PlanStepPatch{Target: json.RawMessage(`{"applicationUuid":"app-2"}`)}); err == nil {
		t.Fatal("amending a step whose later step already ran must be refused")
	}
}

// A manual (non-Run-all) plan with a failed step must read failed, not submitted.
// The step failed, and no runner will retry it on its own.
func TestManualPlanWithAFailedStepReadsFailed(t *testing.T) {
	st := planStore(t)
	plan := PlanRec{ID: "plan-10", Worker: "piso-worker-demo", Slug: "demo", Status: PlanStatusSubmitted}
	step := planStep("s1", plan.ID, 0, ActionStatusFailed)
	step.Retryable = true
	st.state.Plans = append(st.state.Plans, plan)
	st.state.ExternalActions = append(st.state.ExternalActions, step)

	if state := st.DerivePlanState(plan); state.Status != PlanStatusFailed {
		t.Fatalf("status = %q, want %q", state.Status, PlanStatusFailed)
	}
}

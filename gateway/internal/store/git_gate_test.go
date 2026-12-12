package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/gitaccess"
)

func gitGateFixture(t *testing.T) (gitWaitMergeProvider, SecretRec, ExternalActionRec) {
	t.Helper()
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &cfg, Value: "tok"}
	rec := ExternalActionRec{
		Provider: ProviderGit,
		Action:   ActionWaitMerge,
		Target:   json.RawMessage(`{"repository":"org/app","branch":"main"}`),
	}
	return gitWaitMergeProvider{}, secret, rec
}

func branchClient(head *string) *http.Client {
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: 200,
			Body:       io.NopCloser(strings.NewReader(`{"commit":{"id":"` + *head + `"}}`)),
			Header:     http.Header{},
		}, nil
	})}
}

func TestGitWaitMergeGatePollsUntilBranchMoves(t *testing.T) {
	p, secret, rec := gitGateFixture(t)
	if !p.Gate() {
		t.Fatal("the merge gate must mark itself a gate")
	}
	if err := p.Validate(rec.Target); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	if err := p.Validate(json.RawMessage(`{"repository":"org/app","branch":""}`)); err == nil {
		t.Fatal("an empty branch was accepted")
	}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("a read-only gate must not require approval: %v", err)
	}
	head := "base1"
	client := branchClient(&head)
	handle, err := p.Submit(context.Background(), client, secret, rec)
	if err != nil {
		t.Fatalf("submit: %v", err)
	}
	state, err := p.Poll(context.Background(), client, secret, rec, handle)
	if err != nil || !state.Running {
		t.Fatalf("unchanged branch must keep waiting: %+v err=%v", state, err)
	}
	head = "merged2"
	state, err = p.Poll(context.Background(), client, secret, rec, handle)
	if err != nil || state.Running || state.Failed {
		t.Fatalf("a moved branch must succeed: %+v err=%v", state, err)
	}
	var result map[string]any
	if err := json.Unmarshal(state.Result, &result); err != nil {
		t.Fatalf("result not readable: %v", err)
	}
	if result["commit"] != "merged2" || result["repository"] != "org/app" {
		t.Fatalf("result missing the merged commit: %v", result)
	}
}

func TestGitWaitMergeGateFailsAtDeadline(t *testing.T) {
	p, secret, rec := gitGateFixture(t)
	head := "base1"
	client := branchClient(&head)
	past, _ := json.Marshal(gitWaitMergeHandle{
		Repository: "org/app", Branch: "main", Base: "base1",
		Deadline: time.Now().Add(-time.Minute),
	})
	state, err := p.Poll(context.Background(), client, secret, rec, past)
	if err != nil || state.Running || !state.Failed {
		t.Fatalf("a past deadline must fail the gate: %+v err=%v", state, err)
	}
}

func TestGitWaitMergeGateMissingBranchKeepsWaiting(t *testing.T) {
	p, secret, rec := gitGateFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	handle, err := p.Submit(context.Background(), client, secret, rec)
	if err != nil {
		t.Fatalf("a missing branch at submit must not fail: %v", err)
	}
	state, err := p.Poll(context.Background(), client, secret, rec, handle)
	if err != nil || !state.Running {
		t.Fatalf("a missing branch must keep waiting: %+v err=%v", state, err)
	}
}

func TestGitWaitMergeGateRunsThroughExecutor(t *testing.T) {
	st := planStore(t)
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	if err := st.AddSecret(SecretRec{
		ID: "git", Kind: gitaccess.Kind, Git: &cfg, Value: "tok",
		Workers: []string{"demo"}, Placeholder: "piso_git_x", EnvKey: "TEA_TOKEN",
	}); err != nil {
		t.Fatal(err)
	}
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	head := "base1"
	client := branchClient(&head)
	ctx := context.Background()
	step, created, err := st.ProposeExternalAction(caller, ProviderGit, ActionWaitMerge, "req-gate", "git",
		json.RawMessage(`{"repository":"org/app","branch":"main"}`), "gate")
	if err != nil || !created {
		t.Fatalf("propose created=%v err=%v", created, err)
	}
	approved, err := st.ApproveExternalAction(ctx, client, step.ID, step.Revision)
	if err != nil || approved.Status != ActionStatusApproved {
		t.Fatalf("approve=%+v err=%v", approved, err)
	}
	// Advance submits the gate, then polls it. The executor drives this on its
	// tick; here it is called directly.
	if _, err := st.AdvanceExternalAction(ctx, client, step.ID); err != nil {
		t.Fatalf("submit: %v", err)
	}
	rec, _ := st.ExternalAction(step.ID)
	if rec.Status != "waiting" {
		t.Fatalf("submitted gate status = %q, want waiting", rec.Status)
	}
	done, err := st.AdvanceExternalAction(ctx, client, step.ID)
	if err != nil || done {
		t.Fatalf("unchanged branch must keep polling: done=%v err=%v", done, err)
	}
	head = "merged2"
	done, err = st.AdvanceExternalAction(ctx, client, step.ID)
	if err != nil || !done {
		t.Fatalf("moved branch must finish: done=%v err=%v", done, err)
	}
	rec, _ = st.ExternalAction(step.ID)
	if rec.Status != "merged" {
		t.Fatalf("terminal gate status = %q, want merged", rec.Status)
	}
	var result map[string]any
	if err := json.Unmarshal(rec.Result, &result); err != nil {
		t.Fatalf("gate result not readable: %v", err)
	}
	if result["commit"] != "merged2" {
		t.Fatalf("gate result missing the merged commit: %v", result)
	}
}

func TestGateWaitingAndPlanStatus(t *testing.T) {
	st := planStore(t)
	rec := ExternalActionRec{
		PlanID: "plan_x", Provider: ProviderGit, Action: ActionWaitMerge,
		Status: gitWaitMergeProvider{}.InProgressStatus(),
	}
	if !GateWaiting(rec) {
		t.Fatal("an in-progress gate must read as waiting")
	}
	rec.Status = ActionStatusApproved
	if GateWaiting(rec) {
		t.Fatal("an approved gate is not yet waiting")
	}
	// A non-gate step never reads as waiting.
	rec.Provider, rec.Action = ProviderCoolify, ActionDeploy
	rec.Status = "deploying"
	if GateWaiting(rec) {
		t.Fatal("a mutation must not read as a gate")
	}

	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "p-status", "", "Release gate")
	if err != nil {
		t.Fatalf("propose: %v", err)
	}
	if _, err := st.PlanSetStatus(plan.ID, PlanStatusRunning, "run_all"); err != nil {
		t.Fatalf("run: %v", err)
	}
	waiting, err := st.PlanSetWaiting(plan.ID)
	if err != nil || waiting.Status != PlanStatusWaiting {
		t.Fatalf("waiting=%+v err=%v", waiting, err)
	}
	// A second call is a no-op, so polling does not churn the version fence.
	again, err := st.PlanSetWaiting(plan.ID)
	if err != nil || again.Version != waiting.Version {
		t.Fatalf("repeat waiting bumped the version: %d -> %d", waiting.Version, again.Version)
	}
	resumed, err := st.PlanSetResumed(plan.ID)
	if err != nil || resumed.Status != PlanStatusRunning {
		t.Fatalf("resumed=%+v err=%v", resumed, err)
	}
}

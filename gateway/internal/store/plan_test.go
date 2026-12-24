package store

import (
	"encoding/json"
	"strings"
	"testing"

	"piso/gateway/internal/gitaccess"
)

// One smoke test for the generic plan: a step reference resolves from an
// earlier step's result, and the plan can be submitted. The full matrix is
// deferred.
func TestPlanStepReferenceAndSubmit(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, created, err := st.ProposePlan(caller, "p1", "", "Deploy acme")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if plan.Title != "Deploy acme" {
		t.Fatalf("title = %q", plan.Title)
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

func TestPlanTitleRequiredAndVersionFenced(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	if _, _, err := st.ProposePlan(caller, "no-title", "", "  "); err == nil {
		t.Fatal("an empty title was accepted")
	}
	plan, _, err := st.ProposePlan(caller, "title-1", "", "First name")
	if err != nil {
		t.Fatal(err)
	}
	updated, conflict, err := st.PlanSetTitle(caller, plan.ID, plan.Version, "Second name")
	if err != nil || conflict || updated.Title != "Second name" {
		t.Fatalf("set title: updated=%+v conflict=%v err=%v", updated, conflict, err)
	}
	if _, conflict, err := st.PlanSetTitle(caller, plan.ID, plan.Version, "Stale name"); err != nil || !conflict {
		t.Fatalf("stale write conflict=%v err=%v", conflict, err)
	}
}

// A draft may run: the human's Run is the approval, and starting freezes the
// plan against further worker edits.
func TestDraftPlanCanRun(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "run-draft", "", "Run a draft")
	if err != nil {
		t.Fatal(err)
	}
	running, err := st.PlanSetRunning(plan.ID)
	if err != nil {
		t.Fatalf("draft run refused: %v", err)
	}
	if running.Status != PlanStatusRunning || !running.RunAll {
		t.Fatalf("plan did not start: %+v", running)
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

func TestRedactStepTargetMasksSecretsAndKeepsPlainValues(t *testing.T) {
	raw := json.RawMessage(`{"name":"app","dockerComposeRaw":"services:\n  db:\n    image: postgres","envs":[{"key":"DB_URL","value":"postgres://user:pw@db/app"},{"key":"DB_PASSWORD","value":"hunter2"},{"key":"REF","value":"$secret:s1.accessKeyId"}]}`)
	red := RedactStepTarget(raw, map[string]bool{"DB_PASSWORD": true})
	if strings.Contains(string(red), "hunter2") {
		t.Fatal("a declared secret leaked from a target")
	}
	if !strings.Contains(string(red), "postgres://user:pw@db/app") {
		t.Fatal("a non-secret value was masked")
	}
	if !strings.Contains(string(red), "image: postgres") {
		t.Fatal("the compose document was dropped")
	}
	if !strings.Contains(string(red), "$secret:s1.accessKeyId") {
		t.Fatal("a reference was masked")
	}
}

func TestStepSecretNamesOnlySecretInputsAndOutputs(t *testing.T) {
	rec := ExternalActionRec{
		StepInputs: []PlanStepInput{
			{Name: "POSTGRES_PASSWORD", Kind: "secret"},
			{Name: "POSTGRES_DB", Kind: "text"},
		},
		StepOutputs: []PlanStepOutput{{Name: "accessKeyId", Secret: true}},
	}
	names := StepSecretNames(rec)
	if !names["POSTGRES_PASSWORD"] || !names["accessKeyId"] {
		t.Fatalf("secret names missing: %v", names)
	}
	if names["POSTGRES_DB"] {
		t.Fatalf("a plain input was marked secret: %v", names)
	}
}

// The exact set_env_many shape: one declared secret input, three plain env
// values. Only the secret may hide; the plain literals must show.
func TestRedactStepTargetKeepsPlainEnvValues(t *testing.T) {
	rec := ExternalActionRec{
		StepInputs: []PlanStepInput{{Name: "POSTGRES_PASSWORD", Kind: "secret", Required: true}},
		Target: json.RawMessage(`{"applications":["app-1"],"envs":[` +
			`{"key":"POSTGRES_DB","value":"technocore"},` +
			`{"key":"POSTGRES_USER","value":"technocore"},` +
			`{"key":"POSTGRES_PASSWORD","value":"resolved-secret"},` +
			`{"key":"DB_BIND_IP","value":"10.0.0.5"}]}`),
	}
	red := RedactStepTarget(rec.Target, StepSecretNames(rec))
	if strings.Contains(string(red), "resolved-secret") {
		t.Fatal("the declared secret leaked")
	}
	for _, want := range []string{"technocore", "10.0.0.5"} {
		if !strings.Contains(string(red), want) {
			t.Fatalf("a plain env value was masked: %s", red)
		}
	}
}

// A read-modify-write that sends the masked target back must be refused, and a
// stored masked target must not be sent to a provider.
func TestRedactionMarkerIsRefusedAsATarget(t *testing.T) {
	if !TargetHasRedactionSentinel(json.RawMessage(`{"envs":[{"key":"X","value":"••••••"}]}`)) {
		t.Fatal("helper missed the redaction marker")
	}
	if TargetHasRedactionSentinel(json.RawMessage(`{"envs":[{"key":"X","value":"plain"}]}`)) {
		t.Fatal("helper flagged a plain value")
	}
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "req-masked", "", "Masked")
	if err != nil {
		t.Fatal(err)
	}
	_, _, _, err = st.PlanAddStep(caller, plan.ID, plan.Version,
		ProviderCoolify, ActionSetEnvMany, "conn", "Set env",
		json.RawMessage(`{"applications":["app-1"],"envs":[{"key":"POSTGRES_DB","value":"••••••"}]}`),
		"masked", []PlanStepInput{{Name: "POSTGRES_PASSWORD", Kind: "secret"}}, nil)
	if err == nil {
		t.Fatal("a target with the redaction marker was accepted")
	}
	// A record that already holds the marker is not runnable, so the plan page
	// can say why instead of sending the masked value to a provider.
	masked := ExternalActionRec{
		ID: "masked", RequestID: "req-masked-step", Worker: "piso-worker-demo", Slug: "demo",
		ConnectionID: "conn", Provider: ProviderCoolify, Action: ActionSetEnvMany,
		PlanID: "plan-masked", Status: ActionStatusProposed, Revision: 1,
		Target: json.RawMessage(`{"applications":["app-1"],"envs":[{"key":"POSTGRES_DB","value":"••••••"}]}`),
	}
	st.mu.Lock()
	st.state.ExternalActions = append(st.state.ExternalActions, masked)
	st.mu.Unlock()
	if ready, reason := st.PlanStepReadiness(masked); ready || !strings.Contains(reason, "redaction marker") {
		t.Fatalf("a masked step read as ready: ready=%v reason=%q", ready, reason)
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

// The dashboard keys a supplied value by "<stepId>.<name>" so two steps may
// declare the same input name. The bare-name lookup is a fallback.
func TestPlanInputReferenceUsesStepQualifiedKey(t *testing.T) {
	st := planStore(t)
	st.SetPlanInputs("plan_x", map[string]string{"s1.DB": "postgres://qualified"})
	rec := ExternalActionRec{ID: "s1", PlanID: "plan_x", Target: json.RawMessage(`{"value":"$input:DB"}`)}
	var got map[string]any
	if err := json.Unmarshal(st.resolvePlanAction(rec).Target, &got); err != nil {
		t.Fatal(err)
	}
	if got["value"] != "postgres://qualified" {
		t.Fatalf("qualified input not resolved: %v", got["value"])
	}
}

func TestGitActionsSecretsValidateAndRaw(t *testing.T) {
	p := gitActionsSecretsProvider{}
	ref := json.RawMessage(`{"repository":"$step:s1.name","secrets":[{"name":"NPM_TOKEN","value":"$input:NPM_TOKEN"}]}`)
	if err := p.Validate(ref); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
	if err := p.ValidateRawTarget(ref); err != nil {
		t.Fatalf("valid raw target refused: %v", err)
	}
	// Validate runs on the resolved target at execute time, so a literal is
	// allowed there; the raw check is what refuses it at proposal time.
	literal := json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"NPM_TOKEN","value":"plaintext"}]}`)
	if err := p.Validate(literal); err != nil {
		t.Fatalf("resolved target refused: %v", err)
	}
	if err := p.ValidateRawTarget(literal); err == nil {
		t.Fatal("a plaintext value was accepted at proposal time")
	}
	// A $step: value is an earlier step's public result, so the raw check
	// accepts it. A genuinely secret value uses $input: or $secret:.
	stepRef := json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"NEXT_PUBLIC_SENTRY_DSN","value":"$step:gt.dsn"}]}`)
	if err := p.ValidateRawTarget(stepRef); err != nil {
		t.Fatalf("a $step: value was refused: %v", err)
	}
	dup := json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"K","value":"$input:K"},{"name":"K","value":"$input:K"}]}`)
	if err := p.Validate(dup); err == nil {
		t.Fatal("a duplicate secret name was accepted")
	}
	noRepo := json.RawMessage(`{"secrets":[{"name":"K","value":"$input:K"}]}`)
	if err := p.Validate(noRepo); err == nil {
		t.Fatal("a missing repository was accepted")
	}
}

func TestGitActionsSecretsRequiresConnectionGrant(t *testing.T) {
	p := gitActionsSecretsProvider{}
	secret := SecretRec{Kind: gitaccess.Kind, Git: &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}}
	if err := p.Revalidate(secret, ExternalActionRec{}, true); err == nil {
		t.Fatal("the connection grant was not required")
	}
	secret.Git.AllowActionsSecrets = true
	if err := p.Revalidate(secret, ExternalActionRec{}, true); err != nil {
		t.Fatalf("a granted connection was refused: %v", err)
	}
}

// The plan page must show the grant refusal before a human clicks Run. The
// execution-time Revalidate error is only logged, so without Ready the page
// shows a blocked plan with no reason.
func TestGitActionsReadyReportsTheGrant(t *testing.T) {
	without := SecretRec{Kind: gitaccess.Kind, Git: &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}}
	if ready, reason := (gitActionsSecretsProvider{}).Ready(without, ExternalActionRec{}, nil); ready || !strings.Contains(reason, "Actions secrets") {
		t.Fatalf("secrets Ready = %v, %q", ready, reason)
	}
	if ready, reason := (gitActionsVariablesProvider{}).Ready(without, ExternalActionRec{}, nil); ready || !strings.Contains(reason, "Actions variables") {
		t.Fatalf("variables Ready = %v, %q", ready, reason)
	}
	granted := SecretRec{Kind: gitaccess.Kind, Git: &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test", AllowActionsSecrets: true, AllowActionsVariables: true}}
	if ready, reason := (gitActionsSecretsProvider{}).Ready(granted, ExternalActionRec{}, nil); !ready {
		t.Fatalf("granted secrets Ready = false: %q", reason)
	}
	if ready, reason := (gitActionsVariablesProvider{}).Ready(granted, ExternalActionRec{}, nil); !ready {
		t.Fatalf("granted variables Ready = false: %q", reason)
	}
}

// A connection the worker is not scoped to passes SecretByID but fails at
// execution. Readiness must catch it, so the page names the reason.
func TestPlanStepReadinessNamesAnUnassignedConnection(t *testing.T) {
	st := planStore(t)
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test", AllowActionsSecrets: true}
	if err := st.AddSecret(SecretRec{ID: "git-other", Kind: gitaccess.Kind, Git: &cfg, Value: "tok", Workers: []string{"other"}}); err != nil {
		t.Fatal(err)
	}
	step := ExternalActionRec{
		ID: "s1", PlanID: "plan_x", Provider: ProviderGit, Action: ActionSetActionsSecrets,
		ConnectionID: "git-other", Slug: "demo",
		Target: json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"K","value":"$input:K"}]}`),
	}
	ready, reason := st.PlanStepReadiness(step)
	if ready || !strings.Contains(reason, "not assigned") {
		t.Fatalf("ready=%v reason=%q", ready, reason)
	}
}

// The step-run route re-checks the execution-time conditions synchronously, so
// a missing grant is an error the page shows instead of a run that starts and
// refuses silently.
func TestPlanStepPreflightReturnsTheGrantRefusal(t *testing.T) {
	st := planStore(t)
	cfg := gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}
	if err := st.AddSecret(SecretRec{ID: "git", Kind: gitaccess.Kind, Git: &cfg, Value: "tok", Workers: []string{"demo"}}); err != nil {
		t.Fatal(err)
	}
	step := ExternalActionRec{
		ID: "s1", RequestID: "req-s1", Worker: "piso-worker-demo", Slug: "demo",
		ConnectionID: "git", Provider: ProviderGit, Action: ActionSetActionsSecrets,
		Status: ActionStatusProposed, Revision: 1,
		Target: json.RawMessage(`{"repository":"acme/app","secrets":[{"name":"K","value":"$input:K"}]}`),
	}
	st.state.ExternalActions = append(st.state.ExternalActions, step)
	err := st.PlanStepPreflight(step.ID, step.Revision)
	if err == nil || !strings.Contains(err.Error(), "Actions secrets") {
		t.Fatalf("preflight = %v", err)
	}
}

// An edit keeps the step id and position, so a later $step: reference still
// resolves, and it bumps the revision so an earlier approval cannot run.
func TestPlanEditStepKeepsIdentityAndBumpsRevision(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "edit-1", "", "Deploy acme")
	if err != nil {
		t.Fatal(err)
	}
	plan, step, _, err := st.PlanAddStep(caller, plan.ID, plan.Version,
		ProviderCoolify, ActionCreateProject, "conn", "Create project",
		json.RawMessage(`{"name":"acme"}`), "test step", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	title := "Create the acme project"
	inputs := []PlanStepInput{{Name: "TOKEN", Kind: "secret", Required: true}}
	updated, edited, conflict, err := st.PlanEditStep(caller, plan.ID, plan.Version, step.ID, PlanStepPatch{
		Title: &title, Target: json.RawMessage(`{"name":"acme-2"}`), Inputs: &inputs,
	})
	if err != nil || conflict {
		t.Fatalf("edit conflict=%v err=%v", conflict, err)
	}
	if edited.ID != step.ID || edited.PlanOrder != step.PlanOrder || edited.PlanID != plan.ID {
		t.Fatalf("identity changed: %+v", edited)
	}
	if edited.StepTitle != title || edited.Revision != step.Revision+1 || edited.Approved {
		t.Fatalf("edit not applied: %+v", edited)
	}
	if len(edited.StepInputs) != 1 || edited.StepInputs[0].Name != "TOKEN" {
		t.Fatalf("inputs not replaced: %+v", edited.StepInputs)
	}
	var target map[string]any
	if err := json.Unmarshal(edited.Target, &target); err != nil || target["name"] != "acme-2" {
		t.Fatalf("target not replaced: %s", edited.Target)
	}
	if updated.Version != plan.Version+1 || updated.LastAction.Action != "step_edit" {
		t.Fatalf("plan not advanced: %+v", updated.LastAction)
	}
}

func TestPlanEditStepRefusesForeignFinishedAndStale(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "edit-2", "", "Deploy acme")
	if err != nil {
		t.Fatal(err)
	}
	plan, step, _, err := st.PlanAddStep(caller, plan.ID, plan.Version,
		ProviderCoolify, ActionCreateProject, "conn", "Create project",
		json.RawMessage(`{"name":"acme"}`), "test step", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	// A foreign worker sees nothing.
	other := WorkerRec{Name: "piso-worker-other", Slug: "other"}
	if _, _, _, err := st.PlanEditStep(other, plan.ID, plan.Version, step.ID, PlanStepPatch{Target: json.RawMessage(`{"name":"x"}`)}); err == nil {
		t.Fatal("a foreign worker edited a plan")
	}
	// A stale version is a conflict, not an edit.
	if _, _, conflict, err := st.PlanEditStep(caller, plan.ID, plan.Version-1, step.ID, PlanStepPatch{Target: json.RawMessage(`{"name":"x"}`)}); err != nil || !conflict {
		t.Fatalf("stale edit conflict=%v err=%v", conflict, err)
	}
	// A step that has run is not editable.
	st.mu.Lock()
	if j := st.actionIndexLocked(step.ID); j >= 0 {
		st.state.ExternalActions[j].Status = "project_created"
	}
	st.mu.Unlock()
	if _, _, _, err := st.PlanEditStep(caller, plan.ID, plan.Version, step.ID, PlanStepPatch{Target: json.RawMessage(`{"name":"x"}`)}); err == nil {
		t.Fatal("a finished step was edited")
	}
}

func TestPlanWithdrawDeletesPlanAndIsVersionFenced(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "withdraw-1", "", "Deploy acme")
	if err != nil {
		t.Fatal(err)
	}
	plan, step, _, err := st.PlanAddStep(caller, plan.ID, plan.Version,
		ProviderCoolify, ActionCreateProject, "conn", "Create project",
		json.RawMessage(`{"name":"acme"}`), "test step", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, conflict, err := st.PlanWithdraw(caller, plan.ID, plan.Version-1); err != nil || !conflict {
		t.Fatalf("stale withdraw conflict=%v err=%v", conflict, err)
	}
	if _, conflict, err := st.PlanWithdraw(caller, plan.ID, plan.Version); err != nil || conflict {
		t.Fatalf("withdraw conflict=%v err=%v", conflict, err)
	}
	if _, ok := st.Plan(plan.ID); ok {
		t.Fatal("plan still present after withdraw")
	}
	if _, ok := st.ExternalAction(step.ID); ok {
		t.Fatal("step still present after withdraw")
	}
}

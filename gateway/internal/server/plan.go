package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"piso/gateway/internal/store"
)

// Multi-connector plans. The agent authors steps through the MCP tools; the
// dashboard page runs them one at a time or as a batch. Secret values are
// supplied with the run request and held in memory only; a read never returns
// them.

type planView struct {
	ID         string           `json:"id"`
	Title      string           `json:"title,omitempty"`
	Worker     string           `json:"worker"`
	Slug       string           `json:"slug"`
	Status     string           `json:"status"`
	Version    int              `json:"version"`
	Steps      []planStepView   `json:"steps"`
	AllDone    bool             `json:"allDone"`
	LastAction store.PlanAction `json:"lastAction,omitempty"`
}

type planStepView struct {
	ID       string `json:"id"`
	Provider string `json:"provider"`
	Action   string `json:"action"`
	Title    string `json:"title"`
	Order    int    `json:"order"`
	State    string `json:"state"`
	// Phase is the provider's own status label (creating_compose, deploying, …)
	// so the page can show what is happening, not just "running".
	Phase     string                 `json:"phase,omitempty"`
	Reason    string                 `json:"reason,omitempty"`
	Error     string                 `json:"error,omitempty"`
	Retryable bool                   `json:"retryable,omitempty"`
	CanRun    bool                   `json:"canRun"`
	Inputs    []store.PlanStepInput  `json:"inputs,omitempty"`
	Outputs   []store.PlanStepOutput `json:"outputs,omitempty"`
	// Target is the authored payload. It is what the plan page shows under the
	// step; the stored target is unchanged and is what execution sends. Literal
	// values are shown as authored, so a value that must not appear on the page
	// uses a $input: or $secret: reference instead.
	Target json.RawMessage `json:"target,omitempty"`
	Result json.RawMessage `json:"result,omitempty"`
}

func (s *Server) planView(plan store.PlanRec) planView {
	steps := s.Store.ExternalActionsForPlan(plan.ID)
	derived := s.Store.DerivePlanStateFor(plan, steps)
	view := planView{
		ID: plan.ID, Title: plan.Title, Worker: plan.Worker, Slug: plan.Slug, Status: derived.Status,
		Version: plan.Version, Steps: []planStepView{}, AllDone: s.Store.PlanAllDone(plan),
		LastAction: plan.LastAction,
	}
	for _, st := range steps {
		state := store.StepState(st)
		// The plan-level state is folded into canRun, so a step button is never
		// enabled while the plan is running or another step is in flight. The
		// server refuses the same runs, so the page and the API agree.
		canRun, reason := s.Store.PlanStepCanRun(plan, st)
		view.Steps = append(view.Steps, planStepView{
			ID: st.ID, Provider: st.Provider, Action: st.Action, Title: st.StepTitle,
			Order: st.PlanOrder, State: state, Phase: st.Status, Reason: reason, Error: st.Error,
			Retryable: st.Retryable, CanRun: canRun,
			Inputs: st.StepInputs, Outputs: st.StepOutputs,
			Target: store.RedactStepTarget(st.Target, store.StepSecretNames(st)), Result: store.RedactStepResult(st.Result),
		})
	}
	return view
}

func (s *Server) registerPlan(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/plans", func(w http.ResponseWriter, r *http.Request) {
		out := []planView{}
		for _, plan := range s.Store.Plans() {
			out = append(out, s.planView(plan))
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /api/v1/plans/{id}", func(w http.ResponseWriter, r *http.Request) {
		plan, ok := s.Store.Plan(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "plan not found"})
			return
		}
		writeJSON(w, 200, s.planView(plan))
	})
	mux.HandleFunc("POST /api/v1/plans/{id}/run-all", s.handlePlanRunAll)
	mux.HandleFunc("POST /api/v1/plans/{id}/step/{stepID}/run", s.handlePlanRunStep)
	mux.HandleFunc("POST /api/v1/plans/{id}/step/{stepID}/recheck", s.handlePlanStepRecheck)
	mux.HandleFunc("POST /api/v1/plans/{id}/complete", s.handlePlanComplete)
	mux.HandleFunc("POST /api/v1/plans/{id}/reject", s.handlePlanReject)
}

type planRunInput struct {
	Values  map[string]string `json:"values"`
	Options map[string]bool   `json:"options"`
}

func decodePlanRun(w http.ResponseWriter, r *http.Request) (planRunInput, bool) {
	var in planRunInput
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid run request"})
		return in, false
	}
	if in.Values == nil {
		in.Values = map[string]string{}
	}
	if in.Options == nil {
		in.Options = map[string]bool{}
	}
	return in, true
}

// missingPlanInputs lists every required input not supplied. A key is
// "<stepID>.<name>". This is the server-side half of the Run-all gate.
func missingPlanInputs(steps []store.ExternalActionRec, in planRunInput, only string) []string {
	missing := []string{}
	for _, st := range steps {
		if only != "" && st.ID != only {
			continue
		}
		// A step that already succeeded will not run again. Its declared
		// inputs are already satisfied and must not gate the run.
		if store.StepSucceeded(st) {
			continue
		}
		for _, inp := range st.StepInputs {
			if !inp.Required {
				continue
			}
			key := st.ID + "." + inp.Name
			if inp.Kind == "option" {
				if !in.Options[key] {
					missing = append(missing, key)
				}
			} else if strings.TrimSpace(in.Values[key]) == "" {
				missing = append(missing, key)
			}
		}
	}
	return missing
}

func (s *Server) handlePlanRunAll(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	plan, ok := s.Store.Plan(id)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "plan not found"})
		return
	}
	in, ok := decodePlanRun(w, r)
	if !ok {
		return
	}
	steps := s.Store.ExternalActionsForPlan(id)
	if inFlight, busy := s.Store.PlanInFlight(steps); busy {
		writeJSON(w, 409, map[string]string{"error": "a step is already running: " + store.StepLabel(inFlight)})
		return
	}
	if missing := missingPlanInputs(steps, in, ""); len(missing) > 0 {
		writeJSON(w, 400, map[string]any{"error": "supply every required input before Run all", "missing": missing})
		return
	}
	s.Store.SetPlanInputs(id, in.Values)
	updated, err := s.Store.PlanSetRunning(id)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	_ = plan
	writeJSON(w, 200, s.planView(updated))
}

func (s *Server) handlePlanRunStep(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	stepID := r.PathValue("stepID")
	plan, found := s.Store.Plan(id)
	if !found {
		writeJSON(w, 404, map[string]string{"error": "plan not found"})
		return
	}
	in, ok := decodePlanRun(w, r)
	if !ok {
		return
	}
	var step store.ExternalActionRec
	stepFound := false
	for _, st := range s.Store.ExternalActionsForPlan(id) {
		if st.ID == stepID {
			step = st
			stepFound = true
			break
		}
	}
	if !stepFound {
		writeJSON(w, 404, map[string]string{"error": "step not found"})
		return
	}
	if missing := missingPlanInputs([]store.ExternalActionRec{step}, in, stepID); len(missing) > 0 {
		writeJSON(w, 400, map[string]any{"error": "supply this step's required inputs first", "missing": missing})
		return
	}
	s.Store.SetPlanInputs(id, in.Values)
	canRun, reason := s.Store.PlanStepCanRun(plan, step)
	if !canRun {
		writeJSON(w, 409, map[string]string{"error": reason})
		return
	}
	// Re-check the execution-time conditions synchronously, so a connection the
	// worker is not scoped to, or a missing grant, is an error the page shows
	// instead of a run that starts and refuses silently.
	if err := s.Store.PlanStepPreflight(step.ID, step.Revision); err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	// Run asynchronously and return 202, so the page polls for progress instead
	// of holding the request open for the whole step. The store marks the step
	// in progress before the side effect, so a poll sees the running state.
	runStep := step
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
		defer cancel()
		approved, err := s.Store.ApproveExternalAction(ctx, s.httpClient(), runStep.ID, runStep.Revision)
		if err != nil {
			log.Printf("plan %s step %s: run: %v", id, runStep.ID, err)
			// The run was refused before the provider ran. Put the reason on the
			// step, or the page would show an unchanged pending step and nothing
			// else.
			s.Store.PlanStepRefused(runStep.ID, err.Error())
			return
		}
		// Retrying a step in a Run-all plan resumes it so the remaining steps
		// continue. A step-by-step plan is left where it is. A retry that fails
		// again (an inline provider that returns to failed) does not resume.
		updated, _ := s.Store.Plan(id)
		if approved.Status != store.ActionStatusFailed && plan.RunAll && updated.Status == store.PlanStatusFailed {
			if resumed, err := s.Store.PlanSetResumed(id); err == nil {
				updated = resumed
			}
		}
		// A terminal failure on a manual run wakes the authoring session.
		switch {
		case approved.Status == store.ActionStatusUnknown:
			s.nudgePlanFailure(plan, approved, "the outcome is unknown: "+approved.Error)
		case approved.Status == store.ActionStatusFailed && !approved.Retryable:
			s.nudgePlanFailure(plan, approved, approved.Error)
		}
	}()
	writeJSON(w, 202, s.planView(plan))
}

// handlePlanStepRecheck confirms a failed step's desired state against the
// provider without repeating the write, then records success. It is how a
// readback mismatch is cleared: the write may already have landed, so a repeat
// would be a second mutation.
func (s *Server) handlePlanStepRecheck(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	stepID := r.PathValue("stepID")
	if _, ok := s.Store.Plan(id); !ok {
		writeJSON(w, 404, map[string]string{"error": "plan not found"})
		return
	}
	stepFound := false
	for _, st := range s.Store.ExternalActionsForPlan(id) {
		if st.ID == stepID {
			stepFound = true
			break
		}
	}
	if !stepFound {
		writeJSON(w, 404, map[string]string{"error": "step not found"})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 60*time.Second)
	defer cancel()
	if _, err := s.Store.PlanStepRecheck(ctx, s.httpClient(), stepID); err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	// Re-read, so the view reflects the confirmed step and any resume.
	plan, _ := s.Store.Plan(id)
	writeJSON(w, 200, s.planView(plan))
}

func (s *Server) handlePlanComplete(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	plan, ok := s.Store.Plan(id)
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "plan not found"})
		return
	}
	if !s.Store.PlanAllDone(plan) {
		writeJSON(w, 409, map[string]string{"error": "every step must finish before the plan can complete"})
		return
	}
	updated, err := s.Store.PlanComplete(id)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, s.planView(updated))
}

func (s *Server) handlePlanReject(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if _, err := s.Store.PlanReject(id); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"deleted": true, "redirect": "#/tasks"})
}

// nudgePlanFailure wakes the session that authored a failed plan with the
// failing step and its error, which carries the bounded provider detail (for
// example a CI log tail). It is idempotent by plan id and step revision, so a
// second pass does not enqueue twice.
func (s *Server) nudgePlanFailure(plan store.PlanRec, step store.ExternalActionRec, reason string) {
	if plan.Session == "" || plan.Worker == "" {
		return
	}
	label := step.StepTitle
	if label == "" {
		label = step.Action
	}
	if label == "" {
		label = step.ID
	}
	text := fmt.Sprintf("Plan %s failed at step %q: %s", plan.ID, label, strings.TrimSpace(reason))
	id, err := s.Nudge(NudgeRequest{Worker: plan.Worker, Session: plan.Session, Kind: "prompt", Text: text, Key: "plan-fail-" + plan.ID + "-" + strconv.Itoa(step.Revision)})
	if err != nil {
		log.Printf("plan %s: failure nudge refused for %s/%s: %v", plan.ID, plan.Worker, plan.Session, err)
		return
	}
	// Logged on success too: the queue is the only place to see a nudge on a
	// local worker, where no supervisor poller is running to deliver it.
	log.Printf("plan %s: failure nudge queued for %s/%s: %s", plan.ID, plan.Worker, plan.Session, id)
}

// runPlanPass walks every running plan and advances its first unfinished step.
// It is called from the external-action loop so a restart resumes. Plan status
// is derived from the steps, so the runner and the page cannot disagree.
func (s *Server) runPlanPass(ctx context.Context) {
	for _, plan := range s.Store.Plans() {
		if !plan.RunAll && plan.Status != store.PlanStatusRunning && plan.Status != store.PlanStatusWaiting {
			continue
		}
		steps := s.Store.ExternalActionsForPlan(plan.ID)
		state := s.Store.DerivePlanStateFor(plan, steps)
		if state.Status == store.PlanStatusFailed {
			// Surface the failure once; the nudge is deduped by step revision.
			if step, ok := failingStep(steps); ok {
				reason := state.Reason
				if reason == "" {
					reason = step.Error
				}
				s.nudgePlanFailure(plan, step, reason)
			}
		}
		if state.Status != plan.Status {
			switch state.Status {
			case store.PlanStatusComplete:
				s.Store.PlanComplete(plan.ID)
			case store.PlanStatusWaiting:
				s.Store.PlanSetWaiting(plan.ID)
			case store.PlanStatusBlocked:
				s.Store.PlanSetBlocked(plan.ID)
			case store.PlanStatusFailed:
				s.Store.PlanSetStatus(plan.ID, store.PlanStatusFailed, "failed")
			default:
				s.Store.PlanSetStatus(plan.ID, state.Status, "running")
			}
		}
		if state.Status != store.PlanStatusRunning {
			continue
		}
		var current *store.ExternalActionRec
		for i := range steps {
			if !store.StepSucceeded(steps[i]) {
				current = &steps[i]
				break
			}
		}
		if current == nil {
			// Every step succeeded: the plan is done. Without this it stays
			// "running" after its last step.
			s.Store.PlanComplete(plan.ID)
			continue
		}
		step := *current
		if step.Status == store.ActionStatusApproved {
			continue
		}
		ready, _ := s.Store.PlanStepReadiness(step)
		if !ready {
			s.Store.PlanSetBlocked(plan.ID)
			continue
		}
		if step.Status == store.ActionStatusProposed || (step.Status == store.ActionStatusFailed && step.Retryable) {
			if _, err := s.Store.ApproveExternalAction(ctx, s.httpClient(), step.ID, step.Revision); err != nil {
				s.Store.PlanStepRefused(step.ID, err.Error())
				s.Store.PlanSetBlocked(plan.ID)
			}
		}
	}
}

// failingStep returns the first step that failed or reached an unknown outcome.
func failingStep(steps []store.ExternalActionRec) (store.ExternalActionRec, bool) {
	for _, st := range steps {
		if st.Status == store.ActionStatusFailed || st.Status == store.ActionStatusUnknown {
			return st, true
		}
	}
	return store.ExternalActionRec{}, false
}

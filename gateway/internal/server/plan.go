package server

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"strconv"
	"strings"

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
	ID        string                 `json:"id"`
	Provider  string                 `json:"provider"`
	Action    string                 `json:"action"`
	Title     string                 `json:"title"`
	Order     int                    `json:"order"`
	State     string                 `json:"state"`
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
	view := planView{
		ID: plan.ID, Title: plan.Title, Worker: plan.Worker, Slug: plan.Slug, Status: plan.Status,
		Version: plan.Version, Steps: []planStepView{}, AllDone: s.Store.PlanAllDone(plan),
		LastAction: plan.LastAction,
	}
	for _, st := range steps {
		state := store.StepState(st)
		ready, reason := s.Store.PlanStepReadiness(st)
		canRun := ready && (st.Status == store.ActionStatusProposed ||
			(st.Status == store.ActionStatusFailed && st.Retryable))
		view.Steps = append(view.Steps, planStepView{
			ID: st.ID, Provider: st.Provider, Action: st.Action, Title: st.StepTitle,
			Order: st.PlanOrder, State: state, Reason: reason, Error: st.Error,
			Retryable: st.Retryable, CanRun: canRun,
			Inputs: st.StepInputs, Outputs: st.StepOutputs,
			Target: st.Target, Result: store.RedactStepResult(st.Result),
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
	if _, ok := s.Store.Plan(id); !ok {
		writeJSON(w, 404, map[string]string{"error": "plan not found"})
		return
	}
	in, ok := decodePlanRun(w, r)
	if !ok {
		return
	}
	var step store.ExternalActionRec
	found := false
	for _, st := range s.Store.ExternalActionsForPlan(id) {
		if st.ID == stepID {
			step = st
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, 404, map[string]string{"error": "step not found"})
		return
	}
	if missing := missingPlanInputs([]store.ExternalActionRec{step}, in, stepID); len(missing) > 0 {
		writeJSON(w, 400, map[string]any{"error": "supply this step's required inputs first", "missing": missing})
		return
	}
	s.Store.SetPlanInputs(id, in.Values)
	ready, reason := s.Store.PlanStepReadiness(step)
	if !ready {
		writeJSON(w, 409, map[string]string{"error": reason})
		return
	}
	if _, err := s.Store.ApproveExternalAction(r.Context(), s.httpClient(), step.ID, step.Revision); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	updated, _ := s.Store.Plan(id)
	writeJSON(w, 200, s.planView(updated))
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
	if _, err := s.Nudge(NudgeRequest{Worker: plan.Worker, Session: plan.Session, Kind: "prompt", Text: text, Key: "plan-fail-" + plan.ID + "-" + strconv.Itoa(step.Revision)}); err != nil {
		log.Printf("plan %s: failure nudge: %v", plan.ID, err)
	}
}

// runPlanPass walks every running plan and advances its first unfinished step.
// It is called from the external-action loop so a restart resumes.
func (s *Server) runPlanPass(ctx context.Context) {
	for _, plan := range s.Store.Plans() {
		if plan.Status != store.PlanStatusRunning && plan.Status != store.PlanStatusWaiting {
			continue
		}
		steps := s.Store.ExternalActionsForPlan(plan.ID)
		var current *store.ExternalActionRec
		for i := range steps {
			if !store.StepSucceeded(steps[i]) {
				current = &steps[i]
				break
			}
		}
		if current == nil {
			continue
		}
		step := *current
		// A gate pauses the plan on an external condition with no human
		// action. The executor keeps polling it; the plan resumes when it opens.
		if store.GateWaiting(step) {
			s.Store.PlanSetWaiting(plan.ID)
			continue
		}
		if plan.Status == store.PlanStatusWaiting {
			s.Store.PlanSetResumed(plan.ID)
		}
		if step.Status == store.ActionStatusUnknown {
			s.Store.PlanSetStatus(plan.ID, store.PlanStatusFailed, "unknown")
			s.nudgePlanFailure(plan, step, "the outcome is unknown: "+step.Error)
			continue
		}
		if step.Status == store.ActionStatusFailed && !step.Retryable {
			s.Store.PlanSetStatus(plan.ID, store.PlanStatusFailed, "failed")
			s.nudgePlanFailure(plan, step, step.Error)
			continue
		}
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
				s.Store.PlanSetBlocked(plan.ID)
			}
		}
	}
}

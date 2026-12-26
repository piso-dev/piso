package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// A plan is an ordered list of steps that may span connectors. Each step is an
// ExternalActionRec whose PlanID names the plan. The plan record holds only the
// order, the status, and the version fence; the step records hold the target,
// the state, and the results. A step may reference an earlier step's result
// ($step:) or a write-only connection field ($secret:), both resolved by the
// executor and never persisted.

const (
	PlanStatusDraft     = "draft"
	PlanStatusSubmitted = "submitted"
	PlanStatusRunning   = "running"
	PlanStatusWaiting   = "waiting"
	PlanStatusBlocked   = "blocked"
	PlanStatusComplete  = "complete"
	PlanStatusFailed    = "failed"
)

// PlanAction records the last write to a plan, so a reader can tell a worker
// edit from a human stage action.
type PlanAction struct {
	By     string    `json:"by"`     // "worker", "human", or "gateway"
	Action string    `json:"action"` // plan_create, step_add, ...
	At     time.Time `json:"at"`
}

// PlanRec is one multi-connector plan.
type PlanRec struct {
	ID        string `json:"id"`
	RequestID string `json:"requestId,omitempty"`
	Worker    string `json:"worker"`
	Slug      string `json:"slug"`
	// Title is the human label for the whole plan, set by the worker from its
	// exchange with the user. It names the plan on the board card and in the
	// plan page header. Empty means the title was never set.
	Title string `json:"title,omitempty"`
	// Session is the pi session that authored the plan. It is what a failure
	// notice is addressed to, so the session that must continue is woken rather
	// than the worker's chat.
	Session    string     `json:"session,omitempty"`
	Status     string     `json:"status"`
	Version    int        `json:"version"`
	Steps      []string   `json:"steps"`
	RunAll     bool       `json:"runAll,omitempty"`
	LastAction PlanAction `json:"lastAction,omitempty"`
	CreatedAt  time.Time  `json:"createdAt"`
	UpdatedAt  time.Time  `json:"updatedAt"`
}

// Plans returns every plan, oldest first.
func (s *Store) Plans() []PlanRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]PlanRec{}, s.state.Plans...)
}

// Plan returns one plan by id.
func (s *Store) Plan(id string) (PlanRec, bool) {
	for _, r := range s.Plans() {
		if r.ID == id {
			return r, true
		}
	}
	return PlanRec{}, false
}

func (s *Store) planRecIndexLocked(id string) int {
	for i := range s.state.Plans {
		if s.state.Plans[i].ID == id {
			return i
		}
	}
	return -1
}

// ProposePlan creates an empty draft. The worker then adds steps. Idempotent by
// requestId: a repeated request returns the stored plan.
func (s *Store) ProposePlan(caller WorkerRec, requestID, session, title string) (PlanRec, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\x00\r\n") {
		return PlanRec{}, false, fmt.Errorf("requestId is required (maximum 128 characters)")
	}
	session = strings.TrimSpace(session)
	if len(session) > 128 || strings.ContainsAny(session, "\x00\r\n") {
		return PlanRec{}, false, fmt.Errorf("session must be at most 128 characters")
	}
	title = strings.TrimSpace(title)
	if title == "" {
		return PlanRec{}, false, fmt.Errorf("a title is required")
	}
	if len(title) > 200 || strings.ContainsAny(title, "\x00\r\n") {
		return PlanRec{}, false, fmt.Errorf("title must be at most 200 characters on one line")
	}
	if caller.InternetDisabled {
		return PlanRec{}, false, fmt.Errorf("internet access is disabled for this worker")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.Plans {
		if r.Worker == caller.Name && r.RequestID == requestID {
			return r, false, nil
		}
	}
	now := time.Now().UTC()
	rec := PlanRec{
		ID:         "plan_" + randID(),
		RequestID:  requestID,
		Worker:     caller.Name,
		Slug:       caller.Slug,
		Title:      title,
		Session:    session,
		Status:     PlanStatusDraft,
		Version:    1,
		Steps:      []string{},
		LastAction: PlanAction{By: "worker", Action: "plan_create", At: now},
		CreatedAt:  now,
		UpdatedAt:  now,
	}
	s.state.Plans = append(s.state.Plans, rec)
	if err := s.save(); err != nil {
		s.state.Plans = s.state.Plans[:len(s.state.Plans)-1]
		return PlanRec{}, false, fmt.Errorf("could not persist plan")
	}
	return rec, true, nil
}

// PlanAddStep creates an external action for the step and appends it to the
// draft. The provider's Validate runs first, so a bad step never lands. The
// step always requires the plan's approval, even when the connection would
// allow an automatic action.
func (s *Store) PlanAddStep(caller WorkerRec, id string, expectedVersion int, provider, action, connectionID, title string, target json.RawMessage, rationale string, inputs []PlanStepInput, outputs []PlanStepOutput) (PlanRec, ExternalActionRec, bool, error) {
	s.mu.Lock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		s.mu.Unlock()
		return PlanRec{}, ExternalActionRec{}, false, fmt.Errorf("plan not found")
	}
	rec := s.state.Plans[i]
	if rec.Worker != caller.Name {
		s.mu.Unlock()
		return PlanRec{}, ExternalActionRec{}, false, fmt.Errorf("plan not found")
	}
	if rec.Status != PlanStatusDraft {
		s.mu.Unlock()
		return rec, ExternalActionRec{}, false, fmt.Errorf("a %s plan can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		s.mu.Unlock()
		return rec, ExternalActionRec{}, true, nil
	}
	order := len(rec.Steps)
	s.mu.Unlock()

	step, _, err := s.ProposeExternalAction(caller, provider, action, "req_"+randID(), connectionID, target, rationale)
	if err != nil {
		return rec, ExternalActionRec{}, false, err
	}
	if err := s.attachPlanStep(id, order, step.ID, title, inputs, outputs); err != nil {
		return rec, step, false, err
	}
	if attached, ok := s.ExternalAction(step.ID); ok {
		step = attached
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	i = s.planRecIndexLocked(id)
	if i < 0 {
		return rec, step, false, fmt.Errorf("plan not found")
	}
	before := s.state.Plans[i]
	rec = before
	if rec.Version != expectedVersion {
		return rec, step, true, nil
	}
	rec.Steps = append(rec.Steps, step.ID)
	rec.Version++
	rec.LastAction = PlanAction{By: "worker", Action: "step_add", At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	if err := s.save(); err != nil {
		s.state.Plans[i] = before
		return before, step, false, fmt.Errorf("could not persist plan")
	}
	return rec, step, false, nil
}

func (s *Store) attachPlanStep(planID string, order int, stepID, title string, inputs []PlanStepInput, outputs []PlanStepOutput) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	j := s.actionIndexLocked(stepID)
	if j < 0 {
		return fmt.Errorf("step action not found")
	}
	rec := s.state.ExternalActions[j]
	rec.PlanID = planID
	rec.PlanOrder = order
	rec.StepTitle = title
	rec.StepInputs = inputs
	rec.StepOutputs = outputs
	rec.Automatic = false
	s.state.ExternalActions[j] = rec
	return s.save()
}

// PlanStepPatch is a partial update to a draft step. A nil field is left
// unchanged. Provider, action, connection, outputs and position are not
// editable: a change to any of those is a remove and add. Keeping the step id
// and its output contract stable is what keeps every $step: reference valid.
type PlanStepPatch struct {
	Title     *string
	Target    json.RawMessage
	Rationale *string
	Inputs    *[]PlanStepInput
}

// PlanEditStep patches a draft step in place. It keeps the step id and its plan
// position, so a later step's $step: reference still resolves. A step that has
// already run, or one that is in flight, is refused. A changed payload bumps
// the action revision and clears an earlier approval, so a stale human
// approval can never execute the new payload.
func (s *Store) PlanEditStep(caller WorkerRec, id string, expectedVersion int, stepID string, patch PlanStepPatch) (PlanRec, ExternalActionRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, ExternalActionRec{}, false, fmt.Errorf("plan not found")
	}
	beforePlan := s.state.Plans[i]
	rec := beforePlan
	if rec.Worker != caller.Name {
		return PlanRec{}, ExternalActionRec{}, false, fmt.Errorf("plan not found")
	}
	amending := false
	switch rec.Status {
	case PlanStatusDraft:
	case PlanStatusFailed:
		if why := s.blockedForAmendmentLocked(rec, stepID); why != "" {
			return rec, ExternalActionRec{}, false, fmt.Errorf("this plan cannot be amended: %s", why)
		}
		amending = true
	default:
		return rec, ExternalActionRec{}, false, fmt.Errorf("a %s plan can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		return rec, ExternalActionRec{}, true, nil
	}
	j := s.actionIndexLocked(stepID)
	if j < 0 || s.state.ExternalActions[j].PlanID != id {
		return rec, ExternalActionRec{}, false, fmt.Errorf("step not found")
	}
	beforeStep := s.state.ExternalActions[j]
	step := beforeStep
	switch step.Status {
	case ActionStatusProposed, ActionStatusReady, ActionStatusFailed:
	default:
		return rec, step, false, fmt.Errorf("a step that has started can no longer be edited")
	}
	// A new target is validated the same way a new step is: the provider
	// Validate, then the raw-reference check, before anything is stored.
	if len(patch.Target) > 0 {
		provider, ok := lookupActionProvider(step.Provider, step.Action)
		if !ok {
			return rec, step, false, fmt.Errorf("unknown external action")
		}
		if err := provider.Validate(patch.Target); err != nil {
			return rec, step, false, err
		}
		if rv, ok := provider.(RawTargetValidator); ok {
			if err := rv.ValidateRawTarget(patch.Target); err != nil {
				return rec, step, false, err
			}
		}
		if TargetHasRedactionSentinel(patch.Target) {
			return rec, step, false, fmt.Errorf("the target contains the redaction marker %q; read the current target again and send the real value", redactionSentinel)
		}
		step.Target = append(json.RawMessage(nil), patch.Target...)
	}
	if patch.Title != nil {
		step.StepTitle = strings.TrimSpace(*patch.Title)
	}
	if patch.Rationale != nil {
		step.Rationale = strings.TrimSpace(*patch.Rationale)
	}
	if patch.Inputs != nil {
		step.StepInputs = *patch.Inputs
	}
	step.Revision++
	step.Approved = false
	step.Status = ActionStatusProposed
	step.Result = nil
	step.Error = ""
	step.Retryable = false
	step.UpdatedAt = time.Now().UTC()
	s.state.ExternalActions[j] = step

	rec.Version++
	editAction := "step_edit"
	if amending {
		editAction = "step_amend"
	}
	rec.LastAction = PlanAction{By: "worker", Action: editAction, At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[j] = beforeStep
		s.state.Plans[i] = beforePlan
		return beforePlan, beforeStep, false, fmt.Errorf("could not persist plan")
	}
	return rec, step, false, nil
}

// PlanRemoveStep removes a draft step and deletes its action.
func (s *Store) PlanRemoveStep(caller WorkerRec, id string, expectedVersion int, stepID string) (PlanRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	before := s.state.Plans[i]
	rec := before
	if rec.Worker != caller.Name {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	if rec.Status != PlanStatusDraft {
		return rec, false, fmt.Errorf("a %s plan can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		return rec, true, nil
	}
	out := rec.Steps[:0]
	for _, sid := range rec.Steps {
		if sid != stepID {
			out = append(out, sid)
		}
	}
	rec.Steps = append([]string(nil), out...)
	rec.Version++
	rec.LastAction = PlanAction{By: "worker", Action: "step_remove", At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	s.state.ExternalActions = filterExternalActions(s.state.ExternalActions, func(a ExternalActionRec) bool { return a.ID != stepID })
	if err := s.save(); err != nil {
		s.state.Plans[i] = before
		return before, false, fmt.Errorf("could not persist plan")
	}
	return rec, false, nil
}

// PlanSubmit freezes a draft for a human to run.
func (s *Store) PlanSubmit(caller WorkerRec, id string, expectedVersion int) (PlanRec, bool, error) {
	return s.mutatePlanWorker(caller, id, expectedVersion, func(rec *PlanRec) error {
		if len(rec.Steps) == 0 {
			return fmt.Errorf("a plan needs at least one step")
		}
		rec.Status = PlanStatusSubmitted
		return nil
	}, "submit")
}

// PlanSetTitle replaces the plan's title. Editing is allowed only while the
// plan is a draft, so the header a human approved does not change under it.
func (s *Store) PlanSetTitle(caller WorkerRec, id string, expectedVersion int, title string) (PlanRec, bool, error) {
	title = strings.TrimSpace(title)
	if title == "" {
		return PlanRec{}, false, fmt.Errorf("a title is required")
	}
	if len(title) > 200 || strings.ContainsAny(title, "\x00\r\n") {
		return PlanRec{}, false, fmt.Errorf("title must be at most 200 characters on one line")
	}
	return s.mutatePlanWorker(caller, id, expectedVersion, func(rec *PlanRec) error {
		rec.Title = title
		return nil
	}, "set_title")
}

func (s *Store) mutatePlanWorker(caller WorkerRec, id string, expectedVersion int, fn func(*PlanRec) error, action string) (PlanRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	before := s.state.Plans[i]
	rec := before
	if rec.Worker != caller.Name {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	if rec.Status != PlanStatusDraft {
		return rec, false, fmt.Errorf("a %s plan can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		return rec, true, nil
	}
	if err := fn(&rec); err != nil {
		return before, false, err
	}
	rec.Version++
	rec.LastAction = PlanAction{By: "worker", Action: action, At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	if err := s.save(); err != nil {
		s.state.Plans[i] = before
		return before, false, fmt.Errorf("could not persist plan")
	}
	return rec, false, nil
}

// PlanSetRunning starts Run all. A draft may run: the human's Run is the
// approval, and starting freezes the plan against further worker edits.
func (s *Store) PlanSetRunning(id string) (PlanRec, error) {
	return s.applyPlanRec(id, func(rec *PlanRec) error {
		if rec.Status != PlanStatusDraft && rec.Status != PlanStatusSubmitted && rec.Status != PlanStatusBlocked {
			return fmt.Errorf("a %s plan cannot run", rec.Status)
		}
		rec.Status = PlanStatusRunning
		rec.RunAll = true
		return nil
	}, "run_all")
}

// PlanSetWaiting marks a running plan paused on a gate. RunAll stays true, so
// the plan resumes by itself when the gate opens. The write is skipped while
// the plan is already waiting, so polling does not churn the version fence.
func (s *Store) PlanSetWaiting(id string) (PlanRec, error) {
	return s.setPlanRunnerStatus(id, PlanStatusWaiting, "waiting")
}

// PlanSetResumed returns a waiting plan to running once its gate opens.
func (s *Store) PlanSetResumed(id string) (PlanRec, error) {
	return s.setPlanRunnerStatus(id, PlanStatusRunning, "resumed")
}

// setPlanRunnerStatus writes a runner-owned status transition. It is a no-op
// when the plan is already in the target state.
func (s *Store) setPlanRunnerStatus(id, status, action string) (PlanRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, fmt.Errorf("plan not found")
	}
	rec := s.state.Plans[i]
	if rec.Status == status {
		return rec, nil
	}
	before := rec
	rec.Status = status
	rec.Version++
	rec.LastAction = PlanAction{By: "gateway", Action: action, At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	if err := s.save(); err != nil {
		s.state.Plans[i] = before
		return before, fmt.Errorf("could not persist plan")
	}
	return rec, nil
}

// GateWaiting reports whether a step is a gate that is currently polling. The
// plan reads as waiting while this holds.
func GateWaiting(rec ExternalActionRec) bool {
	if rec.PlanID == "" {
		return false
	}
	p, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return false
	}
	if _, isGate := p.(GateProvider); !isGate {
		return false
	}
	return rec.Status == p.InProgressStatus()
}

// PlanSetBlocked pauses a Run all that is waiting on a reason. RunAll stays
// true: a batch run pauses on a condition and resumes when the condition
// clears. Clearing it would strand a plan that merely waited.
func (s *Store) PlanSetBlocked(id string) (PlanRec, error) {
	return s.applyPlanRec(id, func(rec *PlanRec) error {
		rec.Status = PlanStatusBlocked
		return nil
	}, "blocked")
}

// PlanStepRefused records a run refusal that happened after readiness passed,
// so the plan page shows the reason instead of leaving the step unchanged. The
// step stays proposed and runnable; the refusal is not a provider outcome, and
// a later markInProgress clears the message.
func (s *Store) PlanStepRefused(id, message string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return
	}
	rec := s.state.ExternalActions[idx]
	if rec.Status != ActionStatusProposed && rec.Status != ActionStatusFailed {
		return
	}
	rec.Error = message
	rec.UpdatedAt = time.Now().UTC()
	s.state.ExternalActions[idx] = rec
	_ = s.save()
}

// PlanSetStatus sets a plan's status directly, used by the runner.
func (s *Store) PlanSetStatus(id, status, action string) (PlanRec, error) {
	return s.applyPlanRec(id, func(rec *PlanRec) error { rec.Status = status; return nil }, action)
}

// PlanComplete marks a finished plan complete.
func (s *Store) PlanComplete(id string) (PlanRec, error) {
	return s.applyPlanRec(id, func(rec *PlanRec) error {
		rec.Status = PlanStatusComplete
		rec.RunAll = false
		return nil
	}, "complete")
}

// PlanReject deletes a plan and its steps. It is refused while any step is
// unknown, because the only record of a possible side effect must not vanish.
func (s *Store) PlanReject(id string) (PlanRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, fmt.Errorf("plan not found")
	}
	rec := s.state.Plans[i]
	for _, step := range s.state.ExternalActions {
		if step.PlanID == id && step.Status == ActionStatusUnknown {
			return rec, fmt.Errorf("a step has an unknown outcome; resolve it before rejecting")
		}
	}
	s.state.Plans = append(s.state.Plans[:i], s.state.Plans[i+1:]...)
	s.state.ExternalActions = filterExternalActions(s.state.ExternalActions, func(a ExternalActionRec) bool { return a.PlanID != id })
	if err := s.save(); err != nil {
		return rec, fmt.Errorf("could not persist plan")
	}
	return rec, nil
}

// PlanWithdraw deletes a draft plan and its steps on the owning worker's
// request. It is refused while any step has an unknown outcome, because the
// only record of a possible side effect must not vanish. Version-fenced.
func (s *Store) PlanWithdraw(caller WorkerRec, id string, expectedVersion int) (PlanRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	rec := s.state.Plans[i]
	if rec.Worker != caller.Name {
		return PlanRec{}, false, fmt.Errorf("plan not found")
	}
	if rec.Version != expectedVersion {
		return rec, true, nil
	}
	for _, step := range s.state.ExternalActions {
		if step.PlanID == id && step.Status == ActionStatusUnknown {
			return rec, false, fmt.Errorf("a step has an unknown outcome; resolve it before withdrawing")
		}
	}
	beforePlans := append([]PlanRec(nil), s.state.Plans...)
	beforeActions := append([]ExternalActionRec(nil), s.state.ExternalActions...)
	s.state.Plans = append(s.state.Plans[:i], s.state.Plans[i+1:]...)
	s.state.ExternalActions = filterExternalActions(s.state.ExternalActions, func(a ExternalActionRec) bool { return a.PlanID != id })
	if err := s.save(); err != nil {
		s.state.Plans = beforePlans
		s.state.ExternalActions = beforeActions
		return rec, false, fmt.Errorf("could not persist plan")
	}
	return rec, false, nil
}

func (s *Store) applyPlanRec(id string, fn func(*PlanRec) error, action string) (PlanRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planRecIndexLocked(id)
	if i < 0 {
		return PlanRec{}, fmt.Errorf("plan not found")
	}
	before := s.state.Plans[i]
	rec := before
	if err := fn(&rec); err != nil {
		return before, err
	}
	rec.Version++
	rec.LastAction = PlanAction{By: "human", Action: action, At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.Plans[i] = rec
	if err := s.save(); err != nil {
		s.state.Plans[i] = before
		return before, fmt.Errorf("could not persist plan")
	}
	return rec, nil
}

func filterExternalActions(in []ExternalActionRec, keep func(ExternalActionRec) bool) []ExternalActionRec {
	out := in[:0]
	for _, r := range in {
		if keep(r) {
			out = append(out, r)
		}
	}
	return out
}

// StepSucceeded reports whether a step reached its provider's success state.
func StepSucceeded(rec ExternalActionRec) bool { return actionSucceeded(rec) }

// StepState maps a step's provider status onto the plan page's vocabulary.
func StepState(rec ExternalActionRec) string {
	switch rec.Status {
	case ActionStatusProposed:
		return "pending"
	case ActionStatusReady:
		return "ready"
	case ActionStatusApproved:
		return "running"
	case ActionStatusRejected:
		return "rejected"
	case ActionStatusFailed:
		// A write that landed but failed its readback is not a plain failure:
		// a re-check can clear it without repeating the write.
		if rec.ErrorClass == ActionClassMismatch {
			return "unverified"
		}
		return "failed"
	case ActionStatusUnknown:
		return "unknown"
	}
	if actionSucceeded(rec) {
		return "done"
	}
	return "running"
}

// PlanAllDone reports whether every step of a plan has succeeded.
func (s *Store) PlanAllDone(plan PlanRec) bool {
	steps := s.ExternalActionsForPlan(plan.ID)
	if len(steps) == 0 {
		return false
	}
	for _, st := range steps {
		if !actionSucceeded(st) {
			return false
		}
	}
	return true
}

// actionSucceeded reports whether a step reached its provider's success state.
func actionSucceeded(rec ExternalActionRec) bool {
	if p, ok := lookupActionProvider(rec.Provider, rec.Action); ok {
		return rec.Status == p.SuccessStatus()
	}
	return rec.Status == "done"
}

// PlanState is the coherent plan-level state. It is derived from the plan's
// steps and the RunAll intent, not read from the stored Status field, so a read
// can never report a plan state that disagrees with its steps.
type PlanState struct {
	Status         string
	Reason         string
	InFlightStepID string
}

// PlanInFlight returns the step the plan is executing or waiting on, if any. A
// gate that is polling counts, because the plan is waiting on it.
func (s *Store) PlanInFlight(steps []ExternalActionRec) (ExternalActionRec, bool) {
	for _, st := range steps {
		if st.Status == ActionStatusApproved || GateWaiting(st) {
			return st, true
		}
	}
	return ExternalActionRec{}, false
}

// DerivePlanState computes the plan-level state from the plan's steps.
func (s *Store) DerivePlanState(plan PlanRec) PlanState {
	return s.derivePlanState(plan, s.ExternalActionsForPlan(plan.ID))
}

// DerivePlanStateFor is DerivePlanState for a caller that already holds the
// steps, so one read does not fan out into a second.
func (s *Store) DerivePlanStateFor(plan PlanRec, steps []ExternalActionRec) PlanState {
	return s.derivePlanState(plan, steps)
}

func (s *Store) derivePlanState(plan PlanRec, steps []ExternalActionRec) PlanState {
	// A completed plan is terminal; do not re-derive it.
	if plan.Status == PlanStatusComplete {
		return PlanState{Status: plan.Status}
	}
	if len(steps) == 0 {
		if plan.Status == PlanStatusDraft {
			return PlanState{Status: PlanStatusDraft}
		}
		return PlanState{Status: PlanStatusSubmitted}
	}
	// A step in flight outranks the stored status: the plan is running while
	// one of its steps is, and waiting while a gate polls.
	for _, st := range steps {
		if GateWaiting(st) {
			return PlanState{Status: PlanStatusWaiting, Reason: "waiting for " + stepLabel(st), InFlightStepID: st.ID}
		}
	}
	for _, st := range steps {
		if st.Status == ActionStatusApproved {
			return PlanState{Status: PlanStatusRunning, InFlightStepID: st.ID}
		}
	}
	// The first step that is not done decides the plan.
	var current *ExternalActionRec
	for i := range steps {
		if !actionSucceeded(steps[i]) {
			current = &steps[i]
			break
		}
	}
	if current == nil {
		// Every step succeeded. The runner completes the plan on its next pass;
		// until then the plan is still running.
		return PlanState{Status: PlanStatusRunning, Reason: "every step is done"}
	}
	step := *current
	switch {
	case step.Status == ActionStatusUnknown:
		return PlanState{Status: PlanStatusFailed, Reason: "the outcome of " + stepLabel(step) + " is unknown"}
	case step.Status == ActionStatusFailed && step.ErrorClass == ActionClassMismatch:
		// The write may have landed; only a re-check can tell. Do not replay it.
		return PlanState{Status: PlanStatusFailed, Reason: "the write for " + stepLabel(step) + " could not be confirmed; re-check it"}
	case step.Status == ActionStatusFailed:
		// A retryable failure in an active batch run is retried by the runner.
		// Every other failure is terminal and waits for a human, so the plan
		// never reads "submitted" over a failed step.
		if step.Retryable && plan.RunAll && (plan.Status == PlanStatusRunning || plan.Status == PlanStatusWaiting) {
			if ready, reason := s.PlanStepReadiness(step); !ready {
				return PlanState{Status: PlanStatusBlocked, Reason: reason}
			}
			return PlanState{Status: PlanStatusRunning}
		}
		return PlanState{Status: PlanStatusFailed, Reason: step.Error}
	case plan.RunAll:
		if ready, reason := s.PlanStepReadiness(step); !ready {
			return PlanState{Status: PlanStatusBlocked, Reason: reason}
		}
		return PlanState{Status: PlanStatusRunning}
	default:
		// No batch run is active. Keep a blocked plan blocked, and otherwise
		// leave the plan open for a human to run one step at a time.
		if plan.Status == PlanStatusBlocked {
			_, reason := s.PlanStepReadiness(step)
			return PlanState{Status: PlanStatusBlocked, Reason: reason}
		}
		if plan.Status == PlanStatusFailed {
			return PlanState{Status: PlanStatusFailed, Reason: step.Error}
		}
		return PlanState{Status: PlanStatusSubmitted}
	}
}

// PlanStepCanRun reports whether a step may be started from the page now, and
// why not. It folds the plan-level state into the step's own readiness, so a
// step is never runnable while the plan is running or another step is in
// flight. The server uses it to refuse a run; the plan view uses it to disable
// the button, so the two cannot disagree.
func (s *Store) PlanStepCanRun(plan PlanRec, step ExternalActionRec) (bool, string) {
	// A finished or rejected step carries no reason; its button states the
	// outcome, and a spurious note would read as a new problem.
	if actionSucceeded(step) || step.Status == ActionStatusRejected {
		return false, ""
	}
	steps := s.ExternalActionsForPlan(plan.ID)
	state := s.derivePlanState(plan, steps)
	switch state.Status {
	case PlanStatusRunning, PlanStatusWaiting:
		return false, "the plan is running; wait for it to pause or finish"
	case PlanStatusComplete:
		return false, "the plan is closed"
	}
	if inFlight, ok := s.PlanInFlight(steps); ok {
		return false, "another step is running: " + stepLabel(inFlight)
	}
	if step.Status == ActionStatusUnknown {
		return false, "the outcome is unknown; inspect the provider before retrying"
	}
	if ready, reason := s.PlanStepReadiness(step); !ready {
		return false, reason
	}
	if step.Status != ActionStatusProposed && step.Status != ActionStatusFailed {
		return false, "the step cannot run in its current state"
	}
	return true, ""
}

// BlockedForAmendment reports why a stopped plan cannot be amended in place, or
// "" when it can. A failed plan may be corrected: no step may be in flight, no
// step may have an unknown outcome, and no later step may have run, because a
// correction would invalidate what that step already consumed.
func (s *Store) BlockedForAmendment(plan PlanRec, stepID string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.blockedForAmendmentLocked(plan, stepID)
}

// blockedForAmendmentLocked is BlockedForAmendment for a caller that already
// holds the store lock.
func (s *Store) blockedForAmendmentLocked(plan PlanRec, stepID string) string {
	steps := s.externalActionsForPlanLocked(plan.ID)
	if _, ok := s.PlanInFlight(steps); ok {
		return "a step is still running"
	}
	for _, st := range steps {
		if st.Status == ActionStatusUnknown {
			return "a step has an unknown outcome"
		}
	}
	found := false
	for _, st := range steps {
		if st.ID == stepID {
			found = true
			continue
		}
		if found && actionSucceeded(st) {
			return "a later step has already run"
		}
	}
	if !found {
		return "step not found"
	}
	return ""
}

func stepLabel(rec ExternalActionRec) string {
	if rec.StepTitle != "" {
		return rec.StepTitle
	}
	if rec.Action != "" {
		return rec.Action
	}
	return rec.ID
}

// StepLabel is the human label for a step, for reasons and messages outside
// the store package.
func StepLabel(rec ExternalActionRec) string { return stepLabel(rec) }

// PlanStepPreflight runs the same checks a run does before it touches the
// provider, so the run route can return the refusal as an error instead of
// starting a run that cannot proceed. It performs no provider I/O.
func (s *Store) PlanStepPreflight(id string, revision int) error {
	rec, provider, secret, err := s.prepareExecution(id, revision, true)
	if err != nil {
		return err
	}
	if rec.Status == provider.SuccessStatus() {
		return nil
	}
	return provider.Revalidate(secret, s.resolvePlanAction(rec), true)
}

// PlanStepReadiness reports whether a step may run now, and why not.
func (s *Store) PlanStepReadiness(rec ExternalActionRec) (bool, string) {
	// A masked value that reached the record must be re-authored before the
	// step can run.
	if TargetHasRedactionSentinel(rec.Target) {
		return false, fmt.Sprintf("the target contains the redaction marker %q; a masked value was written back, so the step must be re-authored", redactionSentinel)
	}
	steps := s.ExternalActionsForPlan(rec.PlanID)
	for _, st := range steps {
		if st.PlanOrder >= rec.PlanOrder {
			break
		}
		if !actionSucceeded(st) {
			return false, fmt.Sprintf("waiting for %s", stepLabel(st))
		}
	}
	secret, ok := s.SecretByID(rec.ConnectionID)
	if !ok {
		return false, "connection is unavailable"
	}
	// prepareExecution refuses a connection the worker is not scoped to. Check it
	// here too, so the plan page shows the reason instead of a silent run failure.
	if !s.SecretAssignedToWorker(secret, rec.Slug) {
		return false, "the connection is not assigned to this worker"
	}
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return false, "unknown action"
	}
	resolved := s.resolvePlanAction(rec)
	if err := provider.Validate(resolved.Target); err != nil {
		return false, err.Error()
	}
	if rp, ok := provider.(ReadinessProvider); ok {
		prior := map[string]json.RawMessage{}
		for _, st := range steps {
			prior[st.ID] = st.Result
		}
		if ready, reason := rp.Ready(secret, resolved, prior); !ready {
			return false, reason
		}
	}
	return true, ""
}

// resolvePlanAction substitutes $step: and $secret: references in a plan step's
// target. The result is a copy; resolved values are never written back to the
// record.
func (s *Store) resolvePlanAction(rec ExternalActionRec) ExternalActionRec {
	if rec.PlanID == "" || len(rec.Target) == 0 {
		return rec
	}
	steps := s.ExternalActionsForPlan(rec.PlanID)
	var doc any
	if json.Unmarshal(rec.Target, &doc) != nil {
		return rec
	}
	doc = s.substituteRefs(doc, steps, rec.PlanID, rec.ID)
	b, err := json.Marshal(doc)
	if err != nil {
		return rec
	}
	rec.Target = b
	return rec
}

func (s *Store) substituteRefs(v any, steps []ExternalActionRec, planID, stepID string) any {
	switch x := v.(type) {
	case string:
		return s.resolveRefString(x, steps, planID, stepID)
	case map[string]any:
		for k := range x {
			x[k] = s.substituteRefs(x[k], steps, planID, stepID)
		}
		return x
	case []any:
		for i := range x {
			x[i] = s.substituteRefs(x[i], steps, planID, stepID)
		}
		return x
	default:
		return v
	}
}

func (s *Store) resolveRefString(str string, steps []ExternalActionRec, planID, stepID string) string {
	if rest, ok := strings.CutPrefix(str, "$input:"); ok {
		name := strings.TrimSpace(rest)
		// The dashboard keys a supplied value by "<stepId>.<name>", which is
		// unambiguous when two steps declare the same input name. Fall back to
		// the bare name for a caller that keys by name alone.
		if v, ok := s.planInput(planID, stepID+"."+name); ok {
			return v
		}
		if v, ok := s.planInput(planID, name); ok {
			return v
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(str, "$step:"); ok {
		id, path, _ := strings.Cut(rest, ".")
		for _, st := range steps {
			if st.ID == id {
				return jsonPathString(st.Result, path)
			}
		}
		return ""
	}
	if rest, ok := strings.CutPrefix(str, "$secret:"); ok {
		id, name, _ := strings.Cut(rest, ".")
		var producer ExternalActionRec
		found := false
		for _, st := range steps {
			if st.ID == id {
				producer = st
				found = true
				break
			}
		}
		if !found {
			return ""
		}
		for _, out := range producer.StepOutputs {
			if out.Name == name {
				if out.ConnectionField != "" {
					field, sub, _ := strings.Cut(out.ConnectionField, ":")
					val, _ := s.connectionFieldValue(producer.ConnectionID, field, sub)
					return val
				}
				return secretOutputValue(producer.Result, name)
			}
		}
		return ""
	}
	return str
}

// connectionFieldValue reads one write-only field from a connection. Only the
// fields that may flow between steps are named here.
func (s *Store) connectionFieldValue(connID, field, sub string) (string, bool) {
	rec, ok := s.SecretByID(connID)
	if !ok {
		return "", false
	}
	switch field {
	case "value":
		return rec.Value, true
	}
	return "", false
}

// secretOutputValue reads one minted secret from a producer step's result. The
// result's secretOutputs map is removed from every read, so this is the only
// path that sees it.
func secretOutputValue(result json.RawMessage, name string) string {
	if len(result) == 0 {
		return ""
	}
	var doc struct {
		SecretOutputs map[string]string `json:"secretOutputs"`
	}
	if json.Unmarshal(result, &doc) != nil {
		return ""
	}
	return doc.SecretOutputs[name]
}

// secretFieldKeys are object keys that name a secret value directly, so a
// plaintext value under one of them is masked on a read. The generic "value"
// key is deliberately absent: set_env_many writes every env value under
// "value", and only the ones the step declares as secret may be hidden.
var secretFieldKeys = map[string]bool{
	"secret": true, "password": true, "token": true,
	"apikey": true, "api_key": true, "accesskey": true, "secretkey": true,
}

// StepSecretNames lists the names a step declares as secret: a secret input,
// or a secret output. A plaintext target value is masked only when it belongs
// to one of these names. A plain literal such as POSTGRES_DB is not secret, so
// it is shown as authored.
func StepSecretNames(rec ExternalActionRec) map[string]bool {
	names := map[string]bool{}
	for _, in := range rec.StepInputs {
		if in.Kind == "secret" {
			names[in.Name] = true
		}
	}
	for _, out := range rec.StepOutputs {
		if out.Secret {
			names[out.Name] = true
		}
	}
	return names
}

// RedactStepTarget masks plaintext secret values in a step target before it is
// returned by a read. A value is secret when its field name is unambiguously a
// secret field, or when it sits beside a key/name the step declared as a secret
// input. A value that is a $reference is kept: it names where the value comes
// from, not the value itself. The stored target is unchanged, so execution
// still sends the authored payload.
func RedactStepTarget(target json.RawMessage, secretNames map[string]bool) json.RawMessage {
	if len(target) == 0 {
		return target
	}
	var doc any
	if json.Unmarshal(target, &doc) != nil {
		return target
	}
	out, err := json.Marshal(redactTargetValue(doc, secretNames))
	if err != nil {
		return target
	}
	return out
}

// redactionSentinel is the placeholder a read substitutes for a secret value.
// It must never be stored or sent to a provider: a target that contains it came
// from a read-modify-write that wrote the masked value back.
const redactionSentinel = "••••••"

// TargetHasRedactionSentinel reports whether a target contains the redaction
// placeholder as a string value.
func TargetHasRedactionSentinel(target json.RawMessage) bool {
	var doc any
	if len(target) == 0 || json.Unmarshal(target, &doc) != nil {
		return false
	}
	return containsRedactionSentinel(doc)
}

func containsRedactionSentinel(v any) bool {
	switch x := v.(type) {
	case string:
		return x == redactionSentinel
	case map[string]any:
		for _, e := range x {
			if containsRedactionSentinel(e) {
				return true
			}
		}
	case []any:
		for _, e := range x {
			if containsRedactionSentinel(e) {
				return true
			}
		}
	}
	return false
}

func redactTargetValue(v any, secretNames map[string]bool) any {
	switch x := v.(type) {
	case map[string]any:
		// The sibling key/name labels the value of this object, for example
		// {key: POSTGRES_PASSWORD, value: ...} or {name: TOKEN, value: ...}.
		label := ""
		if s, ok := x["key"].(string); ok {
			label = strings.TrimSpace(s)
		}
		if label == "" {
			if s, ok := x["name"].(string); ok {
				label = strings.TrimSpace(s)
			}
		}
		for k := range x {
			s, ok := x[k].(string)
			if ok && s != "" && !strings.HasPrefix(s, "$") {
				if secretFieldKeys[strings.ToLower(k)] || (k == "value" && label != "" && secretNames[label]) {
					x[k] = redactionSentinel
					continue
				}
			}
			x[k] = redactTargetValue(x[k], secretNames)
		}
		return x
	case []any:
		for i := range x {
			x[i] = redactTargetValue(x[i], secretNames)
		}
		return x
	default:
		return v
	}
}

// RedactStepResult removes minted secret outputs from a step result before it
// is returned by any read. The value stays in the record so the runner can
// resolve it; it never leaves the gateway.
func RedactStepResult(result json.RawMessage) json.RawMessage {
	if len(result) == 0 {
		return result
	}
	var doc map[string]any
	if json.Unmarshal(result, &doc) != nil {
		return result
	}
	if _, ok := doc["secretOutputs"]; !ok {
		return result
	}
	delete(doc, "secretOutputs")
	out, err := json.Marshal(doc)
	if err != nil {
		return result
	}
	return out
}

func jsonPathString(raw json.RawMessage, path string) string {
	if path == "" {
		return strings.Trim(string(raw), "\"")
	}
	var doc any
	if json.Unmarshal(raw, &doc) != nil {
		return ""
	}
	for _, seg := range strings.Split(path, ".") {
		m, ok := doc.(map[string]any)
		if !ok {
			return ""
		}
		doc = m[seg]
	}
	switch t := doc.(type) {
	case string:
		return t
	case nil:
		return ""
	default:
		b, err := json.Marshal(t)
		if err != nil {
			return ""
		}
		return string(b)
	}
}

// planInputs holds human-supplied values for a running plan. It is memory only:
// values are never persisted, so a restart clears them and the plan blocks.
func (s *Store) SetPlanInputs(planID string, values map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.planInputs == nil {
		s.planInputs = map[string]map[string]string{}
	}
	s.planInputs[planID] = values
}

func (s *Store) planInputValue(planID, name string) string {
	v, _ := s.planInput(planID, name)
	return v
}

func (s *Store) planInput(planID, name string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	v, ok := s.planInputs[planID][name]
	return v, ok
}

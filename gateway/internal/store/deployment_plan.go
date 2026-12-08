package store

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// A deployment plan is the durable record shared by the agent and the
// proposal card. The agent authors the plan (project, environment variables,
// compose resources); a human executes it stage by stage from the card, and
// the card writes stage state back into this same record. The agent reads that
// state to follow progress. It carries no secret value: a variable is declared
// by name and description, and the human supplies the value.
//
// The record is versioned. Every write bumps Version, and an agent edit must
// carry the version it last saw; a mismatch is a conflict that returns the
// current record instead of overwriting a change the agent did not see.

// Deployment plan statuses. Only a draft may be edited by the agent; once
// submitted, the card owns the record.
const (
	PlanStatusDraft     = "draft"
	PlanStatusSubmitted = "submitted"
	PlanStatusApproved  = "approved"
	PlanStatusRejected  = "rejected"
	PlanStatusExecuting = "executing"
	PlanStatusDone      = "done"
	PlanStatusFailed    = "failed"
)

// Per-resource execution state.
const (
	ResourcePending   = "pending"
	ResourceDeploying = "deploying"
	ResourceRunning   = "running"
	ResourceFailed    = "failed"
)

// ErrDeploymentPlanConflict means the plan changed since the version the
// caller held. The caller must re-read and re-evaluate, not resend blindly.
var ErrDeploymentPlanConflict = errors.New("deployment plan changed since it was read")

// PlanAction records the last write, so a reader can tell an agent edit from a
// human stage action.
type PlanAction struct {
	By     string    `json:"by"`     // "worker" or "human"
	Action string    `json:"action"` // plan_create, env_set, resource_add, ...
	At     time.Time `json:"at"`
}

// ResourceProgress is the live state of one resource as the card executes it.
type ResourceProgress struct {
	State           string `json:"state"`
	ApplicationUUID string `json:"applicationUuid,omitempty"`
	DeploymentUUID  string `json:"deploymentUuid,omitempty"`
	URL             string `json:"url,omitempty"`
	Error           string `json:"error,omitempty"`
}

// DeploymentPlanRec is one deployment plan and its stage state.
type DeploymentPlanRec struct {
	ID           string `json:"id"`
	RequestID    string `json:"requestId,omitempty"`
	Worker       string `json:"worker"`
	Slug         string `json:"slug"`
	ConnectionID string `json:"connectionId"`
	Status       string `json:"status"`
	Version      int    `json:"version"`
	// Plan is the content the agent authored. It is a coolify.DeployPlan so
	// the validator and the store share one shape.
	Plan coolify.DeployPlan `json:"plan"`
	// ProjectCreated is true once the project exists at Coolify. ProjectUUID
	// holds the resolved id, whether the plan named an existing project or the
	// card created a new one.
	ProjectCreated bool `json:"projectCreated,omitempty"`
	// EnvSet names the variables whose values a human has supplied. Values
	// themselves are never stored.
	EnvSet map[string]bool `json:"envSet,omitempty"`
	// ResourceState is the live execution state per resource name.
	ResourceState map[string]ResourceProgress `json:"resourceState,omitempty"`
	LastAction    PlanAction                  `json:"lastAction,omitempty"`
	CreatedAt     time.Time                   `json:"createdAt"`
	UpdatedAt     time.Time                   `json:"updatedAt"`
}

// DeploymentPlans returns every plan, oldest first.
func (s *Store) DeploymentPlans() []DeploymentPlanRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]DeploymentPlanRec{}, s.state.DeploymentPlans...)
}

// DeploymentPlan returns one plan by id.
func (s *Store) DeploymentPlan(id string) (DeploymentPlanRec, bool) {
	for _, r := range s.DeploymentPlans() {
		if r.ID == id {
			return r, true
		}
	}
	return DeploymentPlanRec{}, false
}

// ProposeDeploymentPlan creates a draft plan for a project. It performs no
// provider I/O and no mutation: the project is created later, from the card,
// and only when the plan names no existing project. A repeated requestId with
// the same project returns the stored plan.
func (s *Store) ProposeDeploymentPlan(caller WorkerRec, connectionID, requestID, projectName, projectUUID string) (DeploymentPlanRec, bool, error) {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\x00\r\n") {
		return DeploymentPlanRec{}, false, fmt.Errorf("requestId is required (maximum 128 characters)")
	}
	projectName = strings.TrimSpace(projectName)
	projectUUID = strings.TrimSpace(projectUUID)
	if projectName == "" {
		return DeploymentPlanRec{}, false, fmt.Errorf("a project name is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.DeploymentPlans {
		if r.Worker != caller.Name || r.RequestID != requestID {
			continue
		}
		if r.Plan.Project != projectName || r.Plan.ProjectUUID != projectUUID {
			return DeploymentPlanRec{}, false, fmt.Errorf("requestId already belongs to a different deployment plan")
		}
		return r, false, nil
	}
	if caller.InternetDisabled {
		return DeploymentPlanRec{}, false, fmt.Errorf("internet access is disabled for this worker")
	}
	var secret SecretRec
	for _, r := range s.state.Secrets {
		if r.ID == connectionID {
			secret = r
			break
		}
	}
	if secret.ID == "" || secret.Kind != coolify.Kind || !s.secretAssignedLocked(secret, caller.Slug) {
		return DeploymentPlanRec{}, false, fmt.Errorf("Coolify connection is unavailable to this worker")
	}
	now := time.Now().UTC()
	rec := DeploymentPlanRec{
		ID:             "plan_" + randID(),
		RequestID:      requestID,
		Worker:         caller.Name,
		Slug:           caller.Slug,
		ConnectionID:   connectionID,
		Status:         PlanStatusDraft,
		Version:        1,
		Plan:           coolify.DeployPlan{Project: projectName, ProjectUUID: projectUUID},
		ProjectCreated: projectUUID != "",
		LastAction:     PlanAction{By: "worker", Action: "plan_create", At: now},
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	s.state.DeploymentPlans = append(s.state.DeploymentPlans, rec)
	if err := s.save(); err != nil {
		s.state.DeploymentPlans = s.state.DeploymentPlans[:len(s.state.DeploymentPlans)-1]
		return DeploymentPlanRec{}, false, fmt.Errorf("could not persist deployment plan")
	}
	return rec, true, nil
}

// DeploymentPlanEnvSet replaces the plan's environment variable declarations.
// It carries no value. Editing is allowed only while the plan is a draft.
func (s *Store) DeploymentPlanEnvSet(caller WorkerRec, id string, expectedVersion int, vars []coolify.PlanEnvVar) (DeploymentPlanRec, bool, error) {
	return s.mutatePlan(caller, id, expectedVersion, func(rec *DeploymentPlanRec) error {
		rec.Plan.EnvVars = append([]coolify.PlanEnvVar(nil), vars...)
		return nil
	}, "env_set")
}

// DeploymentPlanResourceAdd upserts a resource by name, so a fix does not need
// a remove and an add.
func (s *Store) DeploymentPlanResourceAdd(caller WorkerRec, id string, expectedVersion int, res coolify.PlanResource) (DeploymentPlanRec, bool, error) {
	return s.mutatePlan(caller, id, expectedVersion, func(rec *DeploymentPlanRec) error {
		res.Name = strings.TrimSpace(res.Name)
		for i := range rec.Plan.Resources {
			if rec.Plan.Resources[i].Name == res.Name {
				rec.Plan.Resources[i] = res
				return nil
			}
		}
		rec.Plan.Resources = append(rec.Plan.Resources, res)
		return nil
	}, "resource_add")
}

// DeploymentPlanResourceRemove removes a resource by name. Removing a resource
// that has already deployed is a separate, explicit card action, so it is only
// reachable while the plan is a draft.
func (s *Store) DeploymentPlanResourceRemove(caller WorkerRec, id string, expectedVersion int, name string) (DeploymentPlanRec, bool, error) {
	return s.mutatePlan(caller, id, expectedVersion, func(rec *DeploymentPlanRec) error {
		name = strings.TrimSpace(name)
		out := rec.Plan.Resources[:0]
		for _, r := range rec.Plan.Resources {
			if r.Name != name {
				out = append(out, r)
			}
		}
		rec.Plan.Resources = out
		return nil
	}, "resource_remove")
}

// DeploymentPlanSubmit freezes the plan: the agent can no longer edit it and
// the card can execute it. The caller validates the plan first.
func (s *Store) DeploymentPlanSubmit(caller WorkerRec, id string, expectedVersion int) (DeploymentPlanRec, bool, error) {
	rec, conflict, err := s.mutatePlan(caller, id, expectedVersion, func(rec *DeploymentPlanRec) error {
		rec.Status = PlanStatusSubmitted
		return nil
	}, "submit")
	return rec, conflict, err
}

// mutatePlan applies one agent edit under the version fence. On a version
// mismatch it returns the current record and conflict=true; other failures
// return conflict=false.
func (s *Store) mutatePlan(caller WorkerRec, id string, expectedVersion int, fn func(*DeploymentPlanRec) error, action string) (DeploymentPlanRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planIndexLocked(id)
	if i < 0 {
		return DeploymentPlanRec{}, false, fmt.Errorf("deployment plan not found")
	}
	before := s.state.DeploymentPlans[i]
	rec := before
	if rec.Worker != caller.Name {
		return DeploymentPlanRec{}, false, fmt.Errorf("deployment plan not found")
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
	s.state.DeploymentPlans[i] = rec
	if err := s.save(); err != nil {
		s.state.DeploymentPlans[i] = before
		return before, false, fmt.Errorf("could not persist deployment plan")
	}
	return rec, false, nil
}

// DeploymentPlanProjectResolved records the project id after the card creates
// the project. It is not version-fenced: the card is the only writer once a
// plan is submitted.
func (s *Store) DeploymentPlanProjectResolved(id, projectUUID string) (DeploymentPlanRec, error) {
	return s.applyPlan(id, func(rec *DeploymentPlanRec) {
		rec.ProjectCreated = true
		rec.Plan.ProjectUUID = projectUUID
		rec.LastAction = PlanAction{By: "human", Action: "project_create", At: time.Now().UTC()}
	})
}

// DeploymentPlanEnvValueSet records that a human supplied a variable's value.
// The value is never passed here.
func (s *Store) DeploymentPlanEnvValueSet(id string, names []string) (DeploymentPlanRec, error) {
	return s.applyPlan(id, func(rec *DeploymentPlanRec) {
		if rec.EnvSet == nil {
			rec.EnvSet = map[string]bool{}
		}
		for _, name := range names {
			rec.EnvSet[name] = true
		}
		rec.LastAction = PlanAction{By: "human", Action: "env_values", At: time.Now().UTC()}
	})
}

// DeploymentPlanResourceProgress records one resource's live state.
func (s *Store) DeploymentPlanResourceProgress(id, name string, progress ResourceProgress) (DeploymentPlanRec, error) {
	return s.applyPlan(id, func(rec *DeploymentPlanRec) {
		if rec.ResourceState == nil {
			rec.ResourceState = map[string]ResourceProgress{}
		}
		rec.ResourceState[name] = progress
		rec.LastAction = PlanAction{By: "human", Action: "resource_" + progress.State, At: time.Now().UTC()}
	})
}

// DeploymentPlanStatus sets the plan's lifecycle status.
func (s *Store) DeploymentPlanStatus(id, status string) (DeploymentPlanRec, error) {
	return s.applyPlan(id, func(rec *DeploymentPlanRec) {
		rec.Status = status
		rec.LastAction = PlanAction{By: "human", Action: "status_" + status, At: time.Now().UTC()}
	})
}

// DeploymentPlanDecision records a human approve or reject on a submitted plan.
func (s *Store) DeploymentPlanDecision(id string, expectedVersion int, approve bool) (DeploymentPlanRec, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planIndexLocked(id)
	if i < 0 {
		return DeploymentPlanRec{}, false, fmt.Errorf("deployment plan not found")
	}
	before := s.state.DeploymentPlans[i]
	rec := before
	if rec.Status != PlanStatusSubmitted {
		return rec, false, fmt.Errorf("a %s plan cannot be decided", rec.Status)
	}
	if rec.Version != expectedVersion {
		return rec, true, nil
	}
	rec.Status = PlanStatusRejected
	if approve {
		rec.Status = PlanStatusApproved
	}
	rec.Version++
	rec.LastAction = PlanAction{By: "human", Action: "decision", At: time.Now().UTC()}
	rec.UpdatedAt = rec.LastAction.At
	s.state.DeploymentPlans[i] = rec
	if err := s.save(); err != nil {
		s.state.DeploymentPlans[i] = before
		return before, false, fmt.Errorf("could not persist deployment plan")
	}
	return rec, false, nil
}

func (s *Store) applyPlan(id string, fn func(*DeploymentPlanRec)) (DeploymentPlanRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := s.planIndexLocked(id)
	if i < 0 {
		return DeploymentPlanRec{}, fmt.Errorf("deployment plan not found")
	}
	before := s.state.DeploymentPlans[i]
	rec := before
	fn(&rec)
	rec.Version++
	rec.UpdatedAt = rec.LastAction.At
	s.state.DeploymentPlans[i] = rec
	if err := s.save(); err != nil {
		s.state.DeploymentPlans[i] = before
		return before, fmt.Errorf("could not persist deployment plan")
	}
	return rec, nil
}

func (s *Store) planIndexLocked(id string) int {
	for i := range s.state.DeploymentPlans {
		if s.state.DeploymentPlans[i].ID == id {
			return i
		}
	}
	return -1
}

package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// A deploy card is the durable plan a worker authors before a first deploy:
// the project, the environment variables to declare, the resources and their
// compose documents, and the deploy order. It carries no secret value and
// performs no Coolify mutation. A human reviews the card; execution is a
// separate step against the live resources.
//
// The card is versioned so an agent edit cannot silently overwrite a change a
// human made in between. Every update carries the version the agent last saw;
// a mismatch is a conflict, not a merge.

// Deploy card statuses. A card stays proposed until its plan is executed or
// abandoned; the version fence, not the status, guards an edit.
const (
	DeployCardProposed = "proposed"
	DeployCardApproved = "approved"
	DeployCardRejected = "rejected"
)

// ErrDeployCardConflict means the card changed since the version the caller
// held. The caller must re-read and re-apply rather than overwrite.
var ErrDeployCardConflict = errors.New("deploy card changed since it was read")

// maxDeployCardHistory caps the retained prior plans. The card keeps enough
// versions to revert an edit, not a full audit log.
const maxDeployCardHistory = 20

// DeployCardRec is one worker-authored deploy plan.
type DeployCardRec struct {
	ID           string `json:"id"`
	RequestID    string `json:"requestId"`
	Worker       string `json:"worker"`
	Slug         string `json:"slug"`
	ConnectionID string `json:"connectionId"`
	Project      string `json:"project"`
	ProjectUUID  string `json:"projectUuid,omitempty"`
	// Plan is the validated coolify.DeployPlan, stored as the worker wrote it.
	Plan      json.RawMessage `json:"plan"`
	Rationale string          `json:"rationale"`
	Version   int             `json:"version"`
	Status    string          `json:"status"`
	// History holds the plans this card replaced, oldest first, so a revert
	// can restore one without the worker re-sending it.
	History   []json.RawMessage `json:"history,omitempty"`
	CreatedAt time.Time         `json:"createdAt"`
	UpdatedAt time.Time         `json:"updatedAt"`
}

// DeployCards returns every card, oldest first.
func (s *Store) DeployCards() []DeployCardRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]DeployCardRec{}, s.state.DeployCards...)
}

// DeployCard returns one card by id.
func (s *Store) DeployCard(id string) (DeployCardRec, bool) {
	for _, r := range s.DeployCards() {
		if r.ID == id {
			return r, true
		}
	}
	return DeployCardRec{}, false
}

// ProposeDeployCard records a card. It performs no provider I/O and no
// mutation: the caller has validated the plan against the live topology. A
// repeated requestId with the same payload returns the stored card; a
// different payload under the same requestId is an error.
func (s *Store) ProposeDeployCard(caller WorkerRec, connectionID, requestID, project, projectUUID string, plan json.RawMessage, rationale string) (DeployCardRec, bool, error) {
	requestID = strings.TrimSpace(requestID)
	rationale = strings.TrimSpace(rationale)
	if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\x00\r\n") {
		return DeployCardRec{}, false, fmt.Errorf("requestId is required (maximum 128 characters)")
	}
	if rationale == "" || len(rationale) > 10000 {
		return DeployCardRec{}, false, fmt.Errorf("rationale is required (maximum 10000 characters)")
	}
	if len(plan) == 0 || !json.Valid(plan) {
		return DeployCardRec{}, false, fmt.Errorf("a valid plan is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.DeployCards {
		if r.Worker != caller.Name || r.RequestID != requestID {
			continue
		}
		if r.Project != project || r.ProjectUUID != projectUUID || !bytes.Equal(r.Plan, plan) || r.Rationale != rationale {
			return DeployCardRec{}, false, fmt.Errorf("requestId already belongs to a different deploy card")
		}
		return r, false, nil
	}
	if caller.InternetDisabled {
		return DeployCardRec{}, false, fmt.Errorf("internet access is disabled for this worker")
	}
	var secret SecretRec
	for _, r := range s.state.Secrets {
		if r.ID == connectionID {
			secret = r
			break
		}
	}
	if secret.ID == "" || secret.Kind != coolify.Kind || !s.secretAssignedLocked(secret, caller.Slug) {
		return DeployCardRec{}, false, fmt.Errorf("Coolify connection is unavailable to this worker")
	}
	now := time.Now().UTC()
	rec := DeployCardRec{
		ID:           "card_" + randID(),
		RequestID:    requestID,
		Worker:       caller.Name,
		Slug:         caller.Slug,
		ConnectionID: connectionID,
		Project:      project,
		ProjectUUID:  projectUUID,
		Plan:         append(json.RawMessage(nil), plan...),
		Rationale:    rationale,
		Version:      1,
		Status:       DeployCardProposed,
		CreatedAt:    now,
		UpdatedAt:    now,
	}
	s.state.DeployCards = append(s.state.DeployCards, rec)
	if err := s.save(); err != nil {
		s.state.DeployCards = s.state.DeployCards[:len(s.state.DeployCards)-1]
		return DeployCardRec{}, false, fmt.Errorf("could not persist deploy card")
	}
	return rec, true, nil
}

// UpdateDeployCard replaces the plan of an undecided card the worker owns. The
// expected version must match the stored one; otherwise the caller acted on a
// stale read and the update is refused.
func (s *Store) UpdateDeployCard(caller WorkerRec, id string, expectedVersion int, project, projectUUID string, plan json.RawMessage, rationale string) (DeployCardRec, error) {
	if len(plan) == 0 || !json.Valid(plan) {
		return DeployCardRec{}, fmt.Errorf("a valid plan is required")
	}
	rationale = strings.TrimSpace(rationale)
	if rationale == "" || len(rationale) > 10000 {
		return DeployCardRec{}, fmt.Errorf("rationale is required (maximum 10000 characters)")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.deployCardIndexLocked(id)
	if idx < 0 {
		return DeployCardRec{}, fmt.Errorf("deploy card not found")
	}
	rec := s.state.DeployCards[idx]
	if rec.Worker != caller.Name {
		return DeployCardRec{}, fmt.Errorf("deploy card not found")
	}
	if rec.Status != DeployCardProposed {
		return DeployCardRec{}, fmt.Errorf("a %s card can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		return DeployCardRec{}, ErrDeployCardConflict
	}
	rec.History = append(capHistory(rec.History), rec.Plan)
	rec.Plan = append(json.RawMessage(nil), plan...)
	rec.Project, rec.ProjectUUID, rec.Rationale = project, projectUUID, rationale
	rec.Version++
	rec.UpdatedAt = time.Now().UTC()
	s.state.DeployCards[idx] = rec
	if err := s.save(); err != nil {
		return DeployCardRec{}, fmt.Errorf("could not persist deploy card")
	}
	return rec, nil
}

// RevertDeployCard restores the plan the card carried before its last update.
// It is the agent-side undo of a bad edit, not a deployment rollback: no
// resource changes.
func (s *Store) RevertDeployCard(caller WorkerRec, id string, expectedVersion int) (DeployCardRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.deployCardIndexLocked(id)
	if idx < 0 {
		return DeployCardRec{}, fmt.Errorf("deploy card not found")
	}
	rec := s.state.DeployCards[idx]
	if rec.Worker != caller.Name {
		return DeployCardRec{}, fmt.Errorf("deploy card not found")
	}
	if rec.Status != DeployCardProposed {
		return DeployCardRec{}, fmt.Errorf("a %s card can no longer be edited", rec.Status)
	}
	if rec.Version != expectedVersion {
		return DeployCardRec{}, ErrDeployCardConflict
	}
	if len(rec.History) == 0 {
		return DeployCardRec{}, fmt.Errorf("this card has no earlier version to revert to")
	}
	rec.Plan = rec.History[len(rec.History)-1]
	rec.History = rec.History[:len(rec.History)-1]
	rec.Version++
	rec.UpdatedAt = time.Now().UTC()
	s.state.DeployCards[idx] = rec
	if err := s.save(); err != nil {
		return DeployCardRec{}, fmt.Errorf("could not persist deploy card")
	}
	return rec, nil
}

func (s *Store) deployCardIndexLocked(id string) int {
	for i := range s.state.DeployCards {
		if s.state.DeployCards[i].ID == id {
			return i
		}
	}
	return -1
}

// capHistory keeps a copy of the prior plan and trims the oldest versions so
// the card does not grow without bound.
func capHistory(history []json.RawMessage) []json.RawMessage {
	if len(history) >= maxDeployCardHistory {
		history = history[len(history)-maxDeployCardHistory+1:]
	}
	return history
}

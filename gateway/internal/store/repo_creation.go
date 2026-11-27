package store

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

type RepoCreationRec struct {
	ID           string `json:"id"`
	RequestID    string `json:"requestId"`
	Worker       string `json:"worker"`
	Slug         string `json:"slug"`
	ConnectionID string `json:"connectionId"`
	Provider     string `json:"provider"`
	BaseURL      string `json:"baseURL"`
	TokenType    string `json:"tokenType"`
	gitaccess.Creation
	Rationale  string                `json:"rationale"`
	Revision   int                   `json:"revision"`
	Status     string                `json:"status"`
	Automatic  bool                  `json:"automatic"`
	Approved   bool                  `json:"approved"`
	Retryable  bool                  `json:"retryable"`
	Error      string                `json:"error,omitempty"`
	Repository *gitaccess.Repository `json:"repository,omitempty"`
	CreatedAt  time.Time             `json:"createdAt"`
	UpdatedAt  time.Time             `json:"updatedAt"`
}

func (s *Store) RepoCreations() []RepoCreationRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]RepoCreationRec{}, s.state.RepoCreations...)
}
func (s *Store) RepoCreation(id string) (RepoCreationRec, bool) {
	for _, r := range s.RepoCreations() {
		if r.ID == id {
			return r, true
		}
	}
	return RepoCreationRec{}, false
}

// ProposeRepoCreation pins the destination at submission and namespaces retry
// keys by caller. Identical retries are reads, never fresh execution attempts.
func (s *Store) ProposeRepoCreation(caller WorkerRec, requestID, connectionID string, in gitaccess.Creation, rationale string) (RepoCreationRec, bool, error) {
	if err := in.Validate(); err != nil {
		return RepoCreationRec{}, false, err
	}
	if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\x00\r\n") || strings.TrimSpace(rationale) == "" || len(rationale) > 10000 {
		return RepoCreationRec{}, false, fmt.Errorf("requestId (maximum 128 bytes) and rationale (maximum 10000 bytes) required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.RepoCreations {
		if r.Worker != caller.Name || r.RequestID != requestID {
			continue
		}
		if r.ConnectionID != connectionID || r.Creation != in || r.Rationale != rationale {
			return RepoCreationRec{}, false, fmt.Errorf("requestId already belongs to a different repository creation payload")
		}
		return r, false, nil
	}
	if caller.InternetDisabled {
		return RepoCreationRec{}, false, fmt.Errorf("internet access is disabled for this worker")
	}
	var secret SecretRec
	found := false
	for _, r := range s.state.Secrets {
		if r.ID == connectionID {
			secret = r
			found = true
			break
		}
	}
	if !found || secret.Kind != gitaccess.Kind || secret.Git == nil || !s.secretVisibleLocked(secret, caller.Slug) {
		return RepoCreationRec{}, false, fmt.Errorf("Git connection is unavailable to this worker")
	}
	now := time.Now().UTC()
	r := RepoCreationRec{ID: "repo_" + randID(), RequestID: requestID, Worker: caller.Name, Slug: caller.Slug, ConnectionID: connectionID, Provider: secret.Git.Provider, BaseURL: secret.Git.BaseURL, TokenType: secret.Git.TokenType, Creation: in, Rationale: rationale, Revision: 1, Status: "proposed", Automatic: secret.Git.AllowRepoCreationWithoutApproval, CreatedAt: now, UpdatedAt: now}
	if r.Automatic {
		r.Status = "ready"
	}
	s.state.RepoCreations = append(s.state.RepoCreations, r)
	if err := s.save(); err != nil {
		s.state.RepoCreations = s.state.RepoCreations[:len(s.state.RepoCreations)-1]
		return RepoCreationRec{}, false, fmt.Errorf("could not persist repository creation request")
	}
	return r, true, nil
}

// ExecuteRepoCreation durably marks execution before touching the provider.
// The exact revision is approved by the host; workers cannot approve or retry.
func (s *Store) ExecuteRepoCreation(ctx context.Context, client *http.Client, id string, revision int, human bool) (RepoCreationRec, error) {
	s.mu.Lock()
	idx := -1
	for i, r := range s.state.RepoCreations {
		if r.ID == id {
			idx = i
			break
		}
	}
	if idx < 0 {
		s.mu.Unlock()
		return RepoCreationRec{}, fmt.Errorf("repository request not found")
	}
	r := s.state.RepoCreations[idx]
	if r.Revision != revision {
		s.mu.Unlock()
		return r, fmt.Errorf("repository request revision changed; reopen the card")
	}
	if r.Status == "created" {
		s.mu.Unlock()
		return r, nil
	}
	allowed := human && (r.Status == "proposed" || r.Status == "failed" && r.Retryable) || !human && r.Automatic && r.Status == "ready"
	if !allowed {
		s.mu.Unlock()
		return r, fmt.Errorf("repository request cannot execute in its current state")
	}
	var secret SecretRec
	for _, sr := range s.state.Secrets {
		if sr.ID == r.ConnectionID {
			secret = sr
			break
		}
	}
	valid := secret.Kind == gitaccess.Kind && secret.Git != nil && s.secretVisibleLocked(secret, r.Slug)
	if valid {
		valid = secret.Git.Provider == r.Provider && secret.Git.BaseURL == r.BaseURL && secret.Git.TokenType == r.TokenType
	}
	if valid && !human {
		valid = secret.Git.AllowRepoCreationWithoutApproval
	}
	for _, w := range s.state.Workers {
		if w.Name == r.Worker && w.InternetDisabled {
			valid = false
		}
	}
	if !valid {
		s.mu.Unlock()
		return r, fmt.Errorf("Git connection, worker access, or destination changed; creation was not attempted")
	}
	old := r
	r.Approved = human || r.Approved
	r.Status = "creating"
	r.Error = ""
	r.Retryable = false
	r.Revision++
	r.UpdatedAt = time.Now().UTC()
	s.state.RepoCreations[idx] = r
	if err := s.save(); err != nil {
		s.state.RepoCreations[idx] = old
		s.mu.Unlock()
		return old, fmt.Errorf("could not persist execution; creation was not attempted")
	}
	s.mu.Unlock()
	repo, createErr := gitaccess.Create(ctx, client, *secret.Git, secret.Value, secret.ID, r.Creation)
	r.Status = "created"
	r.Repository = &repo
	if createErr != nil {
		r.Repository = nil
		r.Status = "failed"
		r.Error = createErr.Error()
		var e *gitaccess.CreationError
		if errors.As(createErr, &e) {
			r.Retryable = e.Retryable
			if e.Ambiguous {
				r.Status = "unknown"
			}
		}
	}
	r.Revision++
	r.UpdatedAt = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	previous := s.state.RepoCreations[idx]
	s.state.RepoCreations[idx] = r
	if err := s.save(); err != nil {
		s.state.RepoCreations[idx] = previous
		return previous, fmt.Errorf("could not persist creation outcome; inspect the Git server before taking further action")
	}
	kind := ActivityKindMilestone
	text := "Created Git repository"
	if createErr != nil {
		kind = ActivityKindNote
		text = "Git repository creation failed; inspect the request result"
	}
	// InsertActivity has its own database/topic locks, not the store mutex.
	if s.activitiesDB != nil {
		_, _ = s.InsertActivity(Activity{Worker: r.Worker, Slug: r.Slug, Kind: kind, Text: text})
	}
	return r, nil
}

func (s *Store) RejectRepoCreation(id string, revision int) (RepoCreationRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, r := range s.state.RepoCreations {
		if r.ID != id {
			continue
		}
		if r.Revision != revision || r.Status != "proposed" {
			return r, fmt.Errorf("repository request is no longer undecided; reopen the card")
		}
		old := r
		r.Status = "rejected"
		r.Revision++
		r.UpdatedAt = time.Now().UTC()
		s.state.RepoCreations[i] = r
		if err := s.save(); err != nil {
			s.state.RepoCreations[i] = old
			return old, err
		}
		return r, nil
	}
	return RepoCreationRec{}, fmt.Errorf("repository request not found")
}

// RecoverRepoCreations never replays a mutation after a gateway restart.
func (s *Store) recoverRepoCreations() error {
	changed := false
	for i, r := range s.state.RepoCreations {
		if r.Status != "creating" {
			continue
		}
		r.Status = "unknown"
		r.Error = "Gateway restarted during repository creation. Inspect the Git server; this request will not be retried."
		r.Retryable = false
		r.Revision++
		s.state.RepoCreations[i] = r
		changed = true
	}
	if changed {
		return s.save()
	}
	return nil
}

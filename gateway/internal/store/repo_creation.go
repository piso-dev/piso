package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"piso/gateway/internal/gitaccess"
)

// RepoCreationRec is the repo-creation projection of a generic ExternalAction.
// The dashboard, the MCP tool, and the Git routes still speak this shape; the
// storage is the shared action record.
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

const (
	gitActionKind   = ProviderGit
	gitActionCreate = ActionCreateRepo
)

// repoCreationTarget is the pinned payload of a repo-creation action. The host
// provider, base URL, and token type are snapshotted so a repointed connection
// is caught before execution.
type repoCreationTarget struct {
	HostProvider string             `json:"hostProvider"`
	BaseURL      string             `json:"baseURL"`
	TokenType    string             `json:"tokenType"`
	Creation     gitaccess.Creation `json:"creation"`
}

type gitRepoProvider struct{}

func (gitRepoProvider) Kind() string               { return gitActionKind }
func (gitRepoProvider) Action() string             { return gitActionCreate }
func (gitRepoProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitRepoProvider) Inline() bool               { return true }
func (gitRepoProvider) InProgressStatus() string   { return "creating" }
func (gitRepoProvider) MaxDuration() time.Duration { return 0 }
func (gitRepoProvider) SuccessStatus() string      { return "created" }
func (gitRepoProvider) Automatic(secret SecretRec) bool {
	return secret.Git != nil && secret.Git.AllowRepoCreationWithoutApproval
}

func (gitRepoProvider) Validate(target json.RawMessage) error {
	t, err := decodeRepoCreationTarget(target)
	if err != nil {
		return err
	}
	return t.Creation.Validate()
}

// ExpandTarget pins the connection destination at authoring time, the way
// ProposeRepoCreation does for the standalone proposal path. A plan step has no
// such call, so without this hook the stored target carries no hostProvider,
// baseURL, or tokenType, and Revalidate refuses it at run time as a changed
// destination. The worker cannot supply these values: the Git connection
// configuration is never exposed to it.
func (gitRepoProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeRepoCreationTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return nil, fmt.Errorf("Git connection is unavailable to this worker")
	}
	t.HostProvider = secret.Git.Provider
	t.BaseURL = secret.Git.BaseURL
	t.TokenType = secret.Git.TokenType
	return json.Marshal(t)
}

func (gitRepoProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeRepoCreationTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if secret.Git.Provider != t.HostProvider || secret.Git.BaseURL != t.BaseURL || secret.Git.TokenType != t.TokenType {
		return fmt.Errorf("Git connection destination changed; creation was not attempted")
	}
	if !human && !secret.Git.AllowRepoCreationWithoutApproval {
		return fmt.Errorf("Git connection no longer allows creation without approval")
	}
	return nil
}

func (gitRepoProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeRepoCreationTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	repo, err := gitaccess.Create(ctx, client, *secret.Git, secret.GitToken(true), secret.ID, t.Creation)
	if err != nil {
		var ce *gitaccess.CreationError
		if errors.As(err, &ce) {
			return nil, &ActionError{Retryable: ce.Retryable, Ambiguous: ce.Ambiguous, Err: err}
		}
		return nil, err
	}
	return json.Marshal(repo)
}

func init() { registerActionProvider(gitRepoProvider{}) }

func decodeRepoCreationTarget(target json.RawMessage) (repoCreationTarget, error) {
	var t repoCreationTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid repository creation target")
	}
	return t, nil
}

// repoCreationView projects an action back to the shape the Git surface
// exposes. A record that is not a repo creation is dropped.
func repoCreationView(rec ExternalActionRec) (RepoCreationRec, bool) {
	if rec.Provider != gitActionKind || rec.Action != gitActionCreate {
		return RepoCreationRec{}, false
	}
	t, err := decodeRepoCreationTarget(rec.Target)
	if err != nil {
		return RepoCreationRec{}, false
	}
	out := RepoCreationRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, Provider: t.HostProvider, BaseURL: t.BaseURL,
		TokenType: t.TokenType, Creation: t.Creation, Rationale: rec.Rationale,
		Revision: rec.Revision, Status: rec.Status, Automatic: rec.Automatic,
		Approved: rec.Approved, Retryable: rec.Retryable, Error: rec.Error,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	if len(rec.Result) > 0 {
		var repo gitaccess.Repository
		if json.Unmarshal(rec.Result, &repo) == nil {
			out.Repository = &repo
		}
	}
	return out, true
}

func (s *Store) RepoCreations() []RepoCreationRec {
	out := []RepoCreationRec{}
	for _, rec := range s.ExternalActions() {
		if view, ok := repoCreationView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) RepoCreation(id string) (RepoCreationRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok {
		return RepoCreationRec{}, false
	}
	return repoCreationView(rec)
}

// ProposeRepoCreation pins the destination at submission and namespaces retry
// keys by caller. Identical retries are reads, never fresh execution attempts.
func (s *Store) ProposeRepoCreation(caller WorkerRec, requestID, connectionID string, in gitaccess.Creation, rationale string) (RepoCreationRec, bool, error) {
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != gitaccess.Kind || secret.Git == nil {
		return RepoCreationRec{}, false, fmt.Errorf("Git connection is unavailable to this worker")
	}
	target, err := json.Marshal(repoCreationTarget{
		HostProvider: secret.Git.Provider,
		BaseURL:      secret.Git.BaseURL,
		TokenType:    secret.Git.TokenType,
		Creation:     in,
	})
	if err != nil {
		return RepoCreationRec{}, false, fmt.Errorf("invalid repository creation target")
	}
	rec, created, err := s.ProposeExternalAction(caller, gitActionKind, gitActionCreate, requestID, connectionID, target, rationale)
	if err != nil {
		return RepoCreationRec{}, false, err
	}
	view, ok := repoCreationView(rec)
	if !ok {
		return RepoCreationRec{}, false, fmt.Errorf("could not read the repository creation proposal")
	}
	return view, created, nil
}

func (s *Store) ExecuteRepoCreation(ctx context.Context, client *http.Client, id string, revision int, human bool) (RepoCreationRec, error) {
	rec, err := s.ExecuteExternalAction(ctx, client, id, revision, human)
	view, ok := repoCreationView(rec)
	if !ok {
		return RepoCreationRec{}, err
	}
	return view, err
}

func (s *Store) RejectRepoCreation(id string, revision int) (RepoCreationRec, error) {
	rec, err := s.RejectExternalAction(id, revision)
	view, ok := repoCreationView(rec)
	if !ok {
		return RepoCreationRec{}, err
	}
	return view, err
}

// toExternalAction converts a legacy repo-creation row. It is used only by the
// v14→v15 migration.
func (r RepoCreationRec) toExternalAction() (ExternalActionRec, bool) {
	target, err := json.Marshal(repoCreationTarget{
		HostProvider: r.Provider,
		BaseURL:      r.BaseURL,
		TokenType:    r.TokenType,
		Creation:     r.Creation,
	})
	if err != nil {
		return ExternalActionRec{}, false
	}
	out := ExternalActionRec{
		ID: r.ID, RequestID: r.RequestID, Worker: r.Worker, Slug: r.Slug,
		ConnectionID: r.ConnectionID, Provider: gitActionKind, Action: gitActionCreate,
		Target: target, Rationale: r.Rationale, Revision: r.Revision, Status: r.Status,
		Automatic: r.Automatic, Approved: r.Approved, Retryable: r.Retryable, Error: r.Error,
		CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
	if r.Repository != nil {
		if raw, err := json.Marshal(r.Repository); err == nil {
			out.Result = raw
		}
	}
	return out, true
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

// A git wait gate pauses a plan until a branch moves. It is the merge gate: the
// plan is provisioned before the merge, the gate records the branch head at
// submit time, and the plan resumes by itself when a later commit lands. It
// performs no mutation and needs no approval beyond the plan's.

const defaultGateDeadline = 7 * 24 * time.Hour

// gitWaitMergeTarget is the pinned payload of a merge gate.
type gitWaitMergeTarget struct {
	Repository string `json:"repository"`
	Branch     string `json:"branch"`
	// Timeout is the optional wait bound in seconds. Zero uses the default.
	TimeoutSeconds int `json:"timeoutSeconds,omitempty"`
}

// gitWaitMergeHandle is the persisted poll state. Base is the branch head read
// at submit time; a different head means the wait is satisfied.
type gitWaitMergeHandle struct {
	Repository string    `json:"repository"`
	Branch     string    `json:"branch"`
	Base       string    `json:"base,omitempty"`
	Deadline   time.Time `json:"deadline"`
}

type gitWaitMergeProvider struct{}

func (gitWaitMergeProvider) Kind() string               { return ProviderGit }
func (gitWaitMergeProvider) Action() string             { return ActionWaitMerge }
func (gitWaitMergeProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitWaitMergeProvider) Inline() bool               { return false }
func (gitWaitMergeProvider) Automatic(SecretRec) bool   { return false }
func (gitWaitMergeProvider) InProgressStatus() string   { return "waiting" }
func (gitWaitMergeProvider) SuccessStatus() string      { return "merged" }
func (gitWaitMergeProvider) MaxDuration() time.Duration { return 0 }
func (gitWaitMergeProvider) Gate() bool                 { return true }

func (gitWaitMergeProvider) Validate(target json.RawMessage) error {
	t, err := decodeGitWaitMergeTarget(target)
	if err != nil {
		return err
	}
	if _, _, ok := splitRepoRef(t.Repository); !ok {
		return fmt.Errorf("repository must be owner/name")
	}
	if strings.TrimSpace(t.Branch) == "" {
		return fmt.Errorf("a branch is required")
	}
	if t.TimeoutSeconds < 0 {
		return fmt.Errorf("timeoutSeconds must not be negative")
	}
	return nil
}

func (gitWaitMergeProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if _, _, err := secret.Git.Normalize(); err != nil {
		return fmt.Errorf("Git connection is invalid")
	}
	// A gate only reads, so it needs no separate approval.
	return nil
}

func (p gitWaitMergeProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeGitWaitMergeTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	base, err := gitaccess.GetBranch(ctx, client, *secret.Git, secret.Value, t.Repository, t.Branch)
	if err != nil && !errors.Is(err, gitaccess.ErrBranchNotFound) {
		return nil, err
	}
	deadline := time.Now().Add(defaultGateDeadline)
	if t.TimeoutSeconds > 0 {
		deadline = time.Now().Add(time.Duration(t.TimeoutSeconds) * time.Second)
	}
	return json.Marshal(gitWaitMergeHandle{
		Repository: t.Repository,
		Branch:     t.Branch,
		Base:       base,
		Deadline:   deadline.UTC(),
	})
}

func (p gitWaitMergeProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h gitWaitMergeHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the gate state could not be read"}, nil
	}
	sha, err := gitaccess.GetBranch(ctx, client, *secret.Git, secret.Value, h.Repository, h.Branch)
	if errors.Is(err, gitaccess.ErrBranchNotFound) {
		if time.Now().After(h.Deadline) {
			return PollState{Failed: true, Detail: "the branch was not created before the deadline"}, nil
		}
		return PollState{Running: true}, nil
	}
	if err != nil {
		// A transport error is transient; leave the record for the next tick.
		return PollState{}, err
	}
	if h.Base != "" && sha == h.Base {
		if time.Now().After(h.Deadline) {
			return PollState{Failed: true, Detail: "the branch did not change before the deadline"}, nil
		}
		return PollState{Running: true}, nil
	}
	result, _ := json.Marshal(map[string]any{
		"repository": h.Repository,
		"branch":     h.Branch,
		"commit":     sha,
		"base":       h.Base,
	})
	return PollState{Detail: "commit " + sha, Result: result}, nil
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly; this path is for a direct caller only.
func (p gitWaitMergeProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	handle, err := p.Submit(ctx, client, secret, rec)
	if err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
		state, err := p.Poll(ctx, client, secret, rec, handle)
		if err != nil {
			continue
		}
		if state.Running {
			continue
		}
		if state.Failed {
			return nil, fmt.Errorf("%s", state.Detail)
		}
		if len(state.Result) > 0 {
			return state.Result, nil
		}
		return handle, nil
	}
}

func init() { registerActionProvider(gitWaitMergeProvider{}) }

func decodeGitWaitMergeTarget(target json.RawMessage) (gitWaitMergeTarget, error) {
	var t gitWaitMergeTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid merge gate target")
	}
	return t, nil
}

// splitRepoRef checks an "owner/name" reference without importing a path
// helper into this package.
func splitRepoRef(repository string) (string, string, bool) {
	parts := strings.Split(strings.TrimSpace(repository), "/")
	if len(parts) != 2 || parts[0] == "" || parts[1] == "" || parts[0] == "." || parts[1] == "." || parts[0] == ".." || parts[1] == ".." {
		return "", "", false
	}
	return parts[0], parts[1], true
}

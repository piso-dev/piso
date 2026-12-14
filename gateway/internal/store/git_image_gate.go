package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

// A package gate pauses a plan until the built image is published. It is the
// artifact half of a release: the merge gate waits for the commit, this waits
// for the container image that the CI pipeline pushes for that commit. It is
// read-only and polls the Git server's package API with the same token.

const defaultImageGateDeadline = 24 * time.Hour

type gitWaitImageTarget struct {
	Owner   string `json:"owner"`
	Package string `json:"package"`
	Version string `json:"version"`
	// Type is the package type; empty means "container".
	Type           string `json:"type,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

type gitWaitImageHandle struct {
	Owner    string    `json:"owner"`
	Package  string    `json:"package"`
	Version  string    `json:"version"`
	Type     string    `json:"type"`
	Deadline time.Time `json:"deadline"`
}

type gitWaitImageProvider struct{}

func (gitWaitImageProvider) Kind() string               { return ProviderGit }
func (gitWaitImageProvider) Action() string             { return ActionWaitImage }
func (gitWaitImageProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitWaitImageProvider) Inline() bool               { return false }
func (gitWaitImageProvider) Automatic(SecretRec) bool   { return false }
func (gitWaitImageProvider) InProgressStatus() string   { return "waiting" }
func (gitWaitImageProvider) SuccessStatus() string      { return "published" }
func (gitWaitImageProvider) MaxDuration() time.Duration { return 0 }
func (gitWaitImageProvider) Gate() bool                 { return true }

func (gitWaitImageProvider) Validate(target json.RawMessage) error {
	t, err := decodeGitWaitImageTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.Owner) == "" || strings.TrimSpace(t.Package) == "" || strings.TrimSpace(t.Version) == "" {
		return fmt.Errorf("owner, package and version are required")
	}
	if t.TimeoutSeconds < 0 {
		return fmt.Errorf("timeoutSeconds must not be negative")
	}
	return nil
}

func (gitWaitImageProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if _, _, err := secret.Git.Normalize(); err != nil {
		return fmt.Errorf("Git connection is invalid")
	}
	return nil
}

func (p gitWaitImageProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeGitWaitImageTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	ptype := strings.TrimSpace(t.Type)
	if ptype == "" {
		ptype = "container"
	}
	deadline := time.Now().Add(defaultImageGateDeadline)
	if t.TimeoutSeconds > 0 {
		deadline = time.Now().Add(time.Duration(t.TimeoutSeconds) * time.Second)
	}
	return json.Marshal(gitWaitImageHandle{
		Owner: t.Owner, Package: t.Package, Version: t.Version, Type: ptype,
		Deadline: deadline.UTC(),
	})
}

func (p gitWaitImageProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h gitWaitImageHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the image gate state could not be read"}, nil
	}
	exists, err := gitaccess.PackageVersionExists(ctx, client, *secret.Git, secret.Value, h.Owner, h.Type, h.Package, h.Version)
	if err != nil {
		return PollState{}, err
	}
	if exists {
		result, _ := json.Marshal(map[string]any{
			"owner": h.Owner, "package": h.Package, "version": h.Version,
			"type": h.Type, "published": true,
		})
		return PollState{Detail: "image published", Result: result}, nil
	}
	if time.Now().After(h.Deadline) {
		return PollState{Failed: true, Detail: "the image was not published before the deadline"}, nil
	}
	return PollState{Running: true}, nil
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly; this path is for a direct caller only.
func (p gitWaitImageProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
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

func init() { registerActionProvider(gitWaitImageProvider{}) }

func decodeGitWaitImageTarget(target json.RawMessage) (gitWaitImageTarget, error) {
	var t gitWaitImageTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid image gate target")
	}
	return t, nil
}

package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"path"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

// A CI gate pauses a plan until the Actions run for a commit finishes. It is
// the release gate: it polls the Git server's Actions API, succeeds on a green
// run, and reports the failure with a bounded log tail. A green run from a
// gateway-owned workflow already implies the image was pushed, so no registry
// or package name is needed.

const defaultCIGateDeadline = 2 * time.Hour
const ciLogTailBytes = 2000

type gitWaitCITarget struct {
	Repository string `json:"repository"`
	Commit     string `json:"commit"`
	// Event is the workflow event; empty means "push".
	Event string `json:"event,omitempty"`
	// Workflow matches a run's workflow path suffix, for example
	// ".gitea/workflows/release.yml". Empty considers every run for the commit.
	Workflow       string `json:"workflow,omitempty"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

type gitWaitCIHandle struct {
	Repository string    `json:"repository"`
	Commit     string    `json:"commit"`
	Event      string    `json:"event"`
	Workflow   string    `json:"workflow,omitempty"`
	Deadline   time.Time `json:"deadline"`
}

type gitWaitCIProvider struct{}

func (gitWaitCIProvider) Kind() string               { return ProviderGit }
func (gitWaitCIProvider) Action() string             { return ActionWaitCI }
func (gitWaitCIProvider) ConnectionKind() string     { return gitaccess.Kind }
func (gitWaitCIProvider) Inline() bool               { return false }
func (gitWaitCIProvider) Automatic(SecretRec) bool   { return false }
func (gitWaitCIProvider) InProgressStatus() string   { return "waiting" }
func (gitWaitCIProvider) SuccessStatus() string      { return "ci_succeeded" }
func (gitWaitCIProvider) MaxDuration() time.Duration { return 0 }
func (gitWaitCIProvider) Gate() bool                 { return true }

func (gitWaitCIProvider) Validate(target json.RawMessage) error {
	t, err := decodeGitWaitCITarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.Repository) == "" {
		return fmt.Errorf("repository is required")
	}
	if strings.TrimSpace(t.Commit) == "" {
		return fmt.Errorf("commit is required")
	}
	if t.TimeoutSeconds < 0 {
		return fmt.Errorf("timeoutSeconds must not be negative")
	}
	return nil
}

func (gitWaitCIProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != gitaccess.Kind || secret.Git == nil {
		return fmt.Errorf("Git connection is unavailable to this worker")
	}
	if _, _, err := secret.Git.Normalize(); err != nil {
		return fmt.Errorf("Git connection is invalid")
	}
	return nil
}

func (p gitWaitCIProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeGitWaitCITarget(rec.Target)
	if err != nil {
		return nil, err
	}
	event := strings.TrimSpace(t.Event)
	if event == "" {
		event = "push"
	}
	deadline := time.Now().Add(defaultCIGateDeadline)
	if t.TimeoutSeconds > 0 {
		deadline = time.Now().Add(time.Duration(t.TimeoutSeconds) * time.Second)
	}
	return json.Marshal(gitWaitCIHandle{
		Repository: t.Repository, Commit: t.Commit, Event: event,
		Workflow: strings.TrimSpace(t.Workflow), Deadline: deadline.UTC(),
	})
}

func (p gitWaitCIProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h gitWaitCIHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the CI gate state could not be read"}, nil
	}
	runs, err := gitaccess.ListWorkflowRuns(ctx, client, *secret.Git, secret.Value, h.Repository, h.Commit, h.Event)
	if err != nil {
		return PollState{}, err
	}
	matched := make([]gitaccess.WorkflowRun, 0, len(runs))
	for _, r := range runs {
		if ciWorkflowMatches(r.Path, h.Workflow) {
			matched = append(matched, r)
		}
	}
	if len(matched) == 0 {
		return p.pending(h, "no run for the commit yet")
	}
	var failed *gitaccess.WorkflowRun
	pending := false
	for i := range matched {
		conclusion := strings.TrimSpace(matched[i].Conclusion)
		switch {
		case ciConclusionFailed(conclusion):
			if failed == nil {
				failed = &matched[i]
			}
		case ciConclusion(conclusion):
			// A green run; keep looking for a failure in another matched run.
		case conclusion == "":
			// The run is still queued or in progress.
			pending = true
		default:
			// A terminal but non-green conclusion (skipped, neutral, ...) is not
			// a success. Report it as a failure without a log tail.
			if failed == nil {
				failed = &matched[i]
			}
		}
	}
	if failed != nil {
		tail := ciFailureTail(ctx, client, *secret.Git, secret.Value, h.Repository, *failed)
		return PollState{Failed: true, Detail: ciFailureDetail(*failed) + tail}, nil
	}
	if pending {
		return p.pending(h, "the run has not finished")
	}
	result, _ := json.Marshal(map[string]any{
		"repository": h.Repository, "commit": h.Commit,
		"conclusion": "success", "runId": matched[0].ID, "workflow": matched[0].Path,
	})
	return PollState{Detail: "CI succeeded", Result: result}, nil
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly; this path is for a direct caller only.
func (p gitWaitCIProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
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

func (p gitWaitCIProvider) pending(h gitWaitCIHandle, reason string) (PollState, error) {
	if time.Now().After(h.Deadline) {
		return PollState{Failed: true, Detail: "CI did not succeed before the deadline"}, nil
	}
	return PollState{Running: true}, nil
}

// ciConclusion reports whether a conclusion is terminal success.
func ciConclusion(conclusion string) bool { return strings.EqualFold(conclusion, "success") }

// ciWorkflowMatches reports whether a run path matches the target's workflow
// selector. GitHub reports ".github/workflows/release.yml"; Gitea reports
// "<workflow file>@<ref>", for example "release.yml@refs/heads/main". A target
// may name the full path or just the file name.
func ciWorkflowMatches(runPath, workflow string) bool {
	workflow = strings.TrimSpace(workflow)
	if workflow == "" {
		return true
	}
	runPath = strings.TrimSpace(runPath)
	if base, _, ok := strings.Cut(runPath, "@"); ok {
		runPath = base
	}
	if runPath == "" {
		return false
	}
	if runPath == workflow || strings.HasSuffix(runPath, "/"+workflow) {
		return true
	}
	// Gitea reports only the workflow file name while the target may carry the
	// repository path to it.
	return !strings.Contains(runPath, "/") && runPath == path.Base(workflow)
}

// ciConclusionFailed reports whether a conclusion is a terminal failure.
func ciConclusionFailed(conclusion string) bool {
	switch strings.ToLower(strings.TrimSpace(conclusion)) {
	case "failure", "cancelled", "timed_out", "action_required", "startup_failure", "stale":
		return true
	}
	return false
}

func ciFailureDetail(run gitaccess.WorkflowRun) string {
	detail := fmt.Sprintf("CI run %q concluded %s", run.Path, run.Conclusion)
	if run.DisplayName != "" {
		detail += " (" + run.DisplayName + ")"
	}
	return detail
}

// ciFailureTail reads the log of the first failed job and returns a bounded tail.
// A failure to read the log never changes the gate outcome.
func ciFailureTail(ctx context.Context, client *http.Client, c gitaccess.Config, token, repository string, run gitaccess.WorkflowRun) string {
	if !ciConclusionFailed(run.Conclusion) {
		return ""
	}
	jobs, err := gitaccess.WorkflowRunJobs(ctx, client, c, token, repository, run.ID)
	if err != nil {
		return ""
	}
	for _, job := range jobs {
		if !ciConclusionFailed(job.Conclusion) {
			continue
		}
		logs, err := gitaccess.JobLogs(ctx, client, c, token, repository, job.ID)
		if err != nil || strings.TrimSpace(logs) == "" {
			continue
		}
		return "\n" + tail(strings.TrimSpace(logs), ciLogTailBytes)
	}
	return ""
}

// tail returns the last n bytes of s, on a line boundary where possible.
func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[len(s)-n:]
	if i := strings.IndexByte(cut, '\n'); i >= 0 {
		cut = cut[i+1:]
	}
	return "…\n" + cut
}

func init() { registerActionProvider(gitWaitCIProvider{}) }

func decodeGitWaitCITarget(target json.RawMessage) (gitWaitCITarget, error) {
	var t gitWaitCITarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid CI gate target")
	}
	return t, nil
}

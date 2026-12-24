package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

const (
	coolifyActionKind   = ProviderCoolify
	coolifyActionDeploy = ActionDeploy
)

// coolifyDeployTarget is the pinned payload of a deployment proposal. The
// application revision is the one read at proposal time; the client refuses to
// deploy when the live application no longer matches it.
type coolifyDeployTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
	Commit          string `json:"commit"`
	Revision        string `json:"revision"`
	Force           bool   `json:"force,omitempty"`
	// Optional release health gate. When a probe URL can be built (an explicit
	// healthUrl, or the application's routed FQDN plus healthPath) the deploy
	// only succeeds after the endpoint reports the expected tag and a stability
	// window. When no URL is routable, Coolify's deployment status is the gate.
	HealthURL            string `json:"healthUrl,omitempty"`
	HealthPath           string `json:"healthPath,omitempty"`
	Tag                  string `json:"tag,omitempty"`
	StabilitySeconds     int    `json:"stabilitySeconds,omitempty"`
	HealthTimeoutSeconds int    `json:"healthTimeoutSeconds,omitempty"`
}

// coolifyDeployProvider runs an approved deployment through the gateway. It is
// tracked, not inline: a build outlives an HTTP request, so approval queues it
// for the executor, which submits and then polls to a terminal state.
type coolifyDeployProvider struct{}

func (coolifyDeployProvider) Kind() string               { return coolifyActionKind }
func (coolifyDeployProvider) Action() string             { return coolifyActionDeploy }
func (coolifyDeployProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyDeployProvider) Inline() bool               { return false }
func (coolifyDeployProvider) Automatic(SecretRec) bool   { return false }
func (coolifyDeployProvider) InProgressStatus() string   { return "deploying" }
func (coolifyDeployProvider) MaxDuration() time.Duration { return 45 * time.Minute }
func (coolifyDeployProvider) SuccessStatus() string      { return "succeeded" }

func (coolifyDeployProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyDeployTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	if strings.TrimSpace(t.Commit) == "" {
		return fmt.Errorf("commit is required")
	}
	if strings.TrimSpace(t.Revision) == "" {
		return fmt.Errorf("revision is required; read the application before proposing a deployment")
	}
	if u := strings.TrimSpace(t.HealthURL); u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return fmt.Errorf("healthUrl must be an http or https URL")
	}
	if t.StabilitySeconds < 0 || t.HealthTimeoutSeconds < 0 {
		return fmt.Errorf("stabilitySeconds and healthTimeoutSeconds must not be negative")
	}
	return nil
}

func (coolifyDeployProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != coolify.Kind || secret.Coolify == nil {
		return fmt.Errorf("Coolify connection is unavailable")
	}
	if _, err := secret.Coolify.Normalize(); err != nil {
		return err
	}
	if !rec.Approved && !human {
		return fmt.Errorf("a deployment requires a human approval")
	}
	return nil
}

// Submit starts the deployment and returns its handle. It is the only point
// where the mutation begins; the executor persists the handle before polling.
func (p coolifyDeployProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeCoolifyDeployTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	handle, err := coolify.Deploy(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.Revision, t.Force)
	if err != nil {
		// A drifted application must be re-read and re-proposed, not retried.
		if errors.Is(err, coolify.ErrRevisionConflict) {
			return nil, &ActionError{Retryable: false, Err: err}
		}
		return nil, err
	}
	return json.Marshal(handle)
}

// Poll reports the deployment's progress. A transport error is transient and
// leaves the record for the next tick.
func (p coolifyDeployProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h coolify.DeploymentHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the provider returned an unreadable deployment handle"}, nil
	}
	if strings.TrimSpace(h.DeploymentUUID) == "" {
		return PollState{Failed: true, Detail: "the provider did not return a deployment id"}, nil
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return PollState{}, err
	}
	d, err := coolify.GetDeployment(ctx, client, cfg, secret.Value, h.DeploymentUUID)
	if err != nil {
		return PollState{}, err
	}
	done, failed := coolify.DeploymentTerminal(d.Status)
	if !done {
		return PollState{Running: true, Detail: d.Status}, nil
	}
	if failed {
		return PollState{Failed: true, Detail: fmt.Sprintf("deployment %s", d.Status)}, nil
	}
	// The deployment finished. When a health URL can be built, verify the
	// release; otherwise Coolify's status is the whole gate. A missing URL is
	// recorded in the result, never treated as a failure.
	var t coolifyDeployTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return PollState{}, err
	}
	healthURL, skip := coolify.ApplicationHealthURL(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.HealthURL, t.HealthPath)
	if healthURL == "" {
		return PollState{Detail: d.Status, Result: healthResultJSON(d.Status, t.ApplicationUUID, false, skip, nil)}, nil
	}
	health, herr := coolify.ProbeApplicationHealth(ctx, client, healthURL)
	if herr != nil {
		if healthDeadlinePassed(d, t) {
			return PollState{Failed: true, Detail: fmt.Sprintf("health check did not pass: %v", herr)}, nil
		}
		return PollState{Running: true, Detail: fmt.Sprintf("%s; waiting for health", d.Status)}, nil
	}
	if t.Tag != "" && health.Tag != "" && health.Tag != t.Tag {
		return PollState{Failed: true, Detail: fmt.Sprintf("health tag %q does not match %q", health.Tag, t.Tag)}, nil
	}
	if t.StabilitySeconds > 0 && health.UptimeSeconds < t.StabilitySeconds {
		if healthDeadlinePassed(d, t) {
			return PollState{Failed: true, Detail: fmt.Sprintf("uptime %ds did not reach %ds", health.UptimeSeconds, t.StabilitySeconds)}, nil
		}
		return PollState{Running: true, Detail: fmt.Sprintf("%s; waiting for stability (%ds/%ds)", d.Status, health.UptimeSeconds, t.StabilitySeconds)}, nil
	}
	return PollState{Detail: d.Status, Result: healthResultJSON(d.Status, t.ApplicationUUID, true, "", &health)}, nil
}

// healthResultJSON is the step result for a finished deployment. It records
// which gate applied, so a plan can tell a verified release from one gated only
// on Coolify's status.
func healthResultJSON(status, applicationUUID string, probed bool, skip string, health *coolify.AppHealth) json.RawMessage {
	out := map[string]any{"deploymentStatus": status, "applicationUuid": applicationUUID, "healthProbed": probed}
	if skip != "" {
		out["healthSkipReason"] = skip
	}
	if health != nil {
		out["healthTag"] = health.Tag
		out["uptimeSeconds"] = health.UptimeSeconds
	}
	b, _ := json.Marshal(out)
	return b
}

// healthDeadlinePassed bounds the health wait, so a never-healthy release fails
// instead of polling until the store's stuck-action bound. The wait starts when
// the deployment finished, read from its updated_at; an unreadable timestamp
// leaves the store's bound as the only limit.
func healthDeadlinePassed(d coolify.Deployment, t coolifyDeployTarget) bool {
	timeout := t.HealthTimeoutSeconds
	if timeout <= 0 {
		timeout = 120
	}
	finished, ok := deploymentFinishedAt(d)
	if !ok {
		return false
	}
	return time.Now().After(finished.Add(time.Duration(timeout) * time.Second))
}

func deploymentFinishedAt(d coolify.Deployment) (time.Time, bool) {
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339, "2006-01-02 15:04:05"} {
		if ts, err := time.Parse(layout, strings.TrimSpace(d.UpdatedAt)); err == nil {
			return ts, true
		}
	}
	return time.Time{}, false
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly so a restart can resume; this path is for a direct caller only.
func (p coolifyDeployProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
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
			return nil, &ActionError{Retryable: false, Err: fmt.Errorf("%s", state.Detail)}
		}
		return handle, nil
	}
}

func init() {
	registerActionProvider(coolifyDeployProvider{})
	registerActionProvider(coolifyRedeployProvider{})
	registerActionProvider(coolifyRestartProvider{})
	registerActionProvider(coolifyCancelProvider{})
	registerActionProvider(coolifySetCommitProvider{})
}

func decodeCoolifyDeployTarget(target json.RawMessage) (coolifyDeployTarget, error) {
	var t coolifyDeployTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid deployment target")
	}
	return t, nil
}

// ---- restart ---------------------------------------------------------------

type coolifyRestartTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
}

// coolifyRestartProvider restarts an application's containers. It is inline:
// the call returns quickly, so approval runs it in the request.
type coolifyRestartProvider struct{}

func (coolifyRestartProvider) Kind() string               { return coolifyActionKind }
func (coolifyRestartProvider) Action() string             { return ActionRestart }
func (coolifyRestartProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyRestartProvider) Inline() bool               { return true }
func (coolifyRestartProvider) Automatic(SecretRec) bool   { return false }
func (coolifyRestartProvider) InProgressStatus() string   { return "restarting" }
func (coolifyRestartProvider) MaxDuration() time.Duration { return 0 }
func (coolifyRestartProvider) SuccessStatus() string      { return "restarted" }

func (p coolifyRestartProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyRestartTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	return nil
}

func (p coolifyRestartProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyRestartProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCoolifyRestartTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.RestartApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"applicationUuid": t.ApplicationUUID})
}

func decodeCoolifyRestartTarget(target json.RawMessage) (coolifyRestartTarget, error) {
	var t coolifyRestartTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid restart target")
	}
	return t, nil
}

// ---- cancel ----------------------------------------------------------------

type coolifyCancelTarget struct {
	DeploymentUUID string `json:"deploymentUuid"`
}

// coolifyCancelProvider cancels a running deployment. Inline.
type coolifyCancelProvider struct{}

func (coolifyCancelProvider) Kind() string               { return coolifyActionKind }
func (coolifyCancelProvider) Action() string             { return ActionCancel }
func (coolifyCancelProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyCancelProvider) Inline() bool               { return true }
func (coolifyCancelProvider) Automatic(SecretRec) bool   { return false }
func (coolifyCancelProvider) InProgressStatus() string   { return "cancelling" }
func (coolifyCancelProvider) MaxDuration() time.Duration { return 0 }
func (coolifyCancelProvider) SuccessStatus() string      { return "cancelled" }

func (p coolifyCancelProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyCancelTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.DeploymentUUID) == "" {
		return fmt.Errorf("deploymentUuid is required")
	}
	return nil
}

func (p coolifyCancelProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyCancelProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCoolifyCancelTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.CancelDeployment(ctx, client, cfg, secret.Value, t.DeploymentUUID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]string{"deploymentUuid": t.DeploymentUUID})
}

func decodeCoolifyCancelTarget(target json.RawMessage) (coolifyCancelTarget, error) {
	var t coolifyCancelTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid cancel target")
	}
	return t, nil
}

// ---- redeploy (set config, then deploy) ------------------------------------

// coolifyRedeployTarget is the combined release step. It applies the approved
// environment variables and an optional commit, reads the application back,
// and deploys the revision it just read. It is the one-step form of the
// set_env + read_app + deploy sequence, so a worker never handles the
// intermediate revision. Because the read happens inside the same provider run
// as the writes, the pinned revision is exactly the approved configuration.
type coolifyRedeployTarget struct {
	ApplicationUUID string               `json:"applicationUuid"`
	Envs            []coolifyRedeployEnv `json:"envs,omitempty"`
	Commit          string               `json:"commit,omitempty"`
	Force           bool                 `json:"force,omitempty"`
	IsPreview       bool                 `json:"isPreview,omitempty"`
	// The optional release health gate is the same one coolify/deploy accepts,
	// with the same JSON names, so the shared poller reads it unchanged.
	HealthURL            string `json:"healthUrl,omitempty"`
	HealthPath           string `json:"healthPath,omitempty"`
	Tag                  string `json:"tag,omitempty"`
	StabilitySeconds     int    `json:"stabilitySeconds,omitempty"`
	HealthTimeoutSeconds int    `json:"healthTimeoutSeconds,omitempty"`
}

type coolifyRedeployEnv struct {
	Key   string `json:"key"`
	Value string `json:"value,omitempty"`
}

type coolifyRedeployProvider struct{}

func (coolifyRedeployProvider) Kind() string               { return coolifyActionKind }
func (coolifyRedeployProvider) Action() string             { return ActionRedeploy }
func (coolifyRedeployProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyRedeployProvider) Inline() bool               { return false }
func (coolifyRedeployProvider) Automatic(SecretRec) bool   { return false }
func (coolifyRedeployProvider) InProgressStatus() string   { return "deploying" }
func (coolifyRedeployProvider) MaxDuration() time.Duration { return 45 * time.Minute }
func (coolifyRedeployProvider) SuccessStatus() string      { return "succeeded" }

func (coolifyRedeployProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyRedeployTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	seen := map[string]bool{}
	for _, e := range t.Envs {
		key := strings.TrimSpace(e.Key)
		if key == "" {
			return fmt.Errorf("an environment variable needs a key")
		}
		if seen[key] {
			return fmt.Errorf("%s is declared more than once", key)
		}
		seen[key] = true
	}
	if u := strings.TrimSpace(t.HealthURL); u != "" && !strings.HasPrefix(u, "http://") && !strings.HasPrefix(u, "https://") {
		return fmt.Errorf("healthUrl must be an http or https URL")
	}
	if t.StabilitySeconds < 0 || t.HealthTimeoutSeconds < 0 {
		return fmt.Errorf("stabilitySeconds and healthTimeoutSeconds must not be negative")
	}
	return nil
}

func (coolifyRedeployProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != coolify.Kind || secret.Coolify == nil {
		return fmt.Errorf("Coolify connection is unavailable")
	}
	if _, err := secret.Coolify.Normalize(); err != nil {
		return err
	}
	if !rec.Approved && !human {
		return fmt.Errorf("a deployment requires a human approval")
	}
	return nil
}

func (p coolifyRedeployProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeCoolifyRedeployTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if len(t.Envs) > 0 {
		vars := make([]coolify.EnvVar, 0, len(t.Envs))
		for _, e := range t.Envs {
			vars = append(vars, coolify.EnvVar{Key: e.Key, Value: e.Value})
		}
		// The bulk write is an idempotent upsert, so a failure here changed
		// nothing and a repeated attempt is safe.
		if err := coolify.SetEnvs(ctx, client, cfg, secret.Value, t.ApplicationUUID, vars, t.IsPreview); err != nil {
			return nil, err
		}
	}
	if strings.TrimSpace(t.Commit) != "" {
		if err := coolify.SetCommit(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.Commit); err != nil {
			return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the environment was set, but the commit could not be set: %w", err)}
		}
	}
	// Read after the writes so the deploy pins the configuration this step just
	// authored, not a revision from before the change.
	app, err := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the configuration was set, but the application could not be read: %w", err)}
	}
	handle, err := coolify.Deploy(ctx, client, cfg, secret.Value, app.UUID, app.Revision, t.Force)
	if err != nil {
		if errors.Is(err, coolify.ErrRevisionConflict) {
			return nil, &ActionError{Retryable: false, Err: err}
		}
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the configuration was set, but the deployment was not started: %w", err)}
	}
	return json.Marshal(handle)
}

// Poll reuses the deployment poller, including its health gate, because the
// two targets share the fields it reads.
func (p coolifyRedeployProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	return coolifyDeployProvider{}.Poll(ctx, client, secret, rec, handle)
}

func (p coolifyRedeployProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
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
			return nil, &ActionError{Retryable: false, Err: fmt.Errorf("%s", state.Detail)}
		}
		return handle, nil
	}
}

func decodeCoolifyRedeployTarget(target json.RawMessage) (coolifyRedeployTarget, error) {
	var t coolifyRedeployTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid redeploy target")
	}
	return t, nil
}

// ---- set commit (two-step) -------------------------------------------------

type coolifySetCommitTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
	Commit          string `json:"commit"`
}

// coolifySetCommitProvider points an application at a commit and deploys it.
// It is tracked because the deploy outlives the request. The commit change is
// durable even if the deploy fails, so the outcome names the changed config.
type coolifySetCommitProvider struct{}

func (coolifySetCommitProvider) Kind() string               { return coolifyActionKind }
func (coolifySetCommitProvider) Action() string             { return ActionSetCommit }
func (coolifySetCommitProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifySetCommitProvider) Inline() bool               { return false }
func (coolifySetCommitProvider) Automatic(SecretRec) bool   { return false }
func (coolifySetCommitProvider) InProgressStatus() string   { return "deploying" }
func (coolifySetCommitProvider) MaxDuration() time.Duration { return 45 * time.Minute }
func (coolifySetCommitProvider) SuccessStatus() string      { return "succeeded" }

func (p coolifySetCommitProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifySetCommitTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" || strings.TrimSpace(t.Commit) == "" {
		return fmt.Errorf("applicationUuid and commit are required")
	}
	return nil
}

func (p coolifySetCommitProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifySetCommitProvider) Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeCoolifySetCommitTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.SetCommit(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.Commit); err != nil {
		return nil, err
	}
	// The pinned commit changed the application's revision, so deploy the
	// revision observed after the patch.
	app, err := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("commit was set, but the application could not be re-read: %w", err)}
	}
	handle, err := coolify.Deploy(ctx, client, cfg, secret.Value, app.UUID, app.Revision, false)
	if err != nil {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("commit was set, but the deployment was not started: %w", err)}
	}
	return json.Marshal(handle)
}

func (p coolifySetCommitProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	return coolifyDeployProvider{}.Poll(ctx, client, secret, rec, handle)
}

func (p coolifySetCommitProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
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
			return nil, &ActionError{Retryable: false, Err: fmt.Errorf("%s", state.Detail)}
		}
		return handle, nil
	}
}

func decodeCoolifySetCommitTarget(target json.RawMessage) (coolifySetCommitTarget, error) {
	var t coolifySetCommitTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("invalid set-commit target")
	}
	return t, nil
}

// coolifyConnectionReady is the shared revalidation for the simple Coolify
// actions: the connection is present and normalized, and an approval exists
// unless the caller is the human approving right now.
func coolifyConnectionReady(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != coolify.Kind || secret.Coolify == nil {
		return fmt.Errorf("Coolify connection is unavailable")
	}
	if _, err := secret.Coolify.Normalize(); err != nil {
		return err
	}
	if !rec.Approved && !human {
		return fmt.Errorf("this action requires a human approval")
	}
	return nil
}

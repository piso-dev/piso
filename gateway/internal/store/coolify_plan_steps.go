package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// The two Coolify plan steps the generic plan needs beyond the existing
// single-action providers: create a project, and create a docker-compose
// application. Both are create-once enough to be idempotent for the common
// case, and both always require the plan's approval.

type coolifyProjectCreateTarget struct {
	Name string `json:"name"`
}

type coolifyProjectCreateProvider struct{}

func (coolifyProjectCreateProvider) Kind() string               { return ProviderCoolify }
func (coolifyProjectCreateProvider) Action() string             { return ActionCreateProject }
func (coolifyProjectCreateProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyProjectCreateProvider) Inline() bool               { return true }
func (coolifyProjectCreateProvider) InProgressStatus() string   { return "creating_project" }
func (coolifyProjectCreateProvider) SuccessStatus() string      { return "project_created" }
func (coolifyProjectCreateProvider) MaxDuration() time.Duration { return 0 }
func (coolifyProjectCreateProvider) Automatic(SecretRec) bool   { return false }

func (coolifyProjectCreateProvider) Validate(target json.RawMessage) error {
	var t coolifyProjectCreateTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid project target")
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a project name is required")
	}
	return nil
}

func (coolifyProjectCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (coolifyProjectCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyProjectCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid project target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	// Reconcile by name before creating: a re-run after a partial failure
	// reuses the project instead of creating a duplicate.
	existing, err := coolify.ListProjects(ctx, client, cfg, secret.Value)
	if err != nil {
		return nil, err
	}
	wanted := strings.TrimSpace(t.Name)
	for _, p := range existing {
		if strings.EqualFold(strings.TrimSpace(p.Name), wanted) {
			return json.Marshal(map[string]any{"uuid": p.UUID, "name": p.Name, "reused": true})
		}
	}
	p, err := coolify.CreateProject(ctx, client, cfg, secret.Value, t.Name)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"uuid": p.UUID, "name": p.Name})
}

type coolifyComposeCreateTarget struct {
	ProjectUUID      string `json:"projectUuid"`
	ServerUUID       string `json:"serverUuid"`
	EnvironmentName  string `json:"environmentName,omitempty"`
	EnvironmentUUID  string `json:"environmentUuid,omitempty"`
	DestinationUUID  string `json:"destinationUuid,omitempty"`
	Name             string `json:"name,omitempty"`
	DockerComposeRaw string `json:"dockerComposeRaw"`
	// Coolify requires a repository and branch on the public create even when
	// dockerComposeRaw is supplied, and it accepts only a URL or SSH URL, not a
	// bare owner/name. Empty values get a placeholder in the client. The
	// underscored spellings are accepted too: a worker that copies Coolify's
	// field names must not be silently ignored.
	GitRepository      string `json:"gitRepository,omitempty"`
	GitBranch          string `json:"gitBranch,omitempty"`
	GitRepositorySnake string `json:"git_repository,omitempty"`
	GitBranchSnake     string `json:"git_branch,omitempty"`
}

type coolifyComposeCreateProvider struct{}

func (coolifyComposeCreateProvider) Kind() string               { return ProviderCoolify }
func (coolifyComposeCreateProvider) Action() string             { return ActionCreateComposeApp }
func (coolifyComposeCreateProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyComposeCreateProvider) Inline() bool               { return true }
func (coolifyComposeCreateProvider) InProgressStatus() string   { return "creating_compose" }
func (coolifyComposeCreateProvider) SuccessStatus() string      { return "compose_created" }
func (coolifyComposeCreateProvider) MaxDuration() time.Duration { return 0 }
func (coolifyComposeCreateProvider) Automatic(SecretRec) bool   { return false }

func (coolifyComposeCreateProvider) Validate(target json.RawMessage) error {
	var t coolifyComposeCreateTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid compose target")
	}
	if strings.TrimSpace(t.ProjectUUID) == "" || strings.TrimSpace(t.ServerUUID) == "" || strings.TrimSpace(t.DockerComposeRaw) == "" {
		return fmt.Errorf("projectUuid, serverUuid and dockerComposeRaw are required")
	}
	return nil
}

func (coolifyComposeCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

// firstNonEmpty returns the first non-blank value, so a target may use either
// field spelling.
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func (coolifyComposeCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyComposeCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid compose target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	// Reconcile by name within the project before creating. Reusing an
	// existing application makes a re-run idempotent; a changed compose body
	// would need an update call, which this slice does not yet have.
	if name := strings.TrimSpace(t.Name); name != "" {
		apps, lerr := coolify.ListApplications(ctx, client, cfg, secret.Value)
		if lerr != nil {
			return nil, lerr
		}
		for _, app := range apps {
			if app.Name == name && (t.ProjectUUID == "" || app.ProjectUUID == t.ProjectUUID) {
				return json.Marshal(app)
			}
		}
	}
	app, err := coolify.CreateComposeApplication(ctx, client, cfg, secret.Value, coolify.ComposeApplicationRequest{
		ProjectUUID:      t.ProjectUUID,
		ServerUUID:       t.ServerUUID,
		EnvironmentName:  t.EnvironmentName,
		EnvironmentUUID:  t.EnvironmentUUID,
		DestinationUUID:  t.DestinationUUID,
		Name:             t.Name,
		DockerComposeRaw: t.DockerComposeRaw,
		GitRepository:    firstNonEmpty(t.GitRepository, t.GitRepositorySnake),
		GitBranch:        firstNonEmpty(t.GitBranch, t.GitBranchSnake),
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(app)
}

// coolifyAppReadProvider reads an application's live state. It is the refresh
// step of a release: after the image tag is set the app's revision changes, so
// the deploy step must pin the revision that exists at deploy time.
type coolifyAppReadTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
}

type coolifyAppReadProvider struct{}

func (coolifyAppReadProvider) Kind() string               { return ProviderCoolify }
func (coolifyAppReadProvider) Action() string             { return ActionReadApp }
func (coolifyAppReadProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyAppReadProvider) Inline() bool               { return true }
func (coolifyAppReadProvider) InProgressStatus() string   { return "reading" }
func (coolifyAppReadProvider) SuccessStatus() string      { return "read" }
func (coolifyAppReadProvider) MaxDuration() time.Duration { return 0 }
func (coolifyAppReadProvider) Automatic(SecretRec) bool   { return false }

func (coolifyAppReadProvider) Validate(target json.RawMessage) error {
	var t coolifyAppReadTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid application read target")
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	return nil
}

func (coolifyAppReadProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (coolifyAppReadProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyAppReadTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid application read target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	app, err := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"applicationUuid": app.UUID,
		"name":            app.Name,
		"fqdn":            app.FQDN,
		"status":          app.Status,
		"commit":          app.GitCommitSHA,
		"revision":        app.Revision,
	})
}

func init() {
	registerActionProvider(coolifyProjectCreateProvider{})
	registerActionProvider(coolifyComposeCreateProvider{})
	registerActionProvider(coolifyAppReadProvider{})
}

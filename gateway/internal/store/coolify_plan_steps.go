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

func (coolifyComposeCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyComposeCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid compose target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	app, err := coolify.CreateComposeApplication(ctx, client, cfg, secret.Value, coolify.ComposeApplicationRequest{
		ProjectUUID:      t.ProjectUUID,
		ServerUUID:       t.ServerUUID,
		EnvironmentName:  t.EnvironmentName,
		EnvironmentUUID:  t.EnvironmentUUID,
		DestinationUUID:  t.DestinationUUID,
		Name:             t.Name,
		DockerComposeRaw: t.DockerComposeRaw,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(app)
}

func init() {
	registerActionProvider(coolifyProjectCreateProvider{})
	registerActionProvider(coolifyComposeCreateProvider{})
}

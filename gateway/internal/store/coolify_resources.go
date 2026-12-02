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

// This file holds the Coolify resource actions: environment variables,
// application create/delete, and database create/delete. Every one is inline
// and human-approved; none is automatic.

// ---- environment variables -------------------------------------------------

type coolifyEnvTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
	Key             string `json:"key"`
	// SecretRef names a gateway credential to resolve at execution. Exactly one
	// of SecretRef and Value may be set; the plaintext never enters the record.
	SecretRef string `json:"secretRef,omitempty"`
	Value     string `json:"value,omitempty"`
	IsPreview bool   `json:"isPreview,omitempty"`
}

type coolifyEnvDeleteTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
	EnvUUID         string `json:"envUuid"`
	Key             string `json:"key,omitempty"`
}

type coolifySetEnvProvider struct{}

func (coolifySetEnvProvider) Kind() string               { return coolifyActionKind }
func (coolifySetEnvProvider) Action() string             { return ActionSetEnv }
func (coolifySetEnvProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifySetEnvProvider) Inline() bool               { return true }
func (coolifySetEnvProvider) Automatic(SecretRec) bool   { return false }
func (coolifySetEnvProvider) InProgressStatus() string   { return "setting" }
func (coolifySetEnvProvider) SuccessStatus() string      { return "env_set" }
func (coolifySetEnvProvider) MaxDuration() time.Duration { return 0 }

func (coolifySetEnvProvider) Validate(target json.RawMessage) error {
	var t coolifyEnvTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid environment target")
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" || strings.TrimSpace(t.Key) == "" {
		return fmt.Errorf("applicationUuid and key are required")
	}
	if strings.TrimSpace(t.SecretRef) != "" && t.Value != "" {
		return fmt.Errorf("set either secretRef or value, not both")
	}
	return nil
}

func (coolifySetEnvProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifySetEnvProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyEnvTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid environment target")
	}
	value := t.Value
	if t.SecretRef != "" {
		// Resolve before the request so a missing secret cannot half-apply.
		v, ok := resolve(t.SecretRef)
		if !ok {
			return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the referenced secret is unavailable")}
		}
		value = v
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.SetEnv(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.Key, value, t.IsPreview); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"applicationUuid": t.ApplicationUUID, "key": t.Key, "hasSecretRef": t.SecretRef != ""})
}

type coolifyDeleteEnvProvider struct{}

func (coolifyDeleteEnvProvider) Kind() string               { return coolifyActionKind }
func (coolifyDeleteEnvProvider) Action() string             { return ActionDeleteEnv }
func (coolifyDeleteEnvProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyDeleteEnvProvider) Inline() bool               { return true }
func (coolifyDeleteEnvProvider) Automatic(SecretRec) bool   { return false }
func (coolifyDeleteEnvProvider) InProgressStatus() string   { return "deleting" }
func (coolifyDeleteEnvProvider) SuccessStatus() string      { return "env_deleted" }
func (coolifyDeleteEnvProvider) MaxDuration() time.Duration { return 0 }

func (coolifyDeleteEnvProvider) Validate(target json.RawMessage) error {
	var t coolifyEnvDeleteTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid environment target")
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" || strings.TrimSpace(t.EnvUUID) == "" {
		return fmt.Errorf("applicationUuid and envUuid are required")
	}
	return nil
}

func (coolifyDeleteEnvProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyDeleteEnvProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyEnvDeleteTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid environment target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.DeleteEnv(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.EnvUUID); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"applicationUuid": t.ApplicationUUID, "envUuid": t.EnvUUID, "key": t.Key})
}

// ---- application create / delete -------------------------------------------

type coolifyAppCreateTarget struct {
	ProjectUUID        string `json:"projectUuid"`
	ServerUUID         string `json:"serverUuid"`
	EnvironmentName    string `json:"environmentName,omitempty"`
	EnvironmentUUID    string `json:"environmentUuid,omitempty"`
	DestinationUUID    string `json:"destinationUuid,omitempty"`
	GitRepository      string `json:"gitRepository"`
	GitBranch          string `json:"gitBranch"`
	BuildPack          string `json:"buildPack"`
	BaseDirectory      string `json:"baseDirectory,omitempty"`
	DockerfileLocation string `json:"dockerfileLocation,omitempty"`
	PortsExposes       string `json:"portsExposes,omitempty"`
	Domains            string `json:"domains,omitempty"`
	Name               string `json:"name,omitempty"`
}

type coolifyAppDeleteTarget struct {
	ApplicationUUID string `json:"applicationUuid"`
	DeleteVolumes   bool   `json:"deleteVolumes,omitempty"`
}

type coolifyCreateAppProvider struct{}

func (coolifyCreateAppProvider) Kind() string               { return coolifyActionKind }
func (coolifyCreateAppProvider) Action() string             { return ActionCreateApp }
func (coolifyCreateAppProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyCreateAppProvider) Inline() bool               { return true }
func (coolifyCreateAppProvider) Automatic(SecretRec) bool   { return false }
func (coolifyCreateAppProvider) InProgressStatus() string   { return "creating_app" }
func (coolifyCreateAppProvider) SuccessStatus() string      { return "app_created" }
func (coolifyCreateAppProvider) MaxDuration() time.Duration { return 0 }

func (coolifyCreateAppProvider) Validate(target json.RawMessage) error {
	var t coolifyAppCreateTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid application target")
	}
	if strings.TrimSpace(t.ProjectUUID) == "" || strings.TrimSpace(t.ServerUUID) == "" ||
		strings.TrimSpace(t.GitRepository) == "" || strings.TrimSpace(t.GitBranch) == "" || strings.TrimSpace(t.BuildPack) == "" {
		return fmt.Errorf("projectUuid, serverUuid, gitRepository, gitBranch and buildPack are required")
	}
	return nil
}

func (coolifyCreateAppProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyCreateAppProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyAppCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid application target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	app, err := coolify.CreatePublicApplication(ctx, client, cfg, secret.Value, coolify.CreateApplicationRequest{
		ProjectUUID:        t.ProjectUUID,
		ServerUUID:         t.ServerUUID,
		EnvironmentName:    t.EnvironmentName,
		EnvironmentUUID:    t.EnvironmentUUID,
		DestinationUUID:    t.DestinationUUID,
		GitRepository:      t.GitRepository,
		GitBranch:          t.GitBranch,
		BuildPack:          t.BuildPack,
		BaseDirectory:      t.BaseDirectory,
		DockerfileLocation: t.DockerfileLocation,
		PortsExposes:       t.PortsExposes,
		Domains:            t.Domains,
		Name:               t.Name,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(app)
}

type coolifyDeleteAppProvider struct{}

func (coolifyDeleteAppProvider) Kind() string               { return coolifyActionKind }
func (coolifyDeleteAppProvider) Action() string             { return ActionDeleteApp }
func (coolifyDeleteAppProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyDeleteAppProvider) Inline() bool               { return true }
func (coolifyDeleteAppProvider) Automatic(SecretRec) bool   { return false }
func (coolifyDeleteAppProvider) InProgressStatus() string   { return "deleting_app" }
func (coolifyDeleteAppProvider) SuccessStatus() string      { return "app_deleted" }
func (coolifyDeleteAppProvider) MaxDuration() time.Duration { return 0 }

func (coolifyDeleteAppProvider) Validate(target json.RawMessage) error {
	var t coolifyAppDeleteTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid application target")
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	return nil
}

func (coolifyDeleteAppProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyDeleteAppProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyAppDeleteTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid application target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.DeleteApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID, t.DeleteVolumes); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"applicationUuid": t.ApplicationUUID, "deleteVolumes": t.DeleteVolumes})
}

// ---- database create / delete ----------------------------------------------

type coolifyDBCreateTarget struct {
	Engine          string `json:"engine"`
	ProjectUUID     string `json:"projectUuid"`
	ServerUUID      string `json:"serverUuid"`
	Name            string `json:"name,omitempty"`
	EnvironmentName string `json:"environmentName,omitempty"`
	EnvironmentUUID string `json:"environmentUuid,omitempty"`
	Image           string `json:"image,omitempty"`
}

type coolifyDBDeleteTarget struct {
	DatabaseUUID  string `json:"databaseUuid"`
	DeleteVolumes bool   `json:"deleteVolumes,omitempty"`
}

type coolifyCreateDBProvider struct{}

func (coolifyCreateDBProvider) Kind() string               { return coolifyActionKind }
func (coolifyCreateDBProvider) Action() string             { return ActionCreateDB }
func (coolifyCreateDBProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyCreateDBProvider) Inline() bool               { return true }
func (coolifyCreateDBProvider) Automatic(SecretRec) bool   { return false }
func (coolifyCreateDBProvider) InProgressStatus() string   { return "creating_db" }
func (coolifyCreateDBProvider) SuccessStatus() string      { return "db_created" }
func (coolifyCreateDBProvider) MaxDuration() time.Duration { return 0 }

func (coolifyCreateDBProvider) Validate(target json.RawMessage) error {
	var t coolifyDBCreateTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid database target")
	}
	if strings.TrimSpace(t.Engine) == "" || strings.TrimSpace(t.ProjectUUID) == "" || strings.TrimSpace(t.ServerUUID) == "" {
		return fmt.Errorf("engine, projectUuid and serverUuid are required")
	}
	return nil
}

func (coolifyCreateDBProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyCreateDBProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyDBCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid database target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	db, err := coolify.CreateDatabase(ctx, client, cfg, secret.Value, t.Engine, coolify.DatabaseRequest{
		ProjectUUID:     t.ProjectUUID,
		ServerUUID:      t.ServerUUID,
		Name:            t.Name,
		EnvironmentName: t.EnvironmentName,
		EnvironmentUUID: t.EnvironmentUUID,
		Image:           t.Image,
	})
	if err != nil {
		return nil, err
	}
	return json.Marshal(db)
}

type coolifyDeleteDBProvider struct{}

func (coolifyDeleteDBProvider) Kind() string               { return coolifyActionKind }
func (coolifyDeleteDBProvider) Action() string             { return ActionDeleteDB }
func (coolifyDeleteDBProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifyDeleteDBProvider) Inline() bool               { return true }
func (coolifyDeleteDBProvider) Automatic(SecretRec) bool   { return false }
func (coolifyDeleteDBProvider) InProgressStatus() string   { return "deleting_db" }
func (coolifyDeleteDBProvider) SuccessStatus() string      { return "db_deleted" }
func (coolifyDeleteDBProvider) MaxDuration() time.Duration { return 0 }

func (coolifyDeleteDBProvider) Validate(target json.RawMessage) error {
	var t coolifyDBDeleteTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid database target")
	}
	if strings.TrimSpace(t.DatabaseUUID) == "" {
		return fmt.Errorf("databaseUuid is required")
	}
	return nil
}

func (coolifyDeleteDBProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifyDeleteDBProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t coolifyDBDeleteTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid database target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if err := coolify.DeleteDatabase(ctx, client, cfg, secret.Value, t.DatabaseUUID, t.DeleteVolumes); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{"databaseUuid": t.DatabaseUUID, "deleteVolumes": t.DeleteVolumes})
}

func init() {
	registerActionProvider(coolifySetEnvProvider{})
	registerActionProvider(coolifyDeleteEnvProvider{})
	registerActionProvider(coolifyCreateAppProvider{})
	registerActionProvider(coolifyDeleteAppProvider{})
	registerActionProvider(coolifyCreateDBProvider{})
	registerActionProvider(coolifyDeleteDBProvider{})
}

package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/glitchtip"
	"piso/gateway/internal/observability"
)

// The GlitchTip project-create plan step.
//
// It reuses the GlitchTip observability connection (secret kind
// "observability", provider "glitchtip"), so a deployment needs one GlitchTip
// connection rather than a second one for writes. The connection's token must
// grant project:read and project:write (and team:read to reconcile by name).
//
// docs/observability.md states that the observability adapter itself has no
// write path and that an observability change belongs in a separate
// proposal/approval slice. This is that slice: a plan step a human approves,
// next to the Coolify steps that wire the DSN into the application.

type glitchtipProjectTarget struct {
	// Org defaults to the connection's configured organization.
	Org string `json:"org,omitempty"`
	// Team must already exist in GlitchTip.
	Team string `json:"team"`
	// Name is the project name. It is the reconcile key.
	Name string `json:"name"`
	// Slug is optional; GlitchTip derives one from the name when omitted.
	Slug string `json:"slug,omitempty"`
	// Platform is optional, for example "node" or "python".
	Platform string `json:"platform,omitempty"`
}

// glitchtipConnection is embedded by every GlitchTip plan provider so the plan
// resolver can tell a GlitchTip observability connection from a Grafana one.
// The two share the observability connection kind.
type glitchtipConnection struct{}

func (glitchtipConnection) MatchesConnection(secret SecretRec) bool {
	ok, _ := glitchtipConnectionReady(secret)
	return ok
}

type glitchtipProjectCreateProvider struct{ glitchtipConnection }

func (glitchtipProjectCreateProvider) Kind() string               { return ProviderGlitchTip }
func (glitchtipProjectCreateProvider) Action() string             { return ActionCreateProject }
func (glitchtipProjectCreateProvider) ConnectionKind() string     { return observability.Kind }
func (glitchtipProjectCreateProvider) Inline() bool               { return true }
func (glitchtipProjectCreateProvider) InProgressStatus() string   { return "creating_project" }
func (glitchtipProjectCreateProvider) SuccessStatus() string      { return "project_created" }
func (glitchtipProjectCreateProvider) MaxDuration() time.Duration { return 0 }
func (glitchtipProjectCreateProvider) Automatic(SecretRec) bool   { return false }

func (glitchtipProjectCreateProvider) Validate(target json.RawMessage) error {
	var t glitchtipProjectTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid GlitchTip project target")
	}
	if strings.TrimSpace(t.Team) == "" {
		return fmt.Errorf("team is required; the team must already exist in GlitchTip")
	}
	name := strings.TrimSpace(t.Name)
	if name == "" {
		return fmt.Errorf("a project name is required")
	}
	if len(name) > 64 {
		return fmt.Errorf("the project name must be at most 64 characters")
	}
	return nil
}

func (glitchtipProjectCreateProvider) Ready(secret SecretRec, rec ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return glitchtipConnectionReady(secret)
}

func (glitchtipProjectCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if ok, reason := glitchtipConnectionReady(secret); !ok {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

// glitchtipConnectionReady is the connection guard shared by both interfaces.
// It refuses any observability connection that is not a GlitchTip one, so a
// plan step cannot be authored against Grafana or Coolify by mistake.
func glitchtipConnectionReady(secret SecretRec) (bool, string) {
	if secret.Kind != observability.Kind || secret.Observability == nil {
		return false, "a GlitchTip observability connection is required"
	}
	cfg, err := secret.Observability.Normalize()
	if err != nil {
		return false, err.Error()
	}
	if cfg.Provider != observability.ProviderGlitchTip {
		return false, "the connection is not a GlitchTip connection"
	}
	return true, ""
}

func (glitchtipProjectCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t glitchtipProjectTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid GlitchTip project target")
	}
	g, org, err := glitchtipContext(client, secret, t.Org)
	if err != nil {
		return nil, err
	}
	team := strings.TrimSpace(t.Team)

	// Reconcile by name before creating, so a retry after a partial failure
	// reuses the project instead of failing on the duplicate name.
	projects, err := g.ListTeamProjects(ctx, org, team)
	if err != nil {
		return nil, glitchtipActionError(err)
	}
	wanted := strings.TrimSpace(t.Name)
	slug := strings.TrimSpace(t.Slug)
	reused := false
	var proj glitchtip.Project
	for i := range projects {
		if strings.EqualFold(strings.TrimSpace(projects[i].Name), wanted) ||
			(slug != "" && strings.EqualFold(strings.TrimSpace(projects[i].Slug), slug)) {
			proj = projects[i]
			reused = true
			break
		}
	}
	if !reused {
		proj, err = g.CreateProject(ctx, org, team, wanted, slug, t.Platform)
		if err != nil {
			return nil, glitchtipActionError(err)
		}
	}
	dsn, err := g.ProjectDSN(ctx, org, proj.Slug)
	if err != nil {
		return nil, glitchtipActionError(err)
	}
	return json.Marshal(map[string]any{
		"slug": proj.Slug, "name": proj.Name, "dsn": dsn, "reused": reused,
	})
}

// glitchtipActionError classifies a client failure for the action engine. A
// transport failure or a 5xx is retryable; a 4xx is a definite refusal.
func glitchtipActionError(err error) error {
	var e *glitchtip.Error
	if errors.As(err, &e) && e.Retryable() {
		return &ActionError{Retryable: true, Err: err}
	}
	return err
}

// ---- update_project ---------------------------------------------------------

type glitchtipProjectUpdateTarget struct {
	Org string `json:"org,omitempty"`
	// Project is the current slug.
	Project           string  `json:"project"`
	Name              *string `json:"name,omitempty"`
	Slug              *string `json:"slug,omitempty"`
	Platform          *string `json:"platform,omitempty"`
	EventThrottleRate *int    `json:"eventThrottleRate,omitempty"`
}

type glitchtipProjectUpdateProvider struct{ glitchtipConnection }

func (glitchtipProjectUpdateProvider) Kind() string               { return ProviderGlitchTip }
func (glitchtipProjectUpdateProvider) Action() string             { return ActionUpdateProject }
func (glitchtipProjectUpdateProvider) ConnectionKind() string     { return observability.Kind }
func (glitchtipProjectUpdateProvider) Inline() bool               { return true }
func (glitchtipProjectUpdateProvider) InProgressStatus() string   { return "updating_project" }
func (glitchtipProjectUpdateProvider) SuccessStatus() string      { return "project_updated" }
func (glitchtipProjectUpdateProvider) MaxDuration() time.Duration { return 0 }
func (glitchtipProjectUpdateProvider) Automatic(SecretRec) bool   { return false }

func (glitchtipProjectUpdateProvider) Validate(target json.RawMessage) error {
	var t glitchtipProjectUpdateTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid GlitchTip project update target")
	}
	if strings.TrimSpace(t.Project) == "" {
		return fmt.Errorf("project (the current slug) is required")
	}
	if t.Name == nil && t.Slug == nil && t.Platform == nil && t.EventThrottleRate == nil {
		return fmt.Errorf("provide name, slug, platform or eventThrottleRate")
	}
	if t.EventThrottleRate != nil && (*t.EventThrottleRate < 0 || *t.EventThrottleRate > 100) {
		return fmt.Errorf("eventThrottleRate must be between 0 and 100")
	}
	if t.Slug != nil {
		slug := strings.TrimSpace(*t.Slug)
		if slug == "" || strings.ContainsAny(slug, " \\/") {
			return fmt.Errorf("slug must be non-empty and carry no spaces or slashes")
		}
	}
	return nil
}

func (glitchtipProjectUpdateProvider) Ready(secret SecretRec, rec ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return glitchtipConnectionReady(secret)
}

func (glitchtipProjectUpdateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if ok, reason := glitchtipConnectionReady(secret); !ok {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (glitchtipProjectUpdateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t glitchtipProjectUpdateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid GlitchTip project update target")
	}
	g, org, err := glitchtipContext(client, secret, t.Org)
	if err != nil {
		return nil, err
	}
	patch := glitchtip.ProjectPatch{Name: t.Name, Slug: t.Slug, Platform: t.Platform, EventThrottleRate: t.EventThrottleRate}
	proj, err := g.UpdateProject(ctx, org, t.Project, patch)
	if err != nil {
		// A retry after a successful rename reaches the old slug and 404s.
		// When the new slug already exists, the update was already applied.
		if glitchtipStatus(err) == http.StatusNotFound && t.Slug != nil && strings.TrimSpace(*t.Slug) != strings.TrimSpace(t.Project) {
			if p, gerr := g.Project(ctx, org, *t.Slug); gerr == nil {
				return json.Marshal(map[string]any{"slug": p.Slug, "name": p.Name, "alreadyApplied": true})
			}
		}
		return nil, glitchtipActionError(err)
	}
	return json.Marshal(map[string]any{"slug": proj.Slug, "name": proj.Name})
}

// ---- delete_project ---------------------------------------------------------

type glitchtipProjectDeleteTarget struct {
	Org     string `json:"org,omitempty"`
	Project string `json:"project"`
}

type glitchtipProjectDeleteProvider struct{ glitchtipConnection }

func (glitchtipProjectDeleteProvider) Kind() string               { return ProviderGlitchTip }
func (glitchtipProjectDeleteProvider) Action() string             { return ActionDeleteProject }
func (glitchtipProjectDeleteProvider) ConnectionKind() string     { return observability.Kind }
func (glitchtipProjectDeleteProvider) Inline() bool               { return true }
func (glitchtipProjectDeleteProvider) InProgressStatus() string   { return "deleting_project" }
func (glitchtipProjectDeleteProvider) SuccessStatus() string      { return "project_deleted" }
func (glitchtipProjectDeleteProvider) MaxDuration() time.Duration { return 0 }
func (glitchtipProjectDeleteProvider) Automatic(SecretRec) bool   { return false }

func (glitchtipProjectDeleteProvider) Validate(target json.RawMessage) error {
	var t glitchtipProjectDeleteTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid GlitchTip project delete target")
	}
	if strings.TrimSpace(t.Project) == "" {
		return fmt.Errorf("project is required")
	}
	return nil
}

func (glitchtipProjectDeleteProvider) Ready(secret SecretRec, rec ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return glitchtipConnectionReady(secret)
}

func (glitchtipProjectDeleteProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if ok, reason := glitchtipConnectionReady(secret); !ok {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (glitchtipProjectDeleteProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t glitchtipProjectDeleteTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid GlitchTip project delete target")
	}
	g, org, err := glitchtipContext(client, secret, t.Org)
	if err != nil {
		return nil, err
	}
	if err := g.DeleteProject(ctx, org, strings.TrimSpace(t.Project)); err != nil {
		// A project that is already gone is the outcome this step wanted, so
		// a retry after a lost response is safe and idempotent.
		if glitchtipStatus(err) == http.StatusNotFound {
			return json.Marshal(map[string]any{"deleted": true, "alreadyGone": true})
		}
		return nil, glitchtipActionError(err)
	}
	return json.Marshal(map[string]any{"deleted": true, "alreadyGone": false})
}

// glitchtipContext normalizes the connection, resolves the organization and
// builds the client. It returns an ActionError when the connection or org is
// unusable.
func glitchtipContext(client *http.Client, secret SecretRec, targetOrg string) (*glitchtip.Client, string, error) {
	cfg, err := secret.Observability.Normalize()
	if err != nil {
		return nil, "", err
	}
	if cfg.Provider != observability.ProviderGlitchTip {
		return nil, "", &ActionError{Retryable: false, Err: fmt.Errorf("the connection is not a GlitchTip connection")}
	}
	org := strings.TrimSpace(targetOrg)
	if org == "" {
		org = cfg.Org
	}
	if org == "" {
		return nil, "", &ActionError{Retryable: false, Err: fmt.Errorf("org is required; set a default on the connection or pass org")}
	}
	return glitchtip.New(client, cfg.Endpoint(), glitchtip.Auth(cfg.Auth), secret.Value), org, nil
}

// glitchtipStatus returns the HTTP status of a client error, or 0.
func glitchtipStatus(err error) int {
	var e *glitchtip.Error
	if errors.As(err, &e) {
		return e.Status
	}
	return 0
}

func init() {
	registerActionProvider(glitchtipProjectCreateProvider{})
	registerActionProvider(glitchtipProjectUpdateProvider{})
	registerActionProvider(glitchtipProjectDeleteProvider{})
}

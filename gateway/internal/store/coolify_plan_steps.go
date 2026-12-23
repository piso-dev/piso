package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/gitaccess"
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
	ProjectUUID     string `json:"projectUuid"`
	ServerUUID      string `json:"serverUuid"`
	EnvironmentName string `json:"environmentName,omitempty"`
	EnvironmentUUID string `json:"environmentUuid,omitempty"`
	DestinationUUID string `json:"destinationUuid,omitempty"`
	Name            string `json:"name,omitempty"`
	// GitConnectionID is the git connection the credential is resolved from. It
	// comes from user_repositories; the token is never in the target.
	GitConnectionID       string `json:"gitConnectionId"`
	GitRepository         string `json:"gitRepository"`
	GitBranch             string `json:"gitBranch"`
	DockerComposeLocation string `json:"dockerComposeLocation,omitempty"`
	// PortsExposes is the real exposed container port (or comma-separated
	// list). Coolify forces "80" on a dockercompose create, so the provider
	// PATCHes it after create; blank leaves Coolify's default.
	PortsExposes string `json:"portsExposes,omitempty"`
	// ServicePrefix is the application prefix every compose service must carry,
	// for example signaltracker. The gateway reads the compose file from the
	// repository and refuses the step when a service does not start with it, so
	// its log lines carry the application name and are selectable.
	ServicePrefix string `json:"servicePrefix,omitempty"`
	// The underscored spellings are accepted too, so a worker that copies
	// Coolify's field names is not silently ignored.
	GitConnectionIDSnake       string `json:"git_connection_id,omitempty"`
	GitRepositorySnake         string `json:"git_repository,omitempty"`
	GitBranchSnake             string `json:"git_branch,omitempty"`
	DockerComposeLocationSnake string `json:"docker_compose_location,omitempty"`
	PortsExposesSnake          string `json:"ports_exposes,omitempty"`
	ServicePrefixSnake         string `json:"service_prefix,omitempty"`
}

type coolifyComposeCreateProvider struct{}

// The executor routes this provider through ExecuteWithGitCredential, so it
// must satisfy GitCredentialActionProvider.
var _ GitCredentialActionProvider = coolifyComposeCreateProvider{}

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
	if strings.TrimSpace(t.ProjectUUID) == "" || strings.TrimSpace(t.ServerUUID) == "" {
		return fmt.Errorf("projectUuid and serverUuid are required")
	}
	if strings.TrimSpace(firstNonEmpty(t.GitConnectionID, t.GitConnectionIDSnake)) == "" {
		return fmt.Errorf("gitConnectionId is required")
	}
	if strings.TrimSpace(firstNonEmpty(t.GitRepository, t.GitRepositorySnake)) == "" ||
		strings.TrimSpace(firstNonEmpty(t.GitBranch, t.GitBranchSnake)) == "" {
		return fmt.Errorf("gitRepository and gitBranch are required")
	}
	if loc := firstNonEmpty(t.DockerComposeLocation, t.DockerComposeLocationSnake); strings.Contains(loc, "..") {
		return fmt.Errorf("dockerComposeLocation must not contain ..")
	}
	if strings.TrimSpace(firstNonEmpty(t.ServicePrefix, t.ServicePrefixSnake)) == "" {
		return fmt.Errorf("servicePrefix is required, so every compose service is named <servicePrefix>-<service> and is selectable in logs")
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
	// The git-backed path needs a resolved credential, so the executor routes
	// this provider through ExecuteWithGitCredential. Reaching Execute means the
	// optional interface was lost.
	return nil, fmt.Errorf("git compose create requires a resolved git credential")
}

func (coolifyComposeCreateProvider) ExecuteWithGitCredential(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool), resolveGit func(connectionID, repoURL string) (GitCredential, bool)) (json.RawMessage, error) {
	var t coolifyComposeCreateTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid compose target")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	repo := firstNonEmpty(t.GitRepository, t.GitRepositorySnake)
	branch := firstNonEmpty(t.GitBranch, t.GitBranchSnake)
	connectionID := firstNonEmpty(t.GitConnectionID, t.GitConnectionIDSnake)
	location := firstNonEmpty(t.DockerComposeLocation, t.DockerComposeLocationSnake)
	portsExposes := firstNonEmpty(t.PortsExposes, t.PortsExposesSnake)
	cred, ok := resolveGit(connectionID, repo)
	if !ok {
		// The connection is missing, out of scope, or does not cover this host.
		// A later run may succeed, so the step is retryable.
		return nil, &ActionError{Retryable: true, Err: fmt.Errorf("the git connection for %s is unavailable", repo)}
	}
	// Fail closed: a create step must name its application prefix, so the gate
	// cannot be skipped by a record that predates the field.
	prefix := strings.TrimSpace(firstNonEmpty(t.ServicePrefix, t.ServicePrefixSnake))
	if prefix == "" {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("servicePrefix is required; re-author this step with the application prefix")}
	}
	if err := checkComposeServicePrefix(ctx, client, cred, repo, branch, location, prefix); err != nil {
		return nil, err
	}
	// Reconcile by name within the project. A reused application gets the
	// current credential written back, because Coolify keeps an encrypted copy
	// that drifts when the connection's token is rotated.
	if name := strings.TrimSpace(t.Name); name != "" {
		apps, lerr := coolify.ListApplications(ctx, client, cfg, secret.Value)
		if lerr != nil {
			return nil, lerr
		}
		for _, app := range apps {
			if app.Name != name || (t.ProjectUUID != "" && app.ProjectUUID != t.ProjectUUID) {
				continue
			}
			got, gerr := coolify.GetApplicationGitConfig(ctx, client, cfg, secret.Value, app.UUID)
			if gerr != nil {
				return nil, gerr
			}
			if got.BuildPack != "dockercompose" || !sameRepoBasename(got.GitRepository, repo) {
				// A same-named application for another build pack or repository is
				// not the one this step owns. A human must resolve it.
				return nil, &ActionError{Retryable: false, Err: fmt.Errorf("application %s already exists as %s (%s), not the requested compose app", app.Name, got.BuildPack, got.GitRepository)}
			}
			if err := coolify.SetGitHTTPSCredential(ctx, client, cfg, secret.Value, app.UUID, coolify.GitHTTPSUsername, cred.Token); err != nil {
				if errors.Is(err, coolify.ErrGitCredentialNotStored) {
					return nil, &ActionError{Retryable: true, Err: err}
				}
				return nil, err
			}
			if err := coolify.SetApplicationPortsExposes(ctx, client, cfg, secret.Value, app.UUID, portsExposes); err != nil {
				return nil, err
			}
			return composeCreateResult(ctx, client, cfg, cred.Token, app, prefix)
		}
	}
	app, err := coolify.CreateGitComposeApplication(ctx, client, cfg, secret.Value, coolify.GitComposeApplicationRequest{
		ProjectUUID:           t.ProjectUUID,
		ServerUUID:            t.ServerUUID,
		EnvironmentName:       t.EnvironmentName,
		EnvironmentUUID:       t.EnvironmentUUID,
		DestinationUUID:       t.DestinationUUID,
		Name:                  t.Name,
		GitRepository:         repo,
		GitBranch:             branch,
		DockerComposeLocation: location,
		GitHTTPSUsername:      coolify.GitHTTPSUsername,
		GitHTTPSPassword:      cred.Token,
	})
	if err != nil {
		if errors.Is(err, coolify.ErrGitCredentialNotStored) {
			return nil, &ActionError{Retryable: true, Err: err}
		}
		return nil, err
	}
	if err := coolify.SetApplicationPortsExposes(ctx, client, cfg, secret.Value, app.UUID, portsExposes); err != nil {
		return nil, err
	}
	return composeCreateResult(ctx, client, cfg, cred.Token, app, prefix)
}

// sameRepoBasename compares the last path segment of two repository URLs,
// ignoring scheme, host and the .git suffix. Coolify normalizes a repository URL
// (it may drop the scheme and host), so a basename comparison is the stable
// check that a same-named application is the one this step owns.
func sameRepoBasename(a, b string) bool {
	return strings.EqualFold(repoBasename(a), repoBasename(b))
}

func repoBasename(repo string) string {
	repo = strings.TrimSuffix(strings.TrimRight(strings.TrimSpace(repo), "/"), ".git")
	if i := strings.LastIndex(repo, "/"); i >= 0 {
		return repo[i+1:]
	}
	return repo
}

// repoOwnerName extracts "owner/name" from a clone URL or from an already
// split "owner/name". It refuses a nested path, which the git API helpers do
// not support.
func repoOwnerName(repoURL string) (string, string, bool) {
	value := strings.TrimSpace(repoURL)
	if u, err := url.Parse(value); err == nil && u.Host != "" {
		value = u.Path
	}
	value = strings.TrimSuffix(strings.Trim(value, "/"), ".git")
	parts := strings.Split(value, "/")
	if len(parts) != 2 {
		return "", "", false
	}
	for _, part := range parts {
		if part == "" || part == "." || part == ".." {
			return "", "", false
		}
	}
	return parts[0], parts[1], true
}

// composePrefixProblems returns the services that do not carry the application
// prefix. An empty service list means the compose document could not be read;
// callers treat that as unknown, not as a failure.
func composePrefixProblems(services []string, prefix string) []string {
	prefix = strings.ToLower(strings.TrimSpace(prefix))
	if prefix == "" || len(services) == 0 {
		return nil
	}
	var out []string
	for _, service := range services {
		name := strings.ToLower(strings.TrimSpace(service))
		if name == prefix || strings.HasPrefix(name, prefix+"-") {
			continue
		}
		out = append(out, service)
	}
	return out
}

// checkComposeServicePrefix reads the compose file from the repository and
// refuses the step when a service does not carry the application prefix. A
// document it cannot parse yields no names, which is treated as unknown and
// does not fail: an empty result for a guessed document must not become a hard
// error. A missing file is a hard error, because the compose must be pushed
// before the application is created.
func checkComposeServicePrefix(ctx context.Context, client *http.Client, cred GitCredential, repo, branch, location, prefix string) error {
	owner, name, ok := repoOwnerName(repo)
	if !ok {
		return &ActionError{Retryable: false, Err: fmt.Errorf("gitRepository must be a clone URL or owner/name, got %q", repo)}
	}
	path := strings.TrimSpace(location)
	if path == "" {
		path = "docker-compose.yaml"
	}
	path = strings.TrimPrefix(path, "/")
	raw, err := gitaccess.ReadFile(ctx, client, cred.Config, cred.Token, owner+"/"+name, branch, path)
	if err != nil {
		if errors.Is(err, gitaccess.ErrFileNotFound) {
			return &ActionError{Retryable: false, Err: fmt.Errorf("compose file %q was not found on branch %q of %s; commit and push it before this step", path, branch, owner+"/"+name)}
		}
		return &ActionError{Retryable: true, Err: err}
	}
	if problems := composePrefixProblems(coolify.ComposeServiceNames(string(raw)), prefix); len(problems) > 0 {
		return &ActionError{Retryable: false, Err: fmt.Errorf("compose services %s do not carry the application prefix %q; name every service %s-<service>", strings.Join(problems, ", "), prefix, prefix)}
	}
	return nil
}

// composeCreateResult adds an advisory naming check to the created or reused
// application. It reads the live compose document through Coolify, so a first
// create that has not deployed yet yields no services and no warning. The check
// never fails the step; the pre-create check is the hard gate.
func composeCreateResult(ctx context.Context, client *http.Client, cfg coolify.Config, token string, app coolify.Application, prefix string) (json.RawMessage, error) {
	warnings := []string{}
	if strings.TrimSpace(prefix) != "" {
		if view, err := coolify.GetComposeDomains(ctx, client, cfg, token, app.UUID); err == nil {
			warnings = composePrefixProblems(view.Services, prefix)
		}
	}
	result := struct {
		coolify.Application
		NamingWarnings []string `json:"namingWarnings,omitempty"`
	}{Application: app, NamingWarnings: warnings}
	return json.Marshal(result)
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

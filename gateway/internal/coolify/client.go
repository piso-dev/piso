package coolify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// maxBody bounds a response. Coolify's metadata replies are small; a larger
// body is a proxy or an error page, not an API reply.
const maxBody = 4 << 20

// maxLogLines caps a log request. Logs are the one reply that can be large, so
// the caller asks for a line count and the client never forwards more.
const maxLogLines = 1000

// defaultLogLines is used when the caller does not ask for a count.
const defaultLogLines = 100

// ErrRevisionConflict means the application changed since it was read. The
// caller must re-read and re-propose rather than retrying blindly.
var ErrRevisionConflict = errors.New("application changed since it was read")

// ErrGitCredentialNotStored means Coolify accepted the create or update but the
// application does not carry the git HTTPS credential. Coolify never returns the
// password, so the caller checks the write-only username as the presence
// signal; an empty username means the application cannot clone the private
// repository.
var ErrGitCredentialNotStored = errors.New("Coolify did not store the git HTTPS credential on the application")

// APIError is a structured upstream failure. It carries the method, the path,
// the status, and Coolify's own message; it never carries the token or a raw
// response body.
type APIError struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *APIError) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("coolify %s %s failed (HTTP %d): %s", e.Method, e.Path, e.Status, e.Message)
	}
	return fmt.Sprintf("coolify %s %s failed: %s", e.Method, e.Path, e.Message)
}

// Application is the whitelisted view of one Coolify application. Environment
// values, secrets, and the raw provider object are not part of it.
type Application struct {
	UUID          string `json:"uuid"`
	Name          string `json:"name"`
	Description   string `json:"description,omitempty"`
	Status        string `json:"status,omitempty"`
	FQDN          string `json:"fqdn,omitempty"`
	GitRepository string `json:"gitRepository,omitempty"`
	GitBranch     string `json:"gitBranch,omitempty"`
	GitCommitSHA  string `json:"gitCommitSHA,omitempty"`
	BuildPack     string `json:"buildPack,omitempty"`
	PortsExposes  string `json:"portsExposes,omitempty"`
	PortsMappings string `json:"portsMappings,omitempty"`
	ServerUUID    string `json:"serverUuid,omitempty"`
	ServerName    string `json:"serverName,omitempty"`
	// ProjectUUID is the Coolify project the application belongs to. It lets a
	// create reconcile by name within one project instead of duplicating.
	ProjectUUID string `json:"projectUuid,omitempty"`
	UpdatedAt   string `json:"updatedAt,omitempty"`
	// ContainerNaming is present only on the single-application read. The list
	// endpoint does not load the settings relation, so it is nil there.
	ContainerNaming *ContainerNaming `json:"containerNaming,omitempty"`
	// Revision identifies this exact observed state. A deployment proposal
	// pins it and the executor refuses to run against a different one.
	Revision string `json:"revision"`
}

// ContainerNaming is one application's Coolify container-naming settings. A
// consistent name is stable across deployments; without it Coolify names each
// container with the application uuid and a deploy timestamp.
type ContainerNaming struct {
	Consistent   bool   `json:"consistent"`
	InternalName string `json:"internalName,omitempty"`
	Prefix       string `json:"prefix,omitempty"`
}

// ContainerNamingPatch is a partial container-naming update. A nil field is
// left unchanged. An internal name sent without a consistent flag turns
// consistent naming on, matching Coolify's own rule.
type ContainerNamingPatch struct {
	Consistent   *bool
	InternalName *string
	Prefix       *string
}

// Project is the whitelisted view of one Coolify project.
type Project struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
}

// Server is the whitelisted view of one Coolify server. Settings, validation
// logs, and proxy configuration are not part of it.
type Server struct {
	UUID string `json:"uuid"`
	Name string `json:"name"`
	// IP is the address Coolify connects over. It may be internal, so it is not
	// necessarily a DNS target.
	IP               string `json:"ip,omitempty"`
	Port             int    `json:"port,omitempty"`
	ProxyType        string `json:"proxyType,omitempty"`
	UnreachableCount int    `json:"unreachableCount,omitempty"`
	// PublicIPv4 and PublicIPv6 come from the server's settings. They are the
	// addresses DNS should point at.
	PublicIPv4     string `json:"publicIpv4,omitempty"`
	PublicIPv6     string `json:"publicIpv6,omitempty"`
	WildcardDomain string `json:"wildcardDomain,omitempty"`
	// IsCloudflareTunnel means the server has no direct public IP; its ingress
	// is a Cloudflare tunnel.
	IsCloudflareTunnel bool `json:"isCloudflareTunnel,omitempty"`
}

// Database is the whitelisted view of one Coolify database. Passwords,
// connection URLs, and init scripts are not part of it.
type Database struct {
	UUID         string `json:"uuid"`
	Name         string `json:"name"`
	DatabaseType string `json:"databaseType,omitempty"`
	Status       string `json:"status,omitempty"`
	ServerStatus bool   `json:"serverStatus,omitempty"`
	Image        string `json:"image,omitempty"`
}

// Deployment is the whitelisted view of one deployment queue entry. The logs
// field is deliberately dropped: it is large and is read through its own call.
type Deployment struct {
	DeploymentUUID  string `json:"deploymentUuid"`
	ApplicationID   string `json:"applicationId,omitempty"`
	ApplicationName string `json:"applicationName,omitempty"`
	ServerName      string `json:"serverName,omitempty"`
	Status          string `json:"status,omitempty"`
	Commit          string `json:"commit,omitempty"`
	CommitMessage   string `json:"commitMessage,omitempty"`
	DeploymentURL   string `json:"deploymentUrl,omitempty"`
	CreatedAt       string `json:"createdAt,omitempty"`
	UpdatedAt       string `json:"updatedAt,omitempty"`
}

// DeploymentHandle is what a deploy call returns. The executor stores the
// deployment UUID and polls Deployment until it reaches a terminal state.
type DeploymentHandle struct {
	DeploymentUUID string `json:"deploymentUuid"`
	ResourceUUID   string `json:"resourceUuid"`
	Message        string `json:"message,omitempty"`
}

// Logs is a bounded slice of an application's logs. Redacted records that a
// best-effort redactor ran; it is not a guarantee that no secret is present.
type Logs struct {
	ApplicationUUID string `json:"applicationUuid"`
	Lines           int    `json:"lines"`
	Logs            string `json:"logs"`
	Redacted        bool   `json:"redacted"`
}

// applicationWire mirrors the upstream reply. It is never returned to a
// caller; only the whitelisted Application is.
type applicationWire struct {
	UUID          string `json:"uuid"`
	Name          string `json:"name"`
	Description   string `json:"description"`
	Status        string `json:"status"`
	FQDN          string `json:"fqdn"`
	GitRepository string `json:"git_repository"`
	GitBranch     string `json:"git_branch"`
	GitCommitSHA  string `json:"git_commit_sha"`
	BuildPack     string `json:"build_pack"`
	PortsExposes  string `json:"ports_exposes"`
	PortsMappings string `json:"ports_mappings"`
	ServerUUID    string `json:"server_id"`
	ServerName    string `json:"server_name"`
	ProjectUUID   string `json:"project_uuid"`
	UpdatedAt     string `json:"updated_at"`
	ConfigHash    string `json:"config_hash"`
	// Settings is present only on the single-application read. The list
	// endpoint does not load the relation, so it is nil there.
	Settings *struct {
		CustomInternalName               string `json:"custom_internal_name"`
		CustomContainerNamePrefix        string `json:"custom_container_name_prefix"`
		IsConsistentContainerNameEnabled bool   `json:"is_consistent_container_name_enabled"`
	} `json:"settings"`
}

func (w applicationWire) view() Application {
	a := Application{
		UUID:          w.UUID,
		Name:          w.Name,
		Description:   w.Description,
		Status:        w.Status,
		FQDN:          w.FQDN,
		GitRepository: w.GitRepository,
		GitBranch:     w.GitBranch,
		GitCommitSHA:  w.GitCommitSHA,
		BuildPack:     w.BuildPack,
		PortsExposes:  w.PortsExposes,
		PortsMappings: w.PortsMappings,
		ServerUUID:    w.ServerUUID,
		ServerName:    w.ServerName,
		ProjectUUID:   w.ProjectUUID,
		UpdatedAt:     w.UpdatedAt,
	}
	if w.Settings != nil {
		a.ContainerNaming = &ContainerNaming{
			Consistent:   w.Settings.IsConsistentContainerNameEnabled,
			InternalName: strings.TrimSpace(w.Settings.CustomInternalName),
			Prefix:       strings.TrimSpace(w.Settings.CustomContainerNamePrefix),
		}
	}
	a.Revision = Revision(a, w.ConfigHash)
	return a
}

type serverWire struct {
	UUID             string `json:"uuid"`
	Name             string `json:"name"`
	IP               string `json:"ip"`
	Port             int    `json:"port"`
	ProxyType        string `json:"proxy_type"`
	UnreachableCount int    `json:"unreachable_count"`
	Settings         struct {
		PublicIPv4         string `json:"public_ipv4"`
		PublicIPv6         string `json:"public_ipv6"`
		WildcardDomain     string `json:"wildcard_domain"`
		IsCloudflareTunnel bool   `json:"is_cloudflare_tunnel"`
	} `json:"settings"`
}

type databaseWire struct {
	UUID         string `json:"uuid"`
	Name         string `json:"name"`
	DatabaseType string `json:"database_type"`
	Status       string `json:"status"`
	ServerStatus bool   `json:"server_status"`
	Image        string `json:"image"`
}

type deploymentWire struct {
	DeploymentUUID  string `json:"deployment_uuid"`
	ApplicationID   string `json:"application_id"`
	ApplicationName string `json:"application_name"`
	ServerName      string `json:"server_name"`
	Status          string `json:"status"`
	Commit          string `json:"commit"`
	CommitMessage   string `json:"commit_message"`
	DeploymentURL   string `json:"deployment_url"`
	CreatedAt       string `json:"created_at"`
	UpdatedAt       string `json:"updated_at"`
}

// ListApplications reads every application visible to the token.
func ListApplications(ctx context.Context, client *http.Client, cfg Config, token string) ([]Application, error) {
	var wire []applicationWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Application, 0, len(wire))
	for _, w := range wire {
		out = append(out, w.view())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UUID < out[j].UUID })
	return out, nil
}

// ServerResource is one resource defined on a server, from
// GET /servers/{uuid}/resources. Only identity and status are whitelisted.
type ServerResource struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

// ListServerResources reads the resources defined on one server. It is how the
// summary maps an application to the server it runs on, because the application
// JSON exposes only a destination id, not a server id.
func ListServerResources(ctx context.Context, client *http.Client, cfg Config, token, serverUUID string) ([]ServerResource, error) {
	seg, err := safeSegment(serverUUID)
	if err != nil {
		return nil, err
	}
	var wire []ServerResource
	if err := call(ctx, client, cfg, token, http.MethodGet, "/servers/"+seg+"/resources", nil, &wire); err != nil {
		return nil, err
	}
	return wire, nil
}

// GetApplication reads one application.
func GetApplication(ctx context.Context, client *http.Client, cfg Config, token, uuid string) (Application, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return Application{}, err
	}
	var wire applicationWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications/"+seg, nil, &wire); err != nil {
		return Application{}, err
	}
	return wire.view(), nil
}

// GitApplicationConfig is the git-backed shape Coolify stores for an
// application: the repository, the branch, the compose location, the build pack
// and the HTTPS username. git_https_password is write-only and never returned,
// so the username is the presence signal for the credential.
type GitApplicationConfig struct {
	GitRepository         string
	GitBranch             string
	DockerComposeLocation string
	BuildPack             string
	GitHTTPSUsername      string
}

// GetApplicationGitConfig reads the git configuration of one application. It is
// the read-back a git-backed create or credential update runs.
func GetApplicationGitConfig(ctx context.Context, client *http.Client, cfg Config, token, uuid string) (GitApplicationConfig, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return GitApplicationConfig{}, err
	}
	var wire struct {
		GitRepository         string `json:"git_repository"`
		GitBranch             string `json:"git_branch"`
		DockerComposeLocation string `json:"docker_compose_location"`
		BuildPack             string `json:"build_pack"`
		GitHTTPSUsername      string `json:"git_https_username"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications/"+seg, nil, &wire); err != nil {
		return GitApplicationConfig{}, err
	}
	return GitApplicationConfig{
		GitRepository:         strings.TrimSpace(wire.GitRepository),
		GitBranch:             strings.TrimSpace(wire.GitBranch),
		DockerComposeLocation: strings.TrimSpace(wire.DockerComposeLocation),
		BuildPack:             strings.TrimSpace(wire.BuildPack),
		GitHTTPSUsername:      strings.TrimSpace(wire.GitHTTPSUsername),
	}, nil
}

// ListServers reads every server visible to the token.
func ListServers(ctx context.Context, client *http.Client, cfg Config, token string) ([]Server, error) {
	var wire []serverWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/servers", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Server, 0, len(wire))
	for _, w := range wire {
		out = append(out, Server{
			UUID:               w.UUID,
			Name:               w.Name,
			IP:                 w.IP,
			Port:               w.Port,
			ProxyType:          w.ProxyType,
			UnreachableCount:   w.UnreachableCount,
			PublicIPv4:         w.Settings.PublicIPv4,
			PublicIPv6:         w.Settings.PublicIPv6,
			WildcardDomain:     w.Settings.WildcardDomain,
			IsCloudflareTunnel: w.Settings.IsCloudflareTunnel,
		})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UUID < out[j].UUID })
	return out, nil
}

// ListDatabases reads every database visible to the token.
func ListDatabases(ctx context.Context, client *http.Client, cfg Config, token string) ([]Database, error) {
	var wire []databaseWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/databases", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Database, 0, len(wire))
	for _, w := range wire {
		out = append(out, databaseView(w))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].UUID < out[j].UUID })
	return out, nil
}

func databaseView(w databaseWire) Database {
	return Database{UUID: w.UUID, Name: w.Name, DatabaseType: w.DatabaseType, Status: w.Status, ServerStatus: w.ServerStatus, Image: w.Image}
}

// ListDeployments reads the deployments Coolify currently reports. The
// endpoint returns running deployments; finished ones are read by UUID.
func ListDeployments(ctx context.Context, client *http.Client, cfg Config, token string) ([]Deployment, error) {
	var wire []deploymentWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/deployments", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Deployment, 0, len(wire))
	for _, w := range wire {
		out = append(out, deploymentView(w))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeploymentUUID < out[j].DeploymentUUID })
	return out, nil
}

// ApplicationDeployments reads one application's deployment history, newest
// first. It is the history the dashboard shows, not the running-only set that
// ListDeployments returns.
func ApplicationDeployments(ctx context.Context, client *http.Client, cfg Config, token, applicationUUID string, skip, take int) ([]Deployment, error) {
	seg, err := safeSegment(applicationUUID)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	if skip > 0 {
		query.Set("skip", strconv.Itoa(skip))
	}
	if take > 0 {
		query.Set("take", strconv.Itoa(take))
	}
	// The endpoint answers an envelope, not a bare array: {count, deployments}.
	var envelope struct {
		Count       int              `json:"count"`
		Deployments []deploymentWire `json:"deployments"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/deployments/applications/"+seg, query, &envelope); err != nil {
		return nil, err
	}
	out := make([]Deployment, 0, len(envelope.Deployments))
	for _, w := range envelope.Deployments {
		out = append(out, deploymentView(w))
	}
	return out, nil
}

// GetDeployment reads one deployment by UUID.
func GetDeployment(ctx context.Context, client *http.Client, cfg Config, token, uuid string) (Deployment, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return Deployment{}, err
	}
	var wire deploymentWire
	if err := call(ctx, client, cfg, token, http.MethodGet, "/deployments/"+seg, nil, &wire); err != nil {
		return Deployment{}, err
	}
	return deploymentView(wire), nil
}

func deploymentView(w deploymentWire) Deployment {
	return Deployment{
		DeploymentUUID:  w.DeploymentUUID,
		ApplicationID:   w.ApplicationID,
		ApplicationName: w.ApplicationName,
		ServerName:      w.ServerName,
		Status:          w.Status,
		Commit:          w.Commit,
		CommitMessage:   w.CommitMessage,
		DeploymentURL:   w.DeploymentURL,
		CreatedAt:       w.CreatedAt,
		UpdatedAt:       w.UpdatedAt,
	}
}

// ApplicationLogs reads the last lines of an application's logs. The count is
// clamped to maxLogLines, and a best-effort redactor removes bearer tokens and
// obvious password assignments. It is not a guarantee: callers must not treat
// the result as safe to publish.
func ApplicationLogs(ctx context.Context, client *http.Client, cfg Config, token, uuid string, lines int) (Logs, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return Logs{}, err
	}
	if lines <= 0 {
		lines = defaultLogLines
	}
	if lines > maxLogLines {
		lines = maxLogLines
	}
	query := url.Values{"lines": {strconv.Itoa(lines)}}
	var wire struct {
		Logs string `json:"logs"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications/"+seg+"/logs", query, &wire); err != nil {
		return Logs{}, err
	}
	redacted, changed := redactLogs(wire.Logs)
	return Logs{ApplicationUUID: seg, Lines: countLines(redacted), Logs: redacted, Redacted: changed}, nil
}

// Deploy asks Coolify to deploy one application at its configured commit. It
// is not exposed as an MCP tool: the gateway runs it only after a human has
// approved the exact proposal.
//
// A baseRevision is mandatory. A deploy built from a stale read would ship a
// commit nobody reviewed, so the live application is read first and a mismatch
// is refused rather than deployed.
func Deploy(ctx context.Context, client *http.Client, cfg Config, token, uuid, baseRevision string, force bool) (DeploymentHandle, error) {
	if strings.TrimSpace(baseRevision) == "" {
		return DeploymentHandle{}, fmt.Errorf("a base revision is required to deploy")
	}
	live, err := GetApplication(ctx, client, cfg, token, uuid)
	if err != nil {
		return DeploymentHandle{}, err
	}
	if live.Revision != baseRevision {
		return DeploymentHandle{}, ErrRevisionConflict
	}
	query := url.Values{"uuid": {live.UUID}, "force": {strconv.FormatBool(force)}}
	var wire struct {
		Deployments []struct {
			Message        string `json:"message"`
			ResourceUUID   string `json:"resource_uuid"`
			DeploymentUUID string `json:"deployment_uuid"`
		} `json:"deployments"`
	}
	if err := call(ctx, client, cfg, token, http.MethodPost, "/deploy", query, &wire); err != nil {
		return DeploymentHandle{}, err
	}
	if len(wire.Deployments) == 0 {
		return DeploymentHandle{}, &APIError{Method: http.MethodPost, Path: "/deploy", Message: "Coolify did not return a deployment"}
	}
	d := wire.Deployments[0]
	return DeploymentHandle{DeploymentUUID: d.DeploymentUUID, ResourceUUID: d.ResourceUUID, Message: d.Message}, nil
}

// Revision hashes the fields that decide what a deployment would ship. It is
// the pin a proposal carries: if the application's repository, branch, commit,
// build pack, or published domain changed, the revision changes and the
// executor refuses to run.
func Revision(a Application, configHash string) string {
	parts := []string{
		a.UUID,
		a.GitRepository,
		a.GitBranch,
		a.GitCommitSHA,
		a.BuildPack,
		a.FQDN,
		configHash,
	}
	h := sha256.New()
	for _, p := range parts {
		h.Write([]byte(strings.TrimSpace(p)))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// safeSegment validates one path segment. Coolify UUIDs are opaque, but a
// caller-supplied value is still checked so a "/" or ".." cannot rewrite the
// path and reach another endpoint on the instance.
func safeSegment(value string) (string, error) {
	v := strings.TrimSpace(value)
	if v == "" || len(v) > 128 || strings.ContainsAny(v, "/\\?#%") || v == "." || v == ".." || strings.Contains(v, "..") {
		return "", fmt.Errorf("invalid Coolify identifier")
	}
	return v, nil
}

// call performs one API request against the pinned endpoint. Redirects are
// never followed, the body is bounded, and errors are sanitized.
func call(ctx context.Context, client *http.Client, cfg Config, token, method, path string, query url.Values, out any) error {
	return callBody(ctx, client, cfg, token, method, path, query, nil, out)
}

// callBody is call with a JSON request body.
func callBody(ctx context.Context, client *http.Client, cfg Config, token, method, path string, query url.Values, body []byte, out any) error {
	raw, err := request(ctx, client, cfg, token, method, path, query, body)
	if err != nil {
		return err
	}
	if out == nil {
		return nil
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return &APIError{Method: method, Path: path, Message: "response was not valid JSON"}
	}
	return nil
}

// request performs one API request against the pinned endpoint and returns the
// body. A non-nil body is sent as JSON. Redirects are never followed, the body
// is bounded, and errors are sanitized.
func request(ctx context.Context, client *http.Client, cfg Config, token, method, path string, query url.Values, body []byte) ([]byte, error) {
	if client == nil {
		client = http.DefaultClient
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(token) == "" {
		return nil, fmt.Errorf("coolify API token is missing")
	}
	endpoint := norm.Endpoint() + path
	if len(query) > 0 {
		endpoint += "?" + query.Encode()
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, fmt.Errorf("could not build the Coolify request")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-coolify")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pinned.Do(req)
	if err != nil {
		// A deadline or cancellation is not a provider rejection: the request
		// may have been received. Preserve it so the caller can mark the
		// outcome unknown instead of failed.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return nil, ctxErr
		}
		return nil, fmt.Errorf("Coolify request failed: %s", TransportMessage(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return nil, &APIError{Method: method, Path: path, Message: "response could not be read"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &APIError{Method: method, Path: path, Status: resp.StatusCode, Message: upstreamMessage(raw)}
	}
	return raw, nil
}

// RestartApplication restarts an application's containers without rebuilding.
func RestartApplication(ctx context.Context, client *http.Client, cfg Config, token, uuid string) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	_, err = request(ctx, client, cfg, token, http.MethodPost, "/applications/"+seg+"/restart", nil, nil)
	return err
}

// CancelDeployment cancels a running deployment.
func CancelDeployment(ctx context.Context, client *http.Client, cfg Config, token, uuid string) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	_, err = request(ctx, client, cfg, token, http.MethodPost, "/deployments/"+seg+"/cancel", nil, nil)
	return err
}

// SetCommit points an application at a commit. It is one step of the two-step
// set-commit-then-deploy flow; the change is durable even if the deploy fails.
func SetCommit(ctx context.Context, client *http.Client, cfg Config, token, uuid, commit string) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	if strings.TrimSpace(commit) == "" {
		return fmt.Errorf("commit is required")
	}
	body, err := json.Marshal(map[string]string{"git_commit_sha": strings.TrimSpace(commit)})
	if err != nil {
		return fmt.Errorf("invalid commit")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg, nil, body)
	return err
}

// DeploymentTerminal classifies a Coolify deployment status. done reports a
// terminal state; failed distinguishes success from failure.
func DeploymentTerminal(status string) (done, failed bool) {
	switch strings.ToLower(strings.TrimSpace(status)) {
	case "finished", "success", "succeeded":
		return true, false
	case "failed", "error", "cancelled", "canceled":
		return true, true
	default:
		return false, false
	}
}

// upstreamMessage extracts Coolify's own error message without echoing the
// body. A body that is not JSON, or carries no message, is not returned.
func upstreamMessage(raw []byte) string {
	var envelope struct {
		Message string                     `json:"message"`
		Errors  map[string]json.RawMessage `json:"errors"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return "request was rejected"
	}
	parts := []string{}
	if m := strings.TrimSpace(envelope.Message); m != "" {
		parts = append(parts, m)
	}
	// Coolify answers a validation failure with message "Validation failed."
	// and the actionable text under errors. "Validation failed." alone is not
	// enough to fix the request, so fold the field errors in. Keys are sorted
	// so the same rejection reads the same way every time.
	keys := make([]string, 0, len(envelope.Errors))
	for k := range envelope.Errors {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		for _, detail := range errorStrings(envelope.Errors[k]) {
			if detail != "" {
				parts = append(parts, k+": "+detail)
			}
		}
	}
	out := strings.Join(parts, "; ")
	if out == "" {
		return "request was rejected"
	}
	if len(out) > 400 {
		out = out[:400]
	}
	return out
}

// errorStrings flattens one errors value, which Coolify sends as either a
// single string or a list of strings.
func errorStrings(raw json.RawMessage) []string {
	var one string
	if json.Unmarshal(raw, &one) == nil {
		return []string{strings.TrimSpace(one)}
	}
	var many []string
	if json.Unmarshal(raw, &many) == nil {
		out := make([]string, 0, len(many))
		for _, s := range many {
			out = append(out, strings.TrimSpace(s))
		}
		return out
	}
	return nil
}

var (
	bearerPattern   = regexp.MustCompile(`(?i)(authorization:\s*bearer\s+)\S+`)
	passwordPattern = regexp.MustCompile(`(?i)((?:password|passwd|secret|api[_-]?key|token)\s*[=:]\s*)\S+`)
)

// countLines reports how many lines a log excerpt actually carries, so a
// caller can tell a short log from a truncated one.
func countLines(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// redactLogs is a best-effort sanitizer for log text. It removes bearer tokens
// and obvious password assignments; it does not understand every format an
// application might print, so the result is reported as redacted rather than
// guaranteed safe.
func redactLogs(s string) (string, bool) {
	out := bearerPattern.ReplaceAllString(s, "${1}[redacted]")
	out = passwordPattern.ReplaceAllString(out, "${1}[redacted]")
	return out, out != s
}

// ---- applications: create / delete -----------------------------------------

// CreateApplicationRequest is the whitelisted subset of the public-repository
// create payload. Creation never auto-deploys: a deployment is a separate
// proposal.
type CreateApplicationRequest struct {
	ProjectUUID        string `json:"project_uuid"`
	ServerUUID         string `json:"server_uuid"`
	EnvironmentName    string `json:"environment_name,omitempty"`
	EnvironmentUUID    string `json:"environment_uuid,omitempty"`
	DestinationUUID    string `json:"destination_uuid,omitempty"`
	GitRepository      string `json:"git_repository"`
	GitBranch          string `json:"git_branch"`
	BuildPack          string `json:"build_pack"`
	BaseDirectory      string `json:"base_directory,omitempty"`
	DockerfileLocation string `json:"dockerfile_location,omitempty"`
	PortsExposes       string `json:"ports_exposes,omitempty"`
	Domains            string `json:"domains,omitempty"`
	Name               string `json:"name,omitempty"`
	// Forced off before the request is sent.
	InstantDeploy               bool `json:"instant_deploy"`
	IsAutoDeployEnabled         bool `json:"is_auto_deploy_enabled"`
	IsPreviewDeploymentsEnabled bool `json:"is_preview_deployments_enabled"`
}

// CreatePublicApplication creates an application from a public repository and
// returns its whitelisted view. instant_deploy, auto-deploy and previews are
// forced off; nothing is built until a human approves a deployment.
func CreatePublicApplication(ctx context.Context, client *http.Client, cfg Config, token string, req CreateApplicationRequest) (Application, error) {
	req.InstantDeploy = false
	req.IsAutoDeployEnabled = false
	req.IsPreviewDeploymentsEnabled = false
	body, err := json.Marshal(req)
	if err != nil {
		return Application{}, fmt.Errorf("invalid application request")
	}
	var wire applicationWire
	if err := callBody(ctx, client, cfg, token, http.MethodPost, "/applications/public", nil, body, &wire); err != nil {
		return Application{}, err
	}
	return wire.view(), nil
}

// DeleteApplication removes an application. Volumes are only destroyed when
// deleteVolumes is explicitly true.
func DeleteApplication(ctx context.Context, client *http.Client, cfg Config, token, uuid string, deleteVolumes bool) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	query := url.Values{"delete_volumes": {strconv.FormatBool(deleteVolumes)}}
	_, err = request(ctx, client, cfg, token, http.MethodDelete, "/applications/"+seg, query, nil)
	return err
}

// ---- environment variables -------------------------------------------------

// EnvironmentVariable is the non-secret shape of one env var. Values are never
// returned.
type EnvironmentVariable struct {
	UUID        string `json:"uuid"`
	Key         string `json:"key"`
	IsPreview   bool   `json:"isPreview,omitempty"`
	IsBuildtime bool   `json:"isBuildtime,omitempty"`
}

// ListEnvs returns the variable keys for one application.
func ListEnvs(ctx context.Context, client *http.Client, cfg Config, token, uuid string) ([]EnvironmentVariable, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return nil, err
	}
	var wire []struct {
		UUID        string `json:"uuid"`
		Key         string `json:"key"`
		IsPreview   bool   `json:"is_preview"`
		IsBuildtime bool   `json:"is_buildtime"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications/"+seg+"/envs", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]EnvironmentVariable, 0, len(wire))
	for _, w := range wire {
		out = append(out, EnvironmentVariable{UUID: w.UUID, Key: w.Key, IsPreview: w.IsPreview, IsBuildtime: w.IsBuildtime})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Key < out[j].Key })
	return out, nil
}

// EnvVar is one environment variable to write. Values are never returned.
type EnvVar struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// SetEnvs upserts several variables on one application in one call. A single
// PATCH /applications/{uuid}/envs only updates an existing key and answers 404
// "Environment variable not found." when the key is absent, so it cannot
// create. The bulk endpoint is the documented upsert: it creates a missing key
// and updates the one that exists, and it is idempotent, so a retry re-applies
// the same set.
func SetEnvs(ctx context.Context, client *http.Client, cfg Config, token, uuid string, vars []EnvVar, isPreview bool) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	if len(vars) == 0 {
		return nil
	}
	data := make([]map[string]any, 0, len(vars))
	for _, v := range vars {
		data = append(data, map[string]any{"key": v.Key, "value": v.Value, "is_preview": isPreview})
	}
	body, err := json.Marshal(map[string]any{"data": data})
	if err != nil {
		return fmt.Errorf("invalid environment value")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg+"/envs/bulk", nil, body)
	return err
}

// SetEnv upserts one variable by key.
func SetEnv(ctx context.Context, client *http.Client, cfg Config, token, uuid, key, value string, isPreview bool) error {
	return SetEnvs(ctx, client, cfg, token, uuid, []EnvVar{{Key: key, Value: value}}, isPreview)
}

// DeleteEnv removes one variable by its UUID.
func DeleteEnv(ctx context.Context, client *http.Client, cfg Config, token, uuid, envUUID string) error {
	app, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	env, err := safeSegment(envUUID)
	if err != nil {
		return err
	}
	_, err = request(ctx, client, cfg, token, http.MethodDelete, "/applications/"+app+"/envs/"+env, nil, nil)
	return err
}

// ---- databases -------------------------------------------------------------

// DatabaseRequest is the create payload for a standalone database. Coolify
// generates the credentials and they are never returned to a worker.
type DatabaseRequest struct {
	ProjectUUID     string `json:"project_uuid"`
	ServerUUID      string `json:"server_uuid"`
	Name            string `json:"name,omitempty"`
	EnvironmentName string `json:"environment_name,omitempty"`
	EnvironmentUUID string `json:"environment_uuid,omitempty"`
	Image           string `json:"image,omitempty"`
	// Forced off before the request is sent.
	InstantDeploy bool `json:"instant_deploy"`
}

// CreateDatabase creates a standalone database of the named engine.
func CreateDatabase(ctx context.Context, client *http.Client, cfg Config, token, engine string, req DatabaseRequest) (Database, error) {
	seg, err := safeSegment(engine)
	if err != nil {
		return Database{}, err
	}
	req.InstantDeploy = false
	body, err := json.Marshal(req)
	if err != nil {
		return Database{}, fmt.Errorf("invalid database request")
	}
	var wire databaseWire
	if err := callBody(ctx, client, cfg, token, http.MethodPost, "/databases/"+seg, nil, body, &wire); err != nil {
		return Database{}, err
	}
	return databaseView(wire), nil
}

// DeleteDatabase removes a database. Volumes are only destroyed when
// deleteVolumes is explicitly true.
func DeleteDatabase(ctx context.Context, client *http.Client, cfg Config, token, uuid string, deleteVolumes bool) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	query := url.Values{"delete_volumes": {strconv.FormatBool(deleteVolumes)}}
	_, err = request(ctx, client, cfg, token, http.MethodDelete, "/databases/"+seg, query, nil)
	return err
}

// ---- projects --------------------------------------------------------------

// ListProjects reads every project visible to the token. A deployment plan
// uses it to tell an existing project from a new one.
func ListProjects(ctx context.Context, client *http.Client, cfg Config, token string) ([]Project, error) {
	var wire []struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/projects", nil, &wire); err != nil {
		return nil, err
	}
	out := make([]Project, 0, len(wire))
	for _, w := range wire {
		out = append(out, Project{UUID: w.UUID, Name: w.Name})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// CreateProject creates a project and returns its id. It is called only from
// the card, when the plan names no existing project. Nothing is deployed.
func CreateProject(ctx context.Context, client *http.Client, cfg Config, token, name string) (Project, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return Project{}, fmt.Errorf("project name is required")
	}
	body, err := json.Marshal(map[string]string{"name": name})
	if err != nil {
		return Project{}, fmt.Errorf("invalid project request")
	}
	// The create endpoint returns only the uuid, so the response cannot supply
	// the name. The name the caller supplied is what Coolify stored; fall back
	// to it rather than reporting an empty name.
	var wire struct {
		UUID string `json:"uuid"`
		Name string `json:"name"`
	}
	if err := callBody(ctx, client, cfg, token, http.MethodPost, "/projects", nil, body, &wire); err != nil {
		return Project{}, err
	}
	out := Project{UUID: wire.UUID, Name: strings.TrimSpace(wire.Name)}
	if out.Name == "" {
		out.Name = name
	}
	return out, nil
}

// ---- git compose applications ----------------------------------------------

// GitHTTPSUsername is the fixed Gitea username that pairs with an access token
// over HTTPS. Gitea accepts the token as the password under the oauth2
// pseudo-user, so a connection only needs to store the token.
const GitHTTPSUsername = "oauth2"

// normalizeComposeLocation returns a repository-absolute compose path. Coolify
// validates docker_compose_location against a leading-slash path pattern and
// rejects a bare relative path, so a caller may pass "deploy/docker-compose.yaml".
func normalizeComposeLocation(location string) string {
	location = strings.TrimSpace(location)
	if location == "" {
		return ""
	}
	if !strings.HasPrefix(location, "/") {
		location = "/" + location
	}
	return location
}

// GitComposeApplicationRequest creates a docker-compose application whose
// compose file lives in a git repository. Auto deploy, previews and instant
// deploy are forced off: the connection is read-only and the gateway triggers
// releases itself, so no webhook or push deploy is wanted.
type GitComposeApplicationRequest struct {
	ProjectUUID     string `json:"project_uuid"`
	ServerUUID      string `json:"server_uuid"`
	EnvironmentName string `json:"environment_name,omitempty"`
	EnvironmentUUID string `json:"environment_uuid,omitempty"`
	DestinationUUID string `json:"destination_uuid,omitempty"`
	Name            string `json:"name,omitempty"`
	GitRepository   string `json:"git_repository"`
	GitBranch       string `json:"git_branch"`
	// DockerComposeLocation is the compose file path in the repository. Empty
	// lets Coolify use its default, /docker-compose.yaml.
	DockerComposeLocation       string `json:"docker_compose_location,omitempty"`
	GitHTTPSUsername            string `json:"git_https_username,omitempty"`
	GitHTTPSPassword            string `json:"git_https_password,omitempty"`
	BuildPack                   string `json:"build_pack,omitempty"`
	InstantDeploy               bool   `json:"instant_deploy"`
	IsAutoDeployEnabled         bool   `json:"is_auto_deploy_enabled"`
	IsPreviewDeploymentsEnabled bool   `json:"is_preview_deployments_enabled"`
}

// CreateGitComposeApplication creates a docker-compose application whose
// compose file lives in a git repository, then reads it back to confirm the
// credential was stored. Nothing is built or started until a deploy.
func CreateGitComposeApplication(ctx context.Context, client *http.Client, cfg Config, token string, req GitComposeApplicationRequest) (Application, error) {
	if strings.TrimSpace(req.GitRepository) == "" || strings.TrimSpace(req.GitBranch) == "" {
		return Application{}, fmt.Errorf("a repository and branch are required")
	}
	req.DockerComposeLocation = normalizeComposeLocation(req.DockerComposeLocation)
	req.InstantDeploy = false
	req.IsAutoDeployEnabled = false
	req.IsPreviewDeploymentsEnabled = false
	req.BuildPack = "dockercompose"
	// Coolify requires an environment and creates a "production" one with every
	// project, so default to it when the caller names none.
	if strings.TrimSpace(req.EnvironmentName) == "" && strings.TrimSpace(req.EnvironmentUUID) == "" {
		req.EnvironmentName = "production"
	}
	if strings.TrimSpace(req.GitHTTPSPassword) != "" && strings.TrimSpace(req.GitHTTPSUsername) == "" {
		req.GitHTTPSUsername = GitHTTPSUsername
	}
	body, err := json.Marshal(req)
	if err != nil {
		return Application{}, fmt.Errorf("invalid git compose application request")
	}
	var wire applicationWire
	if err := callBody(ctx, client, cfg, token, http.MethodPost, "/applications/public", nil, body, &wire); err != nil {
		return Application{}, err
	}
	// The create endpoint returns only uuid and domains. Re-read the live
	// application so the caller gets the name and the revision a deployment must
	// pin; the create response's own revision is computed from absent fields.
	app := wire.view()
	if live, lerr := GetApplication(ctx, client, cfg, token, wire.UUID); lerr == nil {
		app = live
	}
	if app.Name == "" {
		app.Name = strings.TrimSpace(req.Name)
	}
	if err := verifyGitCredential(ctx, client, cfg, token, wire.UUID); err != nil {
		return Application{}, err
	}
	return app, nil
}

// SetApplicationPortsExposes writes the exposed container ports on an existing
// application. Coolify forces ports_exposes to "80" when it creates a
// dockercompose application, so the caller sets the real port with a follow-up
// PATCH. A blank value is a no-op.
func SetApplicationPortsExposes(ctx context.Context, client *http.Client, cfg Config, token, uuid, portsExposes string) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	portsExposes = strings.TrimSpace(portsExposes)
	if portsExposes == "" {
		return nil
	}
	body, err := json.Marshal(map[string]string{"ports_exposes": portsExposes})
	if err != nil {
		return fmt.Errorf("invalid ports request")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg, nil, body)
	return err
}

// SetApplicationContainerNaming writes container-naming settings on an existing
// application. Coolify replaces only the fields present in the body, so a nil
// patch field is left as it is. An internal name sent without a consistent flag
// turns consistent naming on; a name sent with the flag off is refused here
// because Coolify rejects it with a 422. A name or prefix already in use is
// Coolify's own 422, not a piso error.
func SetApplicationContainerNaming(ctx context.Context, client *http.Client, cfg Config, token, uuid string, patch ContainerNamingPatch) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	internal := patch.InternalName
	consistent := patch.Consistent
	if internal != nil && strings.TrimSpace(*internal) != "" && consistent == nil {
		on := true
		consistent = &on
	}
	if consistent != nil && !*consistent && internal != nil && strings.TrimSpace(*internal) != "" {
		return fmt.Errorf("an internal name needs consistent naming on")
	}
	body := map[string]any{}
	if consistent != nil {
		body["is_consistent_container_name_enabled"] = *consistent
	}
	if internal != nil {
		body["custom_internal_name"] = strings.TrimSpace(*internal)
	}
	if patch.Prefix != nil {
		body["custom_container_name_prefix"] = strings.TrimSpace(*patch.Prefix)
	}
	if len(body) == 0 {
		return fmt.Errorf("no container-naming field to write")
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("invalid container-naming request")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg, nil, raw)
	return err
}

// SetGitHTTPSCredential writes the HTTPS credential on an existing application.
// It is the reconcile path: Coolify keeps an encrypted copy of the token, so a
// later plan re-applies the connection's current token to keep the two in step.
// An empty password clears both fields.
func SetGitHTTPSCredential(ctx context.Context, client *http.Client, cfg Config, token, uuid, username, password string) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	if strings.TrimSpace(password) != "" && strings.TrimSpace(username) == "" {
		username = GitHTTPSUsername
	}
	body, err := json.Marshal(map[string]string{
		"git_https_username": username,
		"git_https_password": password,
	})
	if err != nil {
		return fmt.Errorf("invalid git credential request")
	}
	if _, err := request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg, nil, body); err != nil {
		return err
	}
	if strings.TrimSpace(password) == "" {
		return nil
	}
	return verifyGitCredential(ctx, client, cfg, token, uuid)
}

// verifyGitCredential reads an application back and refuses it when the
// credential or the dockercompose build pack is missing. Coolify never returns
// the password, so the write-only username is the presence signal.
func verifyGitCredential(ctx context.Context, client *http.Client, cfg Config, token, uuid string) error {
	got, err := GetApplicationGitConfig(ctx, client, cfg, token, uuid)
	if err != nil {
		return err
	}
	if got.GitHTTPSUsername == "" {
		return fmt.Errorf("%w: application %s has no git_https_username", ErrGitCredentialNotStored, uuid)
	}
	if got.BuildPack != "dockercompose" {
		return fmt.Errorf("%w: application %s is build pack %q, not dockercompose", ErrGitCredentialNotStored, uuid, got.BuildPack)
	}
	return nil
}

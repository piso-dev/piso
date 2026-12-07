package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
)

// registerCoolify registers the read-only half of the Coolify adapter.
//
// Reads are deliberately the whole first slice. A deployment is a mutation
// that changes what a server runs, so it belongs behind the same durable
// proposal and dashboard approval that repository creation uses. Adding a
// deploy tool here without that would put an unapproved, externally visible
// change in reach of a worker.
func (h *Handler) registerCoolify() {
	connectionProp := map[string]any{"type": "string", "description": "Optional Coolify connection id. Required only when more than one connection can reach this worker."}
	uuidProp := map[string]any{"type": "string", "description": "Coolify resource UUID."}

	h.Register(Tool{
		Name:        "coolify_applications_list",
		Description: "List the Coolify applications reachable with the connections assigned to this worker. Returns uuid, name, status, domain, repository, branch, commit, build pack, and a revision identifying the observed state. A connection that fails is reported in errors with complete=false; the others are still listed. No API token is returned. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyApplicationsList,
	})
	h.Register(Tool{
		Name:        "coolify_servers_list",
		Description: "List the Coolify servers reachable with the connections assigned to this worker. Each server carries its Piso topology: roles (each with the operator's explanation) and ipEnv, the name of the team shared variable that holds its internal IP. No API token is returned. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyServersList,
	})
	h.Register(Tool{
		Name:        "coolify_databases_list",
		Description: "List the Coolify databases reachable with the connections assigned to this worker. Returns uuid, name, engine, status, and server reachability. Passwords and connection URLs are never returned. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyDatabasesList,
	})
	h.Register(Tool{
		Name:        "coolify_deployments_list",
		Description: "List the deployments Coolify currently reports for the connections assigned to this worker. Returns deployment uuid, application, server, status, commit, and timestamps. Deployment logs are not included. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyDeploymentsList,
	})
	h.Register(Tool{
		Name:        "coolify_application_get",
		Description: "Read one Coolify application by UUID, including the revision that identifies its observed state. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"uuid":         uuidProp,
				"connectionId": connectionProp,
			},
			"required":             []string{"uuid"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyApplicationGet,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_get",
		Description: "Read one Coolify deployment by UUID. Use this to poll a deployment after it has been approved and started. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"uuid":         uuidProp,
				"connectionId": connectionProp,
			},
			"required":             []string{"uuid"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyDeploymentGet,
	})
	h.Register(Tool{
		Name:        "coolify_propose_deploy",
		Description: "Propose deploying one Coolify application at a pinned commit. This writes a durable proposal a human approves; it makes no Coolify mutation. The gateway reads the application to pin the exact revision and refuses if the application is not configured for the commit you name. Reuse requestId after a lost response: an identical retry reads the stored proposal and never creates a second one.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"commit":          map[string]any{"type": "string", "description": "The full commit the application is configured for."},
				"rationale":       map[string]any{"type": "string"},
				"force":           map[string]any{"type": "boolean"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "commit", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeDeploy,
	})
	h.Register(Tool{
		Name:        "coolify_propose_restart",
		Description: "Propose restarting one Coolify application's containers. Writes a durable proposal a human approves; makes no Coolify mutation.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeRestart,
	})
	h.Register(Tool{
		Name:        "coolify_propose_cancel",
		Description: "Propose cancelling a running Coolify deployment. Writes a durable proposal a human approves; makes no Coolify mutation.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":      map[string]any{"type": "string"},
				"deploymentUuid": map[string]any{"type": "string"},
				"rationale":      map[string]any{"type": "string"},
				"connectionId":   connectionProp,
			},
			"required":             []string{"requestId", "deploymentUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeCancel,
	})
	h.Register(Tool{
		Name:        "coolify_propose_set_commit",
		Description: "Propose pointing one Coolify application at a commit and deploying it. Writes a durable proposal a human approves; makes no Coolify mutation. The commit change is durable even if the deployment fails.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"commit":          map[string]any{"type": "string"},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "commit", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeSetCommit,
	})
	h.Register(Tool{
		Name:        "coolify_envs_list",
		Description: "List the environment variable keys of one Coolify application. Values are never returned. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"uuid":         map[string]any{"type": "string", "description": "Coolify application UUID."},
				"connectionId": connectionProp,
			},
			"required":             []string{"uuid"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyEnvsList,
	})
	h.Register(Tool{
		Name:        "coolify_propose_set_env",
		Description: "Propose creating or updating one environment variable on a Coolify application. Writes a durable proposal a human approves; makes no Coolify mutation. Give either secretRef (a gateway credential resolved at execution) or value (plain); a secret value is never stored in the proposal.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"key":             map[string]any{"type": "string"},
				"secretRef":       map[string]any{"type": "string", "description": "Gateway credential id whose value is injected at execution."},
				"value":           map[string]any{"type": "string", "description": "Plain value. Do not put a secret here."},
				"isPreview":       map[string]any{"type": "boolean"},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "key", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeSetEnv,
	})
	h.Register(Tool{
		Name:        "coolify_propose_delete_env",
		Description: "Propose deleting one environment variable from a Coolify application. Writes a durable proposal a human approves; makes no Coolify mutation.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"envUuid":         map[string]any{"type": "string"},
				"key":             map[string]any{"type": "string"},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "envUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeDeleteEnv,
	})
	h.Register(Tool{
		Name:        "coolify_propose_create_app",
		Description: "Propose creating a Coolify application from a public repository. Writes a durable proposal a human approves; makes no Coolify mutation. Creation never auto-deploys (instant deploy, auto-deploy and previews are forced off); deploying it is a separate proposal.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":          map[string]any{"type": "string"},
				"projectUuid":        map[string]any{"type": "string"},
				"serverUuid":         map[string]any{"type": "string"},
				"environmentName":    map[string]any{"type": "string"},
				"environmentUuid":    map[string]any{"type": "string"},
				"destinationUuid":    map[string]any{"type": "string"},
				"gitRepository":      map[string]any{"type": "string"},
				"gitBranch":          map[string]any{"type": "string"},
				"buildPack":          map[string]any{"type": "string", "enum": []string{"nixpacks", "railpack", "static", "dockerfile", "dockercompose"}},
				"baseDirectory":      map[string]any{"type": "string"},
				"dockerfileLocation": map[string]any{"type": "string"},
				"portsExposes":       map[string]any{"type": "string"},
				"domains":            map[string]any{"type": "string"},
				"name":               map[string]any{"type": "string"},
				"rationale":          map[string]any{"type": "string"},
				"connectionId":       connectionProp,
			},
			"required":             []string{"requestId", "projectUuid", "serverUuid", "gitRepository", "gitBranch", "buildPack", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeCreateApp,
	})
	h.Register(Tool{
		Name:        "coolify_propose_delete_app",
		Description: "Propose deleting a Coolify application. Writes a durable proposal a human approves; makes no Coolify mutation. Volumes and their data are only destroyed when deleteVolumes is true.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"applicationUuid": map[string]any{"type": "string"},
				"deleteVolumes":   map[string]any{"type": "boolean", "description": "Destroys the application's volumes and their data. Defaults to false."},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "applicationUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeDeleteApp,
	})
	h.Register(Tool{
		Name:        "coolify_propose_create_db",
		Description: "Propose creating a standalone Coolify database. Writes a durable proposal a human approves; makes no Coolify mutation. Coolify generates the credentials and they are never returned to a worker.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":       map[string]any{"type": "string"},
				"engine":          map[string]any{"type": "string", "description": "Database engine, such as postgresql, mysql, mariadb, mongodb, redis, keydb, dragonfly, clickhouse."},
				"projectUuid":     map[string]any{"type": "string"},
				"serverUuid":      map[string]any{"type": "string"},
				"name":            map[string]any{"type": "string"},
				"environmentName": map[string]any{"type": "string"},
				"environmentUuid": map[string]any{"type": "string"},
				"image":           map[string]any{"type": "string"},
				"rationale":       map[string]any{"type": "string"},
				"connectionId":    connectionProp,
			},
			"required":             []string{"requestId", "engine", "projectUuid", "serverUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeCreateDB,
	})
	h.Register(Tool{
		Name:        "coolify_propose_delete_db",
		Description: "Propose deleting a standalone Coolify database. Writes a durable proposal a human approves; makes no Coolify mutation. Volumes and their data are only destroyed when deleteVolumes is true.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":     map[string]any{"type": "string"},
				"databaseUuid":  map[string]any{"type": "string"},
				"deleteVolumes": map[string]any{"type": "boolean"},
				"rationale":     map[string]any{"type": "string"},
				"connectionId":  connectionProp,
			},
			"required":             []string{"requestId", "databaseUuid", "rationale"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyProposeDeleteDB,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_status",
		Description: "Read the durable state of your own deployment proposal. Cannot approve, retry, or see the token.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"id": map[string]any{"type": "string"}},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyDeploymentStatus,
	})
	h.Register(Tool{
		Name:        "coolify_logs_get",
		Description: "Read the most recent log lines for one Coolify application. The line count is clamped to 1000. Bearer tokens and obvious password assignments are redacted on a best-effort basis, so the result is not guaranteed free of secrets. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"uuid":         map[string]any{"type": "string", "description": "Coolify application UUID."},
				"lines":        map[string]any{"type": "integer", "description": "Number of log lines to return. Defaults to 100 and is clamped to 1000."},
				"connectionId": connectionProp,
			},
			"required":             []string{"uuid"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyLogsGet,
	})
}

// CoolifyListing is the list result: one entry per connection, so a resource
// reachable through two connections is visible as the duplicate it is.
type CoolifyListing struct {
	Connections []CoolifyConnection `json:"connections"`
	Complete    bool                `json:"complete"`
	Errors      []CoolifyError      `json:"errors"`
}

type CoolifyConnection struct {
	ConnectionID string                `json:"connectionId"`
	Name         string                `json:"name"`
	Applications []coolify.Application `json:"applications,omitempty"`
	Servers      []CoolifyServer       `json:"servers,omitempty"`
	Databases    []coolify.Database    `json:"databases,omitempty"`
	Deployments  []coolify.Deployment  `json:"deployments,omitempty"`
}

// CoolifyServer is one Coolify server plus the Piso topology Coolify does not
// model: the roles it plays and the name of the team shared variable that
// carries its internal IP. The variable's value lives at Coolify, never here.
type CoolifyServer struct {
	coolify.Server
	Roles []coolify.RoleConfig `json:"roles,omitempty"`
	IPEnv string               `json:"ipEnv,omitempty"`
}

type CoolifyError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// coolifyConnections returns the Coolify secrets this worker may use. A
// connection with no visible secret is not an error: it is simply not this
// worker's to see. The token is gateway-only, so scope is checked without
// asking whether the worker could be handed a placeholder.
func (h *Handler) coolifyConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	out := []store.SecretRec{}
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != coolify.Kind || rec.Coolify == nil {
			continue
		}
		if !h.Store.SecretAssignedToWorker(rec, caller.Slug) {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// coolifyConnectionFor resolves the connection to use. An explicit id must be
// one the worker may use; otherwise exactly one connection must be visible,
// because guessing between two instances would read the wrong infrastructure.
func (h *Handler) coolifyConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.coolifyConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Coolify connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Coolify connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Coolify connection is assigned to this worker; pass connectionId"}
	}
}

// coolifyList runs one read across every connection this worker may use. A
// failing connection is reported and does not hide the others.
func (h *Handler) coolifyList(caller store.WorkerRec, args json.RawMessage, fill func(context.Context, coolify.Config, string, *CoolifyConnection) error) (*CoolifyListing, *rpcError) {
	if err := coolifyNoArgs(args); err != nil {
		return nil, err
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Coolify access unavailable"}
	}
	out := &CoolifyListing{Complete: true, Errors: []CoolifyError{}}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	for _, rec := range h.coolifyConnections(caller) {
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CoolifyError{rec.ID, err.Error()})
			continue
		}
		conn := CoolifyConnection{ConnectionID: rec.ID, Name: rec.Name}
		if err := fill(ctx, cfg, rec.Value, &conn); err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CoolifyError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, conn)
	}
	return out, nil
}

func (h *Handler) toolCoolifyApplicationsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	return h.coolifyList(caller, args, func(ctx context.Context, cfg coolify.Config, token string, conn *CoolifyConnection) error {
		apps, err := coolify.ListApplications(ctx, h.CoolifyHTTPClient, cfg, token)
		if err != nil {
			return err
		}
		conn.Applications = apps
		return nil
	})
}

func (h *Handler) toolCoolifyServersList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	return h.coolifyList(caller, args, func(ctx context.Context, cfg coolify.Config, token string, conn *CoolifyConnection) error {
		servers, err := coolify.ListServers(ctx, h.CoolifyHTTPClient, cfg, token)
		if err != nil {
			return err
		}
		out := make([]CoolifyServer, 0, len(servers))
		for _, srv := range servers {
			view := CoolifyServer{Server: srv}
			if topo, ok := cfg.ServerTopology(srv.UUID); ok {
				view.Roles, view.IPEnv = topo.Roles, topo.IPEnv
			}
			out = append(out, view)
		}
		conn.Servers = out
		return nil
	})
}

func (h *Handler) toolCoolifyDatabasesList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	return h.coolifyList(caller, args, func(ctx context.Context, cfg coolify.Config, token string, conn *CoolifyConnection) error {
		databases, err := coolify.ListDatabases(ctx, h.CoolifyHTTPClient, cfg, token)
		if err != nil {
			return err
		}
		conn.Databases = databases
		return nil
	})
}

func (h *Handler) toolCoolifyDeploymentsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	return h.coolifyList(caller, args, func(ctx context.Context, cfg coolify.Config, token string, conn *CoolifyConnection) error {
		deployments, err := coolify.ListDeployments(ctx, h.CoolifyHTTPClient, cfg, token)
		if err != nil {
			return err
		}
		conn.Deployments = deployments
		return nil
	})
}

func (h *Handler) toolCoolifyApplicationGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		UUID         string `json:"uuid"`
		ConnectionID string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.UUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "uuid is required"}
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	app, err := coolify.GetApplication(ctx, h.CoolifyHTTPClient, cfg, rec.Value, in.UUID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return app, nil
}

func (h *Handler) toolCoolifyDeploymentGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		UUID         string `json:"uuid"`
		ConnectionID string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.UUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "uuid is required"}
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	deployment, err := coolify.GetDeployment(ctx, h.CoolifyHTTPClient, cfg, rec.Value, in.UUID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return deployment, nil
}

func (h *Handler) toolCoolifyLogsGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		UUID         string `json:"uuid"`
		Lines        int    `json:"lines"`
		ConnectionID string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.UUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "uuid is required"}
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	logs, err := coolify.ApplicationLogs(ctx, h.CoolifyHTTPClient, cfg, rec.Value, in.UUID, in.Lines)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return logs, nil
}

func (h *Handler) toolCoolifyProposeDeploy(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		Commit          string `json:"commit"`
		Rationale       string `json:"rationale"`
		Force           bool   `json:"force"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" || strings.TrimSpace(in.Commit) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid and commit are required"}
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	// Read the application so the proposal pins verified state, not a
	// worker-supplied revision.
	app, err := coolify.GetApplication(ctx, h.CoolifyHTTPClient, cfg, rec.Value, in.ApplicationUUID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if !strings.EqualFold(app.GitCommitSHA, strings.TrimSpace(in.Commit)) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the application is configured for a different commit; propose the deployed commit or set it first"}
	}
	target, err := json.Marshal(map[string]any{
		"applicationUuid": app.UUID,
		"commit":          app.GitCommitSHA,
		"revision":        app.Revision,
		"force":           in.Force,
	})
	if err != nil {
		return nil, &rpcError{Code: codeInternal, Message: "could not build the deployment proposal"}
	}
	proposal, created, err := h.Store.ProposeExternalAction(caller, store.ProviderCoolify, store.ActionDeploy, in.RequestID, rec.ID, target, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	_ = created
	return coolifyDeploymentView(proposal), nil
}

func (h *Handler) toolCoolifyDeploymentStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID string `json:"id"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Coolify access unavailable"}
	}
	rec, ok := h.Store.ExternalAction(in.ID)
	if !ok || rec.Worker != caller.Name || rec.Provider != store.ProviderCoolify {
		return nil, &rpcError{Code: codeServer, Message: "deployment request not found"}
	}
	return coolifyDeploymentView(rec), nil
}

func (h *Handler) toolCoolifyProposeRestart(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid is required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionRestart, in.RequestID, in.ConnectionID, in.Rationale, func(app coolify.Application) (map[string]any, error) {
		return map[string]any{"applicationUuid": app.UUID}, nil
	}, in.ApplicationUUID)
}

func (h *Handler) toolCoolifyProposeCancel(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID      string `json:"requestId"`
		DeploymentUUID string `json:"deploymentUuid"`
		Rationale      string `json:"rationale"`
		ConnectionID   string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.DeploymentUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "deploymentUuid is required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionCancel, in.RequestID, in.ConnectionID, in.Rationale, func(coolify.Application) (map[string]any, error) {
		return map[string]any{"deploymentUuid": in.DeploymentUUID}, nil
	}, "")
}

func (h *Handler) toolCoolifyProposeSetCommit(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		Commit          string `json:"commit"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" || strings.TrimSpace(in.Commit) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid and commit are required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionSetCommit, in.RequestID, in.ConnectionID, in.Rationale, func(app coolify.Application) (map[string]any, error) {
		return map[string]any{"applicationUuid": app.UUID, "commit": strings.TrimSpace(in.Commit)}, nil
	}, in.ApplicationUUID)
}

// proposeCoolifyAction resolves the connection, optionally reads the
// application to pin verified state, builds the provider target, and stores a
// proposal. It performs no mutation.
func (h *Handler) proposeCoolifyAction(caller store.WorkerRec, action, requestID, connectionID, rationale string, target func(coolify.Application) (map[string]any, error), applicationUUID string) (any, *rpcError) {
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, connectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	app := coolify.Application{}
	if strings.TrimSpace(applicationUUID) != "" {
		app, err = coolify.GetApplication(ctx, h.CoolifyHTTPClient, cfg, rec.Value, applicationUUID)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
	}
	fields, err := target(app)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	body, err := json.Marshal(fields)
	if err != nil {
		return nil, &rpcError{Code: codeInternal, Message: "could not build the proposal"}
	}
	proposal, _, err := h.Store.ProposeExternalAction(caller, store.ProviderCoolify, action, requestID, rec.ID, body, rationale)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return coolifyDeploymentView(proposal), nil
}

func (h *Handler) toolCoolifyEnvsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		UUID         string `json:"uuid"`
		ConnectionID string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.UUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "uuid is required"}
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Coolify.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	envs, err := coolify.ListEnvs(ctx, h.CoolifyHTTPClient, cfg, rec.Value, in.UUID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "applicationUuid": in.UUID, "variables": envs}, nil
}

func (h *Handler) toolCoolifyProposeSetEnv(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		Key             string `json:"key"`
		SecretRef       string `json:"secretRef"`
		Value           string `json:"value"`
		IsPreview       bool   `json:"isPreview"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" || strings.TrimSpace(in.Key) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid and key are required"}
	}
	// A referenced secret must be one this worker is already allowed to use, so
	// it cannot name an unrelated credential and have the gateway inject it.
	if ref := strings.TrimSpace(in.SecretRef); ref != "" {
		if h.Store == nil {
			return nil, &rpcError{Code: codeInternal, Message: "secret reference unavailable"}
		}
		secret, ok := h.Store.SecretByID(ref)
		if !ok || !h.Store.SecretAssignedToWorker(secret, caller.Slug) {
			return nil, &rpcError{Code: codeInvalidParams, Message: "the referenced secret is not available to this worker"}
		}
	}
	return h.proposeCoolifyAction(caller, store.ActionSetEnv, in.RequestID, in.ConnectionID, in.Rationale, func(app coolify.Application) (map[string]any, error) {
		return map[string]any{"applicationUuid": app.UUID, "key": in.Key, "secretRef": in.SecretRef, "value": in.Value, "isPreview": in.IsPreview}, nil
	}, in.ApplicationUUID)
}

func (h *Handler) toolCoolifyProposeDeleteEnv(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		EnvUUID         string `json:"envUuid"`
		Key             string `json:"key"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" || strings.TrimSpace(in.EnvUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid and envUuid are required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionDeleteEnv, in.RequestID, in.ConnectionID, in.Rationale, func(app coolify.Application) (map[string]any, error) {
		return map[string]any{"applicationUuid": app.UUID, "envUuid": in.EnvUUID, "key": in.Key}, nil
	}, in.ApplicationUUID)
}

func (h *Handler) toolCoolifyProposeCreateApp(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID          string `json:"requestId"`
		ProjectUUID        string `json:"projectUuid"`
		ServerUUID         string `json:"serverUuid"`
		EnvironmentName    string `json:"environmentName"`
		EnvironmentUUID    string `json:"environmentUuid"`
		DestinationUUID    string `json:"destinationUuid"`
		GitRepository      string `json:"gitRepository"`
		GitBranch          string `json:"gitBranch"`
		BuildPack          string `json:"buildPack"`
		BaseDirectory      string `json:"baseDirectory"`
		DockerfileLocation string `json:"dockerfileLocation"`
		PortsExposes       string `json:"portsExposes"`
		Domains            string `json:"domains"`
		Name               string `json:"name"`
		Rationale          string `json:"rationale"`
		ConnectionID       string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ProjectUUID) == "" || strings.TrimSpace(in.ServerUUID) == "" ||
		strings.TrimSpace(in.GitRepository) == "" || strings.TrimSpace(in.GitBranch) == "" || strings.TrimSpace(in.BuildPack) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "projectUuid, serverUuid, gitRepository, gitBranch and buildPack are required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionCreateApp, in.RequestID, in.ConnectionID, in.Rationale, func(coolify.Application) (map[string]any, error) {
		return map[string]any{
			"projectUuid": in.ProjectUUID, "serverUuid": in.ServerUUID, "environmentName": in.EnvironmentName,
			"environmentUuid": in.EnvironmentUUID, "destinationUuid": in.DestinationUUID,
			"gitRepository": in.GitRepository, "gitBranch": in.GitBranch, "buildPack": in.BuildPack,
			"baseDirectory": in.BaseDirectory, "dockerfileLocation": in.DockerfileLocation,
			"portsExposes": in.PortsExposes, "domains": in.Domains, "name": in.Name,
		}, nil
	}, "")
}

func (h *Handler) toolCoolifyProposeDeleteApp(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		ApplicationUUID string `json:"applicationUuid"`
		DeleteVolumes   bool   `json:"deleteVolumes"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.ApplicationUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "applicationUuid is required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionDeleteApp, in.RequestID, in.ConnectionID, in.Rationale, func(app coolify.Application) (map[string]any, error) {
		return map[string]any{"applicationUuid": app.UUID, "deleteVolumes": in.DeleteVolumes}, nil
	}, in.ApplicationUUID)
}

func (h *Handler) toolCoolifyProposeCreateDB(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID       string `json:"requestId"`
		Engine          string `json:"engine"`
		ProjectUUID     string `json:"projectUuid"`
		ServerUUID      string `json:"serverUuid"`
		Name            string `json:"name"`
		EnvironmentName string `json:"environmentName"`
		EnvironmentUUID string `json:"environmentUuid"`
		Image           string `json:"image"`
		Rationale       string `json:"rationale"`
		ConnectionID    string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Engine) == "" || strings.TrimSpace(in.ProjectUUID) == "" || strings.TrimSpace(in.ServerUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "engine, projectUuid and serverUuid are required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionCreateDB, in.RequestID, in.ConnectionID, in.Rationale, func(coolify.Application) (map[string]any, error) {
		return map[string]any{
			"engine": in.Engine, "projectUuid": in.ProjectUUID, "serverUuid": in.ServerUUID,
			"name": in.Name, "environmentName": in.EnvironmentName, "environmentUuid": in.EnvironmentUUID, "image": in.Image,
		}, nil
	}, "")
}

func (h *Handler) toolCoolifyProposeDeleteDB(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID     string `json:"requestId"`
		DatabaseUUID  string `json:"databaseUuid"`
		DeleteVolumes bool   `json:"deleteVolumes"`
		Rationale     string `json:"rationale"`
		ConnectionID  string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.DatabaseUUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "databaseUuid is required"}
	}
	return h.proposeCoolifyAction(caller, store.ActionDeleteDB, in.RequestID, in.ConnectionID, in.Rationale, func(coolify.Application) (map[string]any, error) {
		return map[string]any{"databaseUuid": in.DatabaseUUID, "deleteVolumes": in.DeleteVolumes}, nil
	}, "")
}

// coolifyDeploymentView is the worker-facing shape of a deployment proposal:
// the pinned target, its state, and the provider result. No token, no raw
// provider object.
func coolifyDeploymentView(rec store.ExternalActionRec) map[string]any {
	var target struct {
		ApplicationUUID string `json:"applicationUuid"`
		Commit          string `json:"commit"`
		Revision        string `json:"revision"`
		DeploymentUUID  string `json:"deploymentUuid"`
	}
	_ = json.Unmarshal(rec.Target, &target)
	var result struct {
		DeploymentUUID string `json:"deploymentUuid"`
	}
	_ = json.Unmarshal(rec.Result, &result)
	if result.DeploymentUUID == "" {
		result.DeploymentUUID = target.DeploymentUUID
	}
	return map[string]any{
		"id":              rec.ID,
		"action":          rec.Action,
		"status":          rec.Status,
		"applicationUuid": target.ApplicationUUID,
		"commit":          target.Commit,
		"revision":        target.Revision,
		"deploymentUuid":  result.DeploymentUUID,
		"retryable":       rec.Retryable,
		"error":           rec.Error,
		"createdAt":       rec.CreatedAt,
		"updatedAt":       rec.UpdatedAt,
	}
}

// coolifyCaller applies the checks every single-resource Coolify tool needs.
func (h *Handler) coolifyCaller(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "Coolify access unavailable"}
	}
	return nil
}

// coolifyNoArgs rejects arguments on a tool that takes none. A silently
// ignored field is a typo the caller would never learn about.
func coolifyNoArgs(raw json.RawMessage) *rpcError {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return nil
	}
	var in map[string]json.RawMessage
	if json.Unmarshal(raw, &in) != nil || len(in) != 0 {
		return &rpcError{Code: codeInvalidParams, Message: "this tool takes no arguments"}
	}
	return nil
}

// coolifyArgs decodes tool arguments strictly: an unknown field is a typo, and
// silently ignoring it would drop a uuid or a connection id.
func coolifyArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Coolify arguments"}
	}
	return nil
}

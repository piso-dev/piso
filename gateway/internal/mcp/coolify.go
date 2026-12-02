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
		Description: "List the Coolify servers reachable with the connections assigned to this worker. Returns uuid, name, address, port, proxy type, and unreachable count. No API token is returned. Read-only.",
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
	Servers      []coolify.Server      `json:"servers,omitempty"`
	Databases    []coolify.Database    `json:"databases,omitempty"`
	Deployments  []coolify.Deployment  `json:"deployments,omitempty"`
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
		conn.Servers = servers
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

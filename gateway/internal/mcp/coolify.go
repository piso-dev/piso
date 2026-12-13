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

// registerCoolify registers the simplified Coolify surface.
//
// A worker does not touch resources directly. It reads the servers and the
// team variables, and it authors a deployment plan. A human executes that plan
// stage by stage from the dashboard card, and the card writes stage state back
// into the same plan record the worker reads. Every plan write carries the
// version the worker last saw, so an agent edit cannot overwrite a human
// action it did not see.
func (h *Handler) registerCoolify() {
	connectionProp := map[string]any{"type": "string", "description": "Optional Coolify connection id. Required only when more than one connection can reach this worker."}
	idProp := map[string]any{"type": "string", "description": "Deployment plan id."}
	versionProp := map[string]any{"type": "integer", "description": "The plan version you last saw. A mismatch is a conflict that returns the current plan."}

	h.Register(Tool{
		Name:        "coolify_servers_list",
		Description: "Summarise every reachable Coolify server: id, name, the public and wireguard IPs read from host metrics, reachability, roles and capabilities, the host ports in use and free, and the running applications on each. Also lists the projects, so a plan can name an existing one. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyServersList,
	})
	h.Register(Tool{
		Name:        "coolify_global_env_list",
		Description: "List the team shared variable names, their descriptions and whether they are locked (shown once). Values are never returned. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyGlobalEnvList,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plans_list",
		Description: "List deployment plans, newest first: id, status, version, project, resource count and the last action. Includes drafts and recently decided plans. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCoolifyDeploymentPlansList,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_get",
		Description: "Read one of your deployment plans: the project, the environment variables (with whether a human has set each, never the value), each resource's live state and deployment id, and the last action. This is how you follow the card's progress. Read-only.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"id": idProp},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyDeploymentPlanGet,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_validate",
		Description: "Validate a plan against the live topology: unresolved ${VAR}, a project variable shadowing a team global, an unknown or ambiguous server, images not pinned by digest, host-port collisions, and missing required resources. Returns every problem; errors block submit, warnings are advisory. Read-only.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           map[string]any{"id": idProp},
			"required":             []string{"id"},
			"additionalProperties": false,
		},
		Call: h.toolCoolifyDeploymentPlanValidate,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_create",
		Description: "Create a draft deployment plan for a project. Pass project.uuid for an existing project, or omit it for a new project the card will create. Makes no Coolify mutation. Reuse requestId after a lost response; an identical retry returns the stored plan.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId": map[string]any{"type": "string"},
				"project": map[string]any{
					"type":     "object",
					"required": []string{"name"},
					"properties": map[string]any{
						"name": map[string]any{"type": "string", "description": "Lowercase project name."},
						"uuid": map[string]any{"type": "string", "description": "Existing project id, or empty for a new project."},
					},
					"additionalProperties": false,
				},
				"connectionId": connectionProp,
			},
			"required":             []string{"requestId", "project"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyDeploymentPlanCreate,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_env_set",
		Description: "Set the plan's environment variable declarations. Each entry is name, description, required, secret, default. Values are never sent: the human fills secrets in on the card. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              idProp,
				"expectedVersion": versionProp,
				"envs":            map[string]any{"type": "array", "items": envVarSchema()},
			},
			"required":             []string{"id", "expectedVersion", "envs"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyDeploymentPlanEnvSet,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_resource_add",
		Description: "Add or replace a resource on a draft plan. A resource is name, server (uuid, Coolify name, or Piso role), compose, and order (lower deploys first). The plan is validated before the write. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              idProp,
				"expectedVersion": versionProp,
				"resource":        resourceSchema(),
			},
			"required":             []string{"id", "expectedVersion", "resource"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyDeploymentPlanResourceAdd,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_resource_remove",
		Description: "Remove a resource from a draft plan by name. Removing a resource that has already deployed is a separate card action, not reachable from here. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              idProp,
				"expectedVersion": versionProp,
				"name":            map[string]any{"type": "string"},
			},
			"required":             []string{"id", "expectedVersion", "name"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyDeploymentPlanResourceRemove,
	})
	h.Register(Tool{
		Name:        "coolify_deployment_plan_submit",
		Description: "Submit a complete draft plan for review. The plan is validated strictly first; errors are returned and nothing is submitted. After submit the plan is frozen and only the card may act on it. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":              idProp,
				"expectedVersion": versionProp,
			},
			"required":             []string{"id", "expectedVersion"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolCoolifyDeploymentPlanSubmit,
	})
}

func envVarSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"name"},
		"properties": map[string]any{
			"name":        map[string]any{"type": "string"},
			"description": map[string]any{"type": "string"},
			"required":    map[string]any{"type": "boolean"},
			"secret":      map[string]any{"type": "boolean"},
			"default":     map[string]any{"type": "string"},
		},
		"additionalProperties": false,
	}
}

func resourceSchema() map[string]any {
	return map[string]any{
		"type":     "object",
		"required": []string{"name", "server", "compose"},
		"properties": map[string]any{
			"name":    map[string]any{"type": "string"},
			"server":  map[string]any{"type": "string", "description": "Server uuid, Coolify name, or Piso role."},
			"compose": map[string]any{"type": "string"},
			"order":   map[string]any{"type": "integer", "description": "Lower groups deploy first; data stores before apps."},
		},
		"additionalProperties": false,
	}
}

// ---- server summary --------------------------------------------------------

type coolifyServersListing struct {
	Connections []coolifyConnectionSummary `json:"connections"`
	Complete    bool                       `json:"complete"`
	Errors      []coolifyError             `json:"errors"`
	// Metrics reports the host-metrics read. It is separate from Complete and
	// Errors: Complete means every Coolify connection was read, while a metrics
	// problem only means the wireguard IP and the live free-port set may be
	// missing.
	Metrics *coolifyMetricsStatus `json:"metrics,omitempty"`
}

type coolifyMetricsStatus struct {
	ConnectionID string `json:"connectionId,omitempty"`
	Error        string `json:"error,omitempty"`
}

type coolifyConnectionSummary struct {
	ConnectionID string              `json:"connectionId"`
	Name         string              `json:"name"`
	Projects     []coolify.Project   `json:"projects,omitempty"`
	Servers      []coolifyServerView `json:"servers"`
	Unmapped     []coolifyServerApp  `json:"unmappedApplications,omitempty"`
}

type coolifyServerView struct {
	ID                string `json:"id"`
	Name              string `json:"name"`
	WireguardIP       string `json:"wireguardIp,omitempty"`
	WireguardIPSource string `json:"wireguardIpSource,omitempty"`
	// PublicIP is the public IPv4 read from host metrics, the DNS target. It
	// comes from host_public_ip_info, an external lookup, a different series from
	// WireguardIP. CoolifyIP is the address Coolify connects over, which may be
	// internal. WireguardIP above is the internal address a compose writes.
	// Neither Coolify's settings.public_ipv4 nor its server ip is used: the live
	// host is the only source.
	PublicIP       string `json:"publicIp,omitempty"`
	PublicIPv6     string `json:"publicIpv6,omitempty"`
	PublicIPSource string `json:"publicIpSource,omitempty"`
	// PublicHost is a stable public hostname for the server, a CNAME target
	// when no public IP is available (for example the primary server).
	PublicHost         string               `json:"publicHost,omitempty"`
	PublicHostSource   string               `json:"publicHostSource,omitempty"`
	CoolifyIP          string               `json:"coolifyIp,omitempty"`
	WildcardDomain     string               `json:"wildcardDomain,omitempty"`
	IsCloudflareTunnel bool                 `json:"isCloudflareTunnel,omitempty"`
	Reachable          bool                 `json:"reachable"`
	Roles              []coolify.RoleConfig `json:"roles,omitempty"`
	Capabilities       []string             `json:"capabilities,omitempty"`
	Ports              coolifyServerPorts   `json:"ports"`
	PortsSource        string               `json:"portsSource,omitempty"`
	Applications       []coolifyServerApp   `json:"applications,omitempty"`
}

type coolifyServerPorts struct {
	Range string            `json:"range,omitempty"`
	Free  []string          `json:"free,omitempty"`
	Used  []coolifyUsedPort `json:"used,omitempty"`
}

type coolifyUsedPort struct {
	HostPort      int    `json:"hostPort"`
	ContainerPort int    `json:"containerPort"`
	Resource      string `json:"resource"`
}

type coolifyServerApp struct {
	Name        string           `json:"name"`
	Description string           `json:"description,omitempty"`
	Repository  string           `json:"repository,omitempty"`
	Branch      string           `json:"branch,omitempty"`
	Commit      string           `json:"commit,omitempty"`
	Status      string           `json:"status,omitempty"`
	Domain      string           `json:"domain,omitempty"`
	Ports       []coolifyAppPort `json:"ports,omitempty"`
}

type coolifyAppPort struct {
	ContainerPort int `json:"containerPort"`
	HostPort      int `json:"hostPort,omitempty"`
}

type coolifyGlobalEnvView struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Locked      bool   `json:"locked,omitempty"`
}

type coolifyGlobalEnvListing struct {
	Connections []coolifyGlobalEnvConnection `json:"connections"`
	Complete    bool                         `json:"complete"`
	Errors      []coolifyError               `json:"errors"`
}

type coolifyGlobalEnvConnection struct {
	ConnectionID string                 `json:"connectionId"`
	Name         string                 `json:"name"`
	Variables    []coolifyGlobalEnvView `json:"variables"`
}

type coolifyError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

func (h *Handler) toolCoolifyServersList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := coolifyNoArgs(args); err != nil {
		return nil, err
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	out := &coolifyServersListing{Complete: true, Errors: []coolifyError{}}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	conns := h.coolifyConnections(caller)
	// Host metrics are best effort. A missing or ambiguous Grafana connection,
	// or a failed read, degrades only the wireguard IP and the live port set;
	// the Coolify summary is still returned. Complete means every Coolify
	// connection was read, so a metrics problem is reported here and never in
	// Complete.
	session, metricsConn, metricsNote := h.bestEffortGrafanaSession(caller)
	if len(conns) > 0 {
		status := &coolifyMetricsStatus{}
		if session != nil {
			status.ConnectionID = metricsConn.ID
		} else {
			status.Error = "host metrics unavailable: " + metricsNote
		}
		out.Metrics = status
	}
	for _, rec := range conns {
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, coolifyError{rec.ID, err.Error()})
			continue
		}
		conn := coolifyConnectionSummary{ConnectionID: rec.ID, Name: rec.Name}
		servers, err := coolify.ListServers(ctx, h.CoolifyHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, coolifyError{rec.ID, err.Error()})
			continue
		}
		var metrics map[string]hostMetrics
		metricsRead := false
		if session != nil {
			if m, merr := fetchHostMetrics(ctx, session, servers); merr == nil {
				metrics, metricsRead = m, true
			} else if out.Metrics != nil && out.Metrics.Error == "" {
				out.Metrics.Error = "host metrics could not be read: " + merr.Error()
			}
		}
		if projects, perr := coolify.ListProjects(ctx, h.CoolifyHTTPClient, cfg, rec.Value); perr == nil {
			conn.Projects = projects
		}
		// The applications are grouped by their server. An application whose
		// server the reader does not name is kept in Unmapped rather than
		// dropped, so nothing is silently missing from the summary.
		byServer := map[string][]coolifyServerApp{}
		unknown := []coolifyServerApp{}
		if apps, aerr := coolify.ListApplications(ctx, h.CoolifyHTTPClient, cfg, rec.Value); aerr == nil {
			for _, app := range apps {
				view := serverAppView(app)
				if app.ServerUUID == "" {
					unknown = append(unknown, view)
					continue
				}
				byServer[app.ServerUUID] = append(byServer[app.ServerUUID], view)
			}
		}
		for _, srv := range servers {
			apps := byServer[srv.UUID]
			sort.Slice(apps, func(i, j int) bool { return apps[i].Name < apps[j].Name })
			// The public and wireguard addresses are both read from host metrics:
			// the public one is the DNS target, the wireguard one is the internal
			// address a worker writes into a compose.
			view := coolifyServerView{
				ID: srv.UUID, Name: srv.Name, Reachable: srv.UnreachableCount == 0,
				CoolifyIP: srv.IP, PublicIPv6: srv.PublicIPv6,
				WildcardDomain: srv.WildcardDomain, IsCloudflareTunnel: srv.IsCloudflareTunnel,
			}
			if topo, ok := cfg.ServerTopology(srv.UUID); ok {
				view.Roles = topo.Roles
				view.Capabilities = roleNames(topo.Roles)
			}
			if m, ok := metrics[srv.UUID]; ok {
				view.PortsSource = "metrics"
				view.Ports.Range = m.Range
				view.Ports.Free = m.FreeRanges
				view.Ports.Used = fillUsedFromApps(m.UsedPorts, apps)
				if m.WireguardIP != "" {
					view.WireguardIP = m.WireguardIP
					view.WireguardIPSource = "metrics"
				} else {
					view.WireguardIPSource = "absent"
				}
				// The public IP is read from host metrics, from a different series
				// than the wireguard IP: host_public_ip_info, an external lookup.
				// An absent series means the lookup failed. Coolify's
				// settings.public_ipv4 and its server ip are deliberately not used,
				// so a stale setting cannot become a DNS target.
				if m.PublicIP != "" {
					view.PublicIP = m.PublicIP
					view.PublicIPSource = "metrics"
				} else {
					view.PublicIPSource = "absent"
				}
			} else {
				if metricsRead {
					// The query succeeded but the exporter reported nothing for
					// this server: its addresses are absent, not empty.
					view.WireguardIPSource = "absent"
					view.PublicIPSource = "absent"
				}
				if topo, ok := cfg.ServerTopology(srv.UUID); ok {
					// The operator-declared range is the fallback when no host metrics
					// are available for this server.
					if lo, hi, rerr := coolify.ParsePortRange(topo.PortRange); rerr == nil {
						view.PortsSource = "coolify"
						view.Ports.Range = topo.PortRange
						used := []int{}
						seen := map[int]bool{}
						for i := range apps {
							for _, p := range apps[i].Ports {
								if p.HostPort > 0 && !seen[p.HostPort] {
									seen[p.HostPort] = true
									used = append(used, p.HostPort)
								}
							}
						}
						sort.Ints(used)
						for _, p := range used {
							host, container := p, 0
							for _, app := range apps {
								for _, port := range app.Ports {
									if port.HostPort == p {
										container = port.ContainerPort
									}
								}
							}
							view.Ports.Used = append(view.Ports.Used, coolifyUsedPort{HostPort: host, ContainerPort: container})
						}
						view.Ports.Free = coolify.FreePortRanges(lo, hi, used)
					}
				}
			}
			// A server the metrics report no public IP for may still be reached by
			// a stable public name, which is a CNAME target.
			if view.PublicIP == "" {
				if host := coolify.ServerHost(srv.IP); host != "" {
					view.PublicHost = host
					view.PublicHostSource = "serverHost"
				}
			}
			view.Applications = apps
			conn.Servers = append(conn.Servers, view)
		}
		conn.Unmapped = unknown
		out.Connections = append(out.Connections, conn)
	}
	return out, nil
}

// fillUsedFromApps adds the container port and the resource name to each
// metrics-used host port when a Coolify application publishes the same host
// port. The metrics are the source of truth for which ports are taken; the
// application mapping only supplies the container side.
func fillUsedFromApps(used []coolifyUsedPort, apps []coolifyServerApp) []coolifyUsedPort {
	out := make([]coolifyUsedPort, len(used))
	copy(out, used)
	for i := range out {
		for _, app := range apps {
			matched := false
			for _, p := range app.Ports {
				if p.HostPort == out[i].HostPort && p.HostPort != 0 {
					out[i].ContainerPort = p.ContainerPort
					out[i].Resource = app.Name
					matched = true
					break
				}
			}
			if matched {
				break
			}
		}
	}
	return out
}

// serverAppView flattens one application. Published ports come from the
// mappings; exposed container ports without a mapping are added so a planner
// sees the container's real listener.
func serverAppView(app coolify.Application) coolifyServerApp {
	view := coolifyServerApp{
		Name: app.Name, Description: app.Description, Repository: app.GitRepository,
		Branch: app.GitBranch, Commit: app.GitCommitSHA, Status: app.Status, Domain: app.FQDN,
	}
	mapped := map[int]bool{}
	for _, m := range coolify.ParsePortMappings(app.PortsMappings) {
		mapped[m.ContainerPort] = true
		view.Ports = append(view.Ports, coolifyAppPort{ContainerPort: m.ContainerPort, HostPort: m.HostPort})
	}
	for _, p := range coolify.ParsePortsExposes(app.PortsExposes) {
		if !mapped[p] {
			mapped[p] = true
			view.Ports = append(view.Ports, coolifyAppPort{ContainerPort: p})
		}
	}
	sort.Slice(view.Ports, func(i, j int) bool { return view.Ports[i].ContainerPort < view.Ports[j].ContainerPort })
	return view
}

func roleNames(roles []coolify.RoleConfig) []string {
	out := []string{}
	for _, r := range roles {
		if name := strings.TrimSpace(r.Name); name != "" {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out
}

func (h *Handler) toolCoolifyGlobalEnvList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := coolifyNoArgs(args); err != nil {
		return nil, err
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	out := &coolifyGlobalEnvListing{Complete: true, Errors: []coolifyError{}}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	for _, rec := range h.coolifyConnections(caller) {
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, coolifyError{rec.ID, err.Error()})
			continue
		}
		envs, err := coolify.ListTeamEnvs(ctx, h.CoolifyHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, coolifyError{rec.ID, err.Error()})
			continue
		}
		conn := coolifyGlobalEnvConnection{ConnectionID: rec.ID, Name: rec.Name, Variables: []coolifyGlobalEnvView{}}
		for _, e := range envs {
			conn.Variables = append(conn.Variables, coolifyGlobalEnvView{Name: e.Key, Description: e.Comment, Locked: e.IsShownOnce})
		}
		out.Connections = append(out.Connections, conn)
	}
	return out, nil
}

// ---- plan reads ------------------------------------------------------------

func (h *Handler) toolCoolifyDeploymentPlansList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := coolifyNoArgs(args); err != nil {
		return nil, err
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "deployment plans unavailable"}
	}
	out := []map[string]any{}
	for _, rec := range h.Store.DeploymentPlans() {
		if rec.Worker != caller.Name {
			continue
		}
		out = append(out, map[string]any{
			"id": rec.ID, "status": rec.Status, "version": rec.Version,
			"project": rec.Plan.Project, "resourceCount": len(rec.Plan.Resources),
			"lastAction": rec.LastAction, "updatedAt": rec.UpdatedAt,
		})
	}
	return map[string]any{"plans": out}, nil
}

func (h *Handler) toolCoolifyDeploymentPlanGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID string `json:"id"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "deployment plans unavailable"}
	}
	rec, ok := h.Store.DeploymentPlan(in.ID)
	if !ok || rec.Worker != caller.Name {
		return nil, &rpcError{Code: codeInvalidParams, Message: "deployment plan not found"}
	}
	return deploymentPlanView(rec), nil
}

func (h *Handler) toolCoolifyDeploymentPlanValidate(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID string `json:"id"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	rec, rpcErr := h.ownPlan(caller, in.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	planCtx, partial, rpcErr := h.planContext(caller, rec)
	if rpcErr != nil {
		return nil, rpcErr
	}
	problems := coolify.ValidatePlan(rec.Plan, planCtx)
	return map[string]any{"ok": len(coolify.PlanErrors(problems)) == 0, "problems": problems, "plan": deploymentPlanView(rec), "partial": partial}, nil
}

// ---- plan writes -----------------------------------------------------------

func (h *Handler) toolCoolifyDeploymentPlanCreate(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID string `json:"requestId"`
		Project   struct {
			Name string `json:"name"`
			UUID string `json:"uuid"`
		} `json:"project"`
		ConnectionID string `json:"connectionId"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.coolifyCaller(caller); rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.coolifyConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	plan, _, err := h.Store.ProposeDeploymentPlan(caller, rec.ID, in.RequestID, in.Project.Name, in.Project.UUID)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return map[string]any{"ok": true, "plan": deploymentPlanView(plan)}, nil
}

func (h *Handler) toolCoolifyDeploymentPlanEnvSet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string               `json:"id"`
		ExpectedVersion int                  `json:"expectedVersion"`
		Envs            []coolify.PlanEnvVar `json:"envs"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	rec, rpcErr := h.ownPlan(caller, in.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rec.Version != in.ExpectedVersion {
		return deploymentPlanConflict(rec), nil
	}
	updated, conflict, err := h.Store.DeploymentPlanEnvSet(caller, in.ID, in.ExpectedVersion, in.Envs)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return deploymentPlanConflict(updated), nil
	}
	planCtx, partial, rpcErr := h.planContext(caller, rec)
	if rpcErr != nil {
		return nil, rpcErr
	}
	problems := coolify.ValidatePlanDraft(updated.Plan, planCtx)
	return map[string]any{"ok": true, "plan": deploymentPlanView(updated), "problems": problems, "partial": partial}, nil
}

func (h *Handler) toolCoolifyDeploymentPlanResourceAdd(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string               `json:"id"`
		ExpectedVersion int                  `json:"expectedVersion"`
		Resource        coolify.PlanResource `json:"resource"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	rec, rpcErr := h.ownPlan(caller, in.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	// The version fence is checked before validation, so a stale write returns
	// the current plan rather than a validation result against a plan the
	// worker has not read.
	if rec.Version != in.ExpectedVersion {
		return deploymentPlanConflict(rec), nil
	}
	// Validate the plan as it would look with the new resource, so the worker
	// learns about an unknown server or a port collision before the write.
	planCtx, partial, rpcErr := h.planContext(caller, rec)
	if rpcErr != nil {
		return nil, rpcErr
	}
	draft := rec.Plan
	replaced := false
	for i := range draft.Resources {
		if draft.Resources[i].Name == strings.TrimSpace(in.Resource.Name) {
			draft.Resources[i] = in.Resource
			replaced = true
		}
	}
	if !replaced {
		draft.Resources = append(draft.Resources, in.Resource)
	}
	problems := coolify.ValidatePlanDraft(draft, planCtx)
	if len(coolify.PlanErrors(problems)) != 0 {
		return map[string]any{"ok": false, "problems": problems, "plan": deploymentPlanView(rec)}, nil
	}
	updated, conflict, err := h.Store.DeploymentPlanResourceAdd(caller, in.ID, in.ExpectedVersion, in.Resource)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return deploymentPlanConflict(updated), nil
	}
	return map[string]any{"ok": true, "plan": deploymentPlanView(updated), "problems": problems, "partial": partial}, nil
}

func (h *Handler) toolCoolifyDeploymentPlanResourceRemove(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
		Name            string `json:"name"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	updated, conflict, err := h.Store.DeploymentPlanResourceRemove(caller, in.ID, in.ExpectedVersion, in.Name)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return deploymentPlanConflict(updated), nil
	}
	return map[string]any{"ok": true, "plan": deploymentPlanView(updated)}, nil
}

func (h *Handler) toolCoolifyDeploymentPlanSubmit(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
	}
	if err := coolifyArgs(args, &in); err != nil {
		return nil, err
	}
	rec, rpcErr := h.ownPlan(caller, in.ID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if rec.Version != in.ExpectedVersion {
		return deploymentPlanConflict(rec), nil
	}
	planCtx, partial, rpcErr := h.planContext(caller, rec)
	if rpcErr != nil {
		return nil, rpcErr
	}
	problems := coolify.ValidatePlan(rec.Plan, planCtx)
	if len(coolify.PlanErrors(problems)) != 0 {
		return map[string]any{"ok": false, "problems": problems, "plan": deploymentPlanView(rec), "partial": partial}, nil
	}
	updated, conflict, err := h.Store.DeploymentPlanSubmit(caller, in.ID, in.ExpectedVersion)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return deploymentPlanConflict(updated), nil
	}
	return map[string]any{"ok": true, "plan": deploymentPlanView(updated), "problems": problems, "partial": partial}, nil
}

// ---- shared helpers --------------------------------------------------------

func (h *Handler) ownPlan(caller store.WorkerRec, id string) (store.DeploymentPlanRec, *rpcError) {
	if h.Store == nil {
		return store.DeploymentPlanRec{}, &rpcError{Code: codeInternal, Message: "deployment plans unavailable"}
	}
	rec, ok := h.Store.DeploymentPlan(id)
	if !ok || rec.Worker != caller.Name {
		return store.DeploymentPlanRec{}, &rpcError{Code: codeInvalidParams, Message: "deployment plan not found"}
	}
	return rec, nil
}

// planContext reads the topology a plan is validated against. The servers are
// required; the other reads are advisory and named in partial.
func (h *Handler) planContext(caller store.WorkerRec, rec store.DeploymentPlanRec) (coolify.PlanContext, []string, *rpcError) {
	conn, rpcErr := h.coolifyConnectionFor(caller, rec.ConnectionID)
	if rpcErr != nil {
		return coolify.PlanContext{}, nil, rpcErr
	}
	cfg, err := conn.Coolify.Normalize()
	if err != nil {
		return coolify.PlanContext{}, nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), coolify.Timeout)
	defer cancel()
	planCtx := coolify.PlanContext{}
	servers, err := coolify.ListServers(ctx, h.CoolifyHTTPClient, cfg, conn.Value)
	if err != nil {
		return planCtx, nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	for _, srv := range servers {
		entry := coolify.PlanServer{UUID: srv.UUID, Name: srv.Name, PublicIP: srv.PublicIPv4, PublicIPv6: srv.PublicIPv6}
		if entry.PublicIP == "" && coolify.IsPublicIPv4(srv.IP) {
			entry.PublicIP = strings.TrimSpace(srv.IP)
		}
		if entry.PublicIP == "" {
			entry.PublicHost = coolify.ServerHost(srv.IP)
		}
		if topo, ok := cfg.ServerTopology(srv.UUID); ok {
			for _, role := range topo.Roles {
				entry.Roles = append(entry.Roles, role.Name)
			}
		}
		planCtx.Servers = append(planCtx.Servers, entry)
	}
	partial := []string{}
	if envs, verr := coolify.ListTeamEnvs(ctx, h.CoolifyHTTPClient, cfg, conn.Value); verr == nil {
		for _, e := range envs {
			planCtx.Globals = append(planCtx.Globals, coolify.PlanGlobal{Key: e.Key, Comment: e.Comment})
		}
	} else {
		partial = append(partial, "team shared variables could not be read")
	}
	if projects, perr := coolify.ListProjects(ctx, h.CoolifyHTTPClient, cfg, conn.Value); perr == nil {
		for _, p := range projects {
			planCtx.Projects = append(planCtx.Projects, coolify.PlanProject{UUID: p.UUID, Name: p.Name})
		}
	} else {
		partial = append(partial, "projects could not be read")
	}
	if apps, aerr := coolify.ListApplications(ctx, h.CoolifyHTTPClient, cfg, conn.Value); aerr == nil {
		for _, app := range apps {
			planCtx.ExistingResources = append(planCtx.ExistingResources, app.Name)
		}
	}
	return planCtx, partial, nil
}

func deploymentPlanView(rec store.DeploymentPlanRec) map[string]any {
	envs := []map[string]any{}
	for _, v := range rec.Plan.EnvVars {
		envs = append(envs, map[string]any{
			"name": v.Name, "description": v.Description, "required": v.Required,
			"secret": v.Secret, "default": v.Default, "set": rec.EnvSet[v.Name],
		})
	}
	resources := []map[string]any{}
	for _, r := range rec.Plan.Resources {
		progress := rec.ResourceState[r.Name]
		state := progress.State
		if state == "" {
			state = store.ResourcePending
		}
		resources = append(resources, map[string]any{
			"name": r.Name, "server": r.Server, "compose": r.Compose, "order": r.DeployOrder,
			"state": state, "applicationUuid": progress.ApplicationUUID,
			"deploymentUuid": progress.DeploymentUUID, "url": progress.URL, "error": progress.Error,
		})
	}
	return map[string]any{
		"id": rec.ID, "status": rec.Status, "version": rec.Version,
		"project":    map[string]any{"name": rec.Plan.Project, "uuid": rec.Plan.ProjectUUID, "created": rec.ProjectCreated},
		"envVars":    envs,
		"resources":  resources,
		"lastAction": rec.LastAction,
		"createdAt":  rec.CreatedAt,
		"updatedAt":  rec.UpdatedAt,
	}
}

func deploymentPlanConflict(rec store.DeploymentPlanRec) map[string]any {
	return map[string]any{
		"ok": false, "conflict": true, "currentVersion": rec.Version,
		"lastAction": rec.LastAction, "plan": deploymentPlanView(rec),
	}
}

// ---- connection plumbing ---------------------------------------------------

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

func (h *Handler) coolifyCaller(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "Coolify access unavailable"}
	}
	return nil
}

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

func coolifyArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Coolify arguments"}
	}
	return nil
}

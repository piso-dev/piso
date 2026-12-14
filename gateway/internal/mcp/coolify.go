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

// registerCoolify registers the read-only Coolify surface: the server summary
// and the team shared variable names. Plans are authored and executed through
// the generic multi-connector plan tools.
func (h *Handler) registerCoolify() {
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
	UUID        string           `json:"uuid"`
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
		// The applications are grouped by their server. The application JSON
		// exposes only a destination id, not a server id, so the mapping comes
		// from each server's resource list. An application the reader cannot place
		// is kept in Unmapped rather than dropped.
		byServer := map[string][]coolifyServerApp{}
		unknown := []coolifyServerApp{}
		appServer := map[string]string{}
		for _, srv := range servers {
			resources, rerr := coolify.ListServerResources(ctx, h.CoolifyHTTPClient, cfg, rec.Value, srv.UUID)
			if rerr != nil {
				continue
			}
			for _, res := range resources {
				if strings.TrimSpace(res.UUID) != "" {
					appServer[res.UUID] = srv.UUID
				}
			}
		}
		if apps, aerr := coolify.ListApplications(ctx, h.CoolifyHTTPClient, cfg, rec.Value); aerr == nil {
			for _, app := range apps {
				view := serverAppView(app)
				if serverID, ok := appServer[app.UUID]; ok {
					byServer[serverID] = append(byServer[serverID], view)
					continue
				}
				unknown = append(unknown, view)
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
		UUID: app.UUID, Name: app.Name, Description: app.Description, Repository: app.GitRepository,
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

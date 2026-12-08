package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
	"piso/gateway/internal/technocore"
)

// A Coolify connection is the same shape as a Git connection: a secret whose
// value is the API token plus a non-secret Config. The dashboard manages it
// here so the token never travels to a worker in the clear.
//
// Unlike a Git credential, a Coolify token is gateway-only: it is never
// substituted into worker traffic, not even as a placeholder. Workers reach
// Coolify through the read tools in the MCP registry.

type coolifyConnection struct {
	ID      string         `json:"id"`
	Name    string         `json:"name"`
	Config  coolify.Config `json:"config"`
	Workers []string       `json:"workers"`
}

func coolifyView(rec store.SecretRec) coolifyConnection {
	return coolifyConnection{rec.ID, rec.Name, *rec.Coolify, rec.Workers}
}

// coolifyConnection resolves a visible Coolify connection by id.
func (s *Server) coolifyConnection(id string) (store.SecretRec, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != coolify.Kind || rec.Coolify == nil || rec.Revoked || !s.Store.SecretVisibleOnGateway(rec) {
		return store.SecretRec{}, false
	}
	return rec, true
}

// ipValueRev tags the team-variable value a server references so a value-only
// change is still a versioned change. The value lives at Coolify; the tag is a
// digest of it, which is enough to tell one value from another and reveals
// nothing a peer could not read from Coolify itself.
func ipValueRev(value string) string {
	sum := sha256.Sum256([]byte(value))
	return hex.EncodeToString(sum[:8])
}

// coolifyServerView is one server plus its Piso topology, for the dashboard's
// topology editor. IPValue is the current value of the team shared variable,
// read back for display; it is never stored in Piso.
type coolifyServerView struct {
	UUID        string               `json:"uuid"`
	Name        string               `json:"name"`
	IP          string               `json:"ip,omitempty"`
	Port        int                  `json:"port,omitempty"`
	Roles       []coolify.RoleConfig `json:"roles,omitempty"`
	IPEnv       string               `json:"ipEnv,omitempty"`
	IPValue     string               `json:"ipValue,omitempty"`
	IPEnvExists bool                 `json:"ipEnvExists,omitempty"`
}

func (s *Server) registerCoolify(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/coolify", func(w http.ResponseWriter, r *http.Request) {
		out := []coolifyConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == coolify.Kind && rec.Coolify != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := coolifyView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/coolify/{id}/test", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != coolify.Kind || rec.Coolify == nil || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
		defer cancel()
		apps, err := coolify.ListApplications(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "applications": len(apps)})
	})
	mux.HandleFunc("POST /api/v1/coolify/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			BaseURL     string `json:"baseURL"`
			Token       string `json:"token"`
			ConfirmHost bool   `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Coolify probe"})
			return
		}
		cfg, err := (coolify.Config{BaseURL: in.BaseURL}).Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		// The token is only ever sent to a destination the operator confirmed.
		// Until then the probe is the unauthenticated health check alone.
		if in.Token != "" && !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the token"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
		defer cancel()
		health, err := coolify.ProbeHealth(ctx, s.httpClient(), cfg)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]any{"host": health.Host, "state": health.State, "message": health.Message}
		if health.State == "ok" && in.Token != "" {
			if version, verr := coolify.ProbeVersion(ctx, s.httpClient(), cfg, in.Token); verr != nil {
				out["tokenError"] = verr.Error()
			} else {
				out["version"] = version
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/coolify", s.handleSaveCoolify)
	mux.HandleFunc("PUT /api/v1/coolify/{id}", s.handleSaveCoolify)
	mux.HandleFunc("DELETE /api/v1/coolify/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != coolify.Kind {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove Coolify connection"})
			return
		}
		w.WriteHeader(204)
	})

	// Topology. Roles and the internal-IP variable name are Piso metadata that
	// Coolify does not model. They ride the connection bundle, so every enrolled
	// gateway sees the same topology. The team shared variable itself lives at
	// Coolify; only its name is recorded here.
	mux.HandleFunc("GET /api/v1/coolify/{id}/servers", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.coolifyConnection(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
		defer cancel()
		servers, err := coolify.ListServers(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		// The team shared variables are the source of truth for a server's
		// internal IP. Piso stores only the reference (the variable name) on the
		// server; the value is fetched here and returned alongside the list, so
		// the dashboard can show each server's current value. A token that may
		// not list them must not hide the server list, so a failure leaves the
		// values blank.
		envs := []coolify.TeamEnv{}
		if listed, verr := coolify.ListTeamEnvs(ctx, s.httpClient(), cfg, rec.Value); verr == nil {
			envs = listed
		}
		values := map[string]string{}
		for _, e := range envs {
			values[e.Key] = e.Value
		}
		out := make([]coolifyServerView, 0, len(servers))
		for _, srv := range servers {
			view := coolifyServerView{UUID: srv.UUID, Name: srv.Name, IP: srv.IP, Port: srv.Port}
			if topo, ok := cfg.ServerTopology(srv.UUID); ok {
				view.Roles, view.IPEnv = topo.Roles, topo.IPEnv
			}
			if view.IPEnv != "" {
				if value, ok := values[view.IPEnv]; ok {
					view.IPValue, view.IPEnvExists = value, true
				}
			}
			out = append(out, view)
		}
		writeJSON(w, 200, map[string]any{"servers": out, "ipVariables": envs})
	})
	mux.HandleFunc("PUT /api/v1/coolify/{id}/servers", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.coolifyConnection(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		var in struct {
			Servers []coolify.ServerConfig `json:"servers"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid server topology"})
			return
		}
		// A role with no name is a mistake, not an empty role.
		for _, srv := range in.Servers {
			for _, role := range srv.Roles {
				if strings.TrimSpace(role.Name) == "" {
					writeJSON(w, 400, map[string]string{"error": "a role needs a name"})
					return
				}
			}
		}
		cfg := *rec.Coolify
		stored := rec.Coolify
		cfg.Servers = in.Servers
		// The editor sends the reference and the roles, never the value tag:
		// the tag describes a value held at Coolify, so the editor has nothing
		// to send. Preserve the stored tag when the reference it belongs to is
		// unchanged, so saving a role does not discard the fact that the value
		// was set. POST /team-envs is the writer that records the tag itself.
		for i, srv := range cfg.Servers {
			if prev, ok := stored.ServerTopology(srv.UUID); ok && prev.IPEnv == strings.TrimSpace(srv.IPEnv) {
				cfg.Servers[i].IPValueRev = prev.IPValueRev
			}
		}
		normalized, err := cfg.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		next := rec
		next.Coolify = &normalized
		// No HTTP happens in this handler, so the window for a concurrent write
		// is the gap between reading the row and writing it back. It is narrow
		// but real: a reconcile pull can land a token rotation there, and an
		// unconditional write would resurrect the bundle that was read. The
		// accessor returns a deep copy, so the comparison here is against a
		// pristine snapshot rather than a slice this handler already edited.
		if err := s.Store.ReplaceSecretIfUnchanged(rec, next); err != nil {
			status := 500
			if errors.Is(err, store.ErrSecretConflict) {
				status = 409
			}
			writeJSON(w, status, map[string]string{"error": "could not save the server topology"})
			return
		}
		// A topology edit lives inside the sealed bundle, so the reconcile pass
		// is what gets it to the coordinator. Waiting for the timer left a long
		// window in which the next pull replaced the edit with the old bundle.
		technocore.Nudge()
		writeJSON(w, 200, map[string]any{"servers": normalized.Servers})
	})

	// Team shared variables. The value is written at Coolify and never stored
	// in Piso; a worker learns the variable by name from the topology, not from
	// here. The upsert is list-then-patch-or-post because the update endpoint is
	// keyed by integer id, not by name.
	mux.HandleFunc("GET /api/v1/coolify/{id}/team-envs", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.coolifyConnection(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
		defer cancel()
		envs, err := coolify.ListTeamEnvs(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"variables": envs})
	})
	mux.HandleFunc("POST /api/v1/coolify/{id}/team-envs", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.coolifyConnection(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
		var in struct {
			UUID  string `json:"uuid"`
			Key   string `json:"key"`
			Value string `json:"value"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10))
		dec.DisallowUnknownFields()
		if dec.Decode(&in) != nil || strings.TrimSpace(in.Key) == "" || strings.TrimSpace(in.UUID) == "" {
			writeJSON(w, 400, map[string]string{"error": "a server, variable name, and value are required"})
			return
		}
		cfg, err := rec.Coolify.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
		defer cancel()
		env, updated, err := coolify.UpsertTeamEnv(ctx, s.httpClient(), cfg, rec.Value, in.Key, coolify.TeamEnv{Value: in.Value})
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		// This endpoint owns both halves of the reference for the named server:
		// the variable name it points at and the tag of the value in it. Writing
		// them in one row write is what makes the change reachable. It was
		// previously two steps -- this call, then PUT /servers from the dashboard
		// -- and neither wrote the tag for a server that had no stored topology
		// yet: this loop only tagged servers that already referenced the key, and
		// the PUT only preserved a tag that already existed. So a fresh Set on an
		// unconfigured server recorded nothing, published nothing, and every peer
		// kept the old value forever.
		rev := ipValueRev(in.Value)
		key := strings.TrimSpace(in.Key)
		uuid := strings.TrimSpace(in.UUID)
		// Build the new row from a deep copy of the config. A shallow copy of
		// the Config struct shares the Servers backing array with rec, so
		// editing an entry would also edit the snapshot that
		// ReplaceSecretIfUnchanged compares against, and the conflict check
		// would reject the write. Copy the slice and each entry's roles first.
		next := rec
		nextCfg := *rec.Coolify
		nextCfg.Servers = make([]coolify.ServerConfig, len(rec.Coolify.Servers))
		for i, srv := range rec.Coolify.Servers {
			entry := srv
			entry.Roles = append([]coolify.RoleConfig(nil), srv.Roles...)
			nextCfg.Servers[i] = entry
		}
		next.Coolify = &nextCfg
		idx := -1
		for i := range next.Coolify.Servers {
			if next.Coolify.Servers[i].UUID == uuid {
				idx = i
				break
			}
		}
		if idx < 0 {
			// The server list comes from Coolify, so a server can be visible in
			// the dashboard while the stored topology has no entry for it yet.
			next.Coolify.Servers = append(next.Coolify.Servers, coolify.ServerConfig{UUID: uuid})
			idx = len(next.Coolify.Servers) - 1
		}
		changed := next.Coolify.Servers[idx].IPEnv != key || next.Coolify.Servers[idx].IPValueRev != rev
		next.Coolify.Servers[idx].IPEnv = key
		next.Coolify.Servers[idx].IPValueRev = rev
		normalized, err := next.Coolify.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		next.Coolify = &normalized
		if changed {
			if err := s.Store.ReplaceSecretIfUnchanged(rec, next); err != nil {
				writeJSON(w, 502, map[string]string{"error": "the variable was written at Coolify but its change could not be recorded locally"})
				return
			}
			technocore.Nudge()
		}
		writeJSON(w, 200, map[string]any{"variable": env, "updated": updated, "replicated": changed})
	})

	// Deployment plans. A worker authors a draft; the card reads it and runs
	// the stage mutations. The stage handlers are the only writers of a plan's
	// execution state, and the agent reads that state back through its own
	// tools. Values for secret variables arrive with the deploy request and are
	// never stored.
	mux.HandleFunc("GET /api/v1/coolify-deployment-plans", func(w http.ResponseWriter, r *http.Request) {
		out := []coolifyDeploymentPlan{}
		for _, rec := range s.Store.DeploymentPlans() {
			out = append(out, coolifyDeploymentPlanView(rec))
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /api/v1/coolify-deployment-plans/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.DeploymentPlan(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "deployment plan not found"})
			return
		}
		writeJSON(w, 200, coolifyDeploymentPlanView(rec))
	})
	mux.HandleFunc("POST /api/v1/coolify-deployment-plans/{id}/decision", s.handleDeploymentPlanDecision)
	mux.HandleFunc("POST /api/v1/coolify-deployment-plans/{id}/create-project", s.handleDeploymentPlanCreateProject)
	mux.HandleFunc("POST /api/v1/coolify-deployment-plans/{id}/deploy", s.handleDeploymentPlanDeploy)
	mux.HandleFunc("POST /api/v1/coolify-deployment-plans/{id}/refresh", s.handleDeploymentPlanRefresh)

	// Deployment proposals. These are the human control plane only: a worker
	// can propose and read its own request, never approve or execute one.
	mux.HandleFunc("GET /api/v1/coolify/deployments", func(w http.ResponseWriter, r *http.Request) {
		out := []coolifyDeployment{}
		for _, rec := range s.Store.ExternalActionsByProvider(store.ProviderCoolify) {
			out = append(out, coolifyDeploymentView(rec))
		}
		writeJSON(w, 200, out)
	})
	for _, decision := range []string{"approve", "retry", "reject"} {
		mux.HandleFunc("POST /api/v1/coolify/deployments/{id}/"+decision, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ExpectedRevision int `json:"expectedRevision"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if dec.Decode(&in) != nil || in.ExpectedRevision < 1 {
				writeJSON(w, 400, map[string]string{"error": "expectedRevision required"})
				return
			}
			row, ok := s.Store.ExternalAction(r.PathValue("id"))
			if !ok || row.Provider != store.ProviderCoolify {
				writeJSON(w, 404, map[string]string{"error": "deployment proposal not found"})
				return
			}
			var err error
			if decision == "reject" {
				row, err = s.Store.RejectExternalAction(row.ID, in.ExpectedRevision)
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				defer cancel()
				row, err = s.Store.ApproveExternalAction(ctx, s.httpClient(), row.ID, in.ExpectedRevision)
			}
			if err != nil {
				writeJSON(w, 409, map[string]any{"error": err.Error(), "request": coolifyDeploymentView(row)})
				return
			}
			if row.Error != "" {
				writeJSON(w, 502, map[string]any{"error": row.Error, "request": coolifyDeploymentView(row)})
				return
			}
			writeJSON(w, 200, coolifyDeploymentView(row))
		})
	}
}

// coolifyDeployment is the dashboard shape of a deployment proposal: the
// pinned target, its state, and the provider result.
func coolifyDeploymentView(rec store.ExternalActionRec) coolifyDeployment {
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
	deploymentUUID := result.DeploymentUUID
	if deploymentUUID == "" {
		deploymentUUID = target.DeploymentUUID
	}
	var raw map[string]any
	_ = json.Unmarshal(rec.Target, &raw)
	return coolifyDeployment{
		ID: rec.ID, Action: rec.Action, Status: rec.Status, Worker: rec.Worker, Slug: rec.Slug,
		Rationale: rec.Rationale, Revision: rec.Revision, Automatic: rec.Automatic,
		Retryable: rec.Retryable, Error: rec.Error, ApplicationUUID: target.ApplicationUUID,
		Commit: target.Commit, ObservedRevision: target.Revision, DeploymentUUID: deploymentUUID,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt, StartedAt: rec.StartedAt,
		Target: raw,
	}
}

type coolifyDeployment struct {
	ID               string         `json:"id"`
	Action           string         `json:"action"`
	Status           string         `json:"status"`
	Worker           string         `json:"worker"`
	Slug             string         `json:"slug"`
	Rationale        string         `json:"rationale"`
	Revision         int            `json:"revision"`
	Automatic        bool           `json:"automatic"`
	Retryable        bool           `json:"retryable"`
	Error            string         `json:"error,omitempty"`
	ApplicationUUID  string         `json:"applicationUuid"`
	Commit           string         `json:"commit"`
	ObservedRevision string         `json:"observedRevision"`
	DeploymentUUID   string         `json:"deploymentUuid,omitempty"`
	CreatedAt        time.Time      `json:"createdAt"`
	UpdatedAt        time.Time      `json:"updatedAt"`
	StartedAt        time.Time      `json:"startedAt,omitempty"`
	Target           map[string]any `json:"target,omitempty"`
}

// coolifyDeploymentPlan is the dashboard shape of a deployment plan. It
// carries no secret value: a variable is declared by name and whether a human
// has set it, never the value.
type coolifyDeploymentPlan struct {
	ID           string                `json:"id"`
	Worker       string                `json:"worker"`
	Slug         string                `json:"slug"`
	ConnectionID string                `json:"connectionId"`
	Status       string                `json:"status"`
	Version      int                   `json:"version"`
	Project      coolifyPlanProject    `json:"project"`
	EnvVars      []coolifyPlanEnvVar   `json:"envVars"`
	Resources    []coolifyPlanResource `json:"resources"`
	LastAction   store.PlanAction      `json:"lastAction"`
	CreatedAt    time.Time             `json:"createdAt"`
	UpdatedAt    time.Time             `json:"updatedAt"`
}

type coolifyPlanProject struct {
	Name    string `json:"name"`
	UUID    string `json:"uuid,omitempty"`
	Created bool   `json:"created"`
}

type coolifyPlanEnvVar struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Required    bool   `json:"required"`
	Secret      bool   `json:"secret"`
	Default     string `json:"default,omitempty"`
	Set         bool   `json:"set"`
}

type coolifyPlanResource struct {
	Name            string `json:"name"`
	Server          string `json:"server"`
	Compose         string `json:"compose"`
	Order           int    `json:"order"`
	State           string `json:"state"`
	ApplicationUUID string `json:"applicationUuid,omitempty"`
	DeploymentUUID  string `json:"deploymentUuid,omitempty"`
	URL             string `json:"url,omitempty"`
	Error           string `json:"error,omitempty"`
}

func coolifyDeploymentPlanView(rec store.DeploymentPlanRec) coolifyDeploymentPlan {
	view := coolifyDeploymentPlan{
		ID: rec.ID, Worker: rec.Worker, Slug: rec.Slug, ConnectionID: rec.ConnectionID,
		Status: rec.Status, Version: rec.Version,
		Project:    coolifyPlanProject{Name: rec.Plan.Project, UUID: rec.Plan.ProjectUUID, Created: rec.ProjectCreated},
		EnvVars:    []coolifyPlanEnvVar{},
		Resources:  []coolifyPlanResource{},
		LastAction: rec.LastAction, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	for _, v := range rec.Plan.EnvVars {
		view.EnvVars = append(view.EnvVars, coolifyPlanEnvVar{
			Name: v.Name, Description: v.Description, Required: v.Required,
			Secret: v.Secret, Default: v.Default, Set: rec.EnvSet[v.Name],
		})
	}
	for _, r := range rec.Plan.Resources {
		p := rec.ResourceState[r.Name]
		state := p.State
		if state == "" {
			state = store.ResourcePending
		}
		view.Resources = append(view.Resources, coolifyPlanResource{
			Name: r.Name, Server: r.Server, Compose: r.Compose, Order: r.DeployOrder, State: state,
			ApplicationUUID: p.ApplicationUUID, DeploymentUUID: p.DeploymentUUID, URL: p.URL, Error: p.Error,
		})
	}
	return view
}

// planAndConnection resolves a plan and its Coolify connection for a stage
// action.
func (s *Server) planAndConnection(id string) (store.DeploymentPlanRec, store.SecretRec, bool) {
	rec, ok := s.Store.DeploymentPlan(id)
	if !ok {
		return store.DeploymentPlanRec{}, store.SecretRec{}, false
	}
	conn, ok := s.coolifyConnection(rec.ConnectionID)
	if !ok {
		return rec, store.SecretRec{}, false
	}
	return rec, conn, true
}

func (s *Server) handleDeploymentPlanDecision(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ExpectedVersion int  `json:"expectedVersion"`
		Approve         bool `json:"approve"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid decision"})
		return
	}
	updated, conflict, err := s.Store.DeploymentPlanDecision(r.PathValue("id"), in.ExpectedVersion, in.Approve)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if conflict {
		writeJSON(w, 409, map[string]any{"error": "the plan changed since you read it", "plan": coolifyDeploymentPlanView(updated)})
		return
	}
	writeJSON(w, 200, coolifyDeploymentPlanView(updated))
}

// handleDeploymentPlanCreateProject creates the project when the plan named a
// new one. It is idempotent: once the project exists the call returns the plan
// unchanged.
func (s *Server) handleDeploymentPlanCreateProject(w http.ResponseWriter, r *http.Request) {
	rec, conn, ok := s.planAndConnection(r.PathValue("id"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "deployment plan not found"})
		return
	}
	if rec.ProjectCreated {
		writeJSON(w, 200, coolifyDeploymentPlanView(rec))
		return
	}
	if rec.Plan.ProjectUUID != "" {
		updated, err := s.Store.DeploymentPlanProjectResolved(rec.ID, rec.Plan.ProjectUUID)
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, coolifyDeploymentPlanView(updated))
		return
	}
	cfg, err := conn.Coolify.Normalize()
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
	defer cancel()
	project, err := coolify.CreateProject(ctx, s.httpClient(), cfg, conn.Value, rec.Plan.Project)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": err.Error()})
		return
	}
	updated, err := s.Store.DeploymentPlanProjectResolved(rec.ID, project.UUID)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, coolifyDeploymentPlanView(updated))
}

// handleDeploymentPlanDeploy runs the resource stage: it creates each compose
// resource, sets its variables from the values supplied with the request, and
// starts the deployment. Values are used immediately and never stored.
func (s *Server) handleDeploymentPlanDeploy(w http.ResponseWriter, r *http.Request) {
	var in struct {
		ExpectedVersion int               `json:"expectedVersion"`
		Values          map[string]string `json:"values"`
	}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256<<10))
	dec.DisallowUnknownFields()
	if dec.Decode(&in) != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid deploy request"})
		return
	}
	rec, conn, ok := s.planAndConnection(r.PathValue("id"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "deployment plan not found"})
		return
	}
	if rec.Plan.ProjectUUID == "" {
		writeJSON(w, 400, map[string]string{"error": "create the project before deploying"})
		return
	}
	if rec.Status == store.PlanStatusDraft {
		writeJSON(w, 400, map[string]string{"error": "the plan has not been submitted"})
		return
	}
	cfg, err := conn.Coolify.Normalize()
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), 10*time.Minute)
	defer cancel()

	current, err := s.Store.DeploymentPlanStatus(rec.ID, store.PlanStatusExecuting)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	resources := append([]coolify.PlanResource(nil), rec.Plan.Resources...)
	sort.SliceStable(resources, func(i, j int) bool { return resources[i].DeployOrder < resources[j].DeployOrder })
	for _, res := range resources {
		progress := current.ResourceState[res.Name]
		if progress.State == store.ResourceRunning {
			continue
		}
		serverUUID, serr := resolveServerRef(ctx, s, cfg, conn.Value, res.Server)
		if serr != "" {
			current = s.recordPlanFailure(current, res.Name, serr)
			continue
		}
		app, err := coolify.CreateComposeApplication(ctx, s.httpClient(), cfg, conn.Value, coolify.ComposeApplicationRequest{
			ProjectUUID: current.Plan.ProjectUUID, ServerUUID: serverUUID, Name: res.Name, DockerComposeRaw: res.Compose,
		})
		if err != nil {
			current = s.recordPlanFailure(current, res.Name, err.Error())
			continue
		}
		if err := s.applyPlanEnv(ctx, cfg, conn.Value, current, app.UUID, in.Values); err != nil {
			current = s.recordPlanFailure(current, res.Name, err.Error())
			continue
		}
		handle, err := coolify.Deploy(ctx, s.httpClient(), cfg, conn.Value, app.UUID, app.Revision, false)
		if err != nil {
			current = s.recordPlanFailure(current, res.Name, err.Error())
			continue
		}
		current, err = s.Store.DeploymentPlanResourceProgress(current.ID, res.Name, store.ResourceProgress{
			State: store.ResourceDeploying, ApplicationUUID: app.UUID, DeploymentUUID: handle.DeploymentUUID, URL: app.FQDN,
		})
		if err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	names := []string{}
	for _, v := range rec.Plan.EnvVars {
		names = append(names, v.Name)
	}
	if len(names) > 0 {
		if current, err = s.Store.DeploymentPlanEnvValueSet(current.ID, names); err != nil {
			writeJSON(w, 500, map[string]string{"error": err.Error()})
			return
		}
	}
	writeJSON(w, 200, coolifyDeploymentPlanView(current))
}

// handleDeploymentPlanRefresh polls the deployments the plan started and
// updates each resource's state. It is safe to call repeatedly.
func (s *Server) handleDeploymentPlanRefresh(w http.ResponseWriter, r *http.Request) {
	rec, conn, ok := s.planAndConnection(r.PathValue("id"))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "deployment plan not found"})
		return
	}
	cfg, err := conn.Coolify.Normalize()
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), coolify.Timeout)
	defer cancel()
	current := rec
	allRunning := len(current.Plan.Resources) > 0
	for _, res := range current.Plan.Resources {
		progress := current.ResourceState[res.Name]
		if progress.DeploymentUUID != "" && progress.State == store.ResourceDeploying {
			if dep, derr := coolify.GetDeployment(ctx, s.httpClient(), cfg, conn.Value, progress.DeploymentUUID); derr == nil {
				if done, failed := coolify.DeploymentTerminal(dep.Status); done {
					progress.State = store.ResourceRunning
					if failed {
						progress.State = store.ResourceFailed
						progress.Error = dep.Status
					}
				}
			}
		}
		if progress.ApplicationUUID != "" {
			if app, aerr := coolify.GetApplication(ctx, s.httpClient(), cfg, conn.Value, progress.ApplicationUUID); aerr == nil {
				progress.URL = app.FQDN
			}
		}
		if progress.State != store.ResourceRunning {
			allRunning = false
		}
		if updated, uerr := s.Store.DeploymentPlanResourceProgress(current.ID, res.Name, progress); uerr == nil {
			current = updated
		}
	}
	if allRunning && current.Status != store.PlanStatusDone {
		if updated, uerr := s.Store.DeploymentPlanStatus(current.ID, store.PlanStatusDone); uerr == nil {
			current = updated
		}
	}
	writeJSON(w, 200, coolifyDeploymentPlanView(current))
}

// resolveServerRef turns a resource's server reference into a Coolify server
// id, using the same rules as the validator.
func resolveServerRef(ctx context.Context, s *Server, cfg coolify.Config, token, ref string) (string, string) {
	servers, err := coolify.ListServers(ctx, s.httpClient(), cfg, token)
	if err != nil {
		return "", err.Error()
	}
	planCtx := coolify.PlanContext{}
	for _, srv := range servers {
		entry := coolify.PlanServer{UUID: srv.UUID, Name: srv.Name}
		if topo, ok := cfg.ServerTopology(srv.UUID); ok {
			for _, role := range topo.Roles {
				entry.Roles = append(entry.Roles, role.Name)
			}
		}
		planCtx.Servers = append(planCtx.Servers, entry)
	}
	uuid, serr := coolify.ResolvePlanServer(planCtx, ref)
	if serr != "" {
		return "", serr
	}
	return uuid, ""
}

// applyPlanEnv sets every declared variable on a created application. A
// required secret with no value fails the resource rather than deploying it
// with a missing variable.
func (s *Server) applyPlanEnv(ctx context.Context, cfg coolify.Config, token string, rec store.DeploymentPlanRec, appUUID string, values map[string]string) error {
	for _, v := range rec.Plan.EnvVars {
		value, ok := values[v.Name]
		if !ok {
			value = v.Default
		}
		if value == "" && v.Required {
			return fmt.Errorf("required variable %s has no value", v.Name)
		}
		if value == "" {
			continue
		}
		if err := coolify.SetEnv(ctx, s.httpClient(), cfg, token, appUUID, v.Name, value, false); err != nil {
			return err
		}
	}
	return nil
}

// recordPlanFailure stores a failed resource state and returns the updated
// plan.
func (s *Server) recordPlanFailure(rec store.DeploymentPlanRec, name, msg string) store.DeploymentPlanRec {
	progress := rec.ResourceState[name]
	progress.State = store.ResourceFailed
	progress.Error = msg
	updated, err := s.Store.DeploymentPlanResourceProgress(rec.ID, name, progress)
	if err != nil {
		return rec
	}
	return updated
}

func (s *Server) handleSaveCoolify(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string         `json:"name"`
		Token       string         `json:"token"`
		Config      coolify.Config `json:"config"`
		Workers     []string       `json:"workers"`
		ConfirmHost bool           `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid Coolify connection"})
		return
	}
	config, err := in.Config.Normalize()
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	if !in.ConfirmHost {
		writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before saving"})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	// The token is stored verbatim; it is never minted, trimmed, or validated
	// against a prefix, because Coolify token formats are not ours to assume.
	if in.Name == "" || strings.ContainsAny(in.Token, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "name and single-line API token required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != coolify.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Coolify connection not found"})
			return
		}
	} else {
		rec.ID = "sec_" + randID()
		rec.CreatedAt = time.Now().UTC()
	}
	// The connection wizard edits the token, URL and hints. The topology has
	// its own section and must survive a token rotation, so an edit that omits
	// it keeps what is stored. A new connection inherits the vocabulary so the
	// set stays single across the tab.
	if editing && rec.Coolify != nil && len(config.Servers) == 0 {
		config.Servers = rec.Coolify.Servers
	}
	if in.Token != "" {
		rec.Value = in.Token
	}
	if rec.Value == "" {
		writeJSON(w, 400, map[string]string{"error": "API token required"})
		return
	}
	rec.Name, rec.Kind, rec.Coolify = in.Name, coolify.Kind, &config
	// A Coolify token is gateway-only: it is never substituted into worker
	// traffic and no placeholder is rendered for it. An env key and a
	// placeholder would only describe a worker-facing secret, so they stay
	// empty and the record is scoped by Workers alone. The destination is kept
	// for reference; SyncRulesForSecret drops it for a gateway-only secret.
	rec.EnvKey, rec.Placeholder, rec.AllowedHosts, rec.Workers, rec.GatewayOnly = "", "", []string{config.AllowedHost()}, in.Workers, true
	if editing {
		err = s.Store.ReplaceSecret(rec)
		if err == nil {
			_, err = s.seedSecretRules(r.Context(), rec)
		}
	} else {
		_, err = s.saveSecret(r.Context(), rec)
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save Coolify connection"})
		return
	}
	technocore.Nudge()
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, coolifyView(rec))
}

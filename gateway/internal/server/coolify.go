package server

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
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

	// Deploy cards. A worker authors a reviewable plan; the dashboard lists
	// them. Execution is a later slice, so the routes here are read-only: there
	// is no approve route that would pretend a plan had been deployed.
	mux.HandleFunc("GET /api/v1/coolify-deploy-cards", func(w http.ResponseWriter, r *http.Request) {
		out := []coolifyDeployCard{}
		for _, rec := range s.Store.DeployCards() {
			out = append(out, coolifyDeployCardView(rec))
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /api/v1/coolify-deploy-cards/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.DeployCard(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "deploy card not found"})
			return
		}
		writeJSON(w, 200, coolifyDeployCardView(rec))
	})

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

// coolifyDeployCard is the dashboard shape of a deploy card. The plan carries
// no secret value: a variable is declared by name, and the human enters its
// value when the card is executed.
type coolifyDeployCard struct {
	ID              string         `json:"id"`
	Worker          string         `json:"worker"`
	Slug            string         `json:"slug"`
	ConnectionID    string         `json:"connectionId"`
	Project         string         `json:"project"`
	ProjectUUID     string         `json:"projectUuid,omitempty"`
	Plan            map[string]any `json:"plan"`
	Rationale       string         `json:"rationale"`
	Version         int            `json:"version"`
	Status          string         `json:"status"`
	HistoryVersions int            `json:"historyVersions"`
	CreatedAt       time.Time      `json:"createdAt"`
	UpdatedAt       time.Time      `json:"updatedAt"`
}

func coolifyDeployCardView(rec store.DeployCardRec) coolifyDeployCard {
	var plan map[string]any
	_ = json.Unmarshal(rec.Plan, &plan)
	return coolifyDeployCard{
		ID: rec.ID, Worker: rec.Worker, Slug: rec.Slug, ConnectionID: rec.ConnectionID,
		Project: rec.Project, ProjectUUID: rec.ProjectUUID, Plan: plan, Rationale: rec.Rationale,
		Version: rec.Version, Status: rec.Status, HistoryVersions: len(rec.History),
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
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

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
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
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, coolifyView(rec))
}

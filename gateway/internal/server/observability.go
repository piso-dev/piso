package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

// An observability connection is the same shape as a Git or Coolify
// connection: a secret whose value is the token plus a non-secret Config. The
// five backends share one kind and one set of routes; Config.Provider says
// which service the connection speaks to. The dashboard manages it here.
//
// Unlike a Git credential, an observability token is gateway-only: it is never
// substituted into worker traffic, not even as a placeholder, and no env key is
// minted for it. Workers reach these backends through the read tools in the MCP
// registry, and scope alone decides which connection each worker may use.

type observabilityConnection struct {
	ID      string               `json:"id"`
	Name    string               `json:"name"`
	Config  observability.Config `json:"config"`
	Workers []string             `json:"workers"`
}

func observabilityView(rec store.SecretRec) observabilityConnection {
	return observabilityConnection{rec.ID, rec.Name, *rec.Observability, rec.Workers}
}

func (s *Server) registerObservability(mux *http.ServeMux) {
	// The wizard checks an origin before saving anything. The probe sends no
	// credential until the operator has confirmed the destination, so a
	// mistyped host never receives the token.
	mux.HandleFunc("POST /api/v1/observability/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Provider      observability.Provider  `json:"provider"`
			BaseURL       string                  `json:"baseURL"`
			Token         string                  `json:"token"`
			Auth          observability.AuthStyle `json:"auth"`
			ClusterPrefix string                  `json:"clusterPrefix"`
			ConfirmHost   bool                    `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid observability probe"})
			return
		}
		if in.Token != "" && !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the token"})
			return
		}
		cfg, err := (observability.Config{Provider: in.Provider, BaseURL: in.BaseURL, Auth: in.Auth, ClusterPrefix: in.ClusterPrefix}).Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), observability.Timeout)
		defer cancel()
		health, err := observability.ProbeHealth(ctx, s.httpClient(), cfg)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		out := map[string]any{"host": health.Host, "state": health.State, "message": health.Message}
		if health.State == "ok" && in.Token != "" {
			if proof, perr := observability.ProbeRead(ctx, s.httpClient(), cfg, in.Token); perr != nil {
				out["tokenError"] = perr.Error()
			} else {
				out["proof"] = proof
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("GET /api/v1/observability", func(w http.ResponseWriter, r *http.Request) {
		out := []observabilityConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == observability.Kind && rec.Observability != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := observabilityView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	// The probe route is read-only: it proves the credential is live and that
	// the pinned origin answers, without changing anything.
	mux.HandleFunc("POST /api/v1/observability/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.observabilityConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "observability connection not found"})
			return
		}
		session, err := observability.Open(s.httpClient(), cfg, rec.Value, time.Now)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), observability.DefaultTimeout)
		defer cancel()
		if err := session.Verify(ctx); err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"ok": true, "provider": cfg.Provider, "endpoint": cfg.Endpoint()})
	})
	mux.HandleFunc("POST /api/v1/observability", s.handleSaveObservability)
	mux.HandleFunc("PUT /api/v1/observability/{id}", s.handleSaveObservability)
	mux.HandleFunc("DELETE /api/v1/observability/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != observability.Kind {
			writeJSON(w, 404, map[string]string{"error": "observability connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove observability connection"})
			return
		}
		w.WriteHeader(204)
	})
}

func (s *Server) observabilityConnectionByID(id string) (store.SecretRec, observability.Config, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != observability.Kind || rec.Observability == nil || rec.Revoked {
		return store.SecretRec{}, observability.Config{}, false
	}
	cfg, err := rec.Observability.Normalize()
	if err != nil {
		return store.SecretRec{}, observability.Config{}, false
	}
	return rec, cfg, true
}

func (s *Server) handleSaveObservability(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string               `json:"name"`
		Token       string               `json:"token"`
		Config      observability.Config `json:"config"`
		Workers     []string             `json:"workers"`
		ConfirmHost bool                 `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid observability connection"})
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
	if config.Auth != observability.AuthNone && in.Token == "" && r.Method != "PUT" {
		writeJSON(w, 400, map[string]string{"error": "a credential is required for this auth style"})
		return
	}
	in.Name = strings.TrimSpace(in.Name)
	// The credential is stored verbatim; it is never trimmed or validated
	// against a prefix, because these are self-hosted tokens of many shapes.
	if in.Name == "" || strings.ContainsAny(in.Token, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "name and single-line credential required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != observability.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "observability connection not found"})
			return
		}
	} else {
		rec.ID = "sec_" + randID()
		rec.CreatedAt = time.Now().UTC()
	}
	if in.Token != "" {
		rec.Value = in.Token
	}
	if rec.Value == "" && config.Auth != observability.AuthNone {
		writeJSON(w, 400, map[string]string{"error": "credential required"})
		return
	}
	rec.Name, rec.Kind, rec.Observability = in.Name, observability.Kind, &config
	// An observability credential is gateway-only: it is never substituted into
	// worker traffic and no placeholder is rendered for it, because every tool
	// for these backends runs in the gateway. An env key and a placeholder would
	// only describe a worker-facing secret, so they stay empty and the record is
	// scoped by Workers alone. The destination is kept for reference;
	// SyncRulesForSecret drops it for a gateway-only secret.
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
		writeJSON(w, 500, map[string]string{"error": "could not save observability connection"})
		return
	}
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, observabilityView(rec))
}

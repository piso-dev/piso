package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/cloudflare"
	"piso/gateway/internal/store"
)

// A Cloudflare connection is the same shape as a Git or Coolify connection: a
// secret whose value is the API token plus a non-secret Config. The dashboard
// manages it here.
//
// Unlike a Git credential, a Cloudflare token is gateway-only: it is never
// substituted into worker traffic, not even as a placeholder, and no env key is
// minted for it. Workers reach Cloudflare through the read tools in the MCP
// registry, and the R2 mutation rides the proposal/approval path, which runs in
// the gateway.

type cloudflareConnection struct {
	ID      string            `json:"id"`
	Name    string            `json:"name"`
	Config  cloudflare.Config `json:"config"`
	Workers []string          `json:"workers"`
	// CredentialSet reports that the API token has a value. The token itself is
	// never returned.
	CredentialSet bool `json:"credentialSet,omitempty"`
}

func cloudflareView(rec store.SecretRec) cloudflareConnection {
	return cloudflareConnection{rec.ID, rec.Name, *rec.Cloudflare, rec.Workers, rec.Value != ""}
}

func (s *Server) registerCloudflare(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/cloudflare", func(w http.ResponseWriter, r *http.Request) {
		out := []cloudflareConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == cloudflare.Kind && rec.Cloudflare != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := cloudflareView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	// The probe routes are read-only: they prove the token is live and show
	// what it can see, without changing anything.
	mux.HandleFunc("POST /api/v1/cloudflare/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.cloudflareConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Cloudflare connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), cloudflare.Timeout)
		defer cancel()
		status, err := cloudflare.VerifyToken(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": cfg.AllowedHost(), "state": "ok", "message": "the token is live", "status": status})
	})
	mux.HandleFunc("POST /api/v1/cloudflare/{id}/zones", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.cloudflareConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Cloudflare connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), cloudflare.Timeout)
		defer cancel()
		zones, err := cloudflare.ListZones(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, zones)
	})
	mux.HandleFunc("POST /api/v1/cloudflare/{id}/buckets", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.cloudflareConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Cloudflare connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), cloudflare.Timeout)
		defer cancel()
		buckets, err := cloudflare.ListBuckets(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, buckets)
	})
	// The probe checks a credential the operator has not saved yet. Cloudflare's
	// API host is fixed, so there is no unauthenticated health read worth doing:
	// the check is the token's own verify call, and it is only sent once the
	// destination is confirmed. The account id is required because an
	// account-owned token only verifies under its account.
	mux.HandleFunc("POST /api/v1/cloudflare/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			APIToken    string `json:"apiToken"`
			AccountID   string `json:"accountId"`
			ConfirmHost bool   `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Cloudflare probe"})
			return
		}
		if in.APIToken == "" {
			writeJSON(w, 400, map[string]string{"error": "API token required"})
			return
		}
		if strings.TrimSpace(in.AccountID) == "" {
			writeJSON(w, 400, map[string]string{"error": "account id required"})
			return
		}
		if !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the token"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), cloudflare.Timeout)
		defer cancel()
		status, err := cloudflare.ProbeToken(ctx, s.httpClient(), in.AccountID, in.APIToken)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": cloudflare.Config{}.AllowedHost(), "state": "ok", "message": "the token is live", "status": status})
	})
	mux.HandleFunc("POST /api/v1/cloudflare", s.handleSaveCloudflare)
	mux.HandleFunc("PUT /api/v1/cloudflare/{id}", s.handleSaveCloudflare)
	mux.HandleFunc("DELETE /api/v1/cloudflare/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != cloudflare.Kind {
			writeJSON(w, 404, map[string]string{"error": "Cloudflare connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove Cloudflare connection"})
			return
		}
		w.WriteHeader(204)
	})
}

func (s *Server) cloudflareConnectionByID(id string) (store.SecretRec, cloudflare.Config, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != cloudflare.Kind || rec.Cloudflare == nil || rec.Revoked {
		return store.SecretRec{}, cloudflare.Config{}, false
	}
	cfg, err := rec.Cloudflare.Normalize()
	if err != nil {
		return store.SecretRec{}, cloudflare.Config{}, false
	}
	return rec, cfg, true
}

func (s *Server) handleSaveCloudflare(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string            `json:"name"`
		APIToken    string            `json:"apiToken"`
		Config      cloudflare.Config `json:"config"`
		Workers     []string          `json:"workers"`
		ConfirmHost bool              `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid Cloudflare connection"})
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
	// against a prefix, because Cloudflare token formats are not ours to assume.
	if in.Name == "" || strings.ContainsAny(in.APIToken, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "name and single-line API token required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != cloudflare.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Cloudflare connection not found"})
			return
		}
	} else {
		rec.ID = "sec_" + randID()
		rec.CreatedAt = time.Now().UTC()
	}
	if in.APIToken != "" {
		rec.Value = in.APIToken
	}
	if rec.Value == "" {
		writeJSON(w, 400, map[string]string{"error": "API token required"})
		return
	}
	rec.Name, rec.Kind, rec.Cloudflare = in.Name, cloudflare.Kind, &config
	// A Cloudflare token is gateway-only: it is never substituted into worker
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
		writeJSON(w, 500, map[string]string{"error": "could not save Cloudflare connection"})
		return
	}
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, cloudflareView(rec))
}

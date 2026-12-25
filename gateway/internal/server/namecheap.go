package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

// A Namecheap connection is the same shape as a Git or Coolify connection: a
// secret whose value is the API key plus a non-secret Config. The dashboard
// manages it here.
//
// Unlike a Git credential, a Namecheap key is gateway-only: it is never
// substituted into worker traffic, not even as a placeholder, and no env key is
// minted for it. Workers reach Namecheap through the read tools in the MCP
// registry, and a DNS write rides the proposal/approval path, which runs in the
// gateway.

type namecheapConnection struct {
	ID      string           `json:"id"`
	Name    string           `json:"name"`
	Config  namecheap.Config `json:"config"`
	Workers []string         `json:"workers"`
	// CredentialSet reports that the API key has a value. The key itself is
	// never returned.
	CredentialSet bool `json:"credentialSet,omitempty"`
}

func namecheapView(rec store.SecretRec) namecheapConnection {
	return namecheapConnection{rec.ID, rec.Name, *rec.Namecheap, rec.Workers, rec.Value != ""}
}

func (s *Server) registerNamecheap(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/namecheap", func(w http.ResponseWriter, r *http.Request) {
		out := []namecheapConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == namecheap.Kind && rec.Namecheap != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := namecheapView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/namecheap/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.namecheapConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Namecheap connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), namecheap.Timeout)
		defer cancel()
		balance, err := namecheap.Verify(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": cfg.AllowedHost(), "state": "ok", "message": "the key is live", "balance": balance})
	})
	mux.HandleFunc("POST /api/v1/namecheap/{id}/domains", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.namecheapConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Namecheap connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), namecheap.Timeout)
		defer cancel()
		domains, err := namecheap.ListDomains(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, domains)
	})
	// The probe checks a credential the operator has not saved yet. It is the
	// balance read, and it is only sent once the destination is confirmed, so a
	// typo in the client IP or the account is caught before anything is stored.
	mux.HandleFunc("POST /api/v1/namecheap/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			APIKey      string           `json:"apiKey"`
			Config      namecheap.Config `json:"config"`
			ConfirmHost bool             `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Namecheap probe"})
			return
		}
		if in.APIKey == "" {
			writeJSON(w, 400, map[string]string{"error": "API key required"})
			return
		}
		if !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the key"})
			return
		}
		config, err := in.Config.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), namecheap.Timeout)
		defer cancel()
		balance, err := namecheap.Verify(ctx, s.httpClient(), config, in.APIKey)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": config.AllowedHost(), "state": "ok", "message": "the key is live", "balance": balance})
	})
	mux.HandleFunc("POST /api/v1/namecheap", s.handleSaveNamecheap)
	mux.HandleFunc("PUT /api/v1/namecheap/{id}", s.handleSaveNamecheap)
	mux.HandleFunc("DELETE /api/v1/namecheap/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != namecheap.Kind {
			writeJSON(w, 404, map[string]string{"error": "Namecheap connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove Namecheap connection"})
			return
		}
		w.WriteHeader(204)
	})
}

func (s *Server) namecheapConnectionByID(id string) (store.SecretRec, namecheap.Config, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != namecheap.Kind || rec.Namecheap == nil || rec.Revoked {
		return store.SecretRec{}, namecheap.Config{}, false
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return store.SecretRec{}, namecheap.Config{}, false
	}
	return rec, cfg, true
}

func (s *Server) handleSaveNamecheap(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string           `json:"name"`
		APIKey      string           `json:"apiKey"`
		Config      namecheap.Config `json:"config"`
		Workers     []string         `json:"workers"`
		ConfirmHost bool             `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid Namecheap connection"})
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
	// The key is stored verbatim; it is never minted, trimmed, or validated
	// against a prefix, because Namecheap key formats are not ours to assume.
	if in.Name == "" || strings.ContainsAny(in.APIKey, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "name and single-line API key required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != namecheap.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Namecheap connection not found"})
			return
		}
	} else {
		rec.ID = "sec_" + randID()
		rec.CreatedAt = time.Now().UTC()
	}
	if in.APIKey != "" {
		rec.Value = in.APIKey
	}
	if rec.Value == "" {
		writeJSON(w, 400, map[string]string{"error": "API key required"})
		return
	}
	rec.Name, rec.Kind, rec.Namecheap = in.Name, namecheap.Kind, &config
	// A Namecheap key is gateway-only: it is never substituted into worker
	// traffic and no placeholder is rendered for it. An env key and a
	// placeholder would only describe a worker-facing secret, so they stay
	// empty and the record is scoped by Workers alone. The pinned API host is
	// kept for reference; SyncRulesForSecret drops it for a gateway-only secret.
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
		writeJSON(w, 500, map[string]string{"error": "could not save Namecheap connection"})
		return
	}
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, namecheapView(rec))
}

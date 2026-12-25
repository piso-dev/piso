package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/store"
)

// A Brevo connection is the same shape as a Namecheap or Cloudflare
// connection: a secret whose value is the API key plus a non-secret Config. The
// dashboard manages it here.
//
// A Brevo key is gateway-only: it is never substituted into worker traffic, not
// even as a placeholder, and no env key is minted for it. Workers reach Brevo
// through the read tools in the MCP registry, and a domain write rides the
// plan/approval path, which runs in the gateway.

type brevoConnection struct {
	ID      string       `json:"id"`
	Name    string       `json:"name"`
	Config  brevo.Config `json:"config"`
	Workers []string     `json:"workers"`
	// CredentialSet reports that the API key has a value. The key itself is
	// never returned.
	CredentialSet bool `json:"credentialSet,omitempty"`
}

func brevoView(rec store.SecretRec) brevoConnection {
	return brevoConnection{rec.ID, rec.Name, *rec.Brevo, rec.Workers, rec.Value != ""}
}

func (s *Server) registerBrevo(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/brevo", func(w http.ResponseWriter, r *http.Request) {
		out := []brevoConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == brevo.Kind && rec.Brevo != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := brevoView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/brevo/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.brevoConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Brevo connection not found"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), brevo.Timeout)
		defer cancel()
		account, err := brevo.Verify(ctx, s.httpClient(), cfg, rec.Value)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": cfg.AllowedHost(), "state": "ok", "message": "the API key is live", "account": account})
	})
	// The probe checks a credential the operator has not saved yet. It is the
	// account read, and it is only sent once the destination is confirmed, so a
	// typo in the host is caught before anything is stored.
	mux.HandleFunc("POST /api/v1/brevo/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			APIKey      string       `json:"apiKey"`
			Config      brevo.Config `json:"config"`
			ConfirmHost bool         `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Brevo probe"})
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
		ctx, cancel := context.WithTimeout(r.Context(), brevo.Timeout)
		defer cancel()
		account, err := brevo.Verify(ctx, s.httpClient(), config, in.APIKey)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": config.AllowedHost(), "state": "ok", "message": "the API key is live", "account": account})
	})
	mux.HandleFunc("POST /api/v1/brevo", s.handleSaveBrevo)
	mux.HandleFunc("PUT /api/v1/brevo/{id}", s.handleSaveBrevo)
	mux.HandleFunc("DELETE /api/v1/brevo/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != brevo.Kind {
			writeJSON(w, 404, map[string]string{"error": "Brevo connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove Brevo connection"})
			return
		}
		w.WriteHeader(204)
	})
}

func (s *Server) brevoConnectionByID(id string) (store.SecretRec, brevo.Config, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != brevo.Kind || rec.Brevo == nil || rec.Revoked {
		return store.SecretRec{}, brevo.Config{}, false
	}
	cfg, err := rec.Brevo.Normalize()
	if err != nil {
		return store.SecretRec{}, brevo.Config{}, false
	}
	return rec, cfg, true
}

func (s *Server) handleSaveBrevo(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name        string       `json:"name"`
		APIKey      string       `json:"apiKey"`
		Config      brevo.Config `json:"config"`
		Workers     []string     `json:"workers"`
		ConfirmHost bool         `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid Brevo connection"})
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
	// against a prefix, because Brevo key formats are not ours to assume.
	if in.Name == "" || strings.ContainsAny(in.APIKey, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "name and single-line API key required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != brevo.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Brevo connection not found"})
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
	rec.Name, rec.Kind, rec.Brevo = in.Name, brevo.Kind, &config
	// A Brevo key is gateway-only: it is never substituted into worker traffic
	// and no placeholder is rendered for it. The pinned API host is kept for
	// reference; SyncRulesForSecret drops it for a gateway-only secret.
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
		writeJSON(w, 500, map[string]string{"error": "could not save Brevo connection"})
		return
	}
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, brevoView(rec))
}

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/store"
	"piso/gateway/internal/zohomail"
)

// A Zoho Mail connection is the same shape as a Namecheap or Brevo connection:
// a gateway-only secret plus a non-secret Config. The secret's Value is a small
// OAuth credential (client secret and refresh token); the client id, data
// center and organization id live in Config.
//
// A Zoho credential is gateway-only: it is never substituted into worker
// traffic and no env key is minted for it. Workers reach Zoho through the read
// tools in the MCP registry, and a domain or mailbox write rides the
// plan/approval path, which runs in the gateway.

type zohoConnection struct {
	ID      string          `json:"id"`
	Name    string          `json:"name"`
	Config  zohomail.Config `json:"config"`
	Workers []string        `json:"workers"`
	// CredentialSet reports that the client secret and refresh token have a
	// value. Neither is ever returned.
	CredentialSet bool `json:"credentialSet,omitempty"`
}

func zohoView(rec store.SecretRec) zohoConnection {
	return zohoConnection{rec.ID, rec.Name, *rec.Zoho, rec.Workers, rec.Value != ""}
}

func (s *Server) registerZoho(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/zoho", func(w http.ResponseWriter, r *http.Request) {
		out := []zohoConnection{}
		for _, rec := range s.Store.Secrets() {
			if rec.Kind == zohomail.Kind && rec.Zoho != nil && !rec.Revoked && s.Store.SecretVisibleOnGateway(rec) {
				view := zohoView(rec)
				view.Workers = s.Store.DisplaySecretWorkers(rec.Workers)
				out = append(out, view)
			}
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/zoho/{id}/verify", func(w http.ResponseWriter, r *http.Request) {
		rec, cfg, ok := s.zohoConnectionByID(r.PathValue("id"))
		if !ok {
			writeJSON(w, 404, map[string]string{"error": "Zoho Mail connection not found"})
			return
		}
		cred, err := zohomail.DecodeCredential(rec.Value)
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), zohomail.Timeout)
		defer cancel()
		org, err := zohomail.Verify(ctx, s.httpClient(), cfg, cred)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": cfg.AllowedHost(), "state": "ok", "message": "the credential is live", "organization": org})
	})
	// The probe checks a credential the operator has not saved yet. It is the
	// organization read, and it is only sent once the destination is confirmed,
	// so a typo in the data center is caught before anything is stored.
	mux.HandleFunc("POST /api/v1/zoho/probe", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Config       zohomail.Config `json:"config"`
			ClientSecret string          `json:"clientSecret"`
			RefreshToken string          `json:"refreshToken"`
			ConfirmHost  bool            `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Zoho Mail probe"})
			return
		}
		if !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the credential"})
			return
		}
		config, err := in.Config.Normalize()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		cred := zohomail.Credential{ClientSecret: strings.TrimSpace(in.ClientSecret), RefreshToken: strings.TrimSpace(in.RefreshToken)}
		if cred.ClientSecret == "" || cred.RefreshToken == "" {
			writeJSON(w, 400, map[string]string{"error": "the client secret and refresh token are required"})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), zohomail.Timeout)
		defer cancel()
		org, err := zohomail.Verify(ctx, s.httpClient(), config, cred)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"host": config.AllowedHost(), "state": "ok", "message": "the credential is live", "organization": org})
	})
	mux.HandleFunc("POST /api/v1/zoho/exchange", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Config       zohomail.Config `json:"config"`
			ClientSecret string          `json:"clientSecret"`
			Code         string          `json:"code"`
			ConfirmHost  bool            `json:"confirmHost"`
		}
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid Zoho Mail exchange"})
			return
		}
		if !in.ConfirmHost {
			writeJSON(w, 400, map[string]string{"error": "confirm the credential destination before sending the credential"})
			return
		}
		config, err := in.Config.NormalizeAuth()
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
		ctx, cancel := context.WithTimeout(r.Context(), zohomail.Timeout)
		defer cancel()
		token, err := zohomail.ExchangeCode(ctx, s.httpClient(), config, in.ClientSecret, in.Code)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		// The refresh token is returned to the browser so the operator can see it
		// filled in; it is not stored here. Nothing is logged.
		out := map[string]any{
			"host": config.AccountsURL(), "state": "ok",
			"refreshToken": token.RefreshToken, "expiresIn": token.ExpiresIn, "apiDomain": token.APIDomain,
		}
		// Discover the zoid from the fresh access token, so the operator does not
		// have to look it up. A failure here does not fail the exchange; it is
		// reported so the operator can enter the zoid by hand.
		if org, derr := zohomail.DiscoverOrg(ctx, s.httpClient(), config, token.AccessToken); derr == nil {
			out["organization"] = org
		} else {
			out["organizationError"] = derr.Error()
		}
		writeJSON(w, 200, out)
	})
	mux.HandleFunc("POST /api/v1/zoho", s.handleSaveZoho)
	mux.HandleFunc("PUT /api/v1/zoho/{id}", s.handleSaveZoho)
	mux.HandleFunc("DELETE /api/v1/zoho/{id}", func(w http.ResponseWriter, r *http.Request) {
		rec, ok := s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != zohomail.Kind {
			writeJSON(w, 404, map[string]string{"error": "Zoho Mail connection not found"})
			return
		}
		if err := s.revokeOrDelete(rec); err != nil {
			writeJSON(w, 500, map[string]string{"error": "could not remove Zoho Mail connection"})
			return
		}
		w.WriteHeader(204)
	})
}

func (s *Server) zohoConnectionByID(id string) (store.SecretRec, zohomail.Config, bool) {
	rec, ok := s.Store.SecretByID(id)
	if !ok || rec.Kind != zohomail.Kind || rec.Zoho == nil || rec.Revoked {
		return store.SecretRec{}, zohomail.Config{}, false
	}
	cfg, err := rec.Zoho.Normalize()
	if err != nil {
		return store.SecretRec{}, zohomail.Config{}, false
	}
	return rec, cfg, true
}

func (s *Server) handleSaveZoho(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Name         string          `json:"name"`
		ClientSecret string          `json:"clientSecret"`
		RefreshToken string          `json:"refreshToken"`
		Config       zohomail.Config `json:"config"`
		Workers      []string        `json:"workers"`
		ConfirmHost  bool            `json:"confirmHost"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid Zoho Mail connection"})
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
	if in.Name == "" {
		writeJSON(w, 400, map[string]string{"error": "a connection name is required"})
		return
	}
	rec := store.SecretRec{}
	editing := r.Method == "PUT"
	if editing {
		var ok bool
		rec, ok = s.Store.SecretByID(r.PathValue("id"))
		if !ok || rec.Kind != zohomail.Kind || rec.Revoked {
			writeJSON(w, 404, map[string]string{"error": "Zoho Mail connection not found"})
			return
		}
	} else {
		rec.ID = "sec_" + randID()
		rec.CreatedAt = time.Now().UTC()
	}
	// An edit that leaves the credential blank keeps the stored one, so the
	// operator can change the org or data center without re-entering secrets.
	cred := zohomail.Credential{}
	if editing && rec.Value != "" {
		if existing, derr := zohomail.DecodeCredential(rec.Value); derr == nil {
			cred = existing
		}
	}
	if strings.TrimSpace(in.ClientSecret) != "" {
		cred.ClientSecret = strings.TrimSpace(in.ClientSecret)
	}
	if strings.TrimSpace(in.RefreshToken) != "" {
		cred.RefreshToken = strings.TrimSpace(in.RefreshToken)
	}
	if cred.ClientSecret == "" || cred.RefreshToken == "" {
		writeJSON(w, 400, map[string]string{"error": "the client secret and refresh token are required"})
		return
	}
	if strings.ContainsAny(cred.ClientSecret, "\r\n\x00") || strings.ContainsAny(cred.RefreshToken, "\r\n\x00") {
		writeJSON(w, 400, map[string]string{"error": "the credential must be single-line"})
		return
	}
	value, err := zohomail.EncodeCredential(cred)
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not encode the Zoho Mail credential"})
		return
	}
	rec.Name, rec.Kind, rec.Zoho, rec.Value = in.Name, zohomail.Kind, &config, value
	// The credential is gateway-only: no placeholder and no env key are minted.
	rec.EnvKey, rec.Placeholder, rec.AllowedHosts, rec.Workers, rec.GatewayOnly = "", "", config.AllowedHosts(), in.Workers, true
	if editing {
		err = s.Store.ReplaceSecret(rec)
		if err == nil {
			_, err = s.seedSecretRules(r.Context(), rec)
		}
	} else {
		_, err = s.saveSecret(r.Context(), rec)
	}
	if err != nil {
		writeJSON(w, 500, map[string]string{"error": "could not save Zoho Mail connection"})
		return
	}
	status := 201
	if editing {
		status = 200
	}
	writeJSON(w, status, zohoView(rec))
}

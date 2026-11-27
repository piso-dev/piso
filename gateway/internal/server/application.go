package server

import (
	"encoding/hex"
	"encoding/json"
	"net/http"
)

func (s *Server) handleProvisionApplication(w http.ResponseWriter, r *http.Request) {
	if !s.requireHost(w, r) {
		return
	}
	var in struct {
		Slug      string `json:"slug"`
		Dir       string `json:"dir"`
		TokenHash string `json:"tokenHash"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid application request"})
		return
	}
	hash, err := hex.DecodeString(in.TokenHash)
	if !workerNameRe.MatchString(in.Slug) || in.Dir == "" || err != nil || len(hash) != 32 {
		writeJSON(w, 400, map[string]string{"error": "slug, directory and SHA-256 token hash required"})
		return
	}
	if err := s.Store.EnsureApplication("piso-app-"+in.Slug, in.Slug, in.Dir, hex.EncodeToString(hash)); err != nil {
		writeJSON(w, 409, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]string{"slug": in.Slug})
}

// Token identity, not caller-supplied name or IP, is authoritative. No IP is
// registered: a recreated container cannot inherit an application's grants.
func (s *Server) handleApplicationCheckin(w http.ResponseWriter, r *http.Request) {
	token := workerBearerToken(r)
	rec, ok := s.Store.WorkerByTokenHash(hashWorkerToken(token))
	if token == "" || !ok || !rec.Application {
		writeJSON(w, 401, map[string]string{"error": "invalid application token"})
		return
	}
	writeJSON(w, 200, map[string]string{"slug": rec.Slug})
}

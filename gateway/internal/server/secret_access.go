package server

import (
	"encoding/json"
	"errors"
	"net/http"
	"piso/gateway/internal/store"
)

func (s *Server) secretAccessRoutes(mux *http.ServeMux) {
	s.secretSharingRoutes(mux)
	mux.HandleFunc("PATCH /api/v1/secrets/{id}/scope", func(w http.ResponseWriter, r *http.Request) {
		if !s.requireHostOrStepUp(w, r) {
			return
		}
		var in struct {
			Mode             string   `json:"mode"`
			Workers          []string `json:"workers"`
			ExpectedRevision string   `json:"expectedRevision"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid scope request"})
			return
		}
		rec, err := s.Store.UpdateSecretScope(r.PathValue("id"), in.ExpectedRevision, in.Mode, in.Workers)
		if err != nil {
			status := 400
			if errors.Is(err, store.ErrSecretConflict) {
				status = 409
			}
			if errors.Is(err, store.ErrSecretNotFound) {
				status = 404
			}
			writeJSON(w, status, map[string]string{"error": err.Error()})
			return
		}
		writeJSON(w, 200, map[string]any{"secret": storeRecToSummary(rec)})
	})
}

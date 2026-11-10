package server

import (
	"context"
	"encoding/json"
	"net/http"
	"piso/gateway/internal/store"
	"time"
)

// These routes are registered only on the human control plane, never worker API.
func (s *Server) registerRepoCreation(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/git/repo-creations", func(w http.ResponseWriter, r *http.Request) {
		out := []store.RepoCreationRec{}
		for _, row := range s.Store.RepoCreations() {
			if !row.Automatic {
				out = append(out, row)
			}
		}
		writeJSON(w, 200, out)
	})
	for _, decision := range []string{"approve", "retry", "reject"} {
		mux.HandleFunc("POST /api/v1/git/repo-creations/{id}/"+decision, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ExpectedRevision int `json:"expectedRevision"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if dec.Decode(&in) != nil || in.ExpectedRevision < 1 {
				writeJSON(w, 400, map[string]string{"error": "expectedRevision required"})
				return
			}
			row, ok := s.Store.RepoCreation(r.PathValue("id"))
			if !ok || row.Automatic {
				writeJSON(w, 404, map[string]string{"error": "repository proposal not found"})
				return
			}
			if decision == "retry" && row.Status != "failed" || decision == "approve" && row.Status != "proposed" {
				writeJSON(w, 409, map[string]string{"error": "repository request state changed; reopen the card"})
				return
			}
			var err error
			if decision == "reject" {
				row, err = s.Store.RejectRepoCreation(row.ID, in.ExpectedRevision)
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				defer cancel()
				row, err = s.Store.ExecuteRepoCreation(ctx, s.httpClient(), row.ID, in.ExpectedRevision, true)
			}
			if err != nil {
				writeJSON(w, 409, map[string]any{"error": err.Error(), "request": row})
				return
			}
			// A provider failure is not approval success. Keep it in the response and
			// on the card so the human sees precisely what happened while approving.
			if row.Error != "" {
				writeJSON(w, 502, map[string]any{"error": row.Error, "request": row})
				return
			}
			writeJSON(w, 200, row)
		})
	}
}

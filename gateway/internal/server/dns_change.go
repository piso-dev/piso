package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// These routes are registered only on the human control plane, never worker API.
// A DNS change replaces a domain's whole host list, so approving one is a human
// decision, exactly like approving a repository creation. The durable record is
// the shared ExternalActionRec; this is the Namecheap-shaped view of it.
func (s *Server) registerDNSChanges(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/namecheap/dns-changes", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.Store.DNSChanges())
	})
	for _, decision := range []string{"approve", "retry", "reject"} {
		mux.HandleFunc("POST /api/v1/namecheap/dns-changes/{id}/"+decision, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ExpectedRevision int `json:"expectedRevision"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if dec.Decode(&in) != nil || in.ExpectedRevision < 1 {
				writeJSON(w, 400, map[string]string{"error": "expectedRevision required"})
				return
			}
			row, ok := s.Store.DNSChange(r.PathValue("id"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "DNS change not found"})
				return
			}
			var err error
			if decision == "reject" {
				_, err = s.Store.RejectExternalAction(row.ID, in.ExpectedRevision)
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				defer cancel()
				_, err = s.Store.ApproveExternalAction(ctx, s.httpClient(), row.ID, in.ExpectedRevision)
			}
			row, _ = s.Store.DNSChange(row.ID)
			if err != nil {
				writeJSON(w, 409, map[string]any{"error": err.Error(), "request": row})
				return
			}
			// A provider failure is not approval success. Keep it in the response
			// and on the card so the human sees precisely what happened.
			if row.Error != "" {
				writeJSON(w, 502, map[string]any{"error": row.Error, "request": row})
				return
			}
			writeJSON(w, 200, row)
		})
	}
}

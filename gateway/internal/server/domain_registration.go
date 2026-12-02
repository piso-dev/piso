package server

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// These routes are registered only on the human control plane, never worker API.
// Registering a domain spends money and cannot be undone, so approving one is a
// human decision with an explicit revision fence, exactly like approving a DNS
// write. The durable record is the shared ExternalActionRec; this is the
// Namecheap-shaped view of it, and it carries no registrant details.
func (s *Server) registerDomainRegistrations(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/namecheap/domain-registrations", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, s.Store.DomainRegistrations())
	})
	for _, decision := range []string{"approve", "retry", "reject"} {
		mux.HandleFunc("POST /api/v1/namecheap/domain-registrations/{id}/"+decision, func(w http.ResponseWriter, r *http.Request) {
			var in struct {
				ExpectedRevision int `json:"expectedRevision"`
			}
			dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
			dec.DisallowUnknownFields()
			if dec.Decode(&in) != nil || in.ExpectedRevision < 1 {
				writeJSON(w, 400, map[string]string{"error": "expectedRevision required"})
				return
			}
			row, ok := s.Store.DomainRegistration(r.PathValue("id"))
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "registration not found"})
				return
			}
			var err error
			if decision == "reject" {
				_, err = s.Store.RejectExternalAction(row.ID, in.ExpectedRevision)
			} else {
				ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
				defer cancel()
				// A registration is not inline: approval queues it and the
				// executor runs it on its next pass, so this call returns the
				// approved row and the human sees the outcome on the card.
				_, err = s.Store.ApproveExternalAction(ctx, s.httpClient(), row.ID, in.ExpectedRevision)
			}
			row, _ = s.Store.DomainRegistration(row.ID)
			if err != nil {
				writeJSON(w, 409, map[string]any{"error": err.Error(), "request": row})
				return
			}
			if row.Error != "" {
				writeJSON(w, 502, map[string]any{"error": row.Error, "request": row})
				return
			}
			writeJSON(w, 200, row)
		})
	}
}

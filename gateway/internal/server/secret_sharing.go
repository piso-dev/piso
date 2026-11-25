package server

import (
	"encoding/json"
	"net/http"
	"piso/gateway/internal/store"
	"piso/gateway/internal/technocore"
)

// Secret-group operations are human-plane only; never mounted on WorkerHandler.
func (s *Server) secretSharingRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/secret-groups", func(w http.ResponseWriter, r *http.Request) {
		_, err := technocore.SecretGroups(s.Store, s.dataDir(), nil)
		if err != nil {
			writeJSON(w, 503, map[string]any{"error": err.Error(), "cached": s.Store.SecretGroupsView(r.URL.Query().Get("worker"))})
			return
		}
		writeJSON(w, 200, s.Store.SecretGroupsView(r.URL.Query().Get("worker")))
	})
	mux.HandleFunc("POST /api/v1/secret-groups", func(w http.ResponseWriter, r *http.Request) {
		var in struct {
			Operation string   `json:"operation"`
			Name      string   `json:"name"`
			GroupID   string   `json:"groupId"`
			Worker    string   `json:"worker"`
			WorkerIDs []string `json:"workerIds"`
			SecretIDs []string `json:"secretIds"`
			Workers   []string `json:"workers"`
			Activate  bool     `json:"activate"`
		}
		d := json.NewDecoder(http.MaxBytesReader(w, r.Body, 65536))
		d.DisallowUnknownFields()
		if err := d.Decode(&in); err != nil {
			writeJSON(w, 400, map[string]string{"error": "invalid group operation"})
			return
		}
		if in.Operation == "skip" || in.Operation == "reset" {
			if err := s.Store.SkipSecretGroup(in.Worker, in.Operation == "skip"); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
			writeJSON(w, 200, s.Store.SecretGroupsView(in.Worker))
			return
		}
		body := map[string]any{"operation": in.Operation, "name": in.Name, "groupId": in.GroupID}
		if in.Operation == "join" {
			worker, ok := s.Store.WorkerBySlug(in.Worker)
			if !ok {
				writeJSON(w, 404, map[string]string{"error": "register worker before choosing a group"})
				return
			}
			if err := technocore.EnrollLocalWorker(s.Store, s.dataDir(), worker); err != nil {
				writeJSON(w, 503, map[string]string{"error": err.Error()})
				return
			}
			worker, _ = s.Store.WorkerBySlug(in.Worker)
			body["workerId"] = worker.PrincipalID
		}
		if in.Operation == "create" {
			ids := []string{}
			for _, slug := range in.Workers {
				worker, ok := s.Store.WorkerBySlug(slug)
				if !ok {
					writeJSON(w, 404, map[string]string{"error": "register each selected worker before creating a group"})
					return
				}
				if err := technocore.EnrollLocalWorker(s.Store, s.dataDir(), worker); err != nil {
					writeJSON(w, 503, map[string]string{"error": err.Error()})
					return
				}
				worker, _ = s.Store.WorkerBySlug(slug)
				ids = append(ids, worker.PrincipalID)
			}
			body["workerIds"] = ids
		}
		if in.Operation == "convert" {
			body["workerIds"] = in.WorkerIDs
		}
		// New group credentials are staged gateway-only. Publish while blocked,
		// then assign authoritatively before permitting any worker access.
		if in.Activate {
			if in.Operation != "assign" || in.GroupID == "" || len(in.SecretIDs) != 1 {
				writeJSON(w, 400, map[string]string{"error": "activation requires one secret and a group"})
				return
			}
			rec, ok := s.Store.SecretByID(in.SecretIDs[0])
			if !ok || (!rec.GatewayOnly && rec.GroupID != in.GroupID) {
				writeJSON(w, 409, map[string]string{"error": "only a staged group credential can be activated"})
				return
			}
			if len(store.CanonicalRuleHosts(rec.AllowedHosts)) == 0 {
				writeJSON(w, 400, map[string]string{"error": "allowed hosts required for group access"})
				return
			}
			if _, err := technocore.PublishPlaceholder(s.Store, s.dataDir(), rec.Placeholder, nil); err != nil {
				writeJSON(w, 502, map[string]string{"error": err.Error()})
				return
			}
		}
		if in.Operation == "assign" || in.Operation == "convert" {
			ids := []string{}
			for _, localID := range in.SecretIDs {
				rec, ok := s.Store.SecretByID(localID)
				if !ok || rec.TechnocoreID == "" || rec.ScopeUnresolved {
					writeJSON(w, 409, map[string]string{"error": "resolve legacy scope and publish each selected secret before assigning it"})
					return
				}
				ids = append(ids, rec.TechnocoreID)
			}
			body["secretIds"] = ids
		}
		created, err := technocore.SecretGroups(s.Store, s.dataDir(), body)
		if err != nil {
			writeJSON(w, 502, map[string]string{"error": err.Error()})
			return
		}
		if in.Activate {
			rec, _ := s.Store.SecretByID(in.SecretIDs[0])
			if rec.GroupID != in.GroupID {
				writeJSON(w, 409, map[string]string{"error": "group assignment was not confirmed; credential remains blocked"})
				return
			}
			next := rec
			next.GatewayOnly = false
			next.Workers = nil
			if err := s.Store.ReplaceSecretIfUnchanged(rec, next); err != nil {
				writeJSON(w, 409, map[string]string{"error": err.Error()})
				return
			}
			if _, err := technocore.PublishPlaceholder(s.Store, s.dataDir(), next.Placeholder, nil); err != nil {
				writeJSON(w, 502, map[string]string{"error": err.Error()})
				return
			}
			if _, err := s.seedSecretRules(r.Context(), next); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		if in.Operation == "convert" {
			if err := s.Store.CompleteGroupConversion(in.Worker); err != nil {
				writeJSON(w, 500, map[string]string{"error": err.Error()})
				return
			}
		}
		writeJSON(w, 200, map[string]any{"createdGroupId": created, "state": s.Store.SecretGroupsView(in.Worker)})
	})
}

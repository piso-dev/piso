package server

import (
	"net/http"
	"strings"
)

// workerPlaceholdersView is the body of GET /api/v1/worker/placeholders: the
// rendered env file itself, so a ship writes the same bytes a colocated worker
// reads off disk rather than a re-derivation that could drift.
type workerPlaceholdersView struct {
	Env string `json:"env"`
}

// handleWorkerGetPlaceholders serves this worker's rendered placeholders.env.
//
// A colocated worker never calls this: the gateway rewrites
// $PISO_DATA/workers/<slug>/placeholders.env in place and the container mounts
// that directory at /etc/piso. A cloud ship is a different machine, so nothing
// there can write the file -- it stays the header-only bootstrap copy the CLI
// created at launch, and every consumer reads an empty env: Git authentication
// fails with "could not read Username", and the tinfoil gate never sees its
// placeholder. worker/placeholders-sync.py pulls this endpoint to fix that.
//
// Placeholders only, never a real value: the same body the gateway writes to
// disk, which by construction contains piso_… strings and PISO_GIT_CONNECTIONS.
func (s *Server) handleWorkerGetPlaceholders(w http.ResponseWriter, r *http.Request) {
	worker := strings.TrimSpace(r.URL.Query().Get("worker"))
	if !workerNameRe.MatchString(worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, worker) {
		return
	}
	if s.Store == nil {
		writeJSON(w, 500, map[string]string{"error": "no store"})
		return
	}
	// The registry's slug wins: it is what the gateway names the env file
	// after, and a worker whose name and slug differ must get its own file.
	slug := slugFromWorker(worker)
	if reg, ok := s.Store.WorkerByName(worker); ok && reg.Slug != "" {
		slug = reg.Slug
	}
	writeJSON(w, 200, workerPlaceholdersView{Env: s.Store.WorkerPlaceholdersEnv(slug)})
}

package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"time"

	"piso/gateway/internal/store"
)

func (s *Server) handleUsage(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	now := time.Now().UnixMilli()
	from, to := now-24*time.Hour.Milliseconds(), now
	var err error
	if q.Has("from") {
		from, err = strconv.ParseInt(q.Get("from"), 10, 64)
	}
	if err == nil && q.Has("to") {
		to, err = strconv.ParseInt(q.Get("to"), 10, 64)
	}
	if err != nil || from < 0 || to <= from {
		writeJSON(w, 400, map[string]string{"error": "from/to must be Unix milliseconds with 0 <= from < to"})
		return
	}
	totals, err := s.Store.UsageTotals(from, to, q.Get("worker"), q.Get("provider"), q.Get("model"), q.Get("project"), q.Get("branch"))
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "usage storage unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"from": from, "to": to, "totals": totals, "coverage": "Gateway-visible supported model requests only; historical requests without usage are excluded."})
}
func (s *Server) handleUsagePrices(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		prices, err := s.Store.UsagePrices()
		if err != nil {
			writeJSON(w, 503, map[string]string{"error": "usage storage unavailable"})
			return
		}
		writeJSON(w, 200, prices)
		return
	}
	var p store.UsagePrice
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&p); err != nil {
		writeJSON(w, 400, map[string]string{"error": "invalid price"})
		return
	}
	if err := s.Store.SetUsagePrice(p); err != nil {
		writeJSON(w, 400, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, p)
}

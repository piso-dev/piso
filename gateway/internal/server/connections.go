package server

import (
	"net/http"
	"strconv"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/cloudflare"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/umami"
	"piso/gateway/internal/zohomail"
)

type connectionView struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Status string `json:"status"`
	Detail string `json:"detail,omitempty"`
}

func (s *Server) handleConnections(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, 200, map[string]any{"connections": s.connectionViews()})
}

func (s *Server) connectionViews() []connectionView {
	return []connectionView{
		s.gitConnection(),
		s.namecheapConnection(),
		s.cloudflareConnector(),
		s.brevoConnection(),
		s.umamiConnection(),
		s.zohoConnection(),
		s.boostConnection(),
		s.observabilityConnection(observability.ProviderGrafana),
		s.observabilityConnection(observability.ProviderGlitchTip),
		s.observabilityConnection(observability.ProviderCoolify),
		{ID: "hammerspace", Name: "Hammerspace", Status: "none", Detail: "Not connected"},
	}
}

// observabilityConnection is one backend's row: errors, dashboards and
// deployments are separate connections even though they share one credential
// model, because they are separate services an operator wires up independently.
// Metrics and logs are not rows of their own; they read through the Grafana
// connection's datasource uids.
func (s *Server) observabilityConnection(provider observability.Provider) connectionView {
	out := connectionView{ID: string(provider), Name: provider.Label(), Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == observability.Kind && rec.Observability != nil && rec.Observability.Provider == provider && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " connection" + plural(n)
	}
	return out
}

func (s *Server) gitConnection() connectionView {
	out := connectionView{ID: "git", Name: "Git", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == gitaccess.Kind && rec.Git != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " token connection" + plural(n)
	}
	return out
}

func (s *Server) cloudflareConnector() connectionView {
	out := connectionView{ID: "cloudflare", Name: "Cloudflare", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == cloudflare.Kind && rec.Cloudflare != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " API connection" + plural(n)
	}
	return out
}

func (s *Server) namecheapConnection() connectionView {
	out := connectionView{ID: "namecheap", Name: "Namecheap", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == namecheap.Kind && rec.Namecheap != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " API connection" + plural(n)
	}
	return out
}

func (s *Server) brevoConnection() connectionView {
	out := connectionView{ID: "brevo", Name: "Brevo", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == brevo.Kind && rec.Brevo != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " API connection" + plural(n)
	}
	return out
}

func (s *Server) umamiConnection() connectionView {
	out := connectionView{ID: "umami", Name: "Umami", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == umami.Kind && rec.Umami != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " API connection" + plural(n)
	}
	return out
}

func (s *Server) zohoConnection() connectionView {
	out := connectionView{ID: "zoho", Name: "Zoho Mail", Status: "none", Detail: "Not connected"}
	n := 0
	for _, rec := range s.Store.Secrets() {
		if rec.Kind == zohomail.Kind && rec.Zoho != nil && !rec.Revoked {
			n++
		}
	}
	if n > 0 {
		out.Status = "ok"
		out.Detail = strconv.Itoa(n) + " API connection" + plural(n)
	}
	return out
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

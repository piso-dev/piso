// Package observability is a pinned, read-only client for the APIs a worker
// needs to see a running application: VictoriaMetrics (metrics), Loki (logs),
// GlitchTip (errors), Grafana (dashboards, annotations, alert state), and
// Coolify (deployments).
//
// Every provider here is read-only through this channel. There is no create,
// update, delete, or admin operation: the tools only GET and a mutation has no
// code path to reach. What a connection needs instead is a pinned origin, an
// auth style, and a budget on how expensive a single query may be, because a
// raw LogQL or PromQL string can cost a production backend far more than a
// write would.
//
// A connection is a gateway secret whose Value is the token (or user:password
// for basic auth). Everything else lives in Config, so the credential is never
// copied into the record. The secret is gateway-only: it is never substituted
// into worker traffic and no placeholder is minted for it, so the worker holds
// nothing that could reach these hosts and every read runs in the gateway.
package observability

import (
	"fmt"
	"net/url"
	"strings"
)

// Kind identifies an observability connection secret. All five providers share
// it; Config.Provider says which backend the connection speaks to.
const Kind = "observability"

// Provider names the backend an observability connection speaks to.
type Provider string

// The supported backends. Each one is pinned to a fixed path prefix under the
// connection's own origin; the origin is chosen by the operator, because these
// are self-hosted services rather than a single public SaaS host.
const (
	ProviderVictoriaMetrics Provider = "victoriametrics"
	ProviderLoki            Provider = "loki"
	ProviderGlitchTip       Provider = "glitchtip"
	ProviderGrafana         Provider = "grafana"
	ProviderCoolify         Provider = "coolify"
)

// Providers is the complete vocabulary, in the order the dashboard offers it.
var Providers = []Provider{ProviderVictoriaMetrics, ProviderLoki, ProviderGlitchTip, ProviderGrafana, ProviderCoolify}

// AuthStyle is how the secret is presented to the backend.
type AuthStyle string

const (
	// AuthBearer sends "Authorization: Bearer <value>". Grafana service-account
	// tokens, GlitchTip tokens and Coolify tokens all use this.
	AuthBearer AuthStyle = "bearer"
	// AuthBasic sends "Authorization: Basic base64(<value>)", where the stored
	// value is "user:password". Loki and VictoriaMetrics often sit behind a
	// reverse proxy with basic auth and have none of their own.
	AuthBasic AuthStyle = "basic"
	// AuthNone sends no credential. A backend on a private network with no
	// authentication at all is a real topology, not a mistake to paper over.
	AuthNone AuthStyle = "none"
)

// AuthStyles is the complete vocabulary, in the order the dashboard offers it.
var AuthStyles = []AuthStyle{AuthBearer, AuthBasic, AuthNone}

// Config is the non-secret half of a connection. The token is the secret's
// Value and never appears here.
type Config struct {
	// Provider selects the backend. It is required and decides the path prefix
	// and the tools that can use this connection.
	Provider Provider `json:"provider"`
	// BaseURL is the origin of the backend, optionally with a path prefix, for
	// example https://grafana.internal or https://host/grafana. It is the only
	// origin this connection may be used against.
	BaseURL string `json:"baseUrl"`
	// Auth is how the secret is presented. Empty means bearer.
	Auth AuthStyle `json:"auth,omitempty"`
	// ClusterPrefix is VictoriaMetrics' cluster path prefix, for example
	// /select/0/prometheus. Empty means a single-node deployment.
	ClusterPrefix string `json:"clusterPrefix,omitempty"`
	// Org and Project are optional GlitchTip defaults, so a worker does not have
	// to repeat them on every call. A tool argument overrides them.
	Org     string `json:"org,omitempty"`
	Project string `json:"project,omitempty"`
	// Services maps a friendly application name to a Coolify application uuid,
	// so a worker can ask for deployments of "checkout-api" without carrying
	// uuids around. A tool argument is treated as a uuid when it is not a key.
	Services map[string]string `json:"services,omitempty"`
	// Hints are operator-provided notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Normalize validates the configuration without contacting the backend. An
// unknown provider or auth style is an error rather than a silent default: a
// typo would otherwise route a query at the wrong path or send no credential.
func (c Config) Normalize() (Config, error) {
	c.BaseURL = strings.TrimSpace(c.BaseURL)
	if !knownProvider(c.Provider) {
		return c, fmt.Errorf("provider must be one of %s", joinProviders())
	}
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return c, fmt.Errorf("base url must be an http or https origin, for example https://grafana.internal")
	}
	if u.User != nil {
		return c, fmt.Errorf("base url must not carry credentials; the token belongs in the secret value")
	}
	u.Path = strings.TrimSuffix(u.Path, "/")
	u.RawQuery, u.Fragment = "", ""
	c.BaseURL = u.String()
	if c.Auth == "" {
		c.Auth = AuthBearer
	}
	if !knownAuth(c.Auth) {
		return c, fmt.Errorf("auth must be one of %s", joinAuths())
	}
	if c.Auth == AuthNone {
		c.Auth = AuthNone
	}
	c.ClusterPrefix = strings.TrimSpace(c.ClusterPrefix)
	if c.ClusterPrefix != "" {
		if c.Provider != ProviderVictoriaMetrics {
			return c, fmt.Errorf("cluster prefix only applies to VictoriaMetrics")
		}
		if !strings.HasPrefix(c.ClusterPrefix, "/") {
			c.ClusterPrefix = "/" + c.ClusterPrefix
		}
		c.ClusterPrefix = strings.TrimSuffix(c.ClusterPrefix, "/")
	}
	c.Org = strings.TrimSpace(c.Org)
	c.Project = strings.TrimSpace(c.Project)
	return c, nil
}

// AllowedHost is the host this credential is pinned to. Because these backends
// are self-hosted, the operator's choice of origin is the interesting part, so
// it is recorded explicitly: the dashboard shows it as the confirmed
// destination and the probe reports it. The credential is gateway-only, so this
// is not a substitution rule; it is the address the gateway itself uses.
func (c Config) AllowedHost() string {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

// Endpoint returns the origin plus the provider's fixed path prefix. A caller
// appends the endpoint's own suffix to this.
func (c Config) Endpoint() string {
	base := strings.TrimSuffix(c.BaseURL, "/")
	switch c.Provider {
	case ProviderVictoriaMetrics:
		return base + c.ClusterPrefix + "/api/v1"
	case ProviderLoki:
		return base + "/loki/api/v1"
	case ProviderGlitchTip:
		return base + "/api/0"
	case ProviderGrafana:
		return base + "/api"
	case ProviderCoolify:
		return base + "/api/v1"
	}
	return base
}

// Label is the provider name a person reads on the dashboard.
func (p Provider) Label() string {
	switch p {
	case ProviderVictoriaMetrics:
		return "VictoriaMetrics"
	case ProviderLoki:
		return "Loki"
	case ProviderGlitchTip:
		return "GlitchTip"
	case ProviderGrafana:
		return "Grafana"
	case ProviderCoolify:
		return "Coolify"
	}
	return string(p)
}

func knownProvider(p Provider) bool {
	for _, known := range Providers {
		if known == p {
			return true
		}
	}
	return false
}

func knownAuth(a AuthStyle) bool {
	for _, known := range AuthStyles {
		if known == a {
			return true
		}
	}
	return false
}

func joinProviders() string {
	out := make([]string, len(Providers))
	for i, p := range Providers {
		out[i] = string(p)
	}
	return strings.Join(out, ", ")
}

func joinAuths() string {
	out := make([]string, len(AuthStyles))
	for i, a := range AuthStyles {
		out[i] = string(a)
	}
	return strings.Join(out, ", ")
}

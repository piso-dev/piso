// Package observability is a pinned, read-only client for the APIs a worker
// needs to see a running application: Grafana (metrics, logs, dashboards,
// annotations, alert state), GlitchTip (errors), and Coolify (deployments).
//
// Metrics and logs go through Grafana rather than a direct VictoriaMetrics or
// Loki credential. The adapter resolves the datasource for each from Grafana's
// own frontend settings and reads through Grafana's data source proxy, so the
// connection holds one origin and one credential, a worker never names a
// datasource, and the package keeps its GET-only guarantee: Grafana itself
// refuses anything but GET on a Prometheus or Loki datasource proxy route.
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
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
)

// Kind identifies an observability connection secret. Every provider shares it;
// Config.Provider says which backend the connection speaks to.
const Kind = "observability"

// Provider names the backend an observability connection speaks to.
type Provider string

// The supported backends. Each one is pinned to a fixed path prefix under the
// connection's own origin; the origin is chosen by the operator, because these
// are self-hosted services rather than a single public SaaS host.
const (
	ProviderGrafana   Provider = "grafana"
	ProviderGlitchTip Provider = "glitchtip"
	ProviderCoolify   Provider = "coolify"
)

// Providers is the complete vocabulary, in the order the dashboard offers it.
var Providers = []Provider{ProviderGrafana, ProviderGlitchTip, ProviderCoolify}

// AuthStyle is how the secret is presented to the backend.
type AuthStyle string

const (
	// AuthBearer sends "Authorization: Bearer <value>". Grafana service-account
	// tokens, GlitchTip tokens and Coolify tokens all use this.
	AuthBearer AuthStyle = "bearer"
	// AuthBasic sends "Authorization: Basic base64(<value>)", where the stored
	// value is "user:password". A self-hosted backend often sits behind a
	// reverse proxy that wants basic auth and has none of its own.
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
	// MetricsDatasource and LogsDatasource pin which Grafana datasource the
	// metrics_* and logs_* tools read. Both are optional: when a uid is empty the
	// adapter resolves the datasource by type from Grafana's frontend settings,
	// the one discovery call a Viewer service account may make. Pinning is for
	// choosing between several datasources of the same type, or for making a
	// configuration readable without asking Grafana.
	MetricsDatasource string `json:"metricsDatasource,omitempty"`
	LogsDatasource    string `json:"logsDatasource,omitempty"`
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
	c.MetricsDatasource = strings.TrimSpace(c.MetricsDatasource)
	c.LogsDatasource = strings.TrimSpace(c.LogsDatasource)
	if c.MetricsDatasource != "" || c.LogsDatasource != "" {
		if c.Provider != ProviderGrafana {
			return c, fmt.Errorf("datasource uids only apply to Grafana")
		}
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
	case ProviderGlitchTip:
		return "GlitchTip"
	case ProviderGrafana:
		return "Grafana"
	case ProviderCoolify:
		return "Coolify"
	}
	return string(p)
}

// KnownProvider reports whether p is a backend this build still speaks to. A
// connection saved by an older build may name a provider that has since been
// retired; the dashboard hides those rather than rendering a row no tool can
// use.
func KnownProvider(p Provider) bool { return knownProvider(p) }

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

// Bundle is the sealed form of a connection that travels between gateways:
// the non-secret Config, the credential, and the worker scope. The coordinator
// envelope provides confidentiality — it is wrapped for every enrolled
// gateway's key — and this carries the structured payload so a peer receives
// the provider, origin, auth style, pinned datasource uids and service map
// alongside the token. Without it a peer holds an inert token it cannot route.
//
// An AuthNone connection has no credential: Value is empty, so Token is empty
// too. The Config is still required, because it is what tells a peer which
// backend the connection speaks to and where.
type Bundle struct {
	Version int      `json:"version"`
	Config  Config   `json:"config"`
	Token   string   `json:"token"`
	Workers []string `json:"workers,omitempty"`
}

// Encode serializes a connection for publication.
func Encode(c Config, token string, workers []string) (string, error) {
	b, err := json.Marshal(Bundle{Version: 1, Config: c, Token: token, Workers: workers})
	return string(b), err
}

// Decode reads a published connection and normalizes its config. An AuthNone
// connection legitimately carries no token, so an empty token is only an error
// when the normalized config says a credential is required.
func Decode(plain string) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal([]byte(plain), &b); err != nil {
		return b, fmt.Errorf("invalid observability connection bundle")
	}
	if b.Version != 1 {
		return b, fmt.Errorf("invalid observability connection bundle")
	}
	c, err := b.Config.Normalize()
	b.Config = c
	if err != nil {
		return b, err
	}
	if c.Auth != AuthNone && b.Token == "" {
		return b, fmt.Errorf("invalid observability connection bundle")
	}
	return b, nil
}

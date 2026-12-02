// Package coolify is a pinned client for the Coolify REST API.
//
// A Coolify connection is a gateway secret whose Value is the API token;
// everything else lives in Config so the token is never copied into the record.
// The package only ever calls the configured instance's /api/v1 endpoints,
// never follows redirects, and never returns the token or a response body
// verbatim in an error.
//
// The client is deliberately read-only in this first slice. Deployment is a
// mutation: it belongs behind the same durable proposal and dashboard approval
// that repository creation uses, so Deploy exists here but has no MCP tool.
package coolify

import (
	"encoding/json"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Kind identifies a Coolify connection secret.
const Kind = "coolify"

// Capabilities are operator-provided intent hints, exactly like gitaccess
// hints. Only Coolify authorizes an operation; a hint is never enforcement.
var Capabilities = []string{"read", "deploy"}

// Config is the non-secret half of a connection. The API token stays in the
// secret's Value.
type Config struct {
	// BaseURL is the instance origin, for example https://coolify.example.com.
	// A trailing /api or /api/v1 is accepted and dropped; the client always
	// appends its own versioned path so a connection cannot be pointed at an
	// arbitrary endpoint on the instance.
	BaseURL string `json:"baseURL"`
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Normalize validates the configuration without contacting the instance.
func (c Config) Normalize() (Config, error) {
	raw := strings.TrimSpace(c.BaseURL)
	if raw == "" {
		return c, fmt.Errorf("instance URL is required")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return c, fmt.Errorf("instance URL is not a valid URL")
	}
	if u.Scheme != "https" {
		return c, fmt.Errorf("instance URL must use HTTPS")
	}
	if u.Host == "" || u.Hostname() == "" {
		return c, fmt.Errorf("instance URL must name a host")
	}
	if u.User != nil {
		return c, fmt.Errorf("instance URL must not carry credentials")
	}
	if u.RawQuery != "" || u.Fragment != "" {
		return c, fmt.Errorf("instance URL must not carry a query or fragment")
	}
	if strings.Contains(u.Host, "*") {
		return c, fmt.Errorf("instance URL must not contain a wildcard")
	}
	// Only the origin is kept. An API path is accepted for convenience because
	// Coolify's own documentation shows one, but the client builds its own
	// paths from the origin, so a URL that names some other endpoint cannot
	// redirect the call.
	switch strings.TrimRight(u.Path, "/") {
	case "", "/api", "/api/v1":
	default:
		return c, fmt.Errorf("instance URL must be an origin, optionally ending in /api or /api/v1")
	}
	c.BaseURL = u.Scheme + "://" + u.Host
	hints := map[string]string{}
	for key, value := range c.Hints {
		known := false
		for _, name := range Capabilities {
			if key == name {
				known = true
				break
			}
		}
		if !known || (value != "allowed" && value != "denied" && value != "unknown") {
			return c, fmt.Errorf("invalid capability hint")
		}
		hints[key] = value
	}
	c.Hints = hints
	return c, nil
}

// Endpoint is the versioned API base this configuration pins to. Paths are
// always appended to this value, never taken from the caller.
func (c Config) Endpoint() string {
	return strings.TrimRight(c.BaseURL, "/") + "/api/v1"
}

// AllowedHost is the only host a Coolify token may be substituted for.
func (c Config) AllowedHost() string {
	u, err := url.Parse(c.BaseURL)
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return u.Hostname()
}

// Timeout bounds one API call.
const Timeout = 30 * time.Second

// Bundle is the sealed form of a connection that travels between gateways: the
// non-secret Config, the token, and the worker scope. The coordinator envelope
// provides confidentiality; this only carries the structured payload so a peer
// receives the instance URL alongside the token.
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

// Decode reads a published connection and normalizes its config.
func Decode(plain string) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal([]byte(plain), &b); err != nil {
		return b, fmt.Errorf("invalid Coolify connection bundle")
	}
	if b.Version != 1 || b.Token == "" {
		return b, fmt.Errorf("invalid Coolify connection bundle")
	}
	c, err := b.Config.Normalize()
	b.Config = c
	return b, err
}

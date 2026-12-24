// Package umami is a pinned client for the Umami analytics API.
//
// A Umami connection is a gateway secret whose Value is an API key; everything
// else lives in Config so the key is never copied into the record. The package
// contacts only the configured HTTPS origin (api.umami.is/v1 by default), never
// follows redirects, and never returns the key or a response body verbatim in
// an error.
//
// A connection also carries an explicit list of the operations it permits. That
// list is enforcement, not a hint: a mutation the connection does not grant
// cannot even be proposed, whatever the API key itself would allow. Reads are
// always permitted, so a connection with no grants is a read-only connection.
package umami

import (
	"encoding/json"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// Kind identifies a Umami connection secret.
const Kind = "umami"

// Operations are the actions a connection can be granted. Read is always
// permitted and is listed only so the dashboard can show the full vocabulary.
const (
	OpRead         = "read"
	OpWebsiteWrite = "websiteWrite"
	OpLinkWrite    = "linkWrite"
)

// Operations is the complete vocabulary, in the order the dashboard offers it.
var Operations = []string{OpRead, OpWebsiteWrite, OpLinkWrite}

// defaultAPIHost is the Umami Cloud API origin. A self-hosted instance sets its
// own origin, for example https://analytics.example.com/api.
const defaultAPIHost = "https://api.umami.is/v1"

// Config is the non-secret half of a connection. The API key is the secret's
// Value and never appears here.
type Config struct {
	// APIHost is the API origin. It pins what the credential may talk to, so a
	// key saved for one instance is never sent to another.
	APIHost string `json:"apiHost,omitempty"`
	// Allow lists the mutations this connection permits. A mutation that is not
	// listed is refused before a proposal exists. Reads are always allowed.
	Allow []string `json:"allow,omitempty"`
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Normalize validates the configuration without contacting Umami. An unknown
// operation name is an error rather than a silent no-op: a typo would otherwise
// disable a grant the operator believed they had made.
func (c Config) Normalize() (Config, error) {
	c.APIHost = strings.TrimSpace(c.APIHost)
	if c.APIHost == "" {
		c.APIHost = defaultAPIHost
	}
	u, err := url.Parse(c.APIHost)
	if err != nil || u.Scheme != "https" || u.Host == "" || u.User != nil {
		return c, fmt.Errorf("API host must be an https origin such as %s", defaultAPIHost)
	}
	c.APIHost = "https://" + u.Host + strings.TrimRight(u.Path, "/")
	allow := make([]string, 0, len(c.Allow))
	seen := map[string]bool{}
	for _, op := range c.Allow {
		op = strings.TrimSpace(op)
		if op == "" {
			continue
		}
		if !knownOperation(op) {
			return c, fmt.Errorf("unknown operation %q; known operations are %s", op, strings.Join(Operations, ", "))
		}
		if seen[op] {
			continue
		}
		seen[op] = true
		allow = append(allow, op)
	}
	c.Allow = allow
	return c, nil
}

// Permits reports whether this connection may perform an operation. Reading is
// always permitted; everything else must be granted explicitly.
func (c Config) Permits(operation string) bool {
	if operation == OpRead {
		return true
	}
	for _, op := range c.Allow {
		if op == operation {
			return true
		}
	}
	return false
}

// Endpoint returns the API origin this configuration pins to, without a
// trailing slash. Callers normalize first.
func (c Config) Endpoint() string { return strings.TrimRight(c.APIHost, "/") }

// AllowedHost is the address the gateway itself calls for this connection. It
// is not a substitution rule: a Umami key is gateway-only, so no worker request
// ever carries it and there is nothing for a rule to permit.
func (c Config) AllowedHost() string {
	u, err := url.Parse(c.APIHost)
	if err != nil {
		return ""
	}
	return u.Host
}

func knownOperation(op string) bool {
	for _, known := range Operations {
		if known == op {
			return true
		}
	}
	return false
}

// Timeout bounds one API call.
const Timeout = 30 * time.Second

// uuidRe matches a canonical UUID, the form Umami uses for every entity id.
var uuidRe = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

// NormalizeID checks an entity id and returns it in lower case. Umami ids are
// UUIDs, and a pinned id must be one before a proposal exists.
func NormalizeID(id string) (string, error) {
	id = strings.ToLower(strings.TrimSpace(id))
	if id == "" {
		return "", fmt.Errorf("id is required")
	}
	if !uuidRe.MatchString(id) {
		return "", fmt.Errorf("%s is not a UUID", id)
	}
	return id, nil
}

// NormalizeDomain lower-cases a website domain and rejects one that is not
// registrable, so a typo fails before a proposal exists rather than after an
// approval.
func NormalizeDomain(name string) (string, error) {
	domain := strings.ToLower(strings.TrimSpace(name))
	domain = strings.TrimSuffix(domain, ".")
	if domain == "" {
		return "", fmt.Errorf("domain is required")
	}
	if len(domain) > 253 || !domainRe.MatchString(domain) {
		return "", fmt.Errorf("%s is not a domain name", name)
	}
	return domain, nil
}

// domainRe matches a registrable name: at least two labels of letters, digits
// and hyphens, with a letters-only top level. Punycode (xn--) is allowed.
var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// Bundle is the sealed form of a connection that travels between gateways: the
// Config, the API key, and the worker scope. The coordinator envelope provides
// confidentiality; this carries the structured payload so a peer receives the
// host and the granted operations alongside the key.
type Bundle struct {
	Version int      `json:"version"`
	Config  Config   `json:"config"`
	APIKey  string   `json:"apiKey"`
	Workers []string `json:"workers,omitempty"`
}

// Encode serializes a connection for publication.
func Encode(c Config, apiKey string, workers []string) (string, error) {
	b, err := json.Marshal(Bundle{Version: 1, Config: c, APIKey: apiKey, Workers: workers})
	return string(b), err
}

// Decode reads a published connection and normalizes its config.
func Decode(plain string) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal([]byte(plain), &b); err != nil {
		return b, fmt.Errorf("invalid Umami connection bundle")
	}
	if b.Version != 1 || b.APIKey == "" {
		return b, fmt.Errorf("invalid Umami connection bundle")
	}
	c, err := b.Config.Normalize()
	b.Config = c
	return b, err
}

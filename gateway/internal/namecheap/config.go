// Package namecheap is a pinned client for the Namecheap XML API.
//
// A Namecheap connection is a gateway secret whose Value is the API key;
// everything else lives in Config so the key is never copied into the record.
// The key is gateway-only: it is never substituted into worker traffic and no
// placeholder or environment key is minted for it. Workers reach Namecheap
// through the tools in the MCP registry, and a DNS write or a registration is
// proposed and then approved by a human.
// The package never contacts anything but the documented XML API endpoint,
// never follows redirects, and never returns the key or a response body
// verbatim in an error.
//
// A connection also carries an explicit list of the operations it permits.
// That list is enforcement, not a hint: a mutation the connection does not
// grant cannot even be proposed, whatever the API key itself would allow, and
// a registration additionally needs a price cap and a registrant profile.
//
// DNS records are edited by replacing the complete host list: Namecheap's
// setHosts is not incremental. Callers must therefore read the live set, apply
// a diff in memory, and pin the read against a concurrent edit — see
// Revision.
package namecheap

import (
	"encoding/json"
	"fmt"
	"net"
	"regexp"
	"strings"
	"time"
)

// Kind identifies a Namecheap connection secret.
const Kind = "namecheap"

// Operations are the actions a connection can be granted. Reading is always
// permitted and is listed only so the dashboard can show the full vocabulary.
const (
	OpRead     = "read"
	OpDNSWrite = "dnsWrite"
	OpNSWrite  = "nsWrite"
	OpRegister = "register"
)

// Operations is the complete vocabulary, in the order the dashboard offers it.
// The list is enforcement, not a hint: an operation a connection does not grant
// cannot even be proposed, whatever the API key itself would allow.
var Operations = []string{OpRead, OpDNSWrite, OpNSWrite, OpRegister}

const (
	prodEndpoint    = "https://api.namecheap.com/xml.response"
	sandboxEndpoint = "https://api.sandbox.namecheap.com/xml.response"
)

// Config is the non-secret half of a connection.
type Config struct {
	// ApiUser is the Namecheap account the API key belongs to.
	ApiUser string `json:"apiUser"`
	// UserName is the account whose domains are managed. It defaults to
	// ApiUser, which is the only shape the dashboard offers.
	UserName string `json:"userName,omitempty"`
	// ClientIP must be the address Namecheap sees the request come from: the
	// gateway's egress address, and the one allowlisted in the Namecheap
	// account. It is required and IPv4-only, because Namecheap rejects a call
	// whose ClientIp parameter is not a valid IPv4 literal.
	ClientIP string `json:"clientIP"`
	// Sandbox selects api.sandbox.namecheap.com. Intended for verification runs.
	Sandbox bool `json:"sandbox,omitempty"`
	// Allow lists the mutations this connection permits. A mutation that is not
	// listed is refused before a proposal exists. Reads are always allowed.
	Allow []string `json:"allow,omitempty"`
	// Registrant is the profile a new registration is submitted with. It is part
	// of the connection, not of a proposal, so the personal details never reach
	// a worker, a proposal card, or a replicated task record.
	Registrant *Contact `json:"registrant,omitempty"`
	// MaxPriceUSD is the most one registration may cost, in the account's
	// billing currency. Zero disables registration on this connection whatever
	// Allow says, so a DNS-only connection cannot spend money by accident.
	MaxPriceUSD float64 `json:"maxPriceUsd,omitempty"`
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Contact is the registrant profile a registration is submitted with. A
// Namecheap registration needs the same person in four roles; this adapter
// uses one profile for all four, which is what a single-owner domain wants.
//
// Phone must be in Namecheap's own format: a plus sign, the country code, a
// dot, then the number, for example +1.5555555555. The country must be the
// two-letter ISO code.
type Contact struct {
	Name         string `json:"name"`
	Organization string `json:"organization,omitempty"`
	Address1     string `json:"address1"`
	Address2     string `json:"address2,omitempty"`
	City         string `json:"city"`
	State        string `json:"state"`
	PostalCode   string `json:"postalCode"`
	Country      string `json:"country"`
	Phone        string `json:"phone"`
	Email        string `json:"email"`
}

// Normalize validates the configuration without contacting Namecheap.
func (c Config) Normalize() (Config, error) {
	c.ApiUser = strings.TrimSpace(c.ApiUser)
	c.UserName = strings.TrimSpace(c.UserName)
	c.ClientIP = strings.TrimSpace(c.ClientIP)
	if c.ApiUser == "" {
		return c, fmt.Errorf("API user is required")
	}
	if c.UserName == "" {
		c.UserName = c.ApiUser
	}
	if ip := net.ParseIP(c.ClientIP); ip == nil || ip.To4() == nil {
		return c, fmt.Errorf("client IP must be an IPv4 address that Namecheap has allowlisted, exactly as it sees the gateway's egress")
	}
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
	if c.Registrant != nil {
		contact := *c.Registrant
		contact.Name = strings.TrimSpace(contact.Name)
		contact.Email = strings.TrimSpace(contact.Email)
		contact.Country = strings.ToUpper(strings.TrimSpace(contact.Country))
		if err := contact.Validate(); err != nil {
			return c, err
		}
		c.Registrant = &contact
	}
	if c.MaxPriceUSD < 0 {
		return c, fmt.Errorf("the registration price cap cannot be negative")
	}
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

func knownOperation(op string) bool {
	for _, known := range Operations {
		if op == known {
			return true
		}
	}
	return false
}

// Validate checks the profile without contacting Namecheap: a missing field is
// caught while the operator is still on the connection form, not after a human
// has approved a billable registration.
func (c Contact) Validate() error {
	required := []struct {
		name  string
		value string
	}{
		{"registrant name", c.Name},
		{"registrant street address", c.Address1},
		{"registrant city", c.City},
		{"registrant state or province", c.State},
		{"registrant postal code", c.PostalCode},
		{"registrant country", c.Country},
		{"registrant phone", c.Phone},
		{"registrant email", c.Email},
	}
	for _, field := range required {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("%s is required to register a domain", field.name)
		}
	}
	if len(strings.TrimSpace(c.Country)) != 2 {
		return fmt.Errorf("registrant country must be the two-letter ISO code, for example US")
	}
	if !phoneRe.MatchString(strings.TrimSpace(c.Phone)) {
		return fmt.Errorf("registrant phone must be in Namecheap's format: +<country code>.<number>, for example +1.5555555555")
	}
	if !strings.Contains(strings.TrimSpace(c.Email), "@") {
		return fmt.Errorf("registrant email must be an email address")
	}
	return nil
}

// NameParts splits a complete legal name into the two fields Namecheap's API
// takes. Everything before the last space is the first name, the last word is
// the last name, and a single word is sent as both.
func (c Contact) NameParts() (first, last string) {
	name := strings.Join(strings.Fields(c.Name), " ")
	i := strings.LastIndex(name, " ")
	if i < 0 {
		return name, name
	}
	return strings.TrimSpace(name[:i]), strings.TrimSpace(name[i+1:])
}

// Endpoint returns the API origin this configuration pins to.
func (c Config) Endpoint() string {
	if c.Sandbox {
		return sandboxEndpoint
	}
	return prodEndpoint
}

// AllowedHost is the API host this configuration pins to. A Namecheap API key
// is gateway-only: it is never substituted into worker traffic, so this is not
// a substitution rule. It is the address the gateway itself calls, and the
// sandbox host is a separate origin, never implied by the production one.
func (c Config) AllowedHost() string {
	if c.Sandbox {
		return "api.sandbox.namecheap.com"
	}
	return "api.namecheap.com"
}

// Bundle is the sealed form of a connection that travels between gateways: the
// Config, the API key, and the worker scope. The coordinator envelope provides
// confidentiality — it is wrapped for every enrolled gateway's key — and this
// carries the structured payload so a peer receives the account, client IP,
// granted operations and registrant alongside the key. Every field is
// connection state a peer needs to call Namecheap itself.
//
// Threading the registrant through the seal is deliberate: the profile is not
// attached to a proposal, card or task record, but a gateway that can execute a
// registration needs it, and every enrolled gateway is already trusted with the
// API key.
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
		return b, fmt.Errorf("invalid Namecheap connection bundle")
	}
	if b.Version != 1 || b.APIKey == "" {
		return b, fmt.Errorf("invalid Namecheap connection bundle")
	}
	c, err := b.Config.Normalize()
	b.Config = c
	return b, err
}

// Timeout bounds one API call. A registration is one call to Namecheap and is
// billed on success, so it is given more room than a read.
const Timeout = 30 * time.Second

// RegisterTimeout bounds a single namecheap.domains.create call.
const RegisterTimeout = 2 * time.Minute

// phoneRe is Namecheap's phone format: +<country code>.<number>.
var phoneRe = regexp.MustCompile(`^\+\d{1,3}\.\d{5,15}$`)

// MaxRecords is Namecheap's documented cap on the host list of one domain.
// setHosts replaces the whole list, so a domain already at the cap cannot
// accept an addition.
const MaxRecords = 150

// DefaultTTL and DefaultMXPref are Namecheap's own defaults, applied when a
// record leaves them unset so a read-then-write round trip does not silently
// change them to zero.
const (
	DefaultTTL    = 1800
	DefaultMXPref = 10
)

// multiLabelSuffixes are public suffixes Namecheap splits from the registrable
// label. This is deliberately a short list rather than a full Public Suffix
// List: an unknown suffix falls back to "last label is the TLD", which is
// correct for every gTLD and for ccTLDs registered at the second level. A
// caller that knows better can pass SLD and TLD explicitly.
var multiLabelSuffixes = map[string]bool{
	"co.uk": true, "org.uk": true, "me.uk": true, "ac.uk": true, "gov.uk": true,
	"com.au": true, "net.au": true, "org.au": true,
	"co.nz": true, "net.nz": true, "org.nz": true,
	"co.za": true, "org.za": true,
	"co.jp": true, "or.jp": true, "ne.jp": true, "ac.jp": true,
	"co.in": true, "net.in": true, "org.in": true,
	"com.br": true, "net.br": true, "org.br": true,
	"com.mx": true, "com.ar": true, "com.sg": true, "com.hk": true,
	"com.tw": true, "co.kr": true, "com.tr": true, "co.il": true,
	"co.id": true, "com.my": true, "com.ph": true, "com.vn": true,
}

// SplitDomain splits a registrable domain into the SDL and TLD parameters
// Namecheap requires. It lowercases and rejects a value with fewer than two
// labels. It does not consult DNS or the registry.
func SplitDomain(domain string) (sld, tld string, err error) {
	d := strings.ToLower(strings.TrimSpace(domain))
	d = strings.TrimSuffix(d, ".")
	if d == "" || strings.ContainsAny(d, "/ :@") {
		return "", "", fmt.Errorf("domain must be a bare registrable name such as example.com")
	}
	labels := strings.Split(d, ".")
	if len(labels) < 2 {
		return "", "", fmt.Errorf("domain must have at least two labels")
	}
	for _, l := range labels {
		if l == "" {
			return "", "", fmt.Errorf("domain has an empty label")
		}
	}
	if len(labels) >= 3 && multiLabelSuffixes[strings.Join(labels[len(labels)-2:], ".")] {
		return strings.Join(labels[:len(labels)-2], "."), strings.Join(labels[len(labels)-2:], "."), nil
	}
	return strings.Join(labels[:len(labels)-1], "."), labels[len(labels)-1], nil
}

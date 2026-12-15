// Package zohomail is a pinned client for the Zoho Mail Admin API.
//
// A Zoho Mail connection is a gateway secret whose Value is a small OAuth
// credential (the client secret and a refresh token); the client id, data
// center and organization id live in Config so the secret is never copied into
// the record. The package contacts only the configured data center's mail and
// accounts hosts, never follows redirects, and never returns the credential or
// a response body verbatim in an error.
//
// A connection also carries an explicit list of the operations it permits. That
// list is enforcement, not a hint: a mutation the connection does not grant
// cannot even be proposed, whatever the OAuth scopes allow. Reads are always
// permitted, so a connection with no grants is a read-only connection.
package zohomail

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"
)

// Kind identifies a Zoho Mail connection secret.
const Kind = "zoho-mail"

// Operations are the actions a connection can be granted. Read is always
// permitted and is listed only so the dashboard can show the full vocabulary.
const (
	OpRead          = "read"
	OpDomainWrite   = "domainWrite"
	OpMailboxCreate = "mailboxCreate"
)

// Operations is the complete vocabulary, in the order the dashboard offers it.
var Operations = []string{OpRead, OpDomainWrite, OpMailboxCreate}

// dcEntry is the host pair for one Zoho data center.
type dcEntry struct {
	mail     string
	accounts string
}

// dataCenters maps a data center key to its hosts. A token issued for one data
// center is refused by another, so the value is pinned in the config and shown
// on the connection card.
var dataCenters = map[string]dcEntry{
	"com":    {"mail.zoho.com", "accounts.zoho.com"},
	"eu":     {"mail.zoho.eu", "accounts.zoho.eu"},
	"in":     {"mail.zoho.in", "accounts.zoho.in"},
	"com.au": {"mail.zoho.com.au", "accounts.zoho.com.au"},
	"jp":     {"mail.zoho.jp", "accounts.zoho.jp"},
	"ca":     {"mail.zohocloud.ca", "accounts.zohocloud.ca"},
	"sa":     {"mail.zoho.sa", "accounts.zoho.sa"},
	"com.cn": {"mail.zoho.com.cn", "accounts.zoho.com.cn"},
}

// Config is the non-secret half of a connection. The OAuth credential is the
// secret's Value and never appears here.
type Config struct {
	// ClientID is the OAuth client id of the Zoho API client the operator made.
	ClientID string `json:"clientId"`
	// DataCenter takes the values dataCenters accepts, for example "com" or
	// "eu". It pins both the mail host and the accounts host.
	DataCenter string `json:"dataCenter"`
	// OrgID is the Zoho organization id (zoid) every administrative path is
	// built from, so no tool can name a different organization.
	OrgID string `json:"orgId"`
	// Allow lists the mutations this connection permits. A mutation that is not
	// listed is refused before a proposal exists. Reads are always allowed.
	Allow []string `json:"allow,omitempty"`
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Normalize validates the configuration without contacting Zoho. An unknown
// operation name is an error rather than a silent no-op: a typo would otherwise
// disable a grant the operator believed they had made.
func (c Config) Normalize() (Config, error) {
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.DataCenter = strings.ToLower(strings.TrimSpace(c.DataCenter))
	c.OrgID = strings.TrimSpace(c.OrgID)
	if c.ClientID == "" || strings.ContainsAny(c.ClientID, "\r\n\x00") {
		return c, fmt.Errorf("the OAuth client id is required and must be a single line")
	}
	if _, ok := dataCenters[c.DataCenter]; !ok {
		return c, fmt.Errorf("data center must be one of %s", strings.Join(dataCenterKeys(), ", "))
	}
	if !orgIDRe.MatchString(c.OrgID) {
		return c, fmt.Errorf("organization id must be the numeric zoid Zoho shows for the organization")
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
	return c, nil
}

// NormalizeAuth validates the fields the OAuth code exchange needs (the client
// id and data center) and leaves the organization id as it is, so the zoid can
// be discovered from the exchange and filled in afterwards.
func (c Config) NormalizeAuth() (Config, error) {
	c.ClientID = strings.TrimSpace(c.ClientID)
	c.DataCenter = strings.ToLower(strings.TrimSpace(c.DataCenter))
	if c.ClientID == "" || strings.ContainsAny(c.ClientID, "\r\n\x00") {
		return c, fmt.Errorf("the OAuth client id is required and must be a single line")
	}
	if _, ok := dataCenters[c.DataCenter]; !ok {
		return c, fmt.Errorf("data center must be one of %s", strings.Join(dataCenterKeys(), ", "))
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

// MailHostURL is the API origin for the organization's data center.
func (c Config) MailHostURL() string {
	if dc, ok := dataCenters[strings.ToLower(strings.TrimSpace(c.DataCenter))]; ok {
		return "https://" + dc.mail
	}
	return ""
}

// AccountsURL is the OAuth origin for the organization's data center.
func (c Config) AccountsURL() string {
	if dc, ok := dataCenters[strings.ToLower(strings.TrimSpace(c.DataCenter))]; ok {
		return "https://" + dc.accounts
	}
	return ""
}

// AllowedHost is the mail API host the gateway calls for this connection. It is
// not a substitution rule: the credential is gateway-only, so no worker request
// ever carries it.
func (c Config) AllowedHost() string {
	if dc, ok := dataCenters[strings.ToLower(strings.TrimSpace(c.DataCenter))]; ok {
		return dc.mail
	}
	return ""
}

// AllowedHosts is every origin the gateway calls for this connection: the mail
// API and the OAuth token endpoint.
func (c Config) AllowedHosts() []string {
	if dc, ok := dataCenters[strings.ToLower(strings.TrimSpace(c.DataCenter))]; ok {
		return []string{dc.mail, dc.accounts}
	}
	return nil
}

// verifySuffix is the DNS suffix Zoho's domain-verification records use, for
// example "zoho.com" for the "com" data center.
func (c Config) verifySuffix() string {
	if dc, ok := dataCenters[strings.ToLower(strings.TrimSpace(c.DataCenter))]; ok {
		return strings.TrimPrefix(dc.mail, "mail.")
	}
	return ""
}

func knownOperation(op string) bool {
	for _, known := range Operations {
		if known == op {
			return true
		}
	}
	return false
}

func dataCenterKeys() []string {
	out := make([]string, 0, len(dataCenters))
	for k := range dataCenters {
		out = append(out, k)
	}
	// A small, stable order for the error message.
	for i := 0; i < len(out); i++ {
		for j := i + 1; j < len(out); j++ {
			if out[j] < out[i] {
				out[i], out[j] = out[j], out[i]
			}
		}
	}
	return out
}

var orgIDRe = regexp.MustCompile(`^[0-9]{4,20}$`)

// domainRe matches a registrable name: at least two labels of letters, digits
// and hyphens, with a letters-only top level. Punycode (xn--) is allowed.
var domainRe = regexp.MustCompile(`^([a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?\.)+[a-z]{2,63}$`)

// NormalizeDomain lower-cases a name and rejects one that is not registrable,
// so a typo fails before a proposal exists rather than after an approval.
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

// NormalizeAddress lower-cases an email address and rejects one that is not on
// the given domain.
func NormalizeAddress(address, domain string) (string, error) {
	addr := strings.ToLower(strings.TrimSpace(address))
	if !strings.Contains(addr, "@") || strings.ContainsAny(addr, " \t\r\n") {
		return "", fmt.Errorf("%s is not an email address", address)
	}
	if domain != "" && !strings.HasSuffix(addr, "@"+strings.ToLower(strings.TrimSuffix(domain, "."))) {
		return "", fmt.Errorf("%s is not on %s", address, domain)
	}
	return addr, nil
}

// Credential is the secret half of a connection: the OAuth client secret and
// the refresh token. It is stored as SecretRec.Value and is gateway-only.
type Credential struct {
	ClientSecret string `json:"clientSecret"`
	RefreshToken string `json:"refreshToken"`
}

// EncodeCredential serializes the secret half for storage.
func EncodeCredential(c Credential) (string, error) {
	b, err := json.Marshal(c)
	return string(b), err
}

// DecodeCredential reads the secret half, rejecting an incomplete one.
func DecodeCredential(plain string) (Credential, error) {
	var c Credential
	if err := json.Unmarshal([]byte(plain), &c); err != nil {
		return c, fmt.Errorf("invalid Zoho Mail credential")
	}
	if strings.TrimSpace(c.ClientSecret) == "" || strings.TrimSpace(c.RefreshToken) == "" {
		return c, fmt.Errorf("invalid Zoho Mail credential")
	}
	return c, nil
}

// Bundle is the sealed form of a connection that travels between gateways: the
// Config, the OAuth credential, and the worker scope.
type Bundle struct {
	Version    int        `json:"version"`
	Config     Config     `json:"config"`
	Credential Credential `json:"credential"`
	Workers    []string   `json:"workers,omitempty"`
}

// Encode serializes a connection for publication.
func Encode(c Config, cred Credential, workers []string) (string, error) {
	b, err := json.Marshal(Bundle{Version: 1, Config: c, Credential: cred, Workers: workers})
	return string(b), err
}

// Decode reads a published connection and normalizes its config.
func Decode(plain string) (Bundle, error) {
	var b Bundle
	if err := json.Unmarshal([]byte(plain), &b); err != nil {
		return b, fmt.Errorf("invalid Zoho Mail connection bundle")
	}
	if b.Version != 1 || strings.TrimSpace(b.Credential.ClientSecret) == "" || strings.TrimSpace(b.Credential.RefreshToken) == "" {
		return b, fmt.Errorf("invalid Zoho Mail connection bundle")
	}
	c, err := b.Config.Normalize()
	b.Config = c
	return b, err
}

// Package cloudflare is a pinned client for the Cloudflare API v4.
//
// A Cloudflare connection is a gateway secret whose Value is an API token;
// everything else lives in Config so the token is never copied into the record.
// The package contacts only api.cloudflare.com, never follows redirects, and
// never returns the token or a response body verbatim in an error.
//
// A connection also carries an explicit list of the operations it permits. That
// list is enforcement, not a hint: an operation the connection does not grant
// cannot even be proposed, whatever the token itself would allow. Reads are
// always permitted, so a connection with no grants is a read-only connection.
package cloudflare

import (
	"fmt"
	"regexp"
	"strings"
	"time"
)

// Kind identifies a Cloudflare connection secret.
const Kind = "cloudflare"

// Operations are the actions a connection can be granted. Read is always
// permitted and is listed only so the dashboard can show the full vocabulary.
const (
	OpRead           = "read"
	OpR2BucketCreate = "r2BucketCreate"
	OpZoneCreate     = "zoneCreate"
	OpDNSWrite       = "dnsWrite"
	OpTokenCreate    = "tokenCreate"
	OpDomainRegister = "domainRegister"
)

// Operations is the complete vocabulary, in the order the dashboard offers it.
var Operations = []string{OpRead, OpR2BucketCreate, OpZoneCreate, OpDNSWrite, OpTokenCreate, OpDomainRegister}

// apiBase is the only origin this client ever calls.
const apiBase = "https://api.cloudflare.com/client/v4"

// accountID is a Cloudflare account id: 32 hexadecimal characters, as shown in
// the dashboard URL and the account's overview page.
var accountIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Config is the non-secret half of a connection. The API token is the secret's
// Value and never appears here.
type Config struct {
	// AccountID binds the connection to exactly one Cloudflare account. Every
	// API path is built from it, so no tool can name a different account.
	AccountID string `json:"accountId"`
	// Allow lists the mutations this connection permits. A mutation that is not
	// listed is refused before a proposal exists. Reads are always allowed.
	Allow []string `json:"allow,omitempty"`
	// Registrant is the contact Cloudflare uses for a registration. It is
	// optional: without it Cloudflare falls back to the account's default
	// address book entry. It never leaves this record.
	Registrant *Contact `json:"registrant,omitempty"`
	// MaxPriceUSD caps what one registration may cost. Zero disables buying a
	// domain on this connection.
	MaxPriceUSD float64 `json:"maxPriceUsd,omitempty"`
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
}

// Contact is the registrant profile Cloudflare accepts for a registration.
// Cloudflare takes the name as one field, unlike Namecheap, so there is no
// first/last split here. The profile is stored on the connection and never
// copied into a proposal, a card, or a handoff.
type Contact struct {
	Name         string `json:"name"`
	Organization string `json:"organization,omitempty"`
	Street       string `json:"street"`
	City         string `json:"city"`
	State        string `json:"state"`
	PostalCode   string `json:"postalCode"`
	Country      string `json:"country"`
	Phone        string `json:"phone"`
	Email        string `json:"email"`
}

// Validate rejects a profile Cloudflare would refuse, before a human is asked
// to approve anything.
func (c Contact) Validate() error {
	for _, field := range []struct {
		name  string
		value string
	}{
		{"registrant name", c.Name},
		{"street address", c.Street},
		{"city", c.City},
		{"state or province", c.State},
		{"postal code", c.PostalCode},
		{"country", c.Country},
		{"phone", c.Phone},
		{"email", c.Email},
	} {
		if strings.TrimSpace(field.value) == "" {
			return fmt.Errorf("the registrant %s is required", field.name)
		}
	}
	if !countryRe.MatchString(c.Country) {
		return fmt.Errorf("the registrant country must be a two-letter ISO code")
	}
	if !phoneRe.MatchString(c.Phone) {
		return fmt.Errorf("the registrant phone must be in international format, for example +1.5555555555")
	}
	if !strings.Contains(c.Email, "@") {
		return fmt.Errorf("the registrant email must be an address")
	}
	return nil
}

// CountryCode is the upper-case country code Cloudflare expects.
func (c Contact) CountryCode() string { return strings.ToUpper(strings.TrimSpace(c.Country)) }

// Normalize validates the configuration without contacting Cloudflare. An
// unknown operation name is an error rather than a silent no-op: a typo would
// otherwise disable a grant the operator believed they had made.
func (c Config) Normalize() (Config, error) {
	c.AccountID = strings.ToLower(strings.TrimSpace(c.AccountID))
	if !accountIDRe.MatchString(c.AccountID) {
		return c, fmt.Errorf("account id must be the 32-character hexadecimal id Cloudflare shows for the account")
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
	if c.MaxPriceUSD < 0 {
		return c, fmt.Errorf("the registration price limit cannot be negative")
	}
	if c.Registrant != nil {
		if err := c.Registrant.Validate(); err != nil {
			return c, err
		}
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

// Endpoint returns the API origin this configuration pins to.
func (c Config) Endpoint() string { return apiBase }

// AllowedHost is the address the gateway itself calls for this connection. It is
// not a substitution rule: a Cloudflare token is gateway-only, so no worker
// request ever carries it and there is nothing for a rule to permit.
func (c Config) AllowedHost() string { return "api.cloudflare.com" }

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

// RegisterTimeout bounds the one call that can wait on a registry.
const RegisterTimeout = 2 * time.Minute

// countryRe matches the two-letter code Cloudflare expects.
var countryRe = regexp.MustCompile(`^[A-Za-z]{2}$`)

// phoneRe matches the international format Cloudflare documents,
// "+<country code>.<number>".
var phoneRe = regexp.MustCompile(`^\+\d{1,3}\.\d{5,15}$`)

// zoneIDRe matches a Cloudflare zone id, which is what every DNS path is built
// from.
var zoneIDRe = regexp.MustCompile(`^[0-9a-f]{32}$`)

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

// ValidateYears rejects a registration term Cloudflare would refuse.
func ValidateYears(years int) error {
	if years < 1 || years > 10 {
		return fmt.Errorf("years must be between 1 and 10")
	}
	return nil
}

// ValidateZoneID rejects anything that is not a Cloudflare zone id. It is
// checked before a path is built, so a value from a proposal cannot steer the
// request at another zone.
func ValidateZoneID(id string) error {
	if !zoneIDRe.MatchString(strings.ToLower(strings.TrimSpace(id))) {
		return fmt.Errorf("zone id must be the 32-character hexadecimal id Cloudflare shows for the zone")
	}
	return nil
}

// bucketNameRe is R2's bucket naming rule: 3 to 63 characters of lowercase
// letters, digits and hyphens, beginning and ending with a letter or digit.
var bucketNameRe = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{1,61}[a-z0-9]$`)

// ipLikeRe matches a dotted-quad string, which R2 refuses as a bucket name
// because it would be ambiguous with an address.
var ipLikeRe = regexp.MustCompile(`^\d{1,3}(\.\d{1,3}){3}$`)

// ValidateBucketName rejects a name R2 would refuse. It does not contact
// Cloudflare: it catches the mistake before a human is asked to approve it.
func ValidateBucketName(name string) error {
	if name != strings.TrimSpace(name) || name == "" {
		return fmt.Errorf("bucket name is required")
	}
	if len(name) < 3 || len(name) > 63 {
		return fmt.Errorf("bucket name must be between 3 and 63 characters")
	}
	if !bucketNameRe.MatchString(name) {
		return fmt.Errorf("bucket name must use lowercase letters, digits and hyphens, and begin and end with a letter or digit")
	}
	if strings.Contains(name, "--") {
		return fmt.Errorf("bucket name must not contain consecutive hyphens")
	}
	if ipLikeRe.MatchString(name) {
		return fmt.Errorf("bucket name must not look like an IP address")
	}
	return nil
}

// locations are the R2 location hints this client will send. An empty value
// means Cloudflare chooses, which is also what "auto" asks for.
var locations = map[string]bool{
	"auto": true, "wnam": true, "enam": true, "weur": true,
	"eeur": true, "apac": true, "oc": true,
}

// ValidateLocation rejects a location hint R2 does not recognise. An unknown
// hint would otherwise fail the whole create after a human approved it.
func ValidateLocation(location string) error {
	loc := strings.ToLower(strings.TrimSpace(location))
	if loc == "" || locations[loc] {
		return nil
	}
	return fmt.Errorf("location must be one of auto, wnam, enam, weur, eeur, apac, oc")
}

// NormalizeLocation maps an empty hint to "auto" for storage and display.
func NormalizeLocation(location string) string {
	loc := strings.ToLower(strings.TrimSpace(location))
	if loc == "" {
		return "auto"
	}
	return loc
}

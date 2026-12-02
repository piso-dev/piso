// Package namecheap is a pinned client for the Namecheap XML API.
//
// A Namecheap connection is a gateway secret whose Value is the API key;
// everything else lives in Config so the key is never copied into the record.
// The key is gateway-only: it is never substituted into worker traffic and no
// placeholder or environment key is minted for it. Workers reach Namecheap
// through the tools in the MCP registry, and a DNS write is proposed and then
// approved by a human.
// The package never contacts anything but the two documented API endpoints,
// never follows redirects, and never returns the key or a response body
// verbatim in an error.
//
// DNS records are edited by replacing the complete host list: Namecheap's
// setHosts is not incremental. Callers must therefore read the live set, apply
// a diff in memory, and pin the read against a concurrent edit — see
// Revision.
package namecheap

import (
	"fmt"
	"net"
	"strings"
	"time"
)

// Kind identifies a Namecheap connection secret.
const Kind = "namecheap"

// Capabilities are operator-provided intent hints, exactly like gitaccess
// hints. Only Namecheap authorizes an operation; a hint is never enforcement.
var Capabilities = []string{"read", "dnsWrite", "nameservers"}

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
	// Hints are operator-provided capability notes, unverified by piso.
	Hints map[string]string `json:"hints,omitempty"`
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
	return c, nil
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

// Timeout bounds one API call.
const Timeout = 30 * time.Second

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

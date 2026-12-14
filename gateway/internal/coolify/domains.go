package coolify

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
)

// ComposeDomain is one compose service's domain configuration. Domain is a
// comma-separated list of public URLs; Redirect is the per-service www/non-www
// setting, one of "www", "non-www", or "both".
type ComposeDomain struct {
	Domain   string `json:"domain"`
	Redirect string `json:"redirect,omitempty"`
}

// ComposeDomainsView is the live per-service domain map of a docker-compose
// application. Services holds the compose service names when the API returned
// the raw document; it is nil when the token cannot read it. Revision changes
// whenever a domain, redirect, or service name changes, so a proposal can pin
// the exact map it reviewed.
type ComposeDomainsView struct {
	Domains  map[string]ComposeDomain
	Services []string
	Revision string
}

// GetComposeDomains reads one application's per-service domain map. Coolify
// stores docker_compose_domains as a JSON string, but the API also returns it
// as an object or an array of entries depending on version, so the decode
// accepts all three.
func GetComposeDomains(ctx context.Context, client *http.Client, cfg Config, token, uuid string) (ComposeDomainsView, error) {
	seg, err := safeSegment(uuid)
	if err != nil {
		return ComposeDomainsView{}, err
	}
	var wire struct {
		UUID                 string          `json:"uuid"`
		UpdatedAt            string          `json:"updated_at"`
		DockerComposeRaw     string          `json:"docker_compose_raw"`
		DockerComposeDomains json.RawMessage `json:"docker_compose_domains"`
	}
	if err := call(ctx, client, cfg, token, http.MethodGet, "/applications/"+seg, nil, &wire); err != nil {
		return ComposeDomainsView{}, err
	}
	domains, err := decodeComposeDomains(wire.DockerComposeDomains)
	if err != nil {
		return ComposeDomainsView{}, err
	}
	return ComposeDomainsView{
		Domains:  domains,
		Services: ComposeServiceNames(wire.DockerComposeRaw),
		Revision: domainsRevision(wire.UUID, wire.UpdatedAt, domains),
	}, nil
}

// SetComposeDomains writes the full per-service domain map. Coolify's
// docker_compose_domains field replaces the whole map, so the caller supplies
// the resulting map, not a partial update. A non-empty baseRevision is fenced:
// the live map is read first and a mismatch returns ErrRevisionConflict rather
// than overwriting a change nobody reviewed. force maps to Coolify's
// force_domain_override, which is only needed when a hostname is already used
// by another resource.
func SetComposeDomains(ctx context.Context, client *http.Client, cfg Config, token, uuid, baseRevision string, domains map[string]ComposeDomain, force bool) error {
	seg, err := safeSegment(uuid)
	if err != nil {
		return err
	}
	if strings.TrimSpace(baseRevision) != "" {
		live, err := GetComposeDomains(ctx, client, cfg, token, uuid)
		if err != nil {
			return err
		}
		if live.Revision != baseRevision {
			return ErrRevisionConflict
		}
	}
	names := make([]string, 0, len(domains))
	for name := range domains {
		names = append(names, name)
	}
	sort.Strings(names)
	type entry struct {
		Name     string `json:"name"`
		Domain   string `json:"domain"`
		Redirect string `json:"redirect,omitempty"`
	}
	entries := make([]entry, 0, len(names))
	for _, name := range names {
		d := domains[name]
		// A service with no domain is expressed by omitting its map entry, so
		// an empty value is skipped rather than sent as an invalid URL.
		if strings.TrimSpace(d.Domain) == "" {
			continue
		}
		entries = append(entries, entry{
			Name:     name,
			Domain:   strings.TrimSpace(d.Domain),
			Redirect: strings.TrimSpace(d.Redirect),
		})
	}
	body := map[string]any{"docker_compose_domains": entries}
	if force {
		body["force_domain_override"] = true
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return fmt.Errorf("invalid compose domains request")
	}
	_, err = request(ctx, client, cfg, token, http.MethodPatch, "/applications/"+seg, nil, raw)
	return err
}

// ValidDomainURL reports whether s is a public URL Coolify will accept as a
// service domain. The scheme must be http or https and a host must be present;
// an internal container port may follow the host, and a path is allowed.
func ValidDomainURL(s string) bool {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\r\n,") {
		return false
	}
	u, err := url.Parse(s)
	if err != nil {
		return false
	}
	if u.Scheme != "http" && u.Scheme != "https" {
		return false
	}
	return strings.TrimSpace(u.Host) != ""
}

// decodeComposeDomains accepts the three shapes the field can arrive in: the
// stored JSON string, an object keyed by service name, or an array of
// {name, domain, redirect} entries.
func decodeComposeDomains(raw json.RawMessage) (map[string]ComposeDomain, error) {
	body := bytes.TrimSpace(raw)
	if len(body) == 0 || bytes.Equal(body, []byte("null")) {
		return map[string]ComposeDomain{}, nil
	}
	if body[0] == '"' {
		var s string
		if err := json.Unmarshal(body, &s); err != nil {
			return nil, fmt.Errorf("docker_compose_domains was not a JSON string")
		}
		body = bytes.TrimSpace([]byte(s))
		if len(body) == 0 || bytes.Equal(body, []byte("null")) {
			return map[string]ComposeDomain{}, nil
		}
	}
	switch body[0] {
	case '{':
		out := map[string]ComposeDomain{}
		if err := json.Unmarshal(body, &out); err != nil {
			return nil, fmt.Errorf("docker_compose_domains was not a service map")
		}
		return out, nil
	case '[':
		var arr []struct {
			Name     string `json:"name"`
			Domain   string `json:"domain"`
			Redirect string `json:"redirect"`
		}
		if err := json.Unmarshal(body, &arr); err != nil {
			return nil, fmt.Errorf("docker_compose_domains was not a service list")
		}
		out := map[string]ComposeDomain{}
		for _, e := range arr {
			name := strings.TrimSpace(e.Name)
			if name == "" {
				continue
			}
			out[name] = ComposeDomain{Domain: e.Domain, Redirect: e.Redirect}
		}
		return out, nil
	default:
		return nil, fmt.Errorf("docker_compose_domains was not a service map")
	}
}

// domainsRevision hashes the application identity, its update time, and the
// canonical domain map, so a domains-only change moves the revision.
func domainsRevision(uuid, updatedAt string, domains map[string]ComposeDomain) string {
	names := make([]string, 0, len(domains))
	for name := range domains {
		names = append(names, name)
	}
	sort.Strings(names)
	h := sha256.New()
	for _, part := range []string{uuid, updatedAt} {
		h.Write([]byte(strings.TrimSpace(part)))
		h.Write([]byte{'\n'})
	}
	for _, name := range names {
		d := domains[name]
		h.Write([]byte(name))
		h.Write([]byte{'\n'})
		h.Write([]byte(strings.TrimSpace(d.Domain)))
		h.Write([]byte{'\n'})
		h.Write([]byte(strings.TrimSpace(d.Redirect)))
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))
}

// ComposeServiceNames returns the top-level keys under services: in a compose
// document. It is a shallow scan, not a YAML parse: piso carries no YAML
// engine. It reads the first indentation level after a top-level services: key
// and stops at the next top-level key. A document it cannot read yields no
// names, which callers treat as "unknown", not "no services".
func ComposeServiceNames(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	lines := strings.Split(raw, "\n")
	start := -1
	for i, line := range lines {
		if leadingIndent(line) == 0 && strings.TrimRight(stripComment(line), " \t") == "services:" {
			start = i
			break
		}
	}
	if start < 0 {
		return nil
	}
	base := -1
	out := []string{}
	for _, line := range lines[start+1:] {
		if strings.TrimSpace(line) == "" || strings.HasPrefix(strings.TrimSpace(line), "#") {
			continue
		}
		indent := leadingIndent(line)
		if indent == 0 {
			break
		}
		if base < 0 {
			base = indent
		}
		if indent < base {
			break
		}
		if indent > base {
			continue
		}
		if name := composeServiceKey(line); name != "" {
			out = append(out, name)
		}
	}
	return out
}

func leadingIndent(line string) int {
	n := 0
	for _, r := range line {
		if r == ' ' {
			n++
			continue
		}
		if r == '\t' {
			n += 2
			continue
		}
		break
	}
	return n
}

func stripComment(line string) string {
	if i := strings.IndexByte(line, '#'); i >= 0 {
		return line[:i]
	}
	return line
}

// composeServiceKey reads the key from a "name:" service line. A list item or
// a line with no key is not a service.
func composeServiceKey(line string) string {
	s := strings.TrimSpace(line)
	if s == "" || strings.HasPrefix(s, "- ") {
		return ""
	}
	i := strings.IndexByte(s, ':')
	if i <= 0 {
		return ""
	}
	name := strings.TrimSpace(s[:i])
	if name == "" || strings.ContainsAny(name, "{}[]") {
		return ""
	}
	return name
}

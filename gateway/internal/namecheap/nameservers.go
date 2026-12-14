package namecheap

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
)

// ErrNameserverRevisionConflict means the live nameserver list changed since it
// was read. The write is refused rather than replacing a list nobody reviewed.
var ErrNameserverRevisionConflict = errors.New("nameservers changed since they were read")

// NameserverSet is a domain's delegation: the nameservers the registry points
// at, and whether Namecheap's own DNS is in use.
type NameserverSet struct {
	Domain      string   `json:"domain"`
	Nameservers []string `json:"nameservers"`
	UsingOurDNS bool     `json:"usingOurDNS"`
	// Revision identifies this exact list. A change pins it, and a later change
	// is refused if the live list moved.
	Revision string `json:"revision"`
}

// nameserverRe matches a nameserver hostname: at least two lowercase labels.
var nameserverRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)

// ValidateNameservers rejects a delegation Namecheap would refuse.
func ValidateNameservers(nameservers []string) error {
	if len(nameservers) < 2 || len(nameservers) > 12 {
		return fmt.Errorf("between 2 and 12 nameservers are required")
	}
	seen := map[string]bool{}
	for _, ns := range nameservers {
		ns = strings.ToLower(strings.TrimSpace(ns))
		if !nameserverRe.MatchString(ns) {
			return fmt.Errorf("%q is not a nameserver hostname", ns)
		}
		if seen[ns] {
			return fmt.Errorf("%s is listed more than once", ns)
		}
		seen[ns] = true
	}
	return nil
}

// NameserverRevision is a short digest of a nameserver list. Order and case do
// not change it.
func NameserverRevision(nameservers []string) string {
	lines := make([]string, 0, len(nameservers))
	for _, ns := range nameservers {
		lines = append(lines, strings.ToLower(strings.TrimSpace(ns)))
	}
	sort.Strings(lines)
	sum := sha256.Sum256([]byte(strings.Join(lines, "\n")))
	return hex.EncodeToString(sum[:])[:16]
}

// GetNameservers reads a domain's current delegation.
func GetNameservers(ctx context.Context, client *http.Client, cfg Config, apiKey, domain string) (NameserverSet, error) {
	sld, tld, err := SplitDomain(domain)
	if err != nil {
		return NameserverSet{}, err
	}
	resp, err := call(ctx, client, cfg, apiKey, "namecheap.domains.dns.getList", url.Values{
		"SLD": {sld},
		"TLD": {tld},
	})
	if err != nil {
		return NameserverSet{}, err
	}
	set := NameserverSet{
		Domain:      strings.ToLower(strings.TrimSpace(resp.GetList.Domain)),
		UsingOurDNS: truthy(resp.GetList.UsingOurDNS),
		Nameservers: make([]string, 0, len(resp.GetList.Nameservers)),
	}
	if set.Domain == "" {
		set.Domain = strings.ToLower(strings.TrimSpace(domain))
	}
	for _, ns := range resp.GetList.Nameservers {
		name := strings.ToLower(strings.TrimSpace(ns.Name))
		if name != "" {
			set.Nameservers = append(set.Nameservers, name)
		}
	}
	set.Revision = NameserverRevision(set.Nameservers)
	return set, nil
}

// SetCustomNameservers points a domain at the given nameservers. The write is
// refused if the live list moved since baseRevision was read.
func SetCustomNameservers(ctx context.Context, client *http.Client, cfg Config, apiKey, domain, baseRevision string, nameservers []string) (NameserverSet, error) {
	if err := ValidateNameservers(nameservers); err != nil {
		return NameserverSet{}, err
	}
	return setNameservers(ctx, client, cfg, apiKey, domain, baseRevision, nameservers, false)
}

// SetDefaultNameservers reverts a domain to Namecheap's own DNS servers. It is
// high-impact for a domain delegated elsewhere, so it is a separate mode.
func SetDefaultNameservers(ctx context.Context, client *http.Client, cfg Config, apiKey, domain, baseRevision string) (NameserverSet, error) {
	return setNameservers(ctx, client, cfg, apiKey, domain, baseRevision, nil, true)
}

func setNameservers(ctx context.Context, client *http.Client, cfg Config, apiKey, domain, baseRevision string, nameservers []string, useDefault bool) (NameserverSet, error) {
	live, err := GetNameservers(ctx, client, cfg, apiKey, domain)
	if err != nil {
		return NameserverSet{}, err
	}
	if baseRevision != "" && live.Revision != baseRevision {
		return NameserverSet{}, ErrNameserverRevisionConflict
	}
	if !useDefault {
		want := NameserverRevision(nameservers)
		if live.Revision == want {
			// Already there. Report the live set rather than issuing a write.
			return live, nil
		}
	}
	sld, tld, err := SplitDomain(domain)
	if err != nil {
		return NameserverSet{}, err
	}
	params := url.Values{"SLD": {sld}, "TLD": {tld}}
	command := "namecheap.domains.dns.setCustom"
	if useDefault {
		command = "namecheap.domains.dns.setDefault"
	} else {
		lower := make([]string, 0, len(nameservers))
		for _, ns := range nameservers {
			lower = append(lower, strings.ToLower(strings.TrimSpace(ns)))
		}
		params.Set("Nameservers", strings.Join(lower, ","))
	}
	resp, err := call(ctx, client, cfg, apiKey, command, params)
	if err != nil {
		return NameserverSet{}, err
	}
	ok := resp.SetCustom.IsSuccess
	if useDefault {
		ok = resp.SetDefault.IsSuccess
	}
	if !truthy(ok) {
		return NameserverSet{}, &APIError{Command: command, Message: "Namecheap did not report success"}
	}
	after, err := GetNameservers(ctx, client, cfg, apiKey, domain)
	if err != nil {
		return NameserverSet{}, fmt.Errorf("nameservers were set but could not be verified: %w", err)
	}
	// The registry may take time to publish the change, so a read-back that
	// still shows the old list is reported, not treated as a failure.
	return after, nil
}

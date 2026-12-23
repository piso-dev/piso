package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// coolifySetDomainsTarget is the pinned payload of a compose-domains change.
// Coolify's docker_compose_domains field replaces the whole per-service map, so
// the write is not incremental: the exact map a human approves is the map that
// gets written, and nothing else.
//
// The base revision is pinned at authoring time. If the live map changes before
// a human approves, execution is refused rather than applied on top of a map
// nobody reviewed.
//
// Changes is the per-service diff the expander computed from its read, kept so
// the card can show what changes. It is display-only: execution writes Domains.
type coolifySetDomainsTarget struct {
	ApplicationUUID string                           `json:"applicationUuid"`
	BaseRevision    string                           `json:"baseRevision"`
	Domains         map[string]coolify.ComposeDomain `json:"domains,omitempty"`
	Changes         []coolifyDomainDiff              `json:"changes,omitempty"`
	// Ops is the delta form: the caller names only the services that change and
	// the gateway reads the live map and applies them. It is exclusive with
	// Domains, and the authoring hook clears it.
	Ops   []coolifyDomainOp `json:"ops,omitempty"`
	Force bool              `json:"force,omitempty"`
}

// coolifyDomainOp is one change in a delta proposal. An op is one of:
//
//	set    - the service ends up with exactly these URLs. Domain may be a
//	         comma-separated list, matching what the Domains field stores.
//	add    - append one URL to the service, if it is not already present.
//	remove - drop one URL from the service; a remove that matches nothing is an
//	         error, because the map the worker believed it was changing moved.
//	rename - move every URL from service From to service To. The old key is
//	         dropped and To must not already carry domains, so a rename is a
//	         move and never a silent merge.
//
// Ops are applied in the order rename, remove, set, add, matching the DNS
// delta. A service no op names is preserved.
type coolifyDomainOp struct {
	Op       string `json:"op"`
	Service  string `json:"service"`
	Domain   string `json:"domain,omitempty"`
	Redirect string `json:"redirect,omitempty"`
	// From and To are the rename form: rename moves every URL from From to To.
	// They are exclusive with Service, Domain and Redirect.
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// coolifyDomainDiff is what changed for one service, for the approval card.
type coolifyDomainDiff struct {
	Service  string `json:"service"`
	Before   string `json:"before,omitempty"`
	After    string `json:"after,omitempty"`
	Redirect string `json:"redirect,omitempty"`
}

// coolifySetDomainsProvider edits a docker-compose application's per-service
// domains. It is inline: one PATCH is fast enough to run inside the approval
// request, and a human approval is always required, because the field replaces
// live routing for every service.
type coolifySetDomainsProvider struct{}

func (coolifySetDomainsProvider) Kind() string               { return ProviderCoolify }
func (coolifySetDomainsProvider) Action() string             { return ActionSetDomains }
func (coolifySetDomainsProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifySetDomainsProvider) Inline() bool               { return true }
func (coolifySetDomainsProvider) Automatic(SecretRec) bool   { return false }
func (coolifySetDomainsProvider) InProgressStatus() string   { return "applying" }
func (coolifySetDomainsProvider) SuccessStatus() string      { return "applied" }
func (coolifySetDomainsProvider) MaxDuration() time.Duration { return 0 }

func (coolifySetDomainsProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyDomainsTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	if len(t.Ops) > 0 {
		return validateCoolifyDomainOps(t.Ops)
	}
	if strings.TrimSpace(t.BaseRevision) == "" {
		return fmt.Errorf("a base revision is required; read the domains before proposing a change")
	}
	return validateCoolifyDomainMap(t.Domains)
}

func (coolifySetDomainsProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

func (p coolifySetDomainsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCoolifyDomainsTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	domains := t.Domains
	base := t.BaseRevision
	if len(t.Ops) > 0 {
		live, gerr := coolify.GetComposeDomains(ctx, client, cfg, secret.Value, t.ApplicationUUID)
		if gerr != nil {
			return nil, gerr
		}
		if base != "" && live.Revision != base {
			return nil, &ActionError{Retryable: false, Err: coolify.ErrRevisionConflict}
		}
		desired, _, aerr := applyCoolifyDomainOps(live.Domains, live.Services, t.Ops)
		if aerr != nil {
			return nil, &ActionError{Retryable: false, Err: aerr}
		}
		domains = desired
		base = live.Revision
	}
	if err := coolify.SetComposeDomains(ctx, client, cfg, secret.Value, t.ApplicationUUID, base, domains, t.Force); err != nil {
		return nil, &ActionError{Retryable: coolifyDomainsRetryable(err), Err: err}
	}
	return json.Marshal(coolifySetDomainsResult{
		ApplicationUUID: t.ApplicationUUID,
		Domains:         domains,
	})
}

// ExpandTarget turns a delta into the full service map at authoring time, so
// the pinned target and its base revision come from one read.
//
// A plan that routes a service it is about to create cannot be expanded yet:
// the application is named by a $step: reference that resolves only at execute.
// Reading now would look up the literal reference. The target is left as ops
// and Execute does the read-and-apply once the reference has resolved.
func (p coolifySetDomainsProvider) ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeCoolifyDomainsTarget(target)
	if err != nil {
		return nil, err
	}
	if len(t.Ops) == 0 {
		return target, nil
	}
	if isPlanReference(t.ApplicationUUID) {
		return target, nil
	}
	if secret.Kind != coolify.Kind || secret.Coolify == nil {
		return nil, fmt.Errorf("Coolify connection is unavailable")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	live, err := coolify.GetComposeDomains(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, err
	}
	desired, changes, err := applyCoolifyDomainOps(live.Domains, live.Services, t.Ops)
	if err != nil {
		return nil, err
	}
	t.Domains = desired
	t.BaseRevision = live.Revision
	t.Changes = changes
	t.Ops = nil
	return json.Marshal(t)
}

func init() { registerActionProvider(coolifySetDomainsProvider{}) }

type coolifySetDomainsResult struct {
	ApplicationUUID string                           `json:"applicationUuid"`
	Domains         map[string]coolify.ComposeDomain `json:"domains"`
}

func decodeCoolifyDomainsTarget(target json.RawMessage) (coolifySetDomainsTarget, error) {
	var t coolifySetDomainsTarget
	if len(target) == 0 {
		return t, fmt.Errorf("domains target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("domains target is unreadable")
	}
	return t, nil
}

// validateCoolifyDomainMap checks a full map without a live read.
func validateCoolifyDomainMap(domains map[string]coolify.ComposeDomain) error {
	names := make([]string, 0, len(domains))
	for name := range domains {
		names = append(names, name)
	}
	sort.Strings(names)
	for _, name := range names {
		d := domains[name]
		if strings.TrimSpace(name) == "" {
			return fmt.Errorf("a service name is required")
		}
		if err := validateDomainList(d.Domain); err != nil {
			return fmt.Errorf("service %s: %w", name, err)
		}
		if !validRedirect(d.Redirect) {
			return fmt.Errorf("service %s: redirect must be www, non-www, or both", name)
		}
	}
	return nil
}

// validateCoolifyDomainOps checks each op's shape without a live read.
func validateCoolifyDomainOps(ops []coolifyDomainOp) error {
	if len(ops) == 0 {
		return fmt.Errorf("at least one op is required")
	}
	if len(ops) > maxCoolifyDomainOps {
		return fmt.Errorf("too many ops")
	}
	for i, op := range ops {
		at := fmt.Sprintf("op %d", i+1)
		name := strings.ToLower(strings.TrimSpace(op.Op))
		switch name {
		case "add", "set", "remove":
		case "rename":
			if strings.TrimSpace(op.From) == "" || strings.TrimSpace(op.To) == "" {
				return fmt.Errorf("%s: rename needs from and to", at)
			}
			if strings.EqualFold(strings.TrimSpace(op.From), strings.TrimSpace(op.To)) {
				return fmt.Errorf("%s: rename from and to name the same service", at)
			}
			if strings.TrimSpace(op.Service) != "" || strings.TrimSpace(op.Domain) != "" || strings.TrimSpace(op.Redirect) != "" {
				return fmt.Errorf("%s: rename takes only from and to", at)
			}
			continue
		default:
			return fmt.Errorf("%s: op must be add, set, remove or rename", at)
		}
		if strings.TrimSpace(op.Service) == "" {
			return fmt.Errorf("%s: service is required", at)
		}
		if !validRedirect(op.Redirect) {
			return fmt.Errorf("%s: redirect must be www, non-www, or both", at)
		}
		switch name {
		case "set":
			if err := validateDomainList(op.Domain); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		default:
			if strings.Contains(op.Domain, ",") {
				return fmt.Errorf("%s: %s takes one URL; use set to replace the list", at, op.Op)
			}
			if err := validateDomainList(op.Domain); err != nil {
				return fmt.Errorf("%s: %w", at, err)
			}
		}
	}
	return nil
}

const maxCoolifyDomainOps = 200

func validRedirect(redirect string) bool {
	switch strings.TrimSpace(redirect) {
	case "", "www", "non-www", "both":
		return true
	}
	return false
}

// validateDomainList accepts a comma-separated list of URLs, the shape the
// Coolify Domains field stores.
func validateDomainList(list string) error {
	urls := splitDomains(list)
	if len(urls) == 0 {
		return fmt.Errorf("a domain is required")
	}
	for _, u := range urls {
		if !coolify.ValidDomainURL(u) {
			return fmt.Errorf("%q is not an http or https URL", u)
		}
	}
	return nil
}

// splitDomains trims a comma-separated domain list, dropping empty entries.
func splitDomains(list string) []string {
	out := []string{}
	for _, part := range strings.Split(list, ",") {
		if p := strings.TrimSpace(part); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func joinDomains(urls []string) string {
	return strings.Join(urls, ",")
}

// applyCoolifyDomainOps returns the map that results from applying ops to live,
// plus the per-service diff for the card. services are the compose service
// names from the raw document. An empty list means the API did not return the
// document: a service not already in the map is then taken on trust, because a
// plan commonly routes a service it created earlier in the same run. When the
// list is known, an unknown service is refused rather than silently dropped.
func applyCoolifyDomainOps(live map[string]coolify.ComposeDomain, services []string, ops []coolifyDomainOp) (map[string]coolify.ComposeDomain, []coolifyDomainDiff, error) {
	if err := validateCoolifyDomainOps(ops); err != nil {
		return nil, nil, err
	}
	out := make(map[string]coolify.ComposeDomain, len(live))
	for k, v := range live {
		out[k] = v
	}
	known := map[string]bool{}
	for name := range live {
		known[name] = true
	}
	for _, name := range services {
		known[name] = true
	}
	for _, op := range ops {
		if strings.ToLower(strings.TrimSpace(op.Op)) == "rename" {
			continue
		}
		if known[op.Service] {
			continue
		}
		if len(services) == 0 {
			// The API did not return the compose document, so the service list is
			// unknown. A plan that routes a service created earlier in the same
			// run lands here: trust the op rather than refuse a service that
			// exists. When the list is known, an unknown name is refused, because
			// Coolify would silently drop the entry.
			continue
		}
		return nil, nil, fmt.Errorf("service %s is not in this compose application", op.Service)
	}

	// rename: move every URL from one service key to another. The old key is
	// dropped and the new key must not already carry domains, so a rename is a
	// move and never a silent merge.
	for _, op := range ops {
		if strings.ToLower(strings.TrimSpace(op.Op)) != "rename" {
			continue
		}
		from := strings.TrimSpace(op.From)
		to := strings.TrimSpace(op.To)
		cur, ok := out[from]
		if !ok {
			return nil, nil, fmt.Errorf("rename %s: the service has no domains", from)
		}
		if _, exists := out[to]; exists {
			return nil, nil, fmt.Errorf("rename %s to %s: %s already has domains", from, to, to)
		}
		if len(services) > 0 && !known[to] {
			return nil, nil, fmt.Errorf("rename %s to %s: %s is not in this compose application", from, to, to)
		}
		out[to] = cur
		delete(out, from)
	}

	// remove: drop one URL; a remove that matches nothing is a mistake.
	for _, op := range ops {
		if strings.ToLower(strings.TrimSpace(op.Op)) != "remove" {
			continue
		}
		cur, ok := out[op.Service]
		if !ok {
			return nil, nil, fmt.Errorf("remove %s: the service has no domains", op.Service)
		}
		want := strings.TrimSpace(op.Domain)
		urls := splitDomains(cur.Domain)
		kept := make([]string, 0, len(urls))
		matched := false
		for _, u := range urls {
			if strings.EqualFold(u, want) {
				matched = true
				continue
			}
			kept = append(kept, u)
		}
		if !matched {
			return nil, nil, fmt.Errorf("remove %s %s: the service does not have that domain", op.Service, want)
		}
		if len(kept) == 0 {
			delete(out, op.Service)
			continue
		}
		out[op.Service] = coolify.ComposeDomain{Domain: joinDomains(kept), Redirect: cur.Redirect}
	}

	// set: replace the service's whole list.
	for _, op := range ops {
		if strings.ToLower(strings.TrimSpace(op.Op)) != "set" {
			continue
		}
		redirect := strings.TrimSpace(op.Redirect)
		if redirect == "" {
			if cur, ok := out[op.Service]; ok {
				redirect = cur.Redirect
			}
		}
		out[op.Service] = coolify.ComposeDomain{Domain: joinDomains(splitDomains(op.Domain)), Redirect: redirect}
	}

	// add: append one URL if it is not already there.
	for _, op := range ops {
		if strings.ToLower(strings.TrimSpace(op.Op)) != "add" {
			continue
		}
		want := strings.TrimSpace(op.Domain)
		cur := out[op.Service]
		urls := splitDomains(cur.Domain)
		present := false
		for _, u := range urls {
			if strings.EqualFold(u, want) {
				present = true
				break
			}
		}
		if !present {
			urls = append(urls, want)
		}
		redirect := strings.TrimSpace(op.Redirect)
		if redirect == "" {
			redirect = cur.Redirect
		}
		out[op.Service] = coolify.ComposeDomain{Domain: joinDomains(urls), Redirect: redirect}
	}

	if err := validateCoolifyDomainMap(out); err != nil {
		return nil, nil, err
	}
	return out, coolifyDomainDiffOf(live, out), nil
}

// coolifyDomainDiffOf reports every service whose domain list or redirect
// changed, in sorted order.
func coolifyDomainDiffOf(before, after map[string]coolify.ComposeDomain) []coolifyDomainDiff {
	names := map[string]bool{}
	for name := range before {
		names[name] = true
	}
	for name := range after {
		names[name] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	sort.Strings(sorted)
	out := []coolifyDomainDiff{}
	for _, name := range sorted {
		b, a := before[name], after[name]
		if b.Domain == a.Domain && b.Redirect == a.Redirect {
			continue
		}
		out = append(out, coolifyDomainDiff{
			Service:  name,
			Before:   b.Domain,
			After:    a.Domain,
			Redirect: a.Redirect,
		})
	}
	return out
}

// coolifyDomainsRetryable reports whether a failed domains write is worth
// retrying, using the shared Coolify write classification.
func coolifyDomainsRetryable(err error) bool {
	return coolifyWriteRetryable(err)
}

// coolifyWriteRetryable reports whether a failed write is worth retrying. A
// revision conflict or a Coolify validation/conflict response is not: the same
// payload would fail the same way. A transport or 5xx error is transient.
func coolifyWriteRetryable(err error) bool {
	if errors.Is(err, coolify.ErrRevisionConflict) {
		return false
	}
	var api *coolify.APIError
	if errors.As(err, &api) {
		return api.Status == 0 || api.Status >= 500
	}
	return true
}

package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

// registerNamecheap registers the Namecheap adapter's tools.
//
// Reading is direct. Writing is not: a DNS write replaces the zone's complete
// host list and cannot be undone, so it goes through the same durable proposal
// and dashboard approval that repository creation uses. A worker can propose a
// change and follow its decision; only the human control plane can apply it.
func (h *Handler) registerNamecheap() {
	h.Register(Tool{
		Name:        "namecheap_domains_list",
		Description: "List the domains reachable with the Namecheap connections assigned to this worker. Returns the domain, its expiry, lock and auto-renew state, and whether Namecheap is the DNS provider. A connection that fails is reported in errors with complete=false; the others are still listed. No API key is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolNamecheapDomainsList,
	})
	h.Register(Tool{
		Name:        "namecheap_dns_get",
		Description: "Read the live DNS host records for one domain from a Namecheap connection. Returns the records plus a revision hash identifying this exact set. A proposal pins that revision, so a zone that changes before a human approves is refused rather than overwritten. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "Registrable domain, for example example.com"},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection can reach the domain."},
			},
			"required":             []string{"domain"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDNSGet,
	})
	h.Register(Tool{
		Name:        "namecheap_dns_propose",
		Description: "Propose a delta change to a domain's DNS host records, for a human to approve in the dashboard. Send only the records that change (add, set, remove); the gateway reads the live zone, applies the ops, and stores the resulting full set, because Namecheap replaces the whole host list. If the zone changes before a human approves, the write is refused rather than applied over it. The reply lists the difference between the live set and the result. This does not write anything.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "Registrable domain, for example example.com"},
				"ops":          map[string]any{"type": "array", "description": "The changes to apply. Records no op names are preserved.", "items": opSchema()},
				"rationale":    map[string]any{"type": "string", "description": "Why the change is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection can reach the domain."},
			},
			"required":             []string{"domain", "ops", "rationale", "requestId"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDNSPropose,
	})
	h.Register(Tool{
		Name:        "namecheap_dns_status",
		Description: "Read the state of DNS changes this worker proposed: pending, applied, failed, or rejected, with the difference each one carries and any error. Pass id or requestId for one, or neither to list the worker's own proposals, newest first. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":        map[string]any{"type": "string", "description": "Proposal id returned by namecheap_dns_propose"},
				"requestId": map[string]any{"type": "string", "description": "The requestId the proposal was made with"},
			},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDNSStatus,
	})
	h.Register(Tool{
		Name:        "namecheap_domain_check",
		Description: "Check whether a domain can be registered through a Namecheap connection, and what one year of it costs this account. Returns availability, whether the name is premium, the quoted price, and whether the connection is allowed to buy it (a grant plus a price limit must both be present). Read-only: nothing is reserved or charged.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "The domain to check, for example example.com"},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection is assigned."},
			},
			"required":             []string{"domain"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDomainCheck,
	})
	h.Register(Tool{
		Name:        "namecheap_domain_propose",
		Description: "Propose registering a new domain, for a human to approve in the dashboard. Registration is billable and cannot be undone, so it always needs an approval, the connection must grant registrations, a registrant profile must be saved on the connection (it is never sent by the worker), and the quoted price must be within the connection's price limit. Confirm availability with namecheap_domain_check first. This does not buy anything.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "The domain to register, for example example.com"},
				"years":        map[string]any{"type": "integer", "description": "Registration term, 1 to 10 years. Defaults to 1."},
				"nameservers":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional nameservers to set at registration, for example Cloudflare's. Omit to use Namecheap's own DNS."},
				"whoisguard":   map[string]any{"type": "boolean", "description": "Request Namecheap's free WHOIS privacy where the extension allows it. Defaults to true."},
				"rationale":    map[string]any{"type": "string", "description": "Why the domain is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection is assigned."},
			},
			"required":             []string{"domain", "rationale", "requestId"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDomainPropose,
	})
	h.Register(Tool{
		Name:        "namecheap_domain_status",
		Description: "Read the state of domain registrations this worker proposed: proposed, registering, registered, failed, unknown, or rejected, with the pinned price and any error. Pass id or requestId for one, or neither to list the worker's own proposals, newest first. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":        map[string]any{"type": "string", "description": "Proposal id returned by namecheap_domain_propose"},
				"requestId": map[string]any{"type": "string", "description": "The requestId the proposal was made with"},
			},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDomainStatus,
	})
	h.Register(Tool{
		Name:        "namecheap_nameservers_get",
		Description: "Read a domain's current delegation: the nameservers the registry points at, whether Namecheap's own DNS is in use, and a revision identifying this exact list. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "Registrable domain, for example example.com"},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection can reach the domain."},
			},
			"required":             []string{"domain"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapNameserversGet,
	})
	h.Register(Tool{
		Name:        "namecheap_nameservers_propose",
		Description: "Propose a change to a domain's delegation, for a human to approve in the dashboard. mode custom sets the nameservers (2 to 12); mode default reverts to Namecheap's own DNS. The gateway reads the live nameservers and pins them, so a delegation that changes before approval is refused rather than overwritten. This does not write anything; use namecheap_nameservers_status to follow the decision.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "Registrable domain, for example example.com"},
				"mode":         map[string]any{"type": "string", "enum": []string{"custom", "default"}, "description": "custom sets nameservers; default reverts to Namecheap DNS."},
				"nameservers":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "The nameserver hostnames. Required for mode custom."},
				"rationale":    map[string]any{"type": "string", "description": "Why the change is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection can reach the domain."},
			},
			"required":             []string{"domain", "mode", "rationale", "requestId"},
			"additionalProperties": false,
		},
		Write: true, Call: h.toolNamecheapNameserversPropose,
	})
	h.Register(Tool{
		Name:        "namecheap_nameservers_status",
		Description: "Read the state of nameserver changes this worker proposed: pending, applied, failed, rejected, or unknown, with the read-back delegation and any error. Pass id or requestId for one, or neither to list the worker's own proposals, newest first. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":        map[string]any{"type": "string", "description": "Proposal id returned by namecheap_nameservers_propose"},
				"requestId": map[string]any{"type": "string", "description": "The requestId the proposal was made with"},
			},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapNameserversStatus,
	})
}

// opSchema is one delta operation. The gateway turns a list of these into the
// full record set it stores, so a worker never resends the whole zone.
func opSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"op":      map[string]any{"type": "string", "enum": []string{"add", "set", "remove"}},
			"name":    map[string]any{"type": "string", "description": "Host name: @ for the root, otherwise the label Namecheap stores"},
			"type":    map[string]any{"type": "string", "description": "A, AAAA, ALIAS, CNAME, MX, TXT, NS, SRV, CAA, URL, URL301 or FRAME"},
			"address": map[string]any{"type": "string", "description": "The record value. For CAA and SRV, the full RDATA exactly as namecheap_dns_get returned it. Omit only for remove, to match any value at the name and type."},
			"mxPref":  map[string]any{"type": "integer", "description": "MX preference. Only meaningful for MX; defaults to 10."},
			"ttl":     map[string]any{"type": "integer", "description": "TTL in seconds. Defaults to 1800."},
		},
		"required":             []string{"op", "name", "type"},
		"additionalProperties": false,
	}
}

// NamecheapListing is the domains_list result: one entry per connection, so a
// domain reachable through two accounts is visible as the duplicate it is.
type NamecheapListing struct {
	Connections []NamecheapConnection `json:"connections"`
	Complete    bool                  `json:"complete"`
	Errors      []NamecheapError      `json:"errors"`
}

type NamecheapConnection struct {
	ConnectionID string             `json:"connectionId"`
	Name         string             `json:"name"`
	Domains      []namecheap.Domain `json:"domains"`
}

type NamecheapError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// namecheapConnections returns the Namecheap secrets this worker may use. A
// connection with no visible secret is not an error: it is simply not this
// worker's to see.
func (h *Handler) namecheapConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != namecheap.Kind || rec.Namecheap == nil {
			continue
		}
		// A gateway-only connection carries no worker-facing env material, so
		// SecretVisibleToWorker would reject it. Assignment is still what decides
		// which workers may use the connection.
		if !h.Store.SecretAssignedToWorker(rec, caller.Slug) {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func (h *Handler) toolNamecheapDomainsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "namecheap_domains_list takes no arguments"}
		}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	out := NamecheapListing{Complete: true, Connections: []NamecheapConnection{}, Errors: []NamecheapError{}}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	for _, rec := range h.namecheapConnections(caller) {
		cfg, err := rec.Namecheap.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, NamecheapError{rec.ID, err.Error()})
			continue
		}
		domains, err := namecheap.ListDomains(ctx, h.NamecheapHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, NamecheapError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, NamecheapConnection{ConnectionID: rec.ID, Name: rec.Name, Domains: domains})
	}
	return out, nil
}

func (h *Handler) toolNamecheapDNSGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string `json:"domain"`
		ConnectionID string `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	set, err := namecheap.GetHosts(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return set, nil
}

// namecheapConnectionFor resolves the connection to use. An explicit id must be
// one the worker can see; without one, exactly one connection must be visible,
// because guessing between two accounts could read the wrong zone.
func (h *Handler) namecheapConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.namecheapConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Namecheap connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeServer, Message: "no Namecheap connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Namecheap connection is assigned to this worker; pass connectionId"}
	}
}

// namecheapArgs decodes tool arguments strictly: an unknown field is a typo,
// and silently ignoring it would drop a domain or a connection id.
func namecheapArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Namecheap arguments"}
	}
	return nil
}

// NamecheapDNSProposal is the worker's view of a proposed DNS write. It carries
// the difference a reviewer will see, so a worker can tell the human what it is
// asking for without a second read.
type NamecheapDNSProposal struct {
	ID           string             `json:"id"`
	Status       string             `json:"status"`
	Domain       string             `json:"domain"`
	ConnectionID string             `json:"connectionId"`
	BaseRevision string             `json:"baseRevision"`
	Rationale    string             `json:"rationale"`
	Changes      []namecheap.Diff   `json:"changes"`
	Records      []namecheap.Record `json:"records"`
	Revision     int                `json:"revision"`
	Retryable    bool               `json:"retryable,omitempty"`
	Error        string             `json:"error,omitempty"`
	CreatedAt    time.Time          `json:"createdAt"`
	UpdatedAt    time.Time          `json:"updatedAt"`
}

func namecheapProposalView(r store.DNSChangeRec) NamecheapDNSProposal {
	changes := r.Changes
	if changes == nil {
		changes = []namecheap.Diff{}
	}
	records := r.Records
	if records == nil {
		records = []namecheap.Record{}
	}
	return NamecheapDNSProposal{ID: r.ID, Status: r.Status, Domain: r.Domain, ConnectionID: r.ConnectionID, BaseRevision: r.BaseRevision, Rationale: r.Rationale, Changes: changes, Records: records, Revision: r.Revision, Retryable: r.Retryable, Error: r.Error, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

func (h *Handler) toolNamecheapDNSPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string         `json:"domain"`
		Ops          []namecheap.Op `json:"ops"`
		Rationale    string         `json:"rationale"`
		RequestID    string         `json:"requestId"`
		ConnectionID string         `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	if len(in.Ops) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "at least one op is required; use add, set or remove"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if !cfg.Permits(namecheap.OpDNSWrite) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the Namecheap connection does not permit DNS writes"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	live, err := namecheap.GetHosts(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if namecheap.HasDDNS(live.Records) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the zone has a Dynamic DNS record; Namecheap's API cannot preserve it through a whole-set write, so manage this zone in the Namecheap UI"}
	}
	desired, changes, err := namecheap.ApplyOps(live.Records, in.Ops)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if namecheap.Revision(desired) == live.Revision {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the ops leave the zone unchanged; there is nothing to approve"}
	}
	proposal, _, err := h.Store.ProposeDNSChange(caller, in.RequestID, rec.ID, in.Domain, live.Revision, desired, changes, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return namecheapProposalView(proposal), nil
}

func (h *Handler) toolNamecheapDNSStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID        string `json:"id"`
		RequestID string `json:"requestId"`
	}
	if len(bytes.TrimSpace(args)) > 0 && !bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		if err := namecheapArgs(args, &in); err != nil {
			return nil, err
		}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	out := []NamecheapDNSProposal{}
	for _, r := range h.Store.DNSChanges() {
		// A proposal belongs to the worker that made it, or to whoever now holds
		// that worker's slug after a restart.
		if r.Worker != caller.Name && r.Slug != caller.Slug {
			continue
		}
		if in.ID != "" && r.ID != in.ID || in.RequestID != "" && r.RequestID != in.RequestID {
			continue
		}
		out = append(out, namecheapProposalView(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if in.ID != "" && len(out) == 0 || in.RequestID != "" && len(out) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no DNS change with that id belongs to this worker"}
	}
	return map[string]any{"changes": out}, nil
}

// NamecheapDomainCheck is the answer to "can I register this, and what will it
// cost". It reports the connection's verdict too, so a worker can tell a human
// exactly what is missing rather than guessing from a refused proposal.
type NamecheapDomainCheck struct {
	ConnectionID string           `json:"connectionId"`
	Domain       string           `json:"domain"`
	Available    bool             `json:"available"`
	Premium      bool             `json:"premium,omitempty"`
	PremiumPrice string           `json:"premiumPrice,omitempty"`
	Price        *namecheap.Price `json:"price,omitempty"`
	PriceAmount  float64          `json:"priceAmount,omitempty"`
	CanRegister  bool             `json:"canRegister"`
	MaxPrice     float64          `json:"maxPrice,omitempty"`
	Reason       string           `json:"reason,omitempty"`
}

func (h *Handler) toolNamecheapDomainCheck(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	in, rpcErr := h.namecheapReadArgs(args)
	if rpcErr != nil {
		return nil, rpcErr
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.connectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	out := NamecheapDomainCheck{ConnectionID: rec.ID, Domain: strings.ToLower(strings.TrimSpace(in.domain)), MaxPrice: cfg.MaxPriceUSD}
	// The connection's own verdict is reported whether or not the domain is
	// free: a missing grant or profile is the usual reason a human never sees
	// the proposal at all.
	switch {
	case !cfg.Permits(namecheap.OpRegister):
		out.Reason = "this Namecheap connection does not permit registrations"
	case cfg.Registrant == nil:
		out.Reason = "the Namecheap connection has no registrant profile"
	case cfg.MaxPriceUSD <= 0:
		out.Reason = "the Namecheap connection has no registration price limit, so registration is disabled"
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	live, err := namecheap.CheckDomains(ctx, h.NamecheapHTTPClient, cfg, rec.Value, []string{in.domain})
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if len(live) > 0 {
		out.Available = live[0].Available
		out.Premium = live[0].Premium
		out.PremiumPrice = live[0].PremiumPrice
		if !out.Available && out.Reason == "" {
			out.Reason = live[0].Description
			if strings.TrimSpace(out.Reason) == "" {
				out.Reason = "the domain is not available"
			}
		}
	}
	if !out.Available {
		return out, nil
	}
	price, err := namecheap.RegistrationPrice(ctx, h.NamecheapHTTPClient, cfg, rec.Value, tldOfDomain(in.domain))
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	out.Price = &price
	if amount, err := namecheap.RegistrationAmount(price); err == nil {
		out.PriceAmount = amount
		if out.Reason == "" && cfg.MaxPriceUSD > 0 && amount > cfg.MaxPriceUSD {
			out.Reason = "the quoted price is above this connection's limit"
		}
	}
	out.CanRegister = out.Reason == ""
	return out, nil
}

// NamecheapRegistrationProposal is the worker's view of a proposed
// registration. It carries the pinned price, never the registrant details.
type NamecheapRegistrationProposal struct {
	ID            string    `json:"id"`
	Status        string    `json:"status"`
	Domain        string    `json:"domain"`
	ConnectionID  string    `json:"connectionId"`
	Years         int       `json:"years"`
	Nameservers   []string  `json:"nameservers,omitempty"`
	Whoisguard    bool      `json:"whoisguard"`
	PriceAmount   string    `json:"priceAmount"`
	Price         float64   `json:"price"`
	PriceCurrency string    `json:"priceCurrency,omitempty"`
	Rationale     string    `json:"rationale"`
	Revision      int       `json:"revision"`
	Retryable     bool      `json:"retryable,omitempty"`
	Error         string    `json:"error,omitempty"`
	CreatedAt     time.Time `json:"createdAt"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

func namecheapRegistrationView(r store.DomainRegistrationRec) NamecheapRegistrationProposal {
	return NamecheapRegistrationProposal{
		ID: r.ID, Status: r.Status, Domain: r.Domain, ConnectionID: r.ConnectionID,
		Years: r.Years, Nameservers: r.Nameservers, Whoisguard: r.Whoisguard,
		PriceAmount: r.PriceAmount, Price: r.Price, PriceCurrency: r.PriceCurrency,
		Rationale: r.Rationale, Revision: r.Revision, Retryable: r.Retryable,
		Error: r.Error, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (h *Handler) toolNamecheapDomainPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string   `json:"domain"`
		Years        int      `json:"years"`
		Nameservers  []string `json:"nameservers"`
		Whoisguard   *bool    `json:"whoisguard"`
		Rationale    string   `json:"rationale"`
		RequestID    string   `json:"requestId"`
		ConnectionID string   `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" || strings.TrimSpace(in.RequestID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain and requestId are required"}
	}
	if in.Years == 0 {
		in.Years = 1
	}
	if in.Years < 1 || in.Years > 10 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "years must be between 1 and 10"}
	}
	whoisguard := true
	if in.Whoisguard != nil {
		whoisguard = *in.Whoisguard
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if !cfg.Permits(namecheap.OpRegister) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "this Namecheap connection does not permit registrations"}
	}
	if cfg.Registrant == nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the Namecheap connection has no registrant profile; add one on the connection before registering a domain"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	live, err := namecheap.CheckDomains(ctx, h.NamecheapHTTPClient, cfg, rec.Value, []string{in.Domain})
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if len(live) == 0 || !live[0].Available {
		return nil, &rpcError{Code: codeInvalidParams, Message: in.Domain + " is not available for registration"}
	}
	price, err := namecheap.RegistrationPrice(ctx, h.NamecheapHTTPClient, cfg, rec.Value, tldOfDomain(in.Domain))
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	proposal, _, err := h.Store.ProposeDomainRegistration(caller, in.RequestID, rec.ID, in.Domain, in.Years, in.Nameservers, whoisguard, price, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return namecheapRegistrationView(proposal), nil
}

func (h *Handler) toolNamecheapDomainStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID        string `json:"id"`
		RequestID string `json:"requestId"`
	}
	if len(bytes.TrimSpace(args)) > 0 && !bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		if err := namecheapArgs(args, &in); err != nil {
			return nil, err
		}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	out := []NamecheapRegistrationProposal{}
	for _, r := range h.Store.DomainRegistrations() {
		if r.Worker != caller.Name && r.Slug != caller.Slug {
			continue
		}
		if in.ID != "" && r.ID != in.ID || in.RequestID != "" && r.RequestID != in.RequestID {
			continue
		}
		out = append(out, namecheapRegistrationView(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if (in.ID != "" || in.RequestID != "") && len(out) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no registration with that id belongs to this worker"}
	}
	return map[string]any{"registrations": out}, nil
}

// namecheapReadArgs is the shared shape of a read that names one domain.
type namecheapReadArgsIn struct {
	domain       string
	connectionID string
}

func (h *Handler) namecheapReadArgs(raw json.RawMessage) (namecheapReadArgsIn, *rpcError) {
	var in struct {
		Domain       string `json:"domain"`
		ConnectionID string `json:"connectionId"`
	}
	if err := namecheapArgs(raw, &in); err != nil {
		return namecheapReadArgsIn{}, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return namecheapReadArgsIn{}, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	return namecheapReadArgsIn{domain: in.Domain, connectionID: in.ConnectionID}, nil
}

// tldOfDomain returns the last label, the product Namecheap quotes a price for.
func tldOfDomain(domain string) string {
	if _, tld, err := namecheap.SplitDomain(domain); err == nil {
		return tld
	}
	return domain
}

// NamecheapNameserverProposal is the worker's view of a delegation change.
type NamecheapNameserverProposal struct {
	ID           string                   `json:"id"`
	Status       string                   `json:"status"`
	ConnectionID string                   `json:"connectionId"`
	Domain       string                   `json:"domain"`
	Mode         string                   `json:"mode"`
	Nameservers  []string                 `json:"nameservers,omitempty"`
	BaseRevision string                   `json:"baseRevision"`
	Rationale    string                   `json:"rationale"`
	Revision     int                      `json:"revision"`
	Retryable    bool                     `json:"retryable,omitempty"`
	Error        string                   `json:"error,omitempty"`
	Result       *namecheap.NameserverSet `json:"result,omitempty"`
	CreatedAt    time.Time                `json:"createdAt"`
	UpdatedAt    time.Time                `json:"updatedAt"`
}

func namecheapNameserverView(r store.NameserverChangeRec) NamecheapNameserverProposal {
	nameservers := r.Nameservers
	if nameservers == nil {
		nameservers = []string{}
	}
	return NamecheapNameserverProposal{
		ID: r.ID, Status: r.Status, ConnectionID: r.ConnectionID, Domain: r.Domain,
		Mode: r.Mode, Nameservers: nameservers, BaseRevision: r.BaseRevision,
		Rationale: r.Rationale, Revision: r.Revision, Retryable: r.Retryable,
		Error: r.Error, Result: r.Result, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (h *Handler) toolNamecheapNameserversGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	in, rpcErr := h.namecheapReadArgs(args)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.connectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	set, err := namecheap.GetNameservers(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return set, nil
}

func (h *Handler) toolNamecheapNameserversPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string   `json:"domain"`
		Mode         string   `json:"mode"`
		Nameservers  []string `json:"nameservers"`
		Rationale    string   `json:"rationale"`
		RequestID    string   `json:"requestId"`
		ConnectionID string   `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	mode := strings.ToLower(strings.TrimSpace(in.Mode))
	if mode != "custom" && mode != "default" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "mode must be custom or default"}
	}
	if mode == "custom" && len(in.Nameservers) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "mode custom requires at least one nameserver"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	rec, rpcErr := h.namecheapConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Namecheap.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if !cfg.Permits(namecheap.OpNSWrite) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the Namecheap connection does not permit nameserver changes"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), namecheap.Timeout)
	defer cancel()
	// Read the live delegation and pin it, so the approval is of the list that
	// exists now and a later change is refused.
	live, err := namecheap.GetNameservers(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	proposal, _, err := h.Store.ProposeNameserverChange(caller, in.RequestID, rec.ID, in.Domain, mode, live.Revision, in.Nameservers, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return namecheapNameserverView(proposal), nil
}

func (h *Handler) toolNamecheapNameserversStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID        string `json:"id"`
		RequestID string `json:"requestId"`
	}
	if len(bytes.TrimSpace(args)) > 0 && !bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		if err := namecheapArgs(args, &in); err != nil {
			return nil, err
		}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Namecheap access unavailable"}
	}
	out := []NamecheapNameserverProposal{}
	for _, r := range h.Store.NameserverChanges() {
		if r.Worker != caller.Name && r.Slug != caller.Slug {
			continue
		}
		if in.ID != "" && r.ID != in.ID || in.RequestID != "" && r.RequestID != in.RequestID {
			continue
		}
		out = append(out, namecheapNameserverView(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if (in.ID != "" || in.RequestID != "") && len(out) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no nameserver change with that id belongs to this worker"}
	}
	return map[string]any{"changes": out}, nil
}

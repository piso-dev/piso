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
		Description: "Read the live DNS host records for one domain from a Namecheap connection. Returns the records plus a revision hash identifying this exact set. A later write must pass that revision back, so a record set that changed in between is refused instead of overwritten. Read-only.",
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
		Description: "Propose replacing a domain's complete DNS host record set, for a human to approve in the dashboard. Namecheap cannot add or edit a record on its own: the whole list is replaced, so send the exact set the zone should have, not a delta, and say what changed in rationale. Pass the revision from namecheap_dns_get as baseRevision; if the zone changed since you read it, the proposal is refused instead of overwriting the newer records. The reply lists the difference between the live set and yours. This does not write anything.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "Registrable domain, for example example.com"},
				"baseRevision": map[string]any{"type": "string", "description": "The revision returned by namecheap_dns_get, which you based the record set on"},
				"records":      map[string]any{"type": "array", "description": "The complete host record set the zone should have afterwards", "items": recordSchema()},
				"rationale":    map[string]any{"type": "string", "description": "Why the change is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Namecheap connection id. Required only when more than one connection can reach the domain."},
			},
			"required":             []string{"domain", "baseRevision", "records", "rationale", "requestId"},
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
}

func recordSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"name":    map[string]any{"type": "string", "description": "Host name: @ for the root, otherwise the label or fully qualified name Namecheap stores"},
			"type":    map[string]any{"type": "string", "description": "A, AAAA, CNAME, MX, TXT, NS, SRV, CAA, or URL"},
			"address": map[string]any{"type": "string", "description": "The record value: an address, a target, or the text of the record"},
			"mxPref":  map[string]any{"type": "integer", "description": "MX preference. Only meaningful for MX; defaults to 10."},
			"ttl":     map[string]any{"type": "integer", "description": "TTL in seconds. Defaults to 1800."},
		},
		"required":             []string{"name", "type", "address"},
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
		Domain       string             `json:"domain"`
		BaseRevision string             `json:"baseRevision"`
		Records      []namecheap.Record `json:"records"`
		Rationale    string             `json:"rationale"`
		RequestID    string             `json:"requestId"`
		ConnectionID string             `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" || strings.TrimSpace(in.BaseRevision) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain and baseRevision are required; read the zone with namecheap_dns_get first"}
	}
	if err := namecheap.ValidateRecords(in.Records); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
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
	live, err := namecheap.GetHosts(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if live.Revision != in.BaseRevision {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the zone changed since baseRevision was read; read it again and recompute the record set"}
	}
	if namecheap.Revision(in.Records) == live.Revision {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the record set is identical to the live zone; there is nothing to approve"}
	}
	changes := namecheap.Changes(live.Records, in.Records)
	proposal, _, err := h.Store.ProposeDNSChange(caller, in.RequestID, rec.ID, in.Domain, in.BaseRevision, in.Records, changes, in.Rationale)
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

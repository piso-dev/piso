package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/cloudflare"
	"piso/gateway/internal/store"
)

// registerCloudflare registers the Cloudflare adapter's tools.
//
// Reading is direct. Creating an R2 bucket is not: a bucket is billable, its
// name is unique across all of Cloudflare, and it cannot be renamed, so it goes
// through the same durable proposal and dashboard approval that repository
// creation uses. A worker can propose a bucket and follow its decision; only
// the human control plane can create it.
//
// There is no tool for deleting a bucket, an object, a zone or a DNS record,
// and none for account or token management. Those operations have no code path
// here, so no token scope, prompt, or leaked placeholder can reach them. A DNS
// proposal replaces the record set it was built from; it never deletes the
// zone's own NS or SOA records.
func (h *Handler) registerCloudflare() {
	h.Register(Tool{
		Name:        "cloudflare_zones_list",
		Description: "List the DNS zones reachable with the Cloudflare connections assigned to this worker. Shows each zone's name, status, whether it is paused, and the account it belongs to. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no API token is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCloudflareZonesList,
	})
	h.Register(Tool{
		Name:        "cloudflare_r2_buckets_list",
		Description: "List the R2 buckets in the Cloudflare accounts assigned to this worker, with each bucket's location and creation date. Read-only. A connection that fails is reported in errors with complete=false; the others are still listed.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolCloudflareBucketsList,
	})
	h.Register(Tool{
		Name:        "cloudflare_dns_get",
		Description: "Read one zone's DNS records and the revision of the full observed set, so a cloudflare/dns_records plan step can pin its baseRevision. Give zone (name) or zoneId. The returned records are the managed set, without the zone's own NS and SOA records, which a plan step neither names nor deletes. Read-only; no API token is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"zone":         map[string]any{"type": "string", "description": "Zone name, for example example.com."},
				"zoneId":       map[string]any{"type": "string", "description": "Zone id, from cloudflare_zones_list."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Cloudflare connection id. Required only when more than one is assigned to this worker."},
			},
			"additionalProperties": false,
		},
		Call: h.toolCloudflareDNSGet,
	})
	h.Register(Tool{
		Name:        "cloudflare_dns_propose",
		Description: "Propose a delta change to a zone's DNS records, for a human to approve in the dashboard. Send only the records that change (add, set, remove); the gateway reads the live zone, applies the ops, and stores the resulting managed set. If the zone changes before a human approves, the write is refused rather than applied over it. This does not write anything; use cloudflare_dns_status to follow the decision.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"zone":         map[string]any{"type": "string", "description": "Zone name, for example example.com."},
				"zoneId":       map[string]any{"type": "string", "description": "Zone id, from cloudflare_zones_list."},
				"ops":          map[string]any{"type": "array", "description": "The changes to apply. Records no op names are preserved.", "items": cloudflareOpSchema()},
				"rationale":    map[string]any{"type": "string", "description": "Why the change is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Cloudflare connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"ops", "rationale", "requestId"},
			"additionalProperties": false,
		},
		Call: h.toolCloudflareDNSPropose,
	})
	h.Register(Tool{
		Name:        "cloudflare_dns_status",
		Description: "Read the state of DNS changes this worker proposed: pending, applied, failed, rejected, or unknown, with the difference each one carries and any error. Pass id or requestId for one, or neither to list the worker's own proposals, newest first. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":        map[string]any{"type": "string", "description": "Proposal id returned by cloudflare_dns_propose"},
				"requestId": map[string]any{"type": "string", "description": "The requestId the proposal was made with"},
			},
			"additionalProperties": false,
		},
		Call: h.toolCloudflareDNSStatus,
	})
	// Cloudflare Registrar tools are out of this slice. A bucket is created
	// with the cloudflare/r2_bucket_create plan step; a DNS change with
	// cloudflare/dns_records.
}

// CloudflareZoneListing is the zones_list result: one entry per connection, so
// a zone reachable through two accounts is visible as the duplicate it is.
type CloudflareZoneListing struct {
	Connections []CloudflareZoneConnection `json:"connections"`
	Complete    bool                       `json:"complete"`
	Errors      []CloudflareError          `json:"errors"`
}

type CloudflareZoneConnection struct {
	ConnectionID string            `json:"connectionId"`
	Name         string            `json:"name"`
	AccountID    string            `json:"accountId"`
	Zones        []cloudflare.Zone `json:"zones"`
	TotalCount   int               `json:"totalCount"`
	Truncated    bool              `json:"truncated,omitempty"`
}

type CloudflareBucketListing struct {
	Connections []CloudflareBucketConnection `json:"connections"`
	Complete    bool                         `json:"complete"`
	Errors      []CloudflareError            `json:"errors"`
}

type CloudflareBucketConnection struct {
	ConnectionID string              `json:"connectionId"`
	Name         string              `json:"name"`
	AccountID    string              `json:"accountId"`
	Buckets      []cloudflare.Bucket `json:"buckets"`
	Truncated    bool                `json:"truncated,omitempty"`
}

type CloudflareError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// cloudflareConnections returns the Cloudflare secrets this worker may use. A
// connection with no visible secret is not an error: it is simply not this
// worker's to see.
func (h *Handler) cloudflareConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != cloudflare.Kind || rec.Cloudflare == nil {
			continue
		}
		if !h.Store.SecretAssignedToWorker(rec, caller.Slug) {
			continue
		}
		out = append(out, rec)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// cloudflareConnectionFor resolves the connection to use. An explicit id must
// be one the worker can see; without one, exactly one connection must be
// visible, because guessing between two accounts could reach the wrong one.
func (h *Handler) cloudflareConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.cloudflareConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Cloudflare connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeServer, Message: "no Cloudflare connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Cloudflare connection is assigned to this worker; pass connectionId"}
	}
}

// cloudflareArgs decodes tool arguments strictly: an unknown field is a typo,
// and silently ignoring it would drop a bucket name or a connection id.
func cloudflareArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Cloudflare arguments"}
	}
	return nil
}

func (h *Handler) toolCloudflareZonesList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "cloudflare_zones_list takes no arguments"}
		}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Cloudflare access unavailable"}
	}
	out := CloudflareZoneListing{Complete: true, Connections: []CloudflareZoneConnection{}, Errors: []CloudflareError{}}
	ctx, cancel := context.WithTimeout(context.Background(), cloudflare.Timeout)
	defer cancel()
	for _, rec := range h.cloudflareConnections(caller) {
		cfg, err := rec.Cloudflare.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		zones, err := cloudflare.ListZones(ctx, h.CloudflareHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, CloudflareZoneConnection{ConnectionID: rec.ID, Name: rec.Name, AccountID: cfg.AccountID, Zones: zones.Zones, TotalCount: zones.TotalCount, Truncated: zones.Truncated})
	}
	return out, nil
}

func (h *Handler) toolCloudflareBucketsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "cloudflare_r2_buckets_list takes no arguments"}
		}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Cloudflare access unavailable"}
	}
	out := CloudflareBucketListing{Complete: true, Connections: []CloudflareBucketConnection{}, Errors: []CloudflareError{}}
	ctx, cancel := context.WithTimeout(context.Background(), cloudflare.Timeout)
	defer cancel()
	for _, rec := range h.cloudflareConnections(caller) {
		cfg, err := rec.Cloudflare.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		buckets, err := cloudflare.ListBuckets(ctx, h.CloudflareHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, CloudflareBucketConnection{ConnectionID: rec.ID, Name: rec.Name, AccountID: cfg.AccountID, Buckets: buckets.Buckets, Truncated: buckets.Truncated})
	}
	return out, nil
}

// CloudflareDNSListing is the cloudflare_dns_get result: one entry per matching
// zone. Records is the managed set, without the zone's own NS and SOA records,
// because a cloudflare/dns_records plan step neither names nor deletes them.
// Revision is the digest of the full observed set, which is exactly what the
// plan step pins as baseRevision.
type CloudflareDNSListing struct {
	Zones    []CloudflareDNSZone `json:"zones"`
	Complete bool                `json:"complete"`
	Errors   []CloudflareError   `json:"errors"`
}

type CloudflareDNSZone struct {
	ConnectionID string                 `json:"connectionId"`
	AccountID    string                 `json:"accountId"`
	ZoneID       string                 `json:"zoneId"`
	Zone         string                 `json:"zone"`
	Revision     string                 `json:"revision"`
	Records      []cloudflare.DNSRecord `json:"records"`
	Truncated    bool                   `json:"truncated,omitempty"`
}

// toolCloudflareDNSGet reads a zone's records and the revision of the set. The
// agent passes the revision back as baseRevision and the managed records as the
// desired set of a cloudflare/dns_records plan step.
func (h *Handler) toolCloudflareDNSGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Zone         string `json:"zone"`
		ZoneID       string `json:"zoneId"`
		ConnectionID string `json:"connectionId"`
	}
	if err := cloudflareArgs(args, &in); err != nil {
		return nil, err
	}
	zone := strings.TrimSpace(in.Zone)
	zoneID := strings.TrimSpace(in.ZoneID)
	if zone == "" && zoneID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "zone or zoneId is required"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Cloudflare access unavailable"}
	}
	conns := h.cloudflareConnections(caller)
	if in.ConnectionID != "" {
		rec, rpcErr := h.cloudflareConnectionFor(caller, in.ConnectionID)
		if rpcErr != nil {
			return nil, rpcErr
		}
		conns = []store.SecretRec{rec}
	}
	out := CloudflareDNSListing{Complete: true, Zones: []CloudflareDNSZone{}, Errors: []CloudflareError{}}
	ctx, cancel := context.WithTimeout(context.Background(), cloudflare.Timeout)
	defer cancel()
	for _, rec := range conns {
		cfg, err := rec.Cloudflare.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		zones, err := cloudflare.ListZones(ctx, h.CloudflareHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
			continue
		}
		for _, z := range zones.Zones {
			if zoneID != "" && z.ID != zoneID {
				continue
			}
			if zone != "" && !strings.EqualFold(z.Name, zone) {
				continue
			}
			records, truncated, err := cloudflare.ListDNSRecords(ctx, h.CloudflareHTTPClient, cfg, rec.Value, z.ID)
			if err != nil {
				out.Complete = false
				out.Errors = append(out.Errors, CloudflareError{rec.ID, err.Error()})
				continue
			}
			managed := make([]cloudflare.DNSRecord, 0, len(records))
			for _, r := range records {
				if !cloudflare.ManagedByCloudflare(r.Type) {
					managed = append(managed, r)
				}
			}
			out.Zones = append(out.Zones, CloudflareDNSZone{
				ConnectionID: rec.ID, AccountID: cfg.AccountID,
				ZoneID: z.ID, Zone: z.Name,
				Revision: cloudflare.RecordsRevision(records),
				Records:  managed, Truncated: truncated,
			})
		}
	}
	return out, nil
}

// CloudflareDNSProposal is the worker's view of a proposed DNS change. No API
// token or raw provider object is part of it.
type CloudflareDNSProposal struct {
	ID           string                    `json:"id"`
	Status       string                    `json:"status"`
	ConnectionID string                    `json:"connectionId"`
	ZoneID       string                    `json:"zoneId"`
	Zone         string                    `json:"zone"`
	BaseRevision string                    `json:"baseRevision"`
	Changes      []store.CFDNSRecordChange `json:"changes"`
	Records      []cloudflare.DNSRecord    `json:"records"`
	Revision     int                       `json:"revision"`
	Retryable    bool                      `json:"retryable,omitempty"`
	Error        string                    `json:"error,omitempty"`
	CreatedAt    time.Time                 `json:"createdAt"`
	UpdatedAt    time.Time                 `json:"updatedAt"`
}

func cloudflareOpSchema() map[string]any {
	return map[string]any{
		"type": "object",
		"properties": map[string]any{
			"op":       map[string]any{"type": "string", "enum": []string{"add", "set", "remove"}},
			"type":     map[string]any{"type": "string", "description": "A, AAAA, CNAME, TXT, MX, and so on."},
			"name":     map[string]any{"type": "string", "description": "@ for the zone itself, otherwise the label."},
			"value":    map[string]any{"type": "string", "description": "The record content. Required for add and set."},
			"ttl":      map[string]any{"type": "integer", "description": "TTL in seconds. 1 means automatic."},
			"proxied":  map[string]any{"type": "boolean"},
			"priority": map[string]any{"type": "integer"},
		},
		"required": []string{"op", "type", "name"},
	}
}

func cloudflareDNSProposalView(r store.CloudflareDNSRecordRec) CloudflareDNSProposal {
	changes := r.Changes
	if changes == nil {
		changes = []store.CFDNSRecordChange{}
	}
	records := r.Records
	if records == nil {
		records = []cloudflare.DNSRecord{}
	}
	return CloudflareDNSProposal{
		ID: r.ID, Status: r.Status, ConnectionID: r.ConnectionID,
		ZoneID: r.ZoneID, Zone: r.Zone, BaseRevision: r.BaseRevision,
		Changes: changes, Records: records, Revision: r.Revision,
		Retryable: r.Retryable, Error: r.Error, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt,
	}
}

func (h *Handler) toolCloudflareDNSPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Zone         string          `json:"zone"`
		ZoneID       string          `json:"zoneId"`
		Ops          []cloudflare.Op `json:"ops"`
		Rationale    string          `json:"rationale"`
		RequestID    string          `json:"requestId"`
		ConnectionID string          `json:"connectionId"`
	}
	if err := cloudflareArgs(args, &in); err != nil {
		return nil, err
	}
	zone := strings.TrimSpace(in.Zone)
	zoneID := strings.TrimSpace(in.ZoneID)
	if zone == "" && zoneID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "zone or zoneId is required"}
	}
	if len(in.Ops) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "at least one op is required; use add, set or remove"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Cloudflare access unavailable"}
	}
	rec, rpcErr := h.cloudflareConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Cloudflare.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if !cfg.Permits(cloudflare.OpDNSWrite) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the Cloudflare connection does not permit DNS changes"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), cloudflare.Timeout)
	defer cancel()
	zones, err := cloudflare.ListZones(ctx, h.CloudflareHTTPClient, cfg, rec.Value)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	var match cloudflare.Zone
	found := false
	for _, cand := range zones.Zones {
		if zoneID != "" && cand.ID == zoneID {
			match, found = cand, true
			break
		}
		if zone != "" && strings.EqualFold(cand.Name, zone) {
			match, found = cand, true
			break
		}
	}
	if !found {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no zone matches; check cloudflare_zones_list"}
	}
	observed, truncated, err := cloudflare.ListDNSRecords(ctx, h.CloudflareHTTPClient, cfg, rec.Value, match.ID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if truncated {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the zone has more records than the gateway reads in one pass; not proposing a change"}
	}
	managed := make([]cloudflare.DNSRecord, 0, len(observed))
	for _, r := range observed {
		if !cloudflare.ManagedByCloudflare(r.Type) {
			managed = append(managed, r)
		}
	}
	desired, err := cloudflare.ApplyOps(managed, in.Ops)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if cloudflare.RecordsRevision(managed) == cloudflare.RecordsRevision(desired) {
		return nil, &rpcError{Code: codeInvalidParams, Message: "the ops leave the zone unchanged; there is nothing to approve"}
	}
	proposal, _, err := h.Store.ProposeCloudflareDNSRecords(caller, in.RequestID, rec.ID, match.ID, match.Name, cloudflare.RecordsRevision(observed), observed, desired, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return cloudflareDNSProposalView(proposal), nil
}

func (h *Handler) toolCloudflareDNSStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID        string `json:"id"`
		RequestID string `json:"requestId"`
	}
	if len(bytes.TrimSpace(args)) > 0 && !bytes.Equal(bytes.TrimSpace(args), []byte("null")) {
		if err := cloudflareArgs(args, &in); err != nil {
			return nil, err
		}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "Cloudflare access unavailable"}
	}
	out := []CloudflareDNSProposal{}
	for _, r := range h.Store.CloudflareDNSRecordChanges() {
		if r.Worker != caller.Name && r.Slug != caller.Slug {
			continue
		}
		if in.ID != "" && r.ID != in.ID || in.RequestID != "" && r.RequestID != in.RequestID {
			continue
		}
		out = append(out, cloudflareDNSProposalView(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if (in.ID != "" || in.RequestID != "") && len(out) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no DNS change with that id belongs to this worker"}
	}
	return map[string]any{"changes": out}, nil
}

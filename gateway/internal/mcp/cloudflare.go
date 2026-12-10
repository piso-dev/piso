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
		Name:        "cloudflare_r2_bucket_propose",
		Description: "Propose creating an R2 bucket, for a human to approve in the dashboard. R2 bucket names are unique across all Cloudflare accounts and a bucket cannot be renamed, so the name you send is the name that is created. The proposal is refused if the connection does not permit creating buckets. This does not create anything; use cloudflare_r2_bucket_status to follow the decision.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"bucket":       map[string]any{"type": "string", "description": "Bucket name: 3-63 lowercase letters, digits and hyphens, beginning and ending with a letter or digit"},
				"location":     map[string]any{"type": "string", "description": "Optional location hint: auto (default), wnam, enam, weur, eeur, apac, or oc"},
				"rationale":    map[string]any{"type": "string", "description": "Why the bucket is wanted, in one or two plain sentences"},
				"requestId":    map[string]any{"type": "string", "description": "Idempotency key. Repeating it with the same payload returns the same proposal."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Cloudflare connection id. Required only when more than one connection is assigned to this worker."},
			},
			"required":             []string{"bucket", "rationale", "requestId"},
			"additionalProperties": false,
		},
		Call: h.toolCloudflareBucketPropose,
	})
	h.Register(Tool{
		Name:        "cloudflare_r2_bucket_status",
		Description: "Read the state of bucket creations this worker proposed: pending, applied, failed, rejected, or unknown, with any error. Pass id or requestId for one, or neither to list the worker's own proposals, newest first. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":        map[string]any{"type": "string", "description": "Proposal id returned by cloudflare_r2_bucket_propose"},
				"requestId": map[string]any{"type": "string", "description": "The requestId the proposal was made with"},
			},
			"additionalProperties": false,
		},
		Call: h.toolCloudflareBucketStatus,
	})
	// DNS-record and Cloudflare Registrar tools are out of this slice. A DNS
	// step is added through deployment_plan_step_add with its own target.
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

// CloudflareBucketProposal is the worker's view of a proposed bucket creation.
type CloudflareBucketProposal struct {
	ID           string             `json:"id"`
	Status       string             `json:"status"`
	ConnectionID string             `json:"connectionId"`
	AccountID    string             `json:"accountId"`
	Bucket       string             `json:"bucket"`
	Location     string             `json:"location"`
	Rationale    string             `json:"rationale"`
	Revision     int                `json:"revision"`
	Existed      bool               `json:"existed,omitempty"`
	Retryable    bool               `json:"retryable,omitempty"`
	Error        string             `json:"error,omitempty"`
	Result       *cloudflare.Bucket `json:"result,omitempty"`
	CreatedAt    time.Time          `json:"createdAt"`
	UpdatedAt    time.Time          `json:"updatedAt"`
}

func cloudflareProposalView(r store.R2BucketChangeRec) CloudflareBucketProposal {
	return CloudflareBucketProposal{ID: r.ID, Status: r.Status, ConnectionID: r.ConnectionID, AccountID: r.AccountID, Bucket: r.Bucket, Location: r.Location, Rationale: r.Rationale, Revision: r.Revision, Existed: r.Existed, Retryable: r.Retryable, Error: r.Error, Result: r.Result, CreatedAt: r.CreatedAt, UpdatedAt: r.UpdatedAt}
}

func (h *Handler) toolCloudflareBucketPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Bucket       string `json:"bucket"`
		Location     string `json:"location"`
		Rationale    string `json:"rationale"`
		RequestID    string `json:"requestId"`
		ConnectionID string `json:"connectionId"`
	}
	if err := cloudflareArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Bucket) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "bucket is required"}
	}
	if err := cloudflare.ValidateBucketName(in.Bucket); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if err := cloudflare.ValidateLocation(in.Location); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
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
	proposal, _, err := h.Store.ProposeR2Bucket(caller, in.RequestID, rec.ID, in.Bucket, in.Location, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return cloudflareProposalView(proposal), nil
}

func (h *Handler) toolCloudflareBucketStatus(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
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
	out := []CloudflareBucketProposal{}
	for _, r := range h.Store.R2BucketChanges() {
		// A proposal belongs to the worker that made it, or to whoever now holds
		// that worker's slug after a restart.
		if r.Worker != caller.Name && r.Slug != caller.Slug {
			continue
		}
		if in.ID != "" && r.ID != in.ID || in.RequestID != "" && r.RequestID != in.RequestID {
			continue
		}
		out = append(out, cloudflareProposalView(r))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	if (in.ID != "" || in.RequestID != "") && len(out) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "no bucket request with that id belongs to this worker"}
	}
	return map[string]any{"requests": out}, nil
}

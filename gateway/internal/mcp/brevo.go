package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/store"
)

// registerBrevo registers the Brevo adapter's read tools.
//
// Reading is direct. A mutation is not: adding and authenticating a sender
// domain are deployment-plan steps, so a worker authors them and a human runs
// them. No tool here writes anything, and none returns the API key.
func (h *Handler) registerBrevo() {
	h.Register(Tool{
		Name:        "brevo_domains_list",
		Description: "List the sender domains reachable with the Brevo connections assigned to this worker, with each domain's name, id, and whether it is authenticated. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no API key is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolBrevoDomainsList,
	})
	h.Register(Tool{
		Name:        "brevo_domain_get",
		Description: "Read one sender domain from a Brevo connection, including the DNS records Brevo asks the operator to publish (DKIM, Brevo code, DMARC) and whether the domain is authenticated. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "The sender domain, for example example.com."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Brevo connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"domain"},
			"additionalProperties": false,
		},
		Call: h.toolBrevoDomainGet,
	})
	h.Register(Tool{
		Name:        "brevo_senders_list",
		Description: "List the authorised sending addresses on the Brevo connections assigned to this worker. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no API key is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolBrevoSendersList,
	})
	h.Register(Tool{
		Name:        "brevo_account_get",
		Description: "Read the account details for the Brevo connections assigned to this worker: the account name and email, and the SMTP relay host and port. Use it to confirm a connection before authoring a brevo/domain_add step. Read-only; no API key is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolBrevoAccountGet,
	})
}

// BrevoDomainListing is the domains_list result: one entry per connection, so a
// domain reachable through two accounts is visible as the duplicate it is.
type BrevoDomainListing struct {
	Connections []BrevoDomainConnection `json:"connections"`
	Complete    bool                    `json:"complete"`
	Errors      []BrevoError            `json:"errors"`
}

type BrevoDomainConnection struct {
	ConnectionID string         `json:"connectionId"`
	Name         string         `json:"name"`
	Host         string         `json:"host"`
	Domains      []brevo.Domain `json:"domains"`
}

type BrevoSenderListing struct {
	Connections []BrevoSenderConnection `json:"connections"`
	Complete    bool                    `json:"complete"`
	Errors      []BrevoError            `json:"errors"`
}

type BrevoSenderConnection struct {
	ConnectionID string         `json:"connectionId"`
	Name         string         `json:"name"`
	Host         string         `json:"host"`
	Senders      []brevo.Sender `json:"senders"`
}

type BrevoAccountListing struct {
	Connections []BrevoAccountConnection `json:"connections"`
	Complete    bool                     `json:"complete"`
	Errors      []BrevoError             `json:"errors"`
}

type BrevoAccountConnection struct {
	ConnectionID string        `json:"connectionId"`
	Name         string        `json:"name"`
	Host         string        `json:"host"`
	Account      brevo.Account `json:"account"`
}

type BrevoError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// brevoConnections returns the Brevo secrets this worker may use.
func (h *Handler) brevoConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != brevo.Kind || rec.Brevo == nil {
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

// brevoConnectionFor resolves the connection to use. An explicit id must be one
// the worker can see; without one, exactly one connection must be visible,
// because guessing between two accounts could reach the wrong one.
func (h *Handler) brevoConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.brevoConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Brevo connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeServer, Message: "no Brevo connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Brevo connection is assigned to this worker; pass connectionId"}
	}
}

// brevoArgs decodes tool arguments strictly: an unknown field is a typo, and
// silently ignoring it would drop a domain or a connection id.
func brevoArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Brevo arguments"}
	}
	return nil
}

func (h *Handler) brevoReady(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "Brevo access unavailable"}
	}
	return nil
}

func (h *Handler) toolBrevoDomainsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "brevo_domains_list takes no arguments"}
		}
	}
	if rerr := h.brevoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := BrevoDomainListing{Complete: true, Connections: []BrevoDomainConnection{}, Errors: []BrevoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), brevo.Timeout)
	defer cancel()
	for _, rec := range h.brevoConnections(caller) {
		cfg, err := rec.Brevo.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		domains, err := brevo.GetDomains(ctx, h.BrevoHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, BrevoDomainConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Domains: domains})
	}
	return out, nil
}

func (h *Handler) toolBrevoDomainGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string `json:"domain"`
		ConnectionID string `json:"connectionId"`
	}
	if err := brevoArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	if rerr := h.brevoReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.brevoConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Brevo.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), brevo.Timeout)
	defer cancel()
	detail, err := brevo.GetDomain(ctx, h.BrevoHTTPClient, cfg, rec.Value, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "domain": detail}, nil
}

func (h *Handler) toolBrevoSendersList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "brevo_senders_list takes no arguments"}
		}
	}
	if rerr := h.brevoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := BrevoSenderListing{Complete: true, Connections: []BrevoSenderConnection{}, Errors: []BrevoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), brevo.Timeout)
	defer cancel()
	for _, rec := range h.brevoConnections(caller) {
		cfg, err := rec.Brevo.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		senders, err := brevo.GetSenders(ctx, h.BrevoHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, BrevoSenderConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Senders: senders})
	}
	return out, nil
}

func (h *Handler) toolBrevoAccountGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "brevo_account_get takes no arguments"}
		}
	}
	if rerr := h.brevoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := BrevoAccountListing{Complete: true, Connections: []BrevoAccountConnection{}, Errors: []BrevoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), brevo.Timeout)
	defer cancel()
	for _, rec := range h.brevoConnections(caller) {
		cfg, err := rec.Brevo.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		account, err := brevo.GetAccount(ctx, h.BrevoHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, BrevoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, BrevoAccountConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Account: account})
	}
	return out, nil
}

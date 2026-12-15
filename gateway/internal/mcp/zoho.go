package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"

	"piso/gateway/internal/store"
	"piso/gateway/internal/zohomail"
)

// registerZoho registers the Zoho Mail adapter's read tools.
//
// Reading is direct. A mutation is not: adding and verifying a domain, its
// DKIM key and its mailbox records, and creating a mailbox, are deployment-plan
// steps, so a worker authors them and a human runs them. No tool here writes
// anything, and none returns the OAuth credential.
func (h *Handler) registerZoho() {
	h.Register(Tool{
		Name:        "zoho_domains_list",
		Description: "List the mail domains on the Zoho Mail connections assigned to this worker, with each domain's verification, MX, SPF and DKIM status. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no credential is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolZohoDomainsList,
	})
	h.Register(Tool{
		Name:        "zoho_domain_get",
		Description: "Read one Zoho mail domain, including its verification code, its MX/SPF/DKIM status, and its DKIM key list (selector, public key, id). Use it to build the DNS records a zoho/domain_add or zoho/dkim_add step needs. Read-only; no credential is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domain":       map[string]any{"type": "string", "description": "The mail domain, for example example.com."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Zoho Mail connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"domain"},
			"additionalProperties": false,
		},
		Call: h.toolZohoDomainGet,
	})
	h.Register(Tool{
		Name:        "zoho_accounts_list",
		Description: "List the mailboxes reachable with the Zoho Mail connections assigned to this worker, with each mailbox's address and status. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no credential is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolZohoAccountsList,
	})
	h.Register(Tool{
		Name:        "zoho_org_get",
		Description: "Read the organization for the Zoho Mail connections assigned to this worker: the zoid and its mail domains. Use it to confirm a connection before authoring a plan. Read-only; no credential is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolZohoOrgGet,
	})
}

type ZohoDomainListing struct {
	Connections []ZohoDomainConnection `json:"connections"`
	Complete    bool                   `json:"complete"`
	Errors      []ZohoError            `json:"errors"`
}

type ZohoDomainConnection struct {
	ConnectionID string            `json:"connectionId"`
	Name         string            `json:"name"`
	Host         string            `json:"host"`
	OrgID        string            `json:"orgId"`
	Domains      []zohomail.Domain `json:"domains"`
}

type ZohoAccountListing struct {
	Connections []ZohoAccountConnection `json:"connections"`
	Complete    bool                    `json:"complete"`
	Errors      []ZohoError             `json:"errors"`
}

type ZohoAccountConnection struct {
	ConnectionID string             `json:"connectionId"`
	Name         string             `json:"name"`
	Host         string             `json:"host"`
	OrgID        string             `json:"orgId"`
	Accounts     []zohomail.Account `json:"accounts"`
}

type ZohoOrgListing struct {
	Connections []ZohoOrgConnection `json:"connections"`
	Complete    bool                `json:"complete"`
	Errors      []ZohoError         `json:"errors"`
}

type ZohoOrgConnection struct {
	ConnectionID string       `json:"connectionId"`
	Name         string       `json:"name"`
	Host         string       `json:"host"`
	Org          zohomail.Org `json:"org"`
}

type ZohoError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// zohoConnections returns the Zoho Mail secrets this worker may use.
func (h *Handler) zohoConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != zohomail.Kind || rec.Zoho == nil {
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

// zohoConnectionFor resolves the connection to use. An explicit id must be one
// the worker can see; without one, exactly one connection must be visible,
// because guessing between two organizations could reach the wrong one.
func (h *Handler) zohoConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.zohoConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Zoho Mail connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeServer, Message: "no Zoho Mail connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Zoho Mail connection is assigned to this worker; pass connectionId"}
	}
}

func zohoArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Zoho Mail arguments"}
	}
	return nil
}

func (h *Handler) zohoReady(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "Zoho Mail access unavailable"}
	}
	return nil
}

// zohoSession decodes a connection's config and credential, or reports why not.
func zohoSession(rec store.SecretRec) (zohomail.Config, zohomail.Credential, error) {
	cfg, err := rec.Zoho.Normalize()
	if err != nil {
		return zohomail.Config{}, zohomail.Credential{}, err
	}
	cred, err := zohomail.DecodeCredential(rec.Value)
	if err != nil {
		return zohomail.Config{}, zohomail.Credential{}, err
	}
	return cfg, cred, nil
}

func (h *Handler) toolZohoOrgGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "zoho_org_get takes no arguments"}
		}
	}
	if rerr := h.zohoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := ZohoOrgListing{Complete: true, Connections: []ZohoOrgConnection{}, Errors: []ZohoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), zohomail.Timeout)
	defer cancel()
	for _, rec := range h.zohoConnections(caller) {
		cfg, cred, err := zohoSession(rec)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		org, err := zohomail.GetOrg(ctx, h.ZohoHTTPClient, cfg, cred)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, ZohoOrgConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Org: org})
	}
	return out, nil
}

func (h *Handler) toolZohoDomainsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "zoho_domains_list takes no arguments"}
		}
	}
	if rerr := h.zohoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := ZohoDomainListing{Complete: true, Connections: []ZohoDomainConnection{}, Errors: []ZohoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), zohomail.Timeout)
	defer cancel()
	for _, rec := range h.zohoConnections(caller) {
		cfg, cred, err := zohoSession(rec)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		domains, err := zohomail.GetDomains(ctx, h.ZohoHTTPClient, cfg, cred)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, ZohoDomainConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), OrgID: cfg.OrgID, Domains: domains})
	}
	return out, nil
}

func (h *Handler) toolZohoDomainGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domain       string `json:"domain"`
		ConnectionID string `json:"connectionId"`
	}
	if err := zohoArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Domain) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "domain is required"}
	}
	if rerr := h.zohoReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.zohoConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, cred, err := zohoSession(rec)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), zohomail.Timeout)
	defer cancel()
	domain, err := zohomail.GetDomain(ctx, h.ZohoHTTPClient, cfg, cred, in.Domain)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	// Include the records the operator should publish, so the worker does not
	// have to reconstruct the fixed MX and SPF values by hand.
	records := append(cfg.MailRecords(), cfg.VerificationRecords(domain)...)
	return map[string]any{
		"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "orgId": cfg.OrgID,
		"domain": domain, "records": records,
	}, nil
}

func (h *Handler) toolZohoAccountsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "zoho_accounts_list takes no arguments"}
		}
	}
	if rerr := h.zohoReady(caller); rerr != nil {
		return nil, rerr
	}
	out := ZohoAccountListing{Complete: true, Connections: []ZohoAccountConnection{}, Errors: []ZohoError{}}
	ctx, cancel := context.WithTimeout(context.Background(), zohomail.Timeout)
	defer cancel()
	for _, rec := range h.zohoConnections(caller) {
		cfg, cred, err := zohoSession(rec)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		accounts, err := zohomail.GetAccounts(ctx, h.ZohoHTTPClient, cfg, cred)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, ZohoError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, ZohoAccountConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), OrgID: cfg.OrgID, Accounts: accounts})
	}
	return out, nil
}

package mcp

import (
	"context"
	"encoding/json"
	"strings"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

// Namecheap domain search. Namecheap's API has no keyword search, so the tool
// takes full candidate names and checks them in one call. Read-only.

type NamecheapDomainResult struct {
	Domain       string           `json:"domain"`
	Available    bool             `json:"available"`
	Premium      bool             `json:"premium,omitempty"`
	PremiumPrice string           `json:"premiumPrice,omitempty"`
	Price        *namecheap.Price `json:"price,omitempty"`
	CanRegister  bool             `json:"canRegister"`
	Reason       string           `json:"reason,omitempty"`
}

func (h *Handler) registerNamecheapSearch() {
	h.Register(Tool{
		Name:        "namecheap_domain_search",
		Description: "Check a list of candidate domains at once: for each, whether it can be registered through a Namecheap connection, whether it is premium, and the one-year price. Read-only; nothing is reserved or charged. Namecheap has no keyword search, so supply full domain names.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"domains":      map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
				"connectionId": map[string]any{"type": "string"},
			},
			"required":             []string{"domains"},
			"additionalProperties": false,
		},
		Call: h.toolNamecheapDomainSearch,
	})
}

func (h *Handler) toolNamecheapDomainSearch(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Domains      []string `json:"domains"`
		ConnectionID string   `json:"connectionId"`
	}
	if err := namecheapArgs(args, &in); err != nil {
		return nil, err
	}
	if len(in.Domains) == 0 || len(in.Domains) > 50 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "between 1 and 50 domains are required"}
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
	live, err := namecheap.CheckDomains(ctx, h.NamecheapHTTPClient, cfg, rec.Value, in.Domains)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	canRegister := cfg.Permits(namecheap.OpRegister) && cfg.Registrant != nil && cfg.MaxPriceUSD > 0
	out := []NamecheapDomainResult{}
	prices := map[string]*namecheap.Price{}
	for _, a := range live {
		res := NamecheapDomainResult{
			Domain: strings.ToLower(strings.TrimSpace(a.Domain)), Available: a.Available,
			Premium: a.Premium, PremiumPrice: a.PremiumPrice, CanRegister: canRegister,
		}
		switch {
		case !a.Available:
			res.Reason = a.Description
			if strings.TrimSpace(res.Reason) == "" {
				res.Reason = "the domain is not available"
			}
		case !canRegister:
			res.Reason = "this Namecheap connection cannot register domains"
		case !a.Premium:
			tld := tldOfDomain(res.Domain)
			if p, ok := prices[tld]; ok {
				res.Price = p
			} else if p, perr := namecheap.RegistrationPrice(ctx, h.NamecheapHTTPClient, cfg, rec.Value, tld); perr == nil {
				prices[tld] = &p
				res.Price = &p
			}
		}
		out = append(out, res)
	}
	return map[string]any{"connectionId": rec.ID, "results": out}, nil
}

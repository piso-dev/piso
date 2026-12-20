package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"

	"piso/gateway/internal/store"
	"piso/gateway/internal/umami"
)

// registerUmami registers the Umami adapter's read tools.
//
// Reading is direct. A mutation is not: creating, updating, sharing, resetting,
// deleting or transferring a website is a deployment-plan step, so a worker
// authors it and a human runs it. No tool here writes anything, and none
// returns the API key.
func (h *Handler) registerUmami() {
	h.Register(Tool{
		Name:        "umami_websites_list",
		Description: "List the websites reachable with the Umami connections assigned to this worker, with each website's id, name, domain, shareId and teamId. A connection that fails is reported in errors with complete=false; the others are still listed. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"page":         map[string]any{"type": "integer", "description": "Optional page number, starting at 1."},
				"pageSize":     map[string]any{"type": "integer", "description": "Optional rows per page, 1 to 100."},
				"search":       map[string]any{"type": "string", "description": "Optional name or domain filter."},
				"includeTeams": map[string]any{"type": "boolean", "description": "Include websites owned by a team."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsitesList,
	})
	h.Register(Tool{
		Name:        "umami_website_get",
		Description: "Read one Umami website by id, including its name, domain, shareId and teamId. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsiteGet,
	})
	h.Register(Tool{
		Name:        "umami_website_stats",
		Description: "Read the summary for one Umami website over a bounded range: pageviews, visitors, visits, bounces and totaltime. Pass period, or startAt and endAt in milliseconds. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"period":       map[string]any{"type": "string", "description": "Optional range name: today, 24h, 7d, 30d, 90d, 6month or 12month."},
				"startAt":      map[string]any{"type": "integer", "description": "Optional range start in milliseconds. Requires endAt."},
				"endAt":        map[string]any{"type": "integer", "description": "Optional range end in milliseconds. Requires startAt."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsiteStats,
	})
	h.Register(Tool{
		Name:        "umami_website_pageviews",
		Description: "Read the pageview time series for one Umami website over a bounded range. Pass period, or startAt and endAt in milliseconds. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"period":       map[string]any{"type": "string", "description": "Optional range name: today, 24h, 7d, 30d, 90d, 6month or 12month."},
				"startAt":      map[string]any{"type": "integer", "description": "Optional range start in milliseconds. Requires endAt."},
				"endAt":        map[string]any{"type": "integer", "description": "Optional range end in milliseconds. Requires startAt."},
				"unit":         map[string]any{"type": "string", "description": "Optional bucket unit: hour, day, month or year."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsitePageviews,
	})
	h.Register(Tool{
		Name:        "umami_website_metrics",
		Description: "Read one metrics report for a Umami website over a bounded range. type is required, for example path, referrer, browser, os, device, country or event. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"type":         map[string]any{"type": "string", "description": "The metric type, for example path, referrer, browser, os, device, country or event."},
				"period":       map[string]any{"type": "string", "description": "Optional range name: today, 24h, 7d, 30d, 90d, 6month or 12month."},
				"startAt":      map[string]any{"type": "integer", "description": "Optional range start in milliseconds. Requires endAt."},
				"endAt":        map[string]any{"type": "integer", "description": "Optional range end in milliseconds. Requires startAt."},
				"limit":        map[string]any{"type": "integer", "description": "Optional row limit, 1 to 100."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId", "type"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsiteMetrics,
	})
	h.Register(Tool{
		Name:        "umami_website_active",
		Description: "Read the realtime visitor count for one Umami website. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsiteActive,
	})
	h.Register(Tool{
		Name:        "umami_website_daterange",
		Description: "Read the earliest and latest recorded dates for one Umami website. Read-only; no API key is returned.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"websiteId":    map[string]any{"type": "string", "description": "The website id (a UUID)."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Umami connection id. Required only when more than one is assigned to this worker."},
			},
			"required":             []string{"websiteId"},
			"additionalProperties": false,
		},
		Call: h.toolUmamiWebsiteDateRange,
	})
	h.Register(Tool{
		Name:        "umami_account_get",
		Description: "Read the account details for the Umami connections assigned to this worker: the account id, username and role. Use it to confirm a connection before authoring a umami/website_ensure step. Read-only; no API key is returned.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolUmamiAccountGet,
	})
}

// UmamiWebsiteListing is the websites_list result: one entry per connection, so
// a website reachable through two accounts is visible as the duplicate it is.
type UmamiWebsiteListing struct {
	Connections []UmamiWebsiteConnection `json:"connections"`
	Complete    bool                     `json:"complete"`
	Errors      []UmamiError             `json:"errors"`
}

type UmamiWebsiteConnection struct {
	ConnectionID string          `json:"connectionId"`
	Name         string          `json:"name"`
	Host         string          `json:"host"`
	Websites     []umami.Website `json:"websites"`
	Count        int             `json:"count"`
}

type UmamiAccountListing struct {
	Connections []UmamiAccountConnection `json:"connections"`
	Complete    bool                     `json:"complete"`
	Errors      []UmamiError             `json:"errors"`
}

type UmamiAccountConnection struct {
	ConnectionID string        `json:"connectionId"`
	Name         string        `json:"name"`
	Host         string        `json:"host"`
	Account      umami.Account `json:"account"`
}

type UmamiError struct {
	ConnectionID string `json:"connectionId"`
	Message      string `json:"message"`
}

// umamiConnections returns the Umami secrets this worker may use.
func (h *Handler) umamiConnections(caller store.WorkerRec) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != umami.Kind || rec.Umami == nil {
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

// umamiConnectionFor resolves the connection to use. An explicit id must be one
// the worker can see; without one, exactly one connection must be visible,
// because guessing between two accounts could reach the wrong one.
func (h *Handler) umamiConnectionFor(caller store.WorkerRec, connectionID string) (store.SecretRec, *rpcError) {
	conns := h.umamiConnections(caller)
	if connectionID != "" {
		for _, rec := range conns {
			if rec.ID == connectionID {
				return rec, nil
			}
		}
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "no Umami connection with that id is assigned to this worker"}
	}
	switch len(conns) {
	case 0:
		return store.SecretRec{}, &rpcError{Code: codeServer, Message: "no Umami connection is assigned to this worker"}
	case 1:
		return conns[0], nil
	default:
		return store.SecretRec{}, &rpcError{Code: codeInvalidParams, Message: "more than one Umami connection is assigned to this worker; pass connectionId"}
	}
}

// umamiArgs decodes tool arguments strictly: an unknown field is a typo, and
// silently ignoring it would drop a website id or a connection id.
func umamiArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid Umami arguments"}
	}
	return nil
}

func (h *Handler) umamiReady(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "Umami access unavailable"}
	}
	return nil
}

// umamiRange validates and bounds a time range. A raw range is capped at 366
// days so a worker cannot pull the whole history in one call.
func umamiRange(period string, startAt, endAt int64) (umami.Range, *rpcError) {
	period = strings.TrimSpace(period)
	if period != "" {
		switch period {
		case "today", "24h", "7d", "30d", "90d", "6month", "12month":
			return umami.Range{Period: period}, nil
		default:
			return umami.Range{}, &rpcError{Code: codeInvalidParams, Message: "period must be one of today, 24h, 7d, 30d, 90d, 6month, 12month"}
		}
	}
	if startAt == 0 && endAt == 0 {
		return umami.Range{Period: "24h"}, nil
	}
	if startAt <= 0 || endAt <= 0 {
		return umami.Range{}, &rpcError{Code: codeInvalidParams, Message: "startAt and endAt must both be set"}
	}
	if endAt <= startAt {
		return umami.Range{}, &rpcError{Code: codeInvalidParams, Message: "endAt must be after startAt"}
	}
	const maxRangeMillis = int64(366 * 24 * 60 * 60 * 1000)
	if endAt-startAt > maxRangeMillis {
		return umami.Range{}, &rpcError{Code: codeInvalidParams, Message: "the range must not be longer than 366 days"}
	}
	return umami.Range{StartAt: startAt, EndAt: endAt}, nil
}

func (h *Handler) toolUmamiWebsitesList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Page         int    `json:"page"`
		PageSize     int    `json:"pageSize"`
		Search       string `json:"search"`
		IncludeTeams bool   `json:"includeTeams"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if in.Page < 0 || in.PageSize < 0 || in.PageSize > 100 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "page must be 0 or more and pageSize must be 1 to 100"}
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	out := UmamiWebsiteListing{Complete: true, Connections: []UmamiWebsiteConnection{}, Errors: []UmamiError{}}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	for _, rec := range h.umamiConnections(caller) {
		if in.ConnectionID != "" && rec.ID != in.ConnectionID {
			continue
		}
		cfg, err := rec.Umami.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, UmamiError{rec.ID, err.Error()})
			continue
		}
		list, err := umami.ListWebsites(ctx, h.UmamiHTTPClient, cfg, rec.Value, umami.WebsiteQuery{
			Page: in.Page, PageSize: in.PageSize, Search: in.Search, IncludeTeams: in.IncludeTeams,
		})
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, UmamiError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, UmamiWebsiteConnection{
			ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Websites: list.Data, Count: list.Count,
		})
	}
	return out, nil
}

func (h *Handler) toolUmamiWebsiteGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	website, err := umami.GetWebsite(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "website": website}, nil
}

func (h *Handler) toolUmamiWebsiteStats(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		Period       string `json:"period"`
		StartAt      int64  `json:"startAt"`
		EndAt        int64  `json:"endAt"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	rng, rerr := umamiRange(in.Period, in.StartAt, in.EndAt)
	if rerr != nil {
		return nil, rerr
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	stats, err := umami.GetStats(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID, rng)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "websiteId": in.WebsiteID, "stats": stats}, nil
}

func (h *Handler) toolUmamiWebsitePageviews(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		Period       string `json:"period"`
		StartAt      int64  `json:"startAt"`
		EndAt        int64  `json:"endAt"`
		Unit         string `json:"unit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	if in.Unit != "" && in.Unit != "hour" && in.Unit != "day" && in.Unit != "month" && in.Unit != "year" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "unit must be hour, day, month or year"}
	}
	rng, rerr := umamiRange(in.Period, in.StartAt, in.EndAt)
	if rerr != nil {
		return nil, rerr
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	points, err := umami.GetPageviews(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID, rng, in.Unit)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "websiteId": in.WebsiteID, "pageviews": points}, nil
}

func (h *Handler) toolUmamiWebsiteMetrics(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		Type         string `json:"type"`
		Period       string `json:"period"`
		StartAt      int64  `json:"startAt"`
		EndAt        int64  `json:"endAt"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	if strings.TrimSpace(in.Type) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "type is required"}
	}
	if in.Limit < 0 || in.Limit > 100 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "limit must be 1 to 100"}
	}
	rng, rerr := umamiRange(in.Period, in.StartAt, in.EndAt)
	if rerr != nil {
		return nil, rerr
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	metrics, err := umami.GetMetrics(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID, in.Type, rng, in.Limit)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "websiteId": in.WebsiteID, "type": in.Type, "metrics": metrics}, nil
}

func (h *Handler) toolUmamiWebsiteActive(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	active, err := umami.GetActive(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "websiteId": in.WebsiteID, "active": active}, nil
}

func (h *Handler) toolUmamiWebsiteDateRange(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		WebsiteID    string `json:"websiteId"`
		ConnectionID string `json:"connectionId"`
	}
	if err := umamiArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.WebsiteID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "websiteId is required"}
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	rec, rpcErr := h.umamiConnectionFor(caller, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	cfg, err := rec.Umami.Normalize()
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	dates, err := umami.GetDateRange(ctx, h.UmamiHTTPClient, cfg, rec.Value, in.WebsiteID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "name": rec.Name, "host": cfg.AllowedHost(), "websiteId": in.WebsiteID, "dateRange": dates}, nil
}

func (h *Handler) toolUmamiAccountGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "umami_account_get takes no arguments"}
		}
	}
	if rerr := h.umamiReady(caller); rerr != nil {
		return nil, rerr
	}
	out := UmamiAccountListing{Complete: true, Connections: []UmamiAccountConnection{}, Errors: []UmamiError{}}
	ctx, cancel := context.WithTimeout(context.Background(), umami.Timeout)
	defer cancel()
	for _, rec := range h.umamiConnections(caller) {
		cfg, err := rec.Umami.Normalize()
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, UmamiError{rec.ID, err.Error()})
			continue
		}
		account, err := umami.GetAccount(ctx, h.UmamiHTTPClient, cfg, rec.Value)
		if err != nil {
			out.Complete = false
			out.Errors = append(out.Errors, UmamiError{rec.ID, err.Error()})
			continue
		}
		out.Connections = append(out.Connections, UmamiAccountConnection{ConnectionID: rec.ID, Name: rec.Name, Host: cfg.AllowedHost(), Account: account})
	}
	return out, nil
}

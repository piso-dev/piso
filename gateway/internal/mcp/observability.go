package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

// registerObservability registers the read-only observability tools.
//
// Five backends share one connection kind and one credential model: the secret
// is a token (or user:password for basic auth), the configuration pins the
// origin, and every tool here is a GET. The credential is gateway-only, so a
// worker never holds it and cannot reach the write surface these backends hide
// behind the same host and token; there is no write, delete, or admin tool for
// any of them, and no substitution rule that could carry one.
//
// The tools follow a discover-then-query shape: labels and dashboards tell a
// worker what exists before it asks a question, because an empty result from a
// query built on a guessed label is indistinguishable from "nothing is wrong".
func (h *Handler) registerObservability() {
	h.Register(Tool{
		Name:        "metrics_labels",
		Description: "Discover what VictoriaMetrics knows before querying it. With neither label nor match, lists label names. With label, lists that label's values (use __name__ for metric names). With match, lists the series matching a PromQL selector, which answers 'does this exist' cheaply. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"label":        map[string]any{"type": "string", "description": "Label name to list values for, for example job, or __name__ for metric names"},
				"match":        map[string]any{"type": "string", "description": "A PromQL series selector, for example {app=\"checkout\", env=\"prod\"}; lists matching series"},
				"from":         map[string]any{"type": "string", "description": "Start time: RFC3339 or Unix seconds. Defaults to one hour before to."},
				"to":           map[string]any{"type": "string", "description": "End time: RFC3339 or Unix seconds. Defaults to now."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum results. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional VictoriaMetrics connection id, required only when more than one is assigned to this worker."},
			},
			"additionalProperties": false,
		},
		Call: h.toolMetricsLabels,
	})
	h.Register(Tool{
		Name:        "metrics_query",
		Description: "Run a PromQL/MetricsQL query against VictoriaMetrics. instant=true (default) evaluates at one point; instant=false runs a range query over from..to with an automatic step unless you pass one. The range is clamped to 192h and the step is chosen to keep the result under 11000 points per series. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":        map[string]any{"type": "string", "description": "A PromQL/MetricsQL expression"},
				"instant":      map[string]any{"type": "boolean", "description": "true (default) evaluates at to; false runs a range query"},
				"from":         map[string]any{"type": "string", "description": "Range start: RFC3339 or Unix seconds. Defaults to six hours before to."},
				"to":           map[string]any{"type": "string", "description": "Evaluation time or range end. Defaults to now."},
				"step":         map[string]any{"type": "string", "description": "Range step as a Go duration, for example 30s or 5m. Defaults to a step that fits the point cap."},
				"connectionId": map[string]any{"type": "string", "description": "Optional VictoriaMetrics connection id."},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
		Call: h.toolMetricsQuery,
	})
	h.Register(Tool{
		Name:        "logs_labels",
		Description: "Discover what Loki knows before querying it. With no label, lists label names. With label, lists that label's values, optionally scoped to a selector. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"label":        map[string]any{"type": "string", "description": "Label name to list values for, for example app or namespace"},
				"query":        map[string]any{"type": "string", "description": "Optional LogQL stream selector to scope the labels, for example {namespace=\"prod\"}"},
				"from":         map[string]any{"type": "string", "description": "Start time: RFC3339 or Unix (seconds, millis, or nanos). Defaults to one hour before to."},
				"to":           map[string]any{"type": "string", "description": "End time. Defaults to now."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum results. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Loki connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolLogsLabels,
	})
	h.Register(Tool{
		Name:        "logs_query",
		Description: "Run a LogQL range query against Loki. Before fetching, the selector is checked against Loki's index: if it matches nothing the result says so, and if it would scan more than 100 GiB the query is refused rather than run. The range is clamped to 24h and at most 100 lines are returned; one extra is requested so truncation is reported. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":        map[string]any{"type": "string", "description": "A LogQL expression, for example {app=\"checkout\"} |= \"timeout\""},
				"from":         map[string]any{"type": "string", "description": "Start time. Defaults to one hour before to."},
				"to":           map[string]any{"type": "string", "description": "End time. Defaults to now."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum lines. Default and maximum 100."},
				"direction":    map[string]any{"type": "string", "description": "forward or backward (default). Backward returns the newest lines first."},
				"step":         map[string]any{"type": "string", "description": "Optional step as a Go duration, for metric queries over logs."},
				"check":        map[string]any{"type": "boolean", "description": "true (default) checks the selector against the index first; false skips the pre-check"},
				"connectionId": map[string]any{"type": "string", "description": "Optional Loki connection id."},
			},
			"required":             []string{"query"},
			"additionalProperties": false,
		},
		Call: h.toolLogsQuery,
	})
	h.Register(Tool{
		Name:        "errors_list",
		Description: "List GlitchTip issues, newest first, optionally for one project or filtered with a Sentry search query such as is:unresolved, or scoped to an environment. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"org":          map[string]any{"type": "string", "description": "Organisation slug. Defaults to the connection's."},
				"project":      map[string]any{"type": "string", "description": "Project slug. Defaults to the connection's; empty lists the whole organisation."},
				"query":        map[string]any{"type": "string", "description": "Sentry search query, for example is:unresolved or level:error"},
				"environment":  map[string]any{"type": "string", "description": "Environment name, for example prod"},
				"from":         map[string]any{"type": "string", "description": "Start time: RFC3339 or Unix. Optional."},
				"to":           map[string]any{"type": "string", "description": "End time. Optional."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum issues. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional GlitchTip connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolErrorsList,
	})
	h.Register(Tool{
		Name:        "errors_get",
		Description: "Read one GlitchTip issue's latest event (or a named event), with its exception type, message, stack frames and tags. Without an event id it also reads the issue's aggregated tag values, which say which release, host, or user is affected. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"issue":        map[string]any{"type": "string", "description": "Issue id, as returned by errors_list"},
				"event":        map[string]any{"type": "string", "description": "Optional event id. Defaults to the latest event."},
				"connectionId": map[string]any{"type": "string", "description": "Optional GlitchTip connection id."},
			},
			"required":             []string{"issue"},
			"additionalProperties": false,
		},
		Call: h.toolErrorsGet,
	})
	h.Register(Tool{
		Name:        "grafana_annotations",
		Description: "List Grafana annotations in a time window, optionally filtered by tags. Deploy markers and incident notes are the fastest way to line a symptom up with a change. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"tags":         map[string]any{"type": "array", "items": map[string]any{"type": "string"}, "description": "Optional tags, for example deploy or incident"},
				"from":         map[string]any{"type": "string", "description": "Start time: RFC3339 or Unix. Defaults to 24 hours before to."},
				"to":           map[string]any{"type": "string", "description": "End time. Defaults to now."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum annotations. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Grafana connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolGrafanaAnnotations,
	})
	h.Register(Tool{
		Name:        "grafana_alerts",
		Description: "Read Grafana-managed alert state: which alerts are firing or pending, with their labels and annotations. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"connectionId": map[string]any{"type": "string", "description": "Optional Grafana connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolGrafanaAlerts,
	})
	h.Register(Tool{
		Name:        "grafana_dashboards",
		Description: "With no uid, searches Grafana dashboards by title or tag. With uid, reads that dashboard's panels and their PromQL/LogQL expressions, so a worker can run the same query a human is looking at instead of guessing one. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"query":        map[string]any{"type": "string", "description": "Search text for a dashboard title or tag"},
				"uid":          map[string]any{"type": "string", "description": "Dashboard uid; when set, returns the dashboard's panel queries"},
				"limit":        map[string]any{"type": "integer", "description": "Maximum search results. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Grafana connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolGrafanaDashboards,
	})
	h.Register(Tool{
		Name:        "deployments_list",
		Description: "With no application, lists the Coolify applications with their uuids. With an application, lists its deployment history, newest first, including status, commit, and timing. The application may be a friendly name from the connection's service map or a raw uuid. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"application":  map[string]any{"type": "string", "description": "Application name from the connection's service map, or a Coolify application uuid. Empty lists applications."},
				"skip":         map[string]any{"type": "integer", "description": "Deployments to skip, for paging. Default 0."},
				"take":         map[string]any{"type": "integer", "description": "Deployments to return. Default 10."},
				"limit":        map[string]any{"type": "integer", "description": "Maximum applications when listing them. Default 100, maximum 1000."},
				"connectionId": map[string]any{"type": "string", "description": "Optional Coolify connection id."},
			},
			"additionalProperties": false,
		},
		Call: h.toolDeploymentsList,
	})
	h.Register(Tool{
		Name:        "deployments_get",
		Description: "Read one Coolify deployment by uuid, with its status, commit, commit message, and timing. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"uuid":         map[string]any{"type": "string", "description": "Deployment uuid, as returned by deployments_list"},
				"connectionId": map[string]any{"type": "string", "description": "Optional Coolify connection id."},
			},
			"required":             []string{"uuid"},
			"additionalProperties": false,
		},
		Call: h.toolDeploymentsGet,
	})
}

// observabilityConnections returns the observability secrets of one provider
// this worker may use.
func (h *Handler) observabilityConnections(caller store.WorkerRec, provider observability.Provider) []store.SecretRec {
	if h.Store == nil {
		return nil
	}
	var out []store.SecretRec
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != observability.Kind || rec.Observability == nil {
			continue
		}
		if rec.Observability.Provider != provider {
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

// observabilitySession resolves the connection and opens a session for it. An
// explicit id must be one the worker can see; without one, exactly one
// connection of that provider must be visible, because guessing between two
// deployments could answer about the wrong environment.
func (h *Handler) observabilitySession(caller store.WorkerRec, provider observability.Provider, connectionID string) (*observability.Session, store.SecretRec, *rpcError) {
	conns := h.observabilityConnections(caller, provider)
	var rec store.SecretRec
	switch {
	case connectionID != "":
		found := false
		for _, candidate := range conns {
			if candidate.ID == connectionID {
				rec, found = candidate, true
				break
			}
		}
		if !found {
			return nil, rec, &rpcError{Code: codeInvalidParams, Message: "no " + string(provider) + " connection with that id is assigned to this worker"}
		}
	case len(conns) == 0:
		return nil, rec, &rpcError{Code: codeServer, Message: "no " + string(provider) + " connection is assigned to this worker"}
	case len(conns) == 1:
		rec = conns[0]
	default:
		return nil, rec, &rpcError{Code: codeInvalidParams, Message: "more than one " + string(provider) + " connection is assigned to this worker; pass connectionId"}
	}
	session, err := observability.Open(h.ObservabilityHTTPClient, *rec.Observability, rec.Value, h.Now)
	if err != nil {
		return nil, rec, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return session, rec, nil
}

// observabilityArgs decodes tool arguments strictly: an unknown field is a typo,
// and silently dropping it could turn a scoped query into a broad one.
func observabilityArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid observability arguments"}
	}
	return nil
}

func (h *Handler) observabilityReady(caller store.WorkerRec) *rpcError {
	if caller.InternetDisabled {
		return &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return &rpcError{Code: codeInternal, Message: "observability access unavailable"}
	}
	return nil
}

// window resolves the from/to arguments, defaulting the end to now and the
// start to span before it. An unparseable timestamp is an error, not a silent
// fallback to a wider range.
func window(now time.Time, fromRaw, toRaw string, span time.Duration) (time.Time, time.Time, error) {
	to, err := observability.ParseOptionalTime(toRaw)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if to.IsZero() {
		to = now.UTC()
	}
	from, err := observability.ParseOptionalTime(fromRaw)
	if err != nil {
		return time.Time{}, time.Time{}, err
	}
	if from.IsZero() {
		from = to.Add(-span)
	}
	return from, to, nil
}

// parseStep reads an optional step. Empty means "let the caller choose".
func parseStep(raw string) (time.Duration, *rpcError) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return 0, nil
	}
	step, err := time.ParseDuration(raw)
	if err != nil || step <= 0 {
		return 0, &rpcError{Code: codeInvalidParams, Message: "step must be a positive duration such as 30s or 5m"}
	}
	return step, nil
}

// MetricsLabelsResult is the metrics_labels result: exactly one of labels,
// values, or series is set, depending on which argument was given.
type MetricsLabelsResult struct {
	ConnectionID string              `json:"connectionId"`
	Kind         string              `json:"kind"`
	Label        string              `json:"label,omitempty"`
	Match        string              `json:"match,omitempty"`
	Labels       []string            `json:"labels,omitempty"`
	Values       []string            `json:"values,omitempty"`
	Series       []map[string]string `json:"series,omitempty"`
	From         time.Time           `json:"from"`
	To           time.Time           `json:"to"`
}

func (h *Handler) toolMetricsLabels(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Label        string `json:"label"`
		Match        string `json:"match"`
		From         string `json:"from"`
		To           string `json:"to"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	if strings.TrimSpace(in.Label) != "" && strings.TrimSpace(in.Match) != "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "pass label or match, not both"}
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderVictoriaMetrics, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	from, to, err := window(h.Now(), in.From, in.To, time.Hour)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	out := MetricsLabelsResult{ConnectionID: rec.ID, Label: in.Label, Match: in.Match, From: from, To: to}
	switch {
	case strings.TrimSpace(in.Match) != "":
		series, err := session.MetricsSeries(ctx, in.Match, from, to, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Kind, out.Series = "series", series
	case strings.TrimSpace(in.Label) != "":
		values, err := session.MetricsLabelValues(ctx, in.Label, from, to, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Kind, out.Values = "values", values
	default:
		names, err := session.MetricsLabelNames(ctx, from, to, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Kind, out.Labels = "names", names
	}
	return out, nil
}

func (h *Handler) toolMetricsQuery(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Query        string `json:"query"`
		Instant      *bool  `json:"instant"`
		From         string `json:"from"`
		To           string `json:"to"`
		Step         string `json:"step"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "query is required"}
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	instant := in.Instant == nil || *in.Instant
	session, _, rpcErr := h.observabilitySession(caller, observability.ProviderVictoriaMetrics, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	span := 6 * time.Hour
	if instant {
		span = 5 * time.Minute
	}
	from, to, err := window(h.Now(), in.From, in.To, span)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	step, stepErr := parseStep(in.Step)
	if stepErr != nil {
		return nil, stepErr
	}
	var clamped bool
	if !instant {
		from, to, clamped, err = observability.Window(from, to, observability.MetricsMaxRange)
		if err != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
		}
		if step == 0 {
			step = observability.StepFor(to.Sub(from), observability.MetricsMaxPoints)
		} else if points := observability.PointsFor(to.Sub(from), step); points > observability.MetricsMaxPoints {
			step = observability.StepFor(to.Sub(from), observability.MetricsMaxPoints)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	result, err := session.MetricsQuery(ctx, in.Query, from, to, step, instant)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{
		"from": from, "to": to, "instant": instant,
		"stepSeconds": result.StepSeconds, "clamped": clamped,
		"resultType": result.ResultType, "series": result.Series, "truncated": result.Truncated,
	}, nil
}

// LogsLabelsResult is the logs_labels result.
type LogsLabelsResult struct {
	ConnectionID string    `json:"connectionId"`
	Kind         string    `json:"kind"`
	Label        string    `json:"label,omitempty"`
	Query        string    `json:"query,omitempty"`
	Labels       []string  `json:"labels,omitempty"`
	Values       []string  `json:"values,omitempty"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
}

func (h *Handler) toolLogsLabels(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Label        string `json:"label"`
		Query        string `json:"query"`
		From         string `json:"from"`
		To           string `json:"to"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderLoki, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	from, to, err := window(h.Now(), in.From, in.To, time.Hour)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	out := LogsLabelsResult{ConnectionID: rec.ID, Label: in.Label, Query: in.Query, From: from, To: to}
	if strings.TrimSpace(in.Label) != "" {
		values, err := session.LogsLabelValues(ctx, in.Label, in.Query, from, to, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Kind, out.Values = "values", values
	} else {
		names, err := session.LogsLabelNames(ctx, in.Query, from, to, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Kind, out.Labels = "names", names
	}
	return out, nil
}

// LogsQueryResult adds the guardrail's findings to a log query result, so an
// empty answer says why it is empty.
type LogsQueryResult struct {
	observability.LogSet
	ConnectionID string    `json:"connectionId"`
	Query        string    `json:"query"`
	From         time.Time `json:"from"`
	To           time.Time `json:"to"`
	Clamped      bool      `json:"clamped,omitempty"`
	Note         string    `json:"note,omitempty"`
}

func (h *Handler) toolLogsQuery(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Query        string `json:"query"`
		From         string `json:"from"`
		To           string `json:"to"`
		Limit        int    `json:"limit"`
		Direction    string `json:"direction"`
		Step         string `json:"step"`
		Check        *bool  `json:"check"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Query) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "query is required"}
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderLoki, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	from, to, err := window(h.Now(), in.From, in.To, time.Hour)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	from, to, clamped, err := observability.Window(from, to, observability.LogsMaxRange)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	step, stepErr := parseStep(in.Step)
	if stepErr != nil {
		return nil, stepErr
	}
	limit := observability.ClampLimit(in.Limit, observability.LogsMaxLines, observability.LogsMaxLines)
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	out := LogsQueryResult{ConnectionID: rec.ID, Query: in.Query, From: from, To: to, Clamped: clamped}
	if in.Check == nil || *in.Check {
		stats, err := session.LogsStats(ctx, in.Query, from, to)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		out.Stats = stats
		if stats.Entries == 0 {
			out.Lines = []observability.LogLine{}
			out.Note = "the selector matched nothing in this window; check the label values with logs_labels or widen the range"
			return out, nil
		}
		if stats.Bytes > observability.LogsMaxBytes {
			return nil, &rpcError{Code: codeInvalidParams, Message: "this selector would scan " + humanBytes(stats.Bytes) + ", over the 100 GiB limit; narrow the range or add a line filter"}
		}
	}
	set, err := session.LogsQuery(ctx, in.Query, from, to, limit, in.Direction, step)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	out.LogSet = set
	return out, nil
}

func (h *Handler) toolErrorsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Org          string `json:"org"`
		Project      string `json:"project"`
		Query        string `json:"query"`
		Environment  string `json:"environment"`
		From         string `json:"from"`
		To           string `json:"to"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderGlitchTip, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	from, to, err := window(h.Now(), in.From, in.To, 0)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if in.From == "" {
		from = time.Time{}
	}
	if in.To == "" {
		to = time.Time{}
	}
	limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	issues, err := session.ErrorsList(ctx, in.Org, in.Project, in.Query, in.Environment, from, to, limit)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "issues": issues, "count": len(issues)}, nil
}

func (h *Handler) toolErrorsGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Issue        string `json:"issue"`
		Event        string `json:"event"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.Issue) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "issue is required"}
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderGlitchTip, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	event, err := session.ErrorsGet(ctx, in.Issue, in.Event)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "event": event}, nil
}

func (h *Handler) toolGrafanaAnnotations(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Tags         []string `json:"tags"`
		From         string   `json:"from"`
		To           string   `json:"to"`
		Limit        int      `json:"limit"`
		ConnectionID string   `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderGrafana, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	from, to, err := window(h.Now(), in.From, in.To, 24*time.Hour)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	annotations, err := session.Annotations(ctx, in.Tags, from, to, limit)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "annotations": annotations, "count": len(annotations)}, nil
}

func (h *Handler) toolGrafanaAlerts(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderGrafana, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	alerts, err := session.Alerts(ctx)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "alerts": alerts, "count": len(alerts)}, nil
}

func (h *Handler) toolGrafanaDashboards(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Query        string `json:"query"`
		UID          string `json:"uid"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderGrafana, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	if strings.TrimSpace(in.UID) != "" {
		detail, err := session.DashboardQueries(ctx, in.UID)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		return map[string]any{"connectionId": rec.ID, "kind": "dashboard", "dashboard": detail}, nil
	}
	limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
	dashboards, err := session.DashboardSearch(ctx, in.Query, limit)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "kind": "search", "dashboards": dashboards, "count": len(dashboards)}, nil
}

func (h *Handler) toolDeploymentsList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Application  string `json:"application"`
		Skip         int    `json:"skip"`
		Take         int    `json:"take"`
		Limit        int    `json:"limit"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderCoolify, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	if strings.TrimSpace(in.Application) == "" {
		limit := observability.ClampLimit(in.Limit, observability.DefaultLimit, observability.MaxLimit)
		apps, err := session.Applications(ctx, limit)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
		return map[string]any{"connectionId": rec.ID, "kind": "applications", "applications": apps, "count": len(apps)}, nil
	}
	take := in.Take
	if take <= 0 {
		take = 10
	}
	skip := in.Skip
	if skip < 0 {
		skip = 0
	}
	deployments, err := session.Deployments(ctx, in.Application, skip, take)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "kind": "deployments", "application": in.Application, "deployments": deployments, "count": len(deployments)}, nil
}

func (h *Handler) toolDeploymentsGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		UUID         string `json:"uuid"`
		ConnectionID string `json:"connectionId"`
	}
	if err := observabilityArgs(args, &in); err != nil {
		return nil, err
	}
	if strings.TrimSpace(in.UUID) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "uuid is required"}
	}
	if rpcErr := h.observabilityReady(caller); rpcErr != nil {
		return nil, rpcErr
	}
	session, rec, rpcErr := h.observabilitySession(caller, observability.ProviderCoolify, in.ConnectionID)
	if rpcErr != nil {
		return nil, rpcErr
	}
	ctx, cancel := context.WithTimeout(context.Background(), observability.DefaultTimeout)
	defer cancel()
	deployment, err := session.Deployment(ctx, in.UUID)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	return map[string]any{"connectionId": rec.ID, "deployment": deployment}, nil
}

// humanBytes renders a byte count for a refusal message a person reads.
func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return itoa(n) + " B"
	}
	div, exp := int64(unit), 0
	for value := n / unit; value >= unit; value /= unit {
		div *= unit
		exp++
	}
	return trimFloat(float64(n)/float64(div)) + " " + string("KMGTPE"[exp]) + "iB"
}

func itoa(n int64) string {
	if n == 0 {
		return "0"
	}
	neg := n < 0
	if neg {
		n = -n
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

func trimFloat(f float64) string {
	rounded := float64(int64(f*10+0.5)) / 10
	whole := int64(rounded)
	if rounded == float64(whole) {
		return itoa(whole)
	}
	return itoa(whole) + "." + string(byte('0'+int64(rounded*10)%10))
}

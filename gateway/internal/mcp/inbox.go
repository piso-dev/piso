package mcp

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"

	"piso/gateway/internal/store"
	gtwc "piso/gateway/internal/technocore"
)

// CoordinatorDo signs a request to the coordinator. Tests inject a fake.
// A nil function, an empty caller PrincipalID, or ErrUnpaired is unpaired.
type CoordinatorDo func(method, path string, query url.Values, body []byte) (status int, payload []byte, err error)

func (h *Handler) registerInbox() {
	idSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"id": map[string]any{"type": "string"},
		},
		"required": []string{"id"},
	}
	h.Register(Tool{
		Name:        "inbox_list",
		Description: "Runnable work this worker may claim or resume. Excludes waiting, terminal, and other workers’ leased tasks. Capped at 50 by default; pass limit (max 200).",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"status": map[string]any{"type": "string"},
				"limit":  map[string]any{"type": "integer", "minimum": 1, "maximum": 200},
			},
		},
		Call: h.toolInboxList,
	})
	h.Register(Tool{
		Name:        "inbox_get",
		Description: "Read authorized task context in any state: directives, feedback, waits, checkpoint, artifacts, and execution history.",
		InputSchema: idSchema,
		Call:        h.toolInboxGet,
	})
	h.Register(Tool{
		Name:        "directives_list",
		Description: "Active directives for this worker's account, each with a short code (D1, D2, …). Read them at session start, the way you read repositories and boosters: they are development preferences, not tasks, and a session with no task still gets the account-wide ones. Label-scoped directives arrive with their task in inbox_get. Name a directive by its code when you follow it.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolDirectivesList,
	})
	// All writes carry an idempotency key; attemptId fences every execution write.
	for _, spec := range []struct {
		name        string
		description string
		required    []string
	}{
		{"claim", "Claim runnable work atomically. Returns attemptId; a conflict is normal.", nil},
		{"renew", "Renew the current unexpired execution lease.", []string{"attemptId"}},
		{"update", "Persist findings, artifacts, and a handoff checkpoint.", []string{"attemptId", "summary"}},
		{"wait", "Atomically checkpoint, create a wait, and end execution. Exit after success.", []string{"attemptId", "summary", "checkpoint", "reason"}},
		{"release", "Checkpoint and give runnable work back without blocking it.", []string{"attemptId", "summary", "checkpoint"}},
		{"complete", "Finish work whose acceptance criteria are met; a PR normally waits for review instead.", []string{"attemptId", "summary"}},
		{"fail", "Terminal failure of the goal, supported by evidence. Use wait/stuck for uncertainty.", []string{"attemptId", "summary", "evidence"}},
	} {
		op := spec.name
		properties := map[string]any{}
		for _, key := range []string{"id", "requestId", "attemptId", "summary", "checkpoint", "question", "evidence"} {
			properties[key] = map[string]any{"type": "string"}
		}
		properties["reason"] = map[string]any{"type": "string", "enum": []string{"review", "needs_input", "external_dependency", "stuck"}}
		properties["ttl"] = map[string]any{"type": "integer", "minimum": 60, "maximum": 86400}
		properties["artifacts"] = map[string]any{"type": "array", "items": map[string]any{"type": "object"}}
		required := append([]string{"id", "requestId"}, spec.required...)
		h.Register(Tool{
			Name: "task_" + op, Description: spec.description,
			InputSchema: map[string]any{"type": "object", "properties": properties, "required": required, "additionalProperties": false},
			Write:       true,
			Call: func(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
				var body map[string]any
				if err := json.Unmarshal(args, &body); err != nil || body == nil {
					return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
				}
				return h.postTask(caller, args, "/"+op, body)
			},
		})
	}
	// task_usage is the only task write that is not a lifecycle transition: it
	// records the pi session's token/cost totals after the session ends, and the
	// attempt it names is usually already ended. It is sent by the unattended
	// watcher, not by pi, so it can land after complete/fail/release.
	h.Register(Tool{
		Name:        "task_usage",
		Description: "Record the pi session's token and cost totals for one attempt, after that session ends. The unattended watcher sums them from the session file. Cost is null when the provider did not report it; tokens are always recorded. A resumed task reports only the lines its own attempt wrote.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":           map[string]any{"type": "string"},
				"requestId":    map[string]any{"type": "string"},
				"attemptId":    map[string]any{"type": "string"},
				"messages":     map[string]any{"type": "integer", "minimum": 0},
				"input":        map[string]any{"type": "integer", "minimum": 0},
				"output":       map[string]any{"type": "integer", "minimum": 0},
				"cacheRead":    map[string]any{"type": "integer", "minimum": 0},
				"cacheWrite":   map[string]any{"type": "integer", "minimum": 0},
				"reasoning":    map[string]any{"type": "integer", "minimum": 0},
				"totalTokens":  map[string]any{"type": "integer", "minimum": 0},
				"costUsd":      map[string]any{"type": []string{"number", "null"}},
				"costReported": map[string]any{"type": "boolean"},
				"byModel":      map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
			},
			"required":             []string{"id", "requestId", "attemptId"},
			"additionalProperties": false,
		},
		Write: true,
		Call: func(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
			var body map[string]any
			if err := json.Unmarshal(args, &body); err != nil || body == nil {
				return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
			}
			return h.postTask(caller, args, "/usage", body)
		},
	})
	h.Register(Tool{
		Name:        "task_propose",
		Description: "Propose a structural change you found but were not asked to do: a repo-wide convention, architecture, or dependency upgrade that brings the project in line with a booster or an upstream standard. Not for failing tests, lint, missing guards, or routine cleanup — fix those in place when small or note them in the handoff. The proposal becomes a real task in the 'proposed' state that nobody can claim until a human approves it in Needs you; rejecting it cancels it. Pass the same requestId on retries so a duplicate proposal is not created.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId":          map[string]any{"type": "string"},
				"title":              map[string]any{"type": "string"},
				"body":               map[string]any{"type": "string"},
				"acceptanceCriteria": map[string]any{"type": "string"},
				"labels":             map[string]any{"type": "object"},
				"priority":           map[string]any{"type": "integer"},
			},
			"required": []string{"requestId", "title", "body"},
		},
		Write: true,
		Call:  h.toolTaskPropose,
	})
	proposalProperties := map[string]any{
		"id":                 map[string]any{"type": "string"},
		"requestId":          map[string]any{"type": "string"},
		"title":              map[string]any{"type": "string"},
		"body":               map[string]any{"type": "string"},
		"acceptanceCriteria": map[string]any{"type": "string"},
		"labels":             map[string]any{"type": "object"},
		"priority":           map[string]any{"type": "integer"},
	}
	h.Register(Tool{
		Name:        "task_propose_edit",
		Description: "Revise a proposal you made that a human has not decided yet. Only the fields you pass change, and the approval card shows the new text; once it is approved or rejected the proposal is frozen, so claim the task instead.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           proposalProperties,
			"required":             []string{"id", "requestId"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolTaskProposeEdit,
	})
	withdrawProperties := map[string]any{
		"id":        map[string]any{"type": "string"},
		"requestId": map[string]any{"type": "string"},
		"reason":    map[string]any{"type": "string"},
	}
	h.Register(Tool{
		Name:        "task_propose_withdraw",
		Description: "Take back your own proposal while it is still undecided. It becomes cancelled, its approval card disappears, and the reason stays on the task for the audit trail.",
		InputSchema: map[string]any{
			"type":                 "object",
			"properties":           withdrawProperties,
			"required":             []string{"id", "requestId"},
			"additionalProperties": false,
		},
		Write: true,
		Call:  h.toolTaskProposeWithdraw,
	})
}

// proposalBody keeps only the keys the caller actually sent, so an edit is a
// patch rather than a full rewrite that would blank the fields it omits.
func proposalBody(in map[string]any, keys ...string) (map[string]any, *rpcError) {
	requestID, _ := in["requestId"].(string)
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "requestId required"}
	}
	body := map[string]any{"requestId": requestID}
	for _, key := range keys {
		value, ok := in[key]
		if !ok || value == nil {
			continue
		}
		if text, isText := value.(string); isText && strings.TrimSpace(text) == "" {
			continue // An empty string means "leave it alone", not "erase it".
		}
		body[key] = value
	}
	return body, nil
}

func (h *Handler) toolTaskProposeEdit(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	var in map[string]any
	if err := json.Unmarshal(args, &in); err != nil || in == nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
	}
	body, rpcErr := proposalBody(in,
		"title", "body", "acceptanceCriteria", "labels", "priority")
	if rpcErr != nil {
		return nil, rpcErr
	}
	if len(body) == 1 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "nothing to change"}
	}
	return h.postTask(caller, args, "/proposal/edit", body)
}

func (h *Handler) toolTaskProposeWithdraw(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	var in map[string]any
	if err := json.Unmarshal(args, &in); err != nil || in == nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
	}
	body, rpcErr := proposalBody(in, "reason")
	if rpcErr != nil {
		return nil, rpcErr
	}
	return h.postTask(caller, args, "/proposal/withdraw", body)
}

func rejectWorkerArg(args json.RawMessage) *rpcError {
	if len(args) == 0 || string(args) == "null" {
		return nil
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		return nil
	}
	if _, ok := m["worker"]; ok {
		return &rpcError{Code: codeInvalidParams, Message: "worker argument is rejected"}
	}
	if _, ok := m["workerId"]; ok {
		return &rpcError{Code: codeInvalidParams, Message: "worker argument is rejected"}
	}
	return nil
}

func safeID(id string) (string, *rpcError) {
	id = strings.TrimSpace(id)
	if id == "" || strings.ContainsAny(id, "/?#") {
		return "", &rpcError{Code: codeInvalidParams, Message: "id required"}
	}
	return id, nil
}

func unpairedDoc() map[string]any {
	return map[string]any{"status": "unpaired", "tasks": []any{}}
}

func (h *Handler) coord(caller store.WorkerRec, method, path string, extra url.Values, body []byte) (int, map[string]any, *rpcError) {
	if strings.TrimSpace(caller.PrincipalID) == "" {
		return 0, nil, &rpcError{Code: codeServer, Message: "worker not enrolled with coordinator; local enrollment is pending"}
	}
	if h.CoordinatorDo == nil {
		return 0, unpairedDoc(), nil
	}
	q := url.Values{}
	q.Set("worker", caller.PrincipalID)
	for k, vs := range extra {
		for _, v := range vs {
			q.Add(k, v)
		}
	}
	status, payload, err := h.CoordinatorDo(method, path, q, body)
	if err != nil {
		if errors.Is(err, gtwc.ErrUnpaired) {
			return 0, unpairedDoc(), nil
		}
		return 0, nil, &rpcError{Code: codeServer, Message: "coordinator unavailable"}
	}
	var doc map[string]any
	if len(payload) > 0 {
		_ = json.Unmarshal(payload, &doc)
	}
	if doc == nil {
		doc = map[string]any{}
	}
	return status, doc, nil
}

func coordErr(status int, doc map[string]any) *rpcError {
	msg := "coordinator error"
	if err, ok := doc["error"].(string); ok && err != "" {
		msg = err
	}
	switch status {
	case http.StatusNotFound:
		msg = "not found"
	case http.StatusConflict:
		msg = "conflict"
	case http.StatusBadRequest:
		if msg == "coordinator error" {
			msg = "invalid request"
		}
	}
	return &rpcError{Code: codeServer, Message: msg}
}

func (h *Handler) toolInboxList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	extra := url.Values{}
	var in struct {
		Status string `json:"status"`
		Limit  int    `json:"limit"`
	}
	_ = json.Unmarshal(args, &in)
	if strings.TrimSpace(in.Status) != "" {
		extra.Set("status", strings.TrimSpace(in.Status))
	}
	if in.Limit > 0 {
		extra.Set("limit", strconv.Itoa(in.Limit))
	}
	status, doc, rpcErr := h.coord(caller, http.MethodGet, "/api/v1/inbox", extra, nil)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if status == 0 {
		return doc, nil
	}
	if status == http.StatusNotFound {
		return map[string]any{"status": "ok", "tasks": []any{}}, nil
	}
	if status >= 400 {
		return nil, coordErr(status, doc)
	}
	if _, ok := doc["status"]; !ok {
		doc["status"] = "ok"
	}
	return doc, nil
}

func (h *Handler) toolInboxGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id required"}
	}
	id, err := safeID(in.ID)
	if err != nil {
		return nil, err
	}
	status, doc, rpcErr := h.coord(caller, http.MethodGet, "/api/v1/inbox/"+id, nil, nil)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if status == 0 {
		return doc, nil
	}
	if status >= 400 {
		return nil, coordErr(status, doc)
	}
	return doc, nil
}

func (h *Handler) toolDirectivesList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	if len(args) != 0 {
		var in map[string]json.RawMessage
		if err := json.Unmarshal(args, &in); err != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "directives_list takes no arguments"}
		}
	}
	status, doc, rpcErr := h.coord(caller, http.MethodGet, "/api/v1/directives", nil, nil)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if status == 0 {
		return doc, nil
	}
	if status == http.StatusNotFound {
		return map[string]any{"status": "ok", "directives": []any{}}, nil
	}
	if status >= 400 {
		return nil, coordErr(status, doc)
	}
	if _, ok := doc["status"]; !ok {
		doc["status"] = "ok"
	}
	return doc, nil
}

func (h *Handler) postTask(caller store.WorkerRec, args json.RawMessage, suffix string, body map[string]any) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id required"}
	}
	id, err := safeID(in.ID)
	if err != nil {
		return nil, err
	}
	raw, _ := json.Marshal(body)
	status, doc, rpcErr := h.coord(caller, http.MethodPost, "/api/v1/tasks/"+id+suffix, nil, raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if status == 0 {
		return doc, nil
	}
	if status >= 400 {
		return nil, coordErr(status, doc)
	}
	return doc, nil
}

// Named entry point retained for callers that claim directly rather than via tools/call.
func (h *Handler) toolTaskClaim(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var body map[string]any
	if err := json.Unmarshal(args, &body); err != nil || body == nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
	}
	return h.postTask(caller, args, "/claim", body)
}

func (h *Handler) toolTaskPropose(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if err := rejectWorkerArg(args); err != nil {
		return nil, err
	}
	var in struct {
		RequestID          string         `json:"requestId"`
		Title              string         `json:"title"`
		Body               string         `json:"body"`
		AcceptanceCriteria string         `json:"acceptanceCriteria"`
		Labels             map[string]any `json:"labels"`
		Priority           *int           `json:"priority"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "object required"}
	}
	if strings.TrimSpace(in.RequestID) == "" || strings.TrimSpace(in.Title) == "" || strings.TrimSpace(in.Body) == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "requestId, title, and body required"}
	}
	body := map[string]any{
		"requestId": strings.TrimSpace(in.RequestID),
		"title":     strings.TrimSpace(in.Title),
		"body":      in.Body,
	}
	if strings.TrimSpace(in.AcceptanceCriteria) != "" {
		body["acceptanceCriteria"] = in.AcceptanceCriteria
	}
	if len(in.Labels) > 0 {
		body["labels"] = in.Labels
	}
	if in.Priority != nil {
		body["priority"] = *in.Priority
	}
	raw, _ := json.Marshal(body)
	status, doc, rpcErr := h.coord(caller, http.MethodPost, "/api/v1/tasks/propose", nil, raw)
	if rpcErr != nil {
		return nil, rpcErr
	}
	if status == 0 {
		return doc, nil
	}
	if status >= 400 {
		return nil, coordErr(status, doc)
	}
	return doc, nil
}

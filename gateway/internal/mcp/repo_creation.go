package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
	"time"
)

func (h *Handler) registerRepoCreation() {
	props := map[string]any{}
	for _, key := range []string{"requestId", "connectionId", "owner", "ownerType", "name", "description", "visibility", "rationale"} {
		props[key] = map[string]any{"type": "string"}
	}
	props["ownerType"] = map[string]any{"type": "string", "enum": []string{"user", "organization"}}
	props["visibility"] = map[string]any{"type": "string", "enum": []string{"private", "public"}}
	h.Register(Tool{Name: "propose_git_repo_creation", Description: "Request creation of a Git repository using an assigned connection. On Gitea the repository is initialized with a README and a first commit on master, so a fork has a base branch for a pull request; GitHub repositories are created empty. By default creates an immutable proposal in the dashboard kanban. If Allow repository creation without approval is enabled, the gateway creates it immediately with NO proposal card. Specify user for the authenticated token account or organization for an organization. Reuse requestId and identical payload after a lost response: retries read the stored result and never repeat creation. Permission failures and unknown outcomes are returned in status/error. Git credentials and execution stay in the gateway.", Write: true, InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": props, "required": []string{"requestId", "connectionId", "owner", "ownerType", "name", "visibility", "rationale"}}, Call: h.toolProposeRepoCreation})
	h.Register(Tool{Name: "git_repo_creation_status", Description: "Read the durable result of your own repository creation request. Cannot approve or retry execution.", InputSchema: map[string]any{"type": "object", "additionalProperties": false, "properties": map[string]any{"id": map[string]any{"type": "string"}}, "required": []string{"id"}}, Call: func(c store.WorkerRec, args json.RawMessage) (any, *rpcError) {
		var in struct {
			ID string `json:"id"`
		}
		if err := repoArgs(args, &in); err != nil {
			return nil, err
		}
		r, ok := h.Store.RepoCreation(in.ID)
		if !ok || r.Worker != c.Name {
			return nil, &rpcError{Code: codeServer, Message: "repository request not found"}
		}
		return r, nil
	}})
}
func repoArgs(raw json.RawMessage, out any) *rpcError {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) || dec.Decode(out) != nil || dec.Decode(new(any)) != io.EOF {
		return &rpcError{Code: codeInvalidParams, Message: "invalid repository request arguments"}
	}
	return nil
}
func (h *Handler) toolProposeRepoCreation(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID    string `json:"requestId"`
		ConnectionID string `json:"connectionId"`
		gitaccess.Creation
		Rationale string `json:"rationale"`
	}
	if err := repoArgs(args, &in); err != nil {
		return nil, err
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "repository creation unavailable"}
	}
	r, created, err := h.Store.ProposeRepoCreation(caller, in.RequestID, in.ConnectionID, in.Creation, in.Rationale)
	if err != nil {
		return nil, &rpcError{Code: codeServer, Message: err.Error()}
	}
	if created && r.Automatic {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		r, err = h.Store.ExecuteRepoCreation(ctx, h.GitHTTPClient, r.ID, r.Revision, false)
		if err != nil {
			return nil, &rpcError{Code: codeServer, Message: err.Error()}
		}
	}
	return r, nil
}

package mcp

import (
	"context"
	"encoding/json"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
)

func (h *Handler) registerGit() {
	h.Register(Tool{Name: "user_repositories", Description: "List HTTPS repositories discoverable with Git tokens assigned to this worker. Returns connection identifiers and operator-provided capability hints (unverified, not enforced by Piso). Pagination failures return complete=false and errors. A listing does not prove write access. No credentials are returned.", InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false}, Call: h.toolUserRepositories})
	h.Register(Tool{
		Name:        "git_actions_secret_list",
		Description: "List the names of Actions secrets a repository and its organization declare. Values are never returned. Give repository (owner/name) and/or organization; the organization defaults to the repository owner. Read-only.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"repository":   map[string]any{"type": "string", "description": "Repository as owner/name."},
				"organization": map[string]any{"type": "string", "description": "Organization whose shared secret names are wanted."},
			},
			"additionalProperties": false,
		},
		Call: h.toolGitActionsSecretList,
	})
}
func (h *Handler) toolUserRepositories(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if len(args) > 0 {
		var in map[string]json.RawMessage
		if json.Unmarshal(args, &in) != nil || len(in) != 0 {
			return nil, &rpcError{Code: codeInvalidParams, Message: "user_repositories takes no arguments"}
		}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "repository discovery unavailable"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := gitaccess.EmptyListing()
	seen := map[string]bool{}
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != gitaccess.Kind || rec.Git == nil || !h.Store.SecretVisibleToWorker(rec, caller.Slug) {
			continue
		}
		listing := gitaccess.List(ctx, h.GitHTTPClient, *rec.Git, rec.Value, rec.ID)
		out.Complete = out.Complete && listing.Complete
		out.Errors = append(out.Errors, listing.Errors...)
		out.Hints[rec.ID] = rec.Git.Hints
		for _, repo := range listing.Repositories {
			key := repo.ConnectionID + "\x00" + repo.CloneURL
			if !seen[key] {
				seen[key] = true
				out.Repositories = append(out.Repositories, repo)
			}
		}
	}
	sort.Slice(out.Repositories, func(i, j int) bool {
		a, b := out.Repositories[i], out.Repositories[j]
		if a.CloneURL == b.CloneURL {
			return a.ConnectionID < b.ConnectionID
		}
		return a.CloneURL < b.CloneURL
	})
	return out, nil
}

// gitActionsSecretListing is a names-only view of Actions secrets. Neither a
// value nor a raw provider object is part of it.
type gitActionsSecretListing struct {
	Connections []gitActionsSecretConnection `json:"connections"`
	Complete    bool                         `json:"complete"`
	Errors      []gitaccess.ListingError     `json:"errors"`
}

type gitActionsSecretConnection struct {
	ConnectionID        string   `json:"connectionId"`
	Name                string   `json:"name"`
	Repository          string   `json:"repository,omitempty"`
	Organization        string   `json:"organization,omitempty"`
	RepositorySecrets   []string `json:"repositorySecrets,omitempty"`
	OrganizationSecrets []string `json:"organizationSecrets,omitempty"`
}

func (h *Handler) toolGitActionsSecretList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		Repository   string `json:"repository"`
		Organization string `json:"organization"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "repository or organization is required"}
	}
	repo := strings.TrimSpace(in.Repository)
	org := strings.TrimSpace(in.Organization)
	if repo != "" {
		parts := strings.Split(repo, "/")
		if len(parts) != 2 || parts[0] == "" || parts[1] == "" {
			return nil, &rpcError{Code: codeInvalidParams, Message: "repository must be owner/name"}
		}
		if org == "" {
			org = parts[0]
		}
	}
	if repo == "" && org == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "repository or organization is required"}
	}
	if caller.InternetDisabled {
		return nil, &rpcError{Code: codeServer, Message: "internet access is disabled for this worker"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "secret listing unavailable"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out := &gitActionsSecretListing{Complete: true, Errors: []gitaccess.ListingError{}}
	for _, rec := range h.Store.Secrets() {
		if rec.Kind != gitaccess.Kind || rec.Git == nil || !h.Store.SecretVisibleToWorker(rec, caller.Slug) {
			continue
		}
		conn := gitActionsSecretConnection{ConnectionID: rec.ID, Name: rec.Name, Repository: repo, Organization: org}
		if repo != "" {
			names, err := gitaccess.ListRepositoryActionsSecrets(ctx, h.GitHTTPClient, *rec.Git, rec.GitToken(true), repo)
			if err != nil {
				out.Complete = false
				out.Errors = append(out.Errors, gitaccess.ListingError{ConnectionID: rec.ID, Message: err.Error()})
			} else {
				conn.RepositorySecrets = names
			}
		}
		if org != "" {
			names, err := gitaccess.ListOrgActionsSecrets(ctx, h.GitHTTPClient, *rec.Git, rec.GitToken(true), org)
			if err != nil {
				out.Complete = false
				out.Errors = append(out.Errors, gitaccess.ListingError{ConnectionID: rec.ID, Message: err.Error()})
			} else {
				conn.OrganizationSecrets = names
			}
		}
		out.Connections = append(out.Connections, conn)
	}
	return out, nil
}

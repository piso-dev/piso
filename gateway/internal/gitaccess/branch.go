package gitaccess

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrBranchNotFound means the branch does not exist at the instance. It is a
// normal "not yet" for a gate, not a hard failure.
var ErrBranchNotFound = errors.New("branch not found")

// GetBranch returns the commit SHA at the tip of a branch. The repository is
// "owner/name". The API base and token come from the pinned connection, so a
// server-supplied URL is never followed and the token never leaves the
// configured host.
func GetBranch(ctx context.Context, client *http.Client, c Config, token, repository, branch string) (string, error) {
	normalized, _, err := c.Normalize()
	if err != nil {
		return "", fmt.Errorf("invalid Git connection configuration")
	}
	c = normalized
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("repository must be owner/name")
	}
	branch = strings.TrimSpace(branch)
	if branch == "" || strings.ContainsAny(branch, "/\\?# ") || strings.Contains(branch, "..") {
		return "", fmt.Errorf("invalid branch name")
	}
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	path := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/branches/" + url.PathEscape(branch)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.APIBase()+path, nil)
	if err != nil {
		return "", fmt.Errorf("invalid branch endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-git-gate")
	resp, err := pinned.Do(req)
	if err != nil {
		return "", fmt.Errorf("branch read failed; check connectivity or retry")
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return "", ErrBranchNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("branch read returned HTTP %d; check the token or retry", resp.StatusCode)
	}
	if readErr != nil || len(raw) > 1<<20 {
		return "", fmt.Errorf("branch response could not be read")
	}
	var wire struct {
		Commit struct {
			SHA string `json:"sha"`
			ID  string `json:"id"`
		} `json:"commit"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return "", fmt.Errorf("invalid branch response")
	}
	sha := strings.TrimSpace(wire.Commit.SHA)
	if sha == "" {
		sha = strings.TrimSpace(wire.Commit.ID)
	}
	if sha == "" {
		return "", fmt.Errorf("branch response named no commit")
	}
	return sha, nil
}

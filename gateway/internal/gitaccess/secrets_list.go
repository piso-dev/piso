package gitaccess

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// SecretNames is a names-only read of Actions secrets. Values are never
// returned: the provider does not expose them after a write.

// ListRepositoryActionsSecrets returns the names of the Actions secrets a
// repository declares. The repository is "owner/name".
func ListRepositoryActionsSecrets(ctx context.Context, client *http.Client, c Config, token, repository string) ([]string, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return nil, fmt.Errorf("repository must be one owner and one name")
	}
	return listActionsSecrets(ctx, client, c, token, "/repos/"+url.PathEscape(owner)+"/"+url.PathEscape(name)+"/actions/secrets")
}

// ListOrgActionsSecrets returns the names of the Actions secrets an
// organization declares. It needs the organization read scope in addition to
// the repository scope.
func ListOrgActionsSecrets(ctx context.Context, client *http.Client, c Config, token, organization string) ([]string, error) {
	organization = strings.TrimSpace(organization)
	if !component.MatchString(organization) {
		return nil, fmt.Errorf("invalid organization")
	}
	return listActionsSecrets(ctx, client, c, token, "/orgs/"+url.PathEscape(organization)+"/actions/secrets")
}

// listActionsSecrets pages a secrets endpoint. Both Gitea and GitHub return an
// envelope with a "secrets" array of objects that carry a "name"; neither
// returns a value. Pagination uses the page-size bound, so a full final page
// costs one extra request for an empty page.
func listActionsSecrets(ctx context.Context, client *http.Client, c Config, token, base string) ([]string, error) {
	normalized, _, err := c.Normalize()
	if err != nil {
		return nil, fmt.Errorf("invalid Git connection configuration")
	}
	c = normalized
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	query := "?page=%d&per_page=100"
	if c.Provider == "gitea" {
		query = "?page=%d&limit=100"
	}
	names := []string{}
	seen := map[string]bool{}
	for page := 1; page <= 1000; page++ {
		endpoint := base + fmt.Sprintf(query, page)
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.APIBase()+endpoint, nil)
		if err != nil {
			return nil, fmt.Errorf("invalid secrets endpoint")
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "piso-git-secret-list")
		resp, err := pinned.Do(req)
		if err != nil {
			return nil, fmt.Errorf("secret listing failed; check connectivity or retry")
		}
		raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return nil, fmt.Errorf("Git server denied the secret listing (HTTP %d); check the token scopes", resp.StatusCode)
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("secret listing returned HTTP %d; check the token or retry", resp.StatusCode)
		}
		if readErr != nil || len(raw) > 1<<20 {
			return nil, fmt.Errorf("secret response could not be read")
		}
		var wire struct {
			Secrets []struct {
				Name string `json:"name"`
			} `json:"secrets"`
		}
		if err := json.Unmarshal(raw, &wire); err != nil {
			return nil, fmt.Errorf("invalid secret response")
		}
		for _, s := range wire.Secrets {
			if s.Name != "" && !seen[s.Name] {
				seen[s.Name] = true
				names = append(names, s.Name)
			}
		}
		if len(wire.Secrets) < 100 {
			return names, nil
		}
	}
	return nil, fmt.Errorf("secret pagination exceeded the safety limit")
}

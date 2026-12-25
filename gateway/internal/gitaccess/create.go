package gitaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
)

// Creation is an immutable, credential-free repository creation specification.
// user means the authenticated token account, never another personal account.
type Creation struct {
	Owner       string `json:"owner"`
	OwnerType   string `json:"ownerType"`
	Name        string `json:"name"`
	Description string `json:"description"`
	Visibility  string `json:"visibility"`
}

var component = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,99}$`)

func (in Creation) Validate() error {
	if !component.MatchString(in.Owner) || !component.MatchString(in.Name) || in.Owner == "." || in.Owner == ".." || in.Name == "." || in.Name == ".." {
		return fmt.Errorf("owner and repository name must be single valid Git path components (at most 100 characters)")
	}
	if in.OwnerType != "user" && in.OwnerType != "organization" {
		return fmt.Errorf("ownerType must be user or organization")
	}
	if in.Visibility != "private" && in.Visibility != "public" {
		return fmt.Errorf("visibility must be private or public")
	}
	if len(in.Description) > 2000 || strings.ContainsAny(in.Description, "\x00\r") {
		return fmt.Errorf("invalid repository description (maximum 2000 bytes)")
	}
	return nil
}

// CreationError never includes upstream response bodies or transport errors.
// Ambiguous means a mutation may have succeeded and must not be replayed.
type CreationError struct {
	Message   string
	Ambiguous bool
	Retryable bool
}

func (e *CreationError) Error() string { return e.Message }

// Create uses only locally constructed endpoints and refuses redirects. An
// existing repository is a conflict, not evidence this operation succeeded.
func Create(ctx context.Context, client *http.Client, c Config, token, id string, in Creation) (Repository, error) {
	fail := func(message string, ambiguous, retryable bool) (Repository, error) {
		return Repository{}, &CreationError{message, ambiguous, retryable}
	}
	if err := in.Validate(); err != nil {
		return fail(err.Error(), false, false)
	}
	normalized, _, err := c.Normalize()
	if err != nil {
		return fail("invalid Git connection configuration", false, false)
	}
	c = normalized
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request := func(method, endpoint string, body []byte) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.APIBase()+endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "piso-git-creation")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := pinned.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		if len(raw) > 1<<20 {
			err = fmt.Errorf("response too large")
		}
		return resp.StatusCode, raw, err
	}
	denied := func(status int) string {
		return fmt.Sprintf("Git server denied repository creation (HTTP %d). Check the token scopes and the account's permission to create repositories under the reviewed owner.", status)
	}
	endpoint := "/orgs/" + url.PathEscape(in.Owner) + "/repos"
	if in.OwnerType == "user" {
		if c.TokenType == "installation" {
			return fail("GitHub installation tokens cannot create personal repositories; select an organization and an appropriately permitted token", false, false)
		}
		code, raw, err := request("GET", "/user", nil)
		if code == 401 || code == 403 {
			return fail(denied(code), false, true)
		}
		if err != nil || code != 200 {
			return fail("Could not verify the authenticated Git account; check connectivity and token permissions", false, true)
		}
		var user struct {
			Login string `json:"login"`
		}
		if json.Unmarshal(raw, &user) != nil || !strings.EqualFold(user.Login, in.Owner) {
			return fail("The reviewed personal owner does not match the authenticated Git account", false, false)
		}
		endpoint = "/user/repos"
	}
	code, _, err := request("GET", "/repos/"+url.PathEscape(in.Owner)+"/"+url.PathEscape(in.Name), nil)
	if code == 200 {
		return fail("A repository already exists at this destination. It was not created by this request; inspect the Git server before submitting a different request.", false, false)
	}
	if code == 401 || code == 403 {
		return fail(denied(code), false, true)
	}
	if err != nil || code != 404 {
		return fail("Could not check the repository destination; no creation was attempted", false, true)
	}
	body := map[string]any{"name": in.Name, "description": in.Description, "private": in.Visibility == "private", "auto_init": false}
	if c.Provider == "gitea" {
		// Initialize the repository with a README and a first commit on master.
		// An empty repository has no base branch, so a fork of it has none and
		// cannot receive a pull request. Gitea accepts these fields on the create
		// call, so the repository is initialized in the same request that creates
		// it. GitHub is not supported here: its create call takes no branch name.
		body["auto_init"] = true
		body["default_branch"] = "master"
		body["readme"] = "Default"
	}
	payload, _ := json.Marshal(body)
	code, raw, err := request("POST", endpoint, payload)
	if code == 401 || code == 403 {
		return fail(denied(code), false, true)
	}
	if code == 400 || code == 404 || code == 409 || code == 422 {
		return fail(fmt.Sprintf("Git server rejected repository creation (HTTP %d). Check owner permissions, repository name, and token scopes.", code), false, true)
	}
	if err != nil || code != 201 {
		return fail("Repository creation outcome is unknown. Inspect the Git server; this request will not be automatically retried.", true, false)
	}
	var repo struct {
		FullName string `json:"full_name"`
		Private  bool   `json:"private"`
	}
	if json.Unmarshal(raw, &repo) != nil || !strings.EqualFold(repo.FullName, in.Owner+"/"+in.Name) || repo.Private != (in.Visibility == "private") {
		return fail("Git server returned an unexpected repository or visibility. Inspect the Git server; this request will not be retried.", true, false)
	}
	return Repository{Name: in.Owner + "/" + in.Name, CloneURL: c.BaseURL + "/" + url.PathEscape(in.Owner) + "/" + url.PathEscape(in.Name) + ".git", ConnectionID: id}, nil
}

// IsCreationEndpoint blocks worker traffic to creation routes, independently
// of the toggle: both automatic and approved creation belong to the gateway.
// Also cover Gitea's administrative personal-repository endpoint and imports.
func IsCreationEndpoint(method string, u *url.URL, c Config) bool {
	if method != http.MethodPost || u == nil {
		return false
	}
	api, err := url.Parse(c.APIBase())
	if err != nil || !strings.EqualFold(u.Host, api.Host) {
		return false
	}
	clean := path.Clean("/" + strings.ReplaceAll(u.Path, "\\", "/"))
	prefix := strings.TrimRight(api.Path, "/") + "/"
	if !strings.HasPrefix(clean, prefix) {
		return false
	}
	parts := strings.Split(strings.TrimPrefix(clean, prefix), "/")
	if len(parts) == 2 && (parts[0] == "user" && parts[1] == "repos" || parts[0] == "repos" && parts[1] == "migrate") {
		return true
	}
	if len(parts) == 3 && parts[0] == "orgs" && parts[2] == "repos" {
		return true
	}
	if len(parts) == 4 && parts[0] == "admin" && parts[1] == "users" && parts[3] == "repos" {
		return true
	}
	// GitHub template generation creates a new repository too.
	return len(parts) == 4 && parts[0] == "repos" && parts[3] == "generate"
}

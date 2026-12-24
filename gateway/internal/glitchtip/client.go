// Package glitchtip is the write half of the GlitchTip integration: the
// project-create call and the project-key read a deployment plan needs.
//
// The read-only observability adapter keeps its GET-only guarantee; this is a
// separate package because docs/observability.md says an observability write
// belongs in a separate proposal/approval slice, not in that adapter. Every
// call here is reached only through a human-approved plan step.
package glitchtip

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"
)

const maxBody = 1 << 20

// Auth is how the connection credential is presented. It mirrors the
// observability adapter's auth styles without importing it, so the two stay
// independent.
type Auth string

const (
	AuthBearer Auth = "bearer"
	AuthBasic  Auth = "basic"
	AuthNone   Auth = "none"
)

// Project is the subset of a GlitchTip project the plan steps use.
type Project struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// ProjectPatch is the settable half of a project. A nil field is left
// unchanged by GlitchTip.
type ProjectPatch struct {
	Name              *string `json:"name,omitempty"`
	Slug              *string `json:"slug,omitempty"`
	Platform          *string `json:"platform,omitempty"`
	EventThrottleRate *int    `json:"eventThrottleRate,omitempty"`
}

// Key is a project key (DSN). name may be empty; label is GlitchTip's own
// display name for the key.
type Key struct {
	ID    string            `json:"id"`
	Name  string            `json:"name"`
	Label string            `json:"label"`
	DSN   map[string]string `json:"dsn"`
}

// Alert is the subset of a project alert rule the plan steps use.
type Alert struct {
	ID   *int   `json:"id"`
	Name string `json:"name"`
}

// Error is a structured GlitchTip failure. It carries the method, the path and
// the HTTP status; it never carries the credential or a raw response body.
type Error struct {
	Method  string
	Path    string
	Status  int
	Message string
}

func (e *Error) Error() string {
	if e.Status != 0 {
		return fmt.Sprintf("GlitchTip %s %s failed: HTTP %d: %s", e.Method, e.Path, e.Status, e.Message)
	}
	return fmt.Sprintf("GlitchTip %s %s failed: %s", e.Method, e.Path, e.Message)
}

// Retryable reports whether a repeated attempt can succeed: a transport
// failure or a 5xx. A 4xx is a definite refusal and is never retried.
func (e *Error) Retryable() bool {
	return e.Status == 0 || e.Status >= 500
}

// Client speaks to one GlitchTip origin with one credential. base is the
// provider endpoint, for example https://glitchtip.example/api/0.
type Client struct {
	base   string
	auth   Auth
	token  string
	client *http.Client
}

// New builds a client. A nil HTTP client uses the default; base must already
// carry the /api/0 prefix.
func New(client *http.Client, base string, auth Auth, token string) *Client {
	if client == nil {
		client = http.DefaultClient
	}
	return &Client{
		base:   strings.TrimSuffix(strings.TrimSpace(base), "/"),
		auth:   auth,
		token:  token,
		client: client,
	}
}

// ListTeamProjects lists the projects a team already has, so a create step can
// reuse an existing project instead of failing on a duplicate name.
func (c *Client) ListTeamProjects(ctx context.Context, org, team string) ([]Project, error) {
	path := "/teams/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(team)) + "/projects/"
	var out []Project
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateProject creates a project under a team and returns it. GlitchTip's
// Sentry-compatible route is POST /api/0/teams/{org}/{team}/projects/ with
// {name, slug?, platform?}.
func (c *Client) CreateProject(ctx context.Context, org, team, name, slug, platform string) (Project, error) {
	body := map[string]any{"name": strings.TrimSpace(name)}
	if s := strings.TrimSpace(slug); s != "" {
		body["slug"] = s
	}
	if p := strings.TrimSpace(platform); p != "" {
		body["platform"] = p
	}
	path := "/teams/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(team)) + "/projects/"
	var out Project
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return Project{}, err
	}
	return out, nil
}

// ProjectDSN reads a project's client keys and returns the first public DSN.
// GlitchTip's route is GET /api/0/projects/{org}/{project}/keys/.
func (c *Client) ProjectDSN(ctx context.Context, org, slug string) (string, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/keys/"
	var keys []Key
	if err := c.do(ctx, http.MethodGet, path, nil, &keys); err != nil {
		return "", err
	}
	for _, k := range keys {
		if dsn := strings.TrimSpace(k.DSN["public"]); dsn != "" {
			return dsn, nil
		}
	}
	return "", &Error{Method: http.MethodGet, Path: path, Message: "the project has no DSN key"}
}

// Project reads one project, so an update can tell "already applied" from a
// vanished project.
func (c *Client) Project(ctx context.Context, org, slug string) (Project, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/"
	var out Project
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return Project{}, err
	}
	return out, nil
}

// UpdateProject applies a patch. GlitchTip's Sentry-compatible route is
// PUT /api/0/projects/{org}/{project}/.
func (c *Client) UpdateProject(ctx context.Context, org, slug string, patch ProjectPatch) (Project, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/"
	var out Project
	if err := c.do(ctx, http.MethodPut, path, patch, &out); err != nil {
		return Project{}, err
	}
	return out, nil
}

// DeleteProject removes a project. The caller decides whether a 404 is a
// success.
func (c *Client) DeleteProject(ctx context.Context, org, slug string) error {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/"
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// Keys lists a project's DSN keys.
func (c *Client) Keys(ctx context.Context, org, slug string) ([]Key, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/keys/"
	var out []Key
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateKey adds a DSN key with the given name.
func (c *Client) CreateKey(ctx context.Context, org, slug, name string) (Key, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/keys/"
	var out Key
	if err := c.do(ctx, http.MethodPost, path, map[string]any{"name": strings.TrimSpace(name)}, &out); err != nil {
		return Key{}, err
	}
	return out, nil
}

// DeleteKey removes one DSN key. The caller decides whether a 404 is a
// success.
func (c *Client) DeleteKey(ctx context.Context, org, slug, keyID string) error {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/keys/" + url.PathEscape(strings.TrimSpace(keyID)) + "/"
	return c.do(ctx, http.MethodDelete, path, nil, nil)
}

// Alerts lists a project's alert rules.
func (c *Client) Alerts(ctx context.Context, org, slug string) ([]Alert, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/alerts/"
	var out []Alert
	if err := c.do(ctx, http.MethodGet, path, nil, &out); err != nil {
		return nil, err
	}
	return out, nil
}

// CreateAlert adds an alert rule.
func (c *Client) CreateAlert(ctx context.Context, org, slug string, body any) (Alert, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/alerts/"
	var out Alert
	if err := c.do(ctx, http.MethodPost, path, body, &out); err != nil {
		return Alert{}, err
	}
	return out, nil
}

// UpdateAlert replaces an alert rule.
func (c *Client) UpdateAlert(ctx context.Context, org, slug string, id int, body any) (Alert, error) {
	path := "/projects/" + url.PathEscape(strings.TrimSpace(org)) + "/" + url.PathEscape(strings.TrimSpace(slug)) + "/alerts/" + url.PathEscape(strconv.Itoa(id)) + "/"
	var out Alert
	if err := c.do(ctx, http.MethodPut, path, body, &out); err != nil {
		return Alert{}, err
	}
	return out, nil
}

// do performs one request against the pinned origin. Redirects are never
// followed, the body is bounded, and errors are sanitized.
func (c *Client) do(ctx context.Context, method, path string, body any, out any) error {
	var reader io.Reader
	if body != nil {
		encoded, err := json.Marshal(body)
		if err != nil {
			return &Error{Method: method, Path: path, Message: "could not encode the request"}
		}
		reader = bytes.NewReader(encoded)
	}
	pinned := *c.client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, reader)
	if err != nil {
		return &Error{Method: method, Path: path, Message: "could not build the request"}
	}
	switch c.auth {
	case AuthNone:
	case AuthBasic:
		if c.token == "" {
			return &Error{Method: method, Path: path, Message: "credential is missing"}
		}
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(c.token)))
	default:
		if c.token == "" {
			return &Error{Method: method, Path: path, Message: "credential is missing"}
		}
		req.Header.Set("Authorization", "Bearer "+c.token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-glitchtip")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := pinned.Do(req)
	if err != nil {
		return &Error{Method: method, Path: path, Message: "request failed; check connectivity or retry"}
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if readErr != nil || len(raw) > maxBody {
		return &Error{Method: method, Path: path, Status: resp.StatusCode, Message: "response was too large to read"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return &Error{Method: method, Path: path, Status: resp.StatusCode, Message: redact(upstreamMessage(raw, resp.StatusCode), c.token)}
	}
	if out != nil && len(raw) > 0 {
		if err := json.Unmarshal(raw, out); err != nil {
			return &Error{Method: method, Path: path, Status: resp.StatusCode, Message: "unexpected response shape"}
		}
	}
	return nil
}

// redact removes the credential from an upstream message before it becomes an
// error or a log line.
func redact(message, token string) string {
	if token == "" {
		return message
	}
	if out := strings.ReplaceAll(message, token, "[redacted]"); out != message {
		return out
	}
	encoded := base64.StdEncoding.EncodeToString([]byte(token))
	if encoded == "" {
		return message
	}
	return strings.ReplaceAll(message, encoded, "[redacted]")
}

// upstreamMessage pulls a short message out of a JSON error body. A non-JSON
// body is a proxy, not the API, so only the status text is reported.
func upstreamMessage(raw []byte, status int) string {
	var env struct {
		Detail  string `json:"detail"`
		Error   string `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(raw, &env) == nil {
		for _, s := range []string{env.Detail, env.Error, env.Message} {
			if trimmed := strings.TrimSpace(s); trimmed != "" {
				return truncate(trimmed, 300)
			}
		}
	}
	if status != 0 {
		return http.StatusText(status)
	}
	return "request failed"
}

func truncate(s string, n int) string {
	if len(s) <= n {
		return s
	}
	cut := s[:n]
	for len(cut) > 0 && !utf8.ValidString(cut) {
		cut = cut[:len(cut)-1]
	}
	return cut + "…"
}

package gitaccess

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// VariableSpec is one plaintext repository Actions variable to write.
type VariableSpec struct {
	Name  string
	Value string
}

// VariableError never includes upstream response bodies or values.
type VariableError struct {
	Message   string
	Ambiguous bool
	Retryable bool
}

func (e *VariableError) Error() string { return e.Message }

// WorkflowRun is one Actions run's non-secret status. No log is part of it.
type WorkflowRun struct {
	ID          int64
	Path        string
	DisplayName string
	Status      string
	Conclusion  string
	HeadSHA     string
}

// WorkflowJob is one job within a run.
type WorkflowJob struct {
	ID         int64
	Name       string
	Status     string
	Conclusion string
}

func actionsClient(c Config, client *http.Client) (Config, *http.Client, error) {
	normalized, _, err := c.Normalize()
	if err != nil {
		return c, nil, fmt.Errorf("invalid Git connection configuration")
	}
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return normalized, &pinned, nil
}

func actionsRequest(ctx context.Context, client *http.Client, c Config, token, method, endpoint string, body []byte) (int, []byte, error) {
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.APIBase()+endpoint, reader)
	if err != nil {
		return 0, nil, fmt.Errorf("invalid Actions endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-git-actions")
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := client.Do(req)
	if err != nil {
		return 0, nil, fmt.Errorf("Actions request failed; check connectivity or retry")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if readErr != nil || len(raw) > 1<<20 {
		return resp.StatusCode, nil, fmt.Errorf("Actions response could not be read")
	}
	return resp.StatusCode, raw, nil
}

// ListWorkflowRuns returns the Actions runs for a commit. headSHA and event
// narrow the query; an empty value omits that filter.
func ListWorkflowRuns(ctx context.Context, client *http.Client, c Config, token, repository, headSHA, event string) ([]WorkflowRun, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return nil, fmt.Errorf("repository must be one owner and one name")
	}
	c, client, err := actionsClient(c, client)
	if err != nil {
		return nil, err
	}
	query := url.Values{}
	query.Set("limit", "50")
	if strings.TrimSpace(headSHA) != "" {
		query.Set("head_sha", strings.TrimSpace(headSHA))
	}
	if strings.TrimSpace(event) != "" {
		query.Set("event", strings.TrimSpace(event))
	}
	endpoint := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/runs?" + query.Encode()
	code, raw, err := actionsRequest(ctx, client, c, token, http.MethodGet, endpoint, nil)
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil, fmt.Errorf("Git server denied the Actions read (HTTP %d); check the token scopes", code)
	}
	if err != nil || code != http.StatusOK {
		return nil, fmt.Errorf("Actions run listing returned HTTP %d; check the token or retry", code)
	}
	var wire struct {
		WorkflowRuns []struct {
			ID           int64  `json:"id"`
			Path         string `json:"path"`
			DisplayTitle string `json:"display_title"`
			Status       string `json:"status"`
			Conclusion   string `json:"conclusion"`
			HeadSHA      string `json:"head_sha"`
		} `json:"workflow_runs"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("invalid Actions run response")
	}
	out := make([]WorkflowRun, 0, len(wire.WorkflowRuns))
	for _, r := range wire.WorkflowRuns {
		out = append(out, WorkflowRun{ID: r.ID, Path: r.Path, DisplayName: r.DisplayTitle, Status: r.Status, Conclusion: r.Conclusion, HeadSHA: r.HeadSHA})
	}
	return out, nil
}

// WorkflowRunJobs returns the jobs of one run.
func WorkflowRunJobs(ctx context.Context, client *http.Client, c Config, token, repository string, runID int64) ([]WorkflowJob, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return nil, fmt.Errorf("repository must be one owner and one name")
	}
	c, client, err := actionsClient(c, client)
	if err != nil {
		return nil, err
	}
	endpoint := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/runs/" + strconv.FormatInt(runID, 10) + "/jobs"
	code, raw, err := actionsRequest(ctx, client, c, token, http.MethodGet, endpoint, nil)
	if code == http.StatusUnauthorized || code == http.StatusForbidden {
		return nil, fmt.Errorf("Git server denied the job read (HTTP %d); check the token scopes", code)
	}
	if err != nil || code != http.StatusOK {
		return nil, fmt.Errorf("job listing returned HTTP %d", code)
	}
	var wire struct {
		Jobs []struct {
			ID         int64  `json:"id"`
			Name       string `json:"name"`
			Status     string `json:"status"`
			Conclusion string `json:"conclusion"`
		} `json:"jobs"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("invalid job response")
	}
	out := make([]WorkflowJob, 0, len(wire.Jobs))
	for _, j := range wire.Jobs {
		out = append(out, WorkflowJob{ID: j.ID, Name: j.Name, Status: j.Status, Conclusion: j.Conclusion})
	}
	return out, nil
}

// JobLogs reads one job's log. The provider answers either a JSON string or an
// object with a content field; anything else is returned as text. The result
// is capped and is not guaranteed free of sensitive values.
func JobLogs(ctx context.Context, client *http.Client, c Config, token, repository string, jobID int64) (string, error) {
	owner, name, ok := splitRepository(repository)
	if !ok {
		return "", fmt.Errorf("repository must be one owner and one name")
	}
	c, client, err := actionsClient(c, client)
	if err != nil {
		return "", err
	}
	endpoint := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/jobs/" + strconv.FormatInt(jobID, 10) + "/logs"
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.APIBase()+endpoint, nil)
	if err != nil {
		return "", fmt.Errorf("invalid log endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-git-actions")
	resp, err := client.Do(req)
	if err != nil {
		return "", fmt.Errorf("log read failed")
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if readErr != nil {
		return "", fmt.Errorf("log response could not be read")
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("log read returned HTTP %d", resp.StatusCode)
	}
	trimmed := strings.TrimSpace(string(raw))
	var asString string
	if json.Unmarshal(raw, &asString) == nil {
		return asString, nil
	}
	var asObject struct {
		Content string `json:"content"`
	}
	if json.Unmarshal(raw, &asObject) == nil && asObject.Content != "" {
		return asObject.Content, nil
	}
	return trimmed, nil
}

// SetActionsVariables upserts plaintext repository Actions variables. A
// variable is not a secret, so the value is not sealed. The write is an
// upsert, so a lost response is retryable.
func SetActionsVariables(ctx context.Context, client *http.Client, c Config, token, id, repository string, vars []VariableSpec) error {
	fail := func(message string, ambiguous, retryable bool) error {
		return &VariableError{message, ambiguous, retryable}
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return fail("repository must be one owner and one name", false, false)
	}
	if len(vars) == 0 {
		return fail("at least one variable is required", false, false)
	}
	seen := map[string]bool{}
	for _, v := range vars {
		if !validSecretName(v.Name) {
			return fail(fmt.Sprintf("invalid variable name %q", v.Name), false, false)
		}
		if seen[v.Name] {
			return fail(fmt.Sprintf("%s is declared more than once", v.Name), false, false)
		}
		seen[v.Name] = true
	}
	c, client, err := actionsClient(c, client)
	if err != nil {
		return fail("invalid Git connection configuration", false, false)
	}
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/variables"
	existing := map[string]bool{}
	if code, raw, err := actionsRequest(ctx, client, c, token, http.MethodGet, base, nil); err == nil && code == http.StatusOK {
		var list []struct {
			Name string `json:"name"`
		}
		if json.Unmarshal(raw, &list) == nil {
			for _, v := range list {
				existing[v.Name] = true
			}
		}
	}
	for _, v := range vars {
		payload, _ := json.Marshal(map[string]string{"name": v.Name, "value": v.Value})
		method := http.MethodPost
		if existing[v.Name] {
			method = http.MethodPut
		}
		code, _, err := actionsRequest(ctx, client, c, token, method, base+"/"+url.PathEscape(v.Name), payload)
		if code == http.StatusUnauthorized || code == http.StatusForbidden {
			return fail(fmt.Sprintf("Git server denied the Actions variable write (HTTP %d); check the token scopes", code), false, true)
		}
		if code == http.StatusNotFound {
			return fail("the repository was not found; confirm the plan created it first", false, false)
		}
		if code == http.StatusConflict || code == http.StatusUnprocessableEntity {
			// The create raced an existing variable; retry as an update.
			code, _, err = actionsRequest(ctx, client, c, token, http.MethodPut, base+"/"+url.PathEscape(v.Name), payload)
		}
		if err != nil || (code != http.StatusCreated && code != http.StatusNoContent && code != http.StatusOK) {
			return fail(fmt.Sprintf("Writing variable %q did not complete; the write is idempotent, so retry is safe.", v.Name), false, true)
		}
	}
	return nil
}

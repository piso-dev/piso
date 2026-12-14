package gitaccess

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

func TestListWorkflowRunsFiltersBySHA(t *testing.T) {
	var query string
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		query = r.URL.RawQuery
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(
			`{"total_count":1,"workflow_runs":[{"id":7,"path":".gitea/workflows/release.yml","display_title":"Release","status":"completed","conclusion":"success","head_sha":"abc"}]}`)), Header: http.Header{}}, nil
	})}
	runs, err := ListWorkflowRuns(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "tok", "org/app", "abc", "push")
	if err != nil || len(runs) != 1 {
		t.Fatalf("runs=%+v err=%v", runs, err)
	}
	if runs[0].ID != 7 || runs[0].Conclusion != "success" || runs[0].Path != ".gitea/workflows/release.yml" {
		t.Fatalf("run parsed wrong: %+v", runs[0])
	}
	if !strings.Contains(query, "head_sha=abc") || !strings.Contains(query, "event=push") {
		t.Fatalf("query=%q", query)
	}
}

func TestWorkflowRunJobsAndLogs(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/jobs"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"total_count":1,"jobs":[{"id":3,"name":"build","status":"completed","conclusion":"failure"}]}`)), Header: http.Header{}}, nil
		case strings.HasSuffix(r.URL.Path, "/logs"):
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`"line one\nline two"`)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 404, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	jobs, err := WorkflowRunJobs(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "tok", "org/app", 7)
	if err != nil || len(jobs) != 1 || jobs[0].ID != 3 || jobs[0].Conclusion != "failure" {
		t.Fatalf("jobs=%+v err=%v", jobs, err)
	}
	logs, err := JobLogs(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "tok", "org/app", 3)
	if err != nil || !strings.Contains(logs, "line two") {
		t.Fatalf("logs=%q err=%v", logs, err)
	}
}

func TestSetActionsVariablesCreateAndUpdate(t *testing.T) {
	var methods []string
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet:
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[{"name":"IMAGE_REPO"}]`)), Header: http.Header{}}, nil
		case r.Method == http.MethodPut, r.Method == http.MethodPost:
			return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(`{}`)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 500, Body: io.NopCloser(strings.NewReader("")), Header: http.Header{}}, nil
	})}
	err := SetActionsVariables(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "tok", "conn", "org/app",
		[]VariableSpec{{Name: "IMAGE_REPO", Value: "git.test/org/app"}, {Name: "OTHER", Value: "x"}})
	if err != nil {
		t.Fatalf("err=%v", err)
	}
	joined := strings.Join(methods, ",")
	if !strings.Contains(joined, "PUT /api/v1/repos/org/app/actions/variables/IMAGE_REPO") {
		t.Fatalf("existing variable was not updated: %s", joined)
	}
	if !strings.Contains(joined, "POST /api/v1/repos/org/app/actions/variables/OTHER") {
		t.Fatalf("new variable was not created: %s", joined)
	}
}

func TestSetActionsVariablesDenied(t *testing.T) {
	client := &http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`[]`)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 403, Body: io.NopCloser(strings.NewReader("no")), Header: http.Header{}}, nil
	})}
	err := SetActionsVariables(context.Background(), client, Config{Provider: "gitea", BaseURL: "https://git.test"}, "tok", "conn", "org/app",
		[]VariableSpec{{Name: "IMAGE_REPO", Value: "x"}})
	if err == nil || !strings.Contains(err.Error(), "denied") {
		t.Fatalf("err=%v", err)
	}
}

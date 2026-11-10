package server

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
	"strings"
	"testing"
)

func repoSpec() gitaccess.Creation {
	return gitaccess.Creation{Owner: "acme", OwnerType: "organization", Name: "new", Visibility: "private"}
}
func proposeRepoForTest(t *testing.T, s *Server, conn string) store.RepoCreationRec {
	t.Helper()
	r, _, err := s.Store.ProposeRepoCreation(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, "request", conn, repoSpec(), "New application")
	if err != nil {
		t.Fatal(err)
	}
	return r
}
func mockRepoProvider(s *Server, code *int, posts *int) {
	s.HTTP = &http.Client{Transport: gitTestTransport(func(r *http.Request) (*http.Response, error) {
		status := 404
		body := `{}`
		if r.Method == "POST" {
			*posts++
			status = *code
			body = `{"full_name":"acme/new","private":true}`
		}
		return &http.Response{StatusCode: status, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}
func TestRepoProposalApprovalPermissionErrorAndRetry(t *testing.T) {
	s := testServer(t)
	conn := saveGitForTest(t, s)
	code := 403
	posts := 0
	mockRepoProvider(s, &code, &posts)
	r := proposeRepoForTest(t, s, conn.ID)
	if r.Automatic || r.Status != "proposed" || posts != 0 {
		t.Fatal(r)
	}
	h := s.ControlHandler()
	url := "/api/v1/git/repo-creations/" + r.ID
	listed := doJSON(t, h, "GET", "/api/v1/git/repo-creations", nil)
	if !strings.Contains(listed.Body.String(), r.ID) {
		t.Fatal("proposal absent")
	}
	stale := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": 99})
	if stale.Code != 409 || posts != 0 {
		t.Fatal("stale approval executed")
	}
	denied := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": r.Revision})
	if denied.Code != 502 || !strings.Contains(denied.Body.String(), "token scopes") || !strings.Contains(denied.Body.String(), "HTTP 403") {
		t.Fatalf("permission error hidden: %d %s", denied.Code, denied.Body.String())
	}
	r, _ = s.Store.RepoCreation(r.ID)
	if !r.Approved || r.Status != "failed" || !r.Retryable {
		t.Fatal(r)
	}
	if strings.Contains(denied.Body.String(), "test-real-token") {
		t.Fatal("credential leaked")
	}
	code = 201
	retry := doJSON(t, h, "POST", url+"/retry", map[string]any{"expectedRevision": r.Revision})
	if retry.Code != 200 || !strings.Contains(retry.Body.String(), "https://github.com/acme/new.git") || posts != 2 {
		t.Fatalf("%d %s posts %d", retry.Code, retry.Body.String(), posts)
	}
	if again := doJSON(t, h, "POST", url+"/approve", map[string]any{"expectedRevision": 1}); again.Code != 409 || posts != 2 {
		t.Fatal("replayed approval")
	}
	// No human approval endpoint exists on the worker listener.
	for _, method := range []string{"GET", "POST"} {
		w := doJSON(t, s.WorkerHandler(), method, url+"/approve", map[string]any{"expectedRevision": 1})
		if w.Code != 404 {
			t.Fatalf("worker endpoint exposed: %d", w.Code)
		}
	}
}
func TestAutomaticRepoCreationHiddenFromKanban(t *testing.T) {
	s := testServer(t)
	conn := saveGitForTest(t, s)
	rec, _ := s.Store.SecretByID(conn.ID)
	rec.Git.AllowRepoCreationWithoutApproval = true
	if err := s.Store.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	code := 201
	posts := 0
	mockRepoProvider(s, &code, &posts)
	r := proposeRepoForTest(t, s, conn.ID)
	if !r.Automatic || r.Status != "ready" {
		t.Fatal(r)
	}
	for _, stage := range []string{"before", "after"} {
		w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/git/repo-creations", nil)
		if w.Body.String() != "[]\n" {
			t.Fatal("automatic request became proposal", w.Body.String())
		}
		if stage == "before" {
			var err error
			r, err = s.Store.ExecuteRepoCreation(context.Background(), s.HTTP, r.ID, r.Revision, false)
			if err != nil || r.Status != "created" || posts != 1 {
				t.Fatalf("%+v %v", r, err)
			}
		}
	}
}
func TestRepoApprovalDestinationAndAccessRevalidation(t *testing.T) {
	for _, change := range []string{"destination", "scope", "revoked"} {
		t.Run(change, func(t *testing.T) {
			s := testServer(t)
			conn := saveGitForTest(t, s)
			r := proposeRepoForTest(t, s, conn.ID)
			rec, _ := s.Store.SecretByID(conn.ID)
			switch change {
			case "destination":
				rec.Git.BaseURL = "https://other.test"
			case "scope":
				rec.Workers = []string{"other"}
			case "revoked":
				rec.Revoked = true
			}
			if err := s.Store.ReplaceSecret(rec); err != nil {
				t.Fatal(err)
			}
			code := 201
			posts := 0
			mockRepoProvider(s, &code, &posts)
			w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/git/repo-creations/"+r.ID+"/approve", map[string]any{"expectedRevision": r.Revision})
			if w.Code != 409 || posts != 0 {
				t.Fatal("changed connection executed")
			}
		})
	}
}
func TestRepoProposalRejectAndTogglePersistence(t *testing.T) {
	s := testServer(t)
	conn := saveGitForTest(t, s)
	r := proposeRepoForTest(t, s, conn.ID)
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/git/repo-creations/"+r.ID+"/reject", map[string]any{"expectedRevision": r.Revision})
	if w.Code != 200 {
		t.Fatal(w.Body.String())
	}
	var out store.RepoCreationRec
	if json.Unmarshal(w.Body.Bytes(), &out) != nil || out.Status != "rejected" {
		t.Fatal(out)
	}
	w = doJSON(t, s.ControlHandler(), "PUT", "/api/v1/git/"+conn.ID, map[string]any{"name": "Git", "envKey": "GH_TOKEN", "workers": []string{"demo"}, "confirmHost": true, "config": gitaccess.Config{Provider: "github", AllowRepoCreationWithoutApproval: true}})
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"allowRepoCreationWithoutApproval":true`) {
		t.Fatalf("toggle not persisted %d %s", w.Code, w.Body.String())
	}
}

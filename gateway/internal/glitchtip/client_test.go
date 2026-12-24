package glitchtip

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// serverFor routes the three calls a plan touches and records them.
func serverFor(t *testing.T) (*httptest.Server, *[]*http.Request, *[]byte) {
	t.Helper()
	seen := &[]*http.Request{}
	postBody := &[]byte{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/teams/acme/web/projects/", func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r)
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, `[{"id":"1","slug":"my-app","name":"my-app"}]`)
		case http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			*postBody = body
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"2","slug":"brand-new","name":"brand new"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/0/projects/acme/my-app/keys/", func(w http.ResponseWriter, r *http.Request) {
		*seen = append(*seen, r)
		io.WriteString(w, `[{"id":"k1","dsn":{"public":"https://pub@example.test/api/1"}}]`)
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	return srv, seen, postBody
}

func TestListCreateAndReadDSN(t *testing.T) {
	srv, seen, postBody := serverFor(t)
	c := New(srv.Client(), srv.URL+"/api/0", AuthBearer, "tok")
	ctx := context.Background()

	projects, err := c.ListTeamProjects(ctx, "acme", "web")
	if err != nil {
		t.Fatalf("ListTeamProjects: %v", err)
	}
	if len(projects) != 1 || projects[0].Slug != "my-app" {
		t.Fatalf("projects = %+v", projects)
	}

	created, err := c.CreateProject(ctx, "acme", "web", "brand new", "brand-new", "node")
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	if created.Slug != "brand-new" {
		t.Fatalf("created = %+v", created)
	}

	dsn, err := c.ProjectDSN(ctx, "acme", "my-app")
	if err != nil {
		t.Fatalf("ProjectDSN: %v", err)
	}
	if dsn != "https://pub@example.test/api/1" {
		t.Fatalf("dsn = %q", dsn)
	}

	// Every request carried the bearer token.
	for _, r := range *seen {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q", got)
		}
	}
	// The POST body carries the name, slug and platform.
	var body map[string]any
	if err := json.Unmarshal(*postBody, &body); err != nil {
		t.Fatalf("decode body %q: %v", *postBody, err)
	}
	if body["name"] != "brand new" || body["slug"] != "brand-new" || body["platform"] != "node" {
		t.Errorf("body = %v", body)
	}
}

func TestBasicAuthUsesBase64(t *testing.T) {
	srv, seen, _ := serverFor(t)
	c := New(srv.Client(), srv.URL+"/api/0", AuthBasic, "user:pass")
	if _, err := c.ListTeamProjects(context.Background(), "acme", "web"); err != nil {
		t.Fatalf("ListTeamProjects: %v", err)
	}
	if got := (*seen)[0].Header.Get("Authorization"); got != "Basic dXNlcjpwYXNz" {
		t.Fatalf("Authorization = %q", got)
	}
}

func TestErrorIsClassifiedAndRedacted(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusForbidden)
		io.WriteString(w, `{"detail":"token tok is not allowed"}`)
	}))
	defer srv.Close()
	c := New(srv.Client(), srv.URL+"/api/0", AuthBearer, "tok")
	_, err := c.ListTeamProjects(context.Background(), "acme", "web")
	if err == nil {
		t.Fatal("expected an error")
	}
	var e *Error
	if !errors.As(err, &e) {
		t.Fatalf("error type = %T", err)
	}
	if e.Status != http.StatusForbidden || e.Retryable() {
		t.Fatalf("status=%d retryable=%v", e.Status, e.Retryable())
	}
	if strings.Contains(err.Error(), "tok") {
		t.Fatalf("token leaked in %q", err.Error())
	}
}

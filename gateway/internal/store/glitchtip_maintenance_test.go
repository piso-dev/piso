package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// record serves a map of "METHOD path" handlers and counts the calls.
type record struct {
	mu    sync.Mutex
	calls []string
}

func (r *record) hit(method, path string) {
	r.mu.Lock()
	r.calls = append(r.calls, method+" "+path)
	r.mu.Unlock()
}

func (r *record) count(method, path string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.calls {
		if c == method+" "+path {
			n++
		}
	}
	return n
}

// glitchtipRun executes one provider against a test server and returns the
// decoded result. It fails the test on any error.
func glitchtipRun(t *testing.T, p interface {
	Execute(context.Context, *http.Client, SecretRec, ExternalActionRec, func(string) (string, bool)) (json.RawMessage, error)
}, srv *httptest.Server, target string) map[string]any {
	t.Helper()
	rec := ExternalActionRec{Provider: ProviderGlitchTip, Target: json.RawMessage(target), ConnectionID: "c1"}
	rec.Action = actionOf(p)
	out, err := p.Execute(context.Background(), srv.Client(), glitchtipSecret(t, srv.URL, "tok"), rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatalf("decode result %s: %v", out, err)
	}
	return got
}

func actionOf(p any) string {
	switch v := p.(type) {
	case glitchtipProjectUpdateProvider:
		return v.Action()
	case glitchtipProjectDeleteProvider:
		return v.Action()
	case glitchtipRotateKeyProvider:
		return v.Action()
	case glitchtipSetAlertProvider:
		return v.Action()
	}
	return ""
}

// ---- update_project ---------------------------------------------------------

func TestGlitchtipUpdateProjectRenames(t *testing.T) {
	rec := &record{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/old/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		if r.Method != http.MethodPut {
			w.WriteHeader(http.StatusMethodNotAllowed)
			return
		}
		io.WriteString(w, `{"id":"1","slug":"new","name":"New Name"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipProjectUpdateProvider{}, srv, `{"org":"acme","project":"old","slug":"new"}`)
	if got["slug"] != "new" {
		t.Fatalf("result = %v", got)
	}
	if rec.count(http.MethodPut, "/api/0/projects/acme/old/") != 1 {
		t.Fatalf("calls = %v", rec.calls)
	}
}

func TestGlitchtipUpdateProjectRecognisesAlreadyAppliedRename(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/old/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"detail":"not found"}`)
	})
	mux.HandleFunc("/api/0/projects/acme/new/", func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"id":"1","slug":"new","name":"New Name"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipProjectUpdateProvider{}, srv, `{"org":"acme","project":"old","slug":"new"}`)
	if got["alreadyApplied"] != true || got["slug"] != "new" {
		t.Fatalf("result = %v", got)
	}
}

func TestGlitchtipUpdateProjectValidate(t *testing.T) {
	p := glitchtipProjectUpdateProvider{}
	for _, bad := range []string{
		`{"project":"x"}`,
		`{"project":""}`,
		`{"project":"x","eventThrottleRate":101}`,
		`{"project":"x","slug":"has space"}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Errorf("expected %s to be refused", bad)
		}
	}
	if err := p.Validate(json.RawMessage(`{"project":"x","platform":"python"}`)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

// ---- delete_project ---------------------------------------------------------

func TestGlitchtipDeleteProjectTreatsGoneAsSuccess(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/gone/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, `{"detail":"not found"}`)
	})
	mux.HandleFunc("/api/0/projects/acme/live/", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	if got := glitchtipRun(t, glitchtipProjectDeleteProvider{}, srv, `{"org":"acme","project":"gone"}`); got["alreadyGone"] != true {
		t.Fatalf("gone result = %v", got)
	}
	if got := glitchtipRun(t, glitchtipProjectDeleteProvider{}, srv, `{"org":"acme","project":"live"}`); got["alreadyGone"] != false || got["deleted"] != true {
		t.Fatalf("live result = %v", got)
	}
}

func TestGlitchtipDeleteProjectValidate(t *testing.T) {
	if err := (glitchtipProjectDeleteProvider{}).Validate(json.RawMessage(`{}`)); err == nil {
		t.Fatal("expected a missing project to be refused")
	}
}

// ---- rotate_key -------------------------------------------------------------

func TestGlitchtipRotateKeyCreatesAndDeletes(t *testing.T) {
	rec := &record{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/app/keys/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, `[{"id":"k1","name":"old","dsn":{"public":"https://old@x/1"}}]`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":"k2","name":"new","dsn":{"public":"https://new@x/2"}}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	mux.HandleFunc("/api/0/projects/acme/app/keys/k1/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipRotateKeyProvider{}, srv, `{"org":"acme","project":"app","name":"new","deleteNames":["old"]}`)
	if got["created"] != true || got["keyId"] != "k2" || got["dsn"] != "https://new@x/2" {
		t.Fatalf("result = %v", got)
	}
	if deleted, _ := got["deleted"].([]any); len(deleted) != 1 || deleted[0] != "old" {
		t.Fatalf("deleted = %v", got["deleted"])
	}
	if rec.count(http.MethodDelete, "/api/0/projects/acme/app/keys/k1/") != 1 {
		t.Fatalf("calls = %v", rec.calls)
	}
}

func TestGlitchtipRotateKeyReusesExistingAndSkipsIt(t *testing.T) {
	rec := &record{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/app/keys/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		if r.Method == http.MethodGet {
			io.WriteString(w, `[{"id":"k2","name":"new","dsn":{"public":"https://new@x/2"}},{"id":"k1","name":"old"}]`)
			return
		}
		w.WriteHeader(http.StatusMethodNotAllowed)
	})
	mux.HandleFunc("/api/0/projects/acme/app/keys/k1/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		w.WriteHeader(http.StatusNoContent)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipRotateKeyProvider{}, srv, `{"org":"acme","project":"app","name":"new","deleteNames":["old"]}`)
	if got["created"] != false || got["keyId"] != "k2" {
		t.Fatalf("result = %v", got)
	}
	if rec.count(http.MethodPost, "/api/0/projects/acme/app/keys/") != 0 {
		t.Fatal("a reused key must not be created twice")
	}
	if rec.count(http.MethodDelete, "/api/0/projects/acme/app/keys/k2/") != 0 {
		t.Fatal("the new key must not be deleted")
	}
}

func TestGlitchtipRotateKeyValidate(t *testing.T) {
	p := glitchtipRotateKeyProvider{}
	for _, bad := range []string{
		`{"project":"x"}`,
		`{"project":"x","create":false}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Errorf("expected %s to be refused", bad)
		}
	}
	if err := p.Validate(json.RawMessage(`{"project":"x","name":"new"}`)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
	if err := p.Validate(json.RawMessage(`{"project":"x","create":false,"deleteKeyIds":["k1"]}`)); err != nil {
		t.Fatalf("Validate delete-only: %v", err)
	}
}

// ---- set_alert --------------------------------------------------------------

func TestGlitchtipSetAlertCreatesWhenAbsent(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/app/alerts/", func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			io.WriteString(w, `[]`)
		case http.MethodPost:
			w.WriteHeader(http.StatusCreated)
			io.WriteString(w, `{"id":7,"name":"Ops"}`)
		default:
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipSetAlertProvider{}, srv,
		`{"org":"acme","project":"app","name":"Ops","quantity":10,"timespanMinutes":5,"alertRecipients":[{"recipientType":"email"}]}`)
	if got["created"] != true {
		t.Fatalf("result = %v", got)
	}
}

func TestGlitchtipSetAlertUpdatesByName(t *testing.T) {
	rec := &record{}
	mux := http.NewServeMux()
	mux.HandleFunc("/api/0/projects/acme/app/alerts/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		io.WriteString(w, `[{"id":7,"name":"ops"}]`)
	})
	mux.HandleFunc("/api/0/projects/acme/app/alerts/7/", func(w http.ResponseWriter, r *http.Request) {
		rec.hit(r.Method, r.URL.Path)
		io.WriteString(w, `{"id":7,"name":"Ops"}`)
	})
	srv := httptest.NewServer(mux)
	defer srv.Close()

	got := glitchtipRun(t, glitchtipSetAlertProvider{}, srv, `{"org":"acme","project":"app","name":"Ops","quantity":10}`)
	if got["created"] != false {
		t.Fatalf("result = %v", got)
	}
	if rec.count(http.MethodPut, "/api/0/projects/acme/app/alerts/7/") != 1 {
		t.Fatalf("calls = %v", rec.calls)
	}
	if rec.count(http.MethodPost, "/api/0/projects/acme/app/alerts/") != 0 {
		t.Fatal("an existing rule must not be created twice")
	}
}

func TestGlitchtipSetAlertValidate(t *testing.T) {
	p := glitchtipSetAlertProvider{}
	for _, bad := range []string{
		`{"project":"x"}`,
		`{"project":"x","name":""}`,
		`{"project":"x","name":"a","quantity":-1}`,
		`{"project":"x","name":"a","alertRecipients":[{"url":"https://x"}]}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Errorf("expected %s to be refused", bad)
		}
	}
	if err := p.Validate(json.RawMessage(`{"project":"x","name":"a","alertRecipients":[{"recipientType":"email"}]}`)); err != nil {
		t.Fatalf("Validate: %v", err)
	}
}

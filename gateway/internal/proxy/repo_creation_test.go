package proxy

import (
	"context"
	"net/http"
	"net/http/httptest"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/model"
	"piso/gateway/internal/scanner"
	"piso/gateway/internal/store"
	"testing"
)

func TestWorkerRepoCreationBlockedEvenWithAutomaticToggle(t *testing.T) {
	for _, automatic := range []bool{false, true} {
		h, st := testHandler(t)
		config := gitaccess.Config{Provider: "github", BaseURL: "https://github.com", AllowRepoCreationWithoutApproval: automatic}
		if err := st.AddSecret(store.SecretRec{ID: "git", Kind: gitaccess.Kind, Git: &config, Placeholder: "piso_git_test", Value: "secret"}); err != nil {
			t.Fatal(err)
		}
		for _, path := range []string{"/user/repos", "/orgs/acme/repos/", "/orgs/acme/%72epos", "/repos/a/b/generate"} {
			req := httptest.NewRequest("POST", "https://api.github.com"+path, nil)
			req.Header.Set("Authorization", "Bearer piso_git_test")
			resp, forward := h.process(context.Background(), req, "https")
			if forward || resp.StatusCode != http.StatusForbidden || resp.Header.Get("X-Piso-Reason") != "repository-creation-gateway-only" {
				t.Fatalf("bypass %s: %d", path, resp.StatusCode)
			}
			if err := applySubstitution(req, nil, model.Decision{Substituted: []string{"piso_git_test"}}, st, scanner.Result{}); err == nil {
				t.Fatal("replay bypassed policy")
			}
		}
		req := httptest.NewRequest("GET", "https://api.github.com/user/repos", nil)
		if workerRepoCreationBlocked(req, st) {
			t.Fatal("discovery blocked")
		}
		req = httptest.NewRequest("POST", "https://api.github.com/repos/acme/new/pulls", nil)
		if workerRepoCreationBlocked(req, st) {
			t.Fatal("PR blocked")
		}
	}
}

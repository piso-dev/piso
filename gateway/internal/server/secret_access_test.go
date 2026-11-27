package server

import (
	"encoding/json"
	"piso/gateway/internal/model"
	"piso/gateway/internal/store"
	"strings"
	"testing"
)

func TestScopeOnlyAPI(t *testing.T) {
	s := testServer(t)
	h := s.ControlHandler()
	created := postSecret(t, h, map[string]any{"name": "scope credential", "envKey": "CUSTOM_KEY", "placeholder": "piso_scope_api", "value": "private-test-credential", "allowedHosts": []string{"api.test"}, "workers": []string{"offline", "alpha"}})
	if created.Code != 201 {
		t.Fatal(created.Code, created.Body.String())
	}
	var out struct {
		Secret model.SecretSummary `json:"secret"`
	}
	if err := json.Unmarshal(created.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	before, _ := s.Store.SecretByID(out.Secret.ID)
	path := "/api/v1/secrets/" + before.ID + "/scope"
	for _, body := range []map[string]any{
		{"mode": "selected", "workers": []string{}, "expectedRevision": out.Secret.ScopeRevision},
		{"mode": "selected", "workers": []string{"*"}, "expectedRevision": out.Secret.ScopeRevision},
		{"mode": "all", "value": "overwrite", "expectedRevision": out.Secret.ScopeRevision},
		{"mode": "invalid", "expectedRevision": out.Secret.ScopeRevision},
	} {
		if w := doJSON(t, h, "PATCH", path, body); w.Code != 400 {
			t.Fatal(w.Code, w.Body.String())
		}
	}
	if w := doJSON(t, h, "PATCH", path, map[string]any{"mode": "all"}); w.Code != 409 {
		t.Fatal(w.Code)
	}
	w := doJSON(t, h, "PATCH", path, map[string]any{"mode": "selected", "workers": []string{"offline", "beta"}, "expectedRevision": out.Secret.ScopeRevision})
	if w.Code != 200 {
		t.Fatal(w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), before.Value) {
		t.Fatal("value leaked")
	}
	after, _ := s.Store.SecretByID(before.ID)
	if after.Value != before.Value || after.EnvKey != before.EnvKey || after.Placeholder != before.Placeholder || strings.Join(after.AllowedHosts, ",") != "api.test" {
		t.Fatal("scope edit modified credential configuration")
	}
	if !s.Store.SecretVisibleToWorker(after, "offline") || !s.Store.SecretVisibleToWorker(after, "beta") || s.Store.SecretVisibleToWorker(after, "alpha") {
		t.Fatal("wrong scope")
	}
	if w := doJSON(t, h, "PATCH", path, map[string]any{"mode": "all", "expectedRevision": out.Secret.ScopeRevision}); w.Code != 409 {
		t.Fatal("stale request accepted", w.Code)
	}
	for _, mode := range []string{"gateway", "all"} {
		w = doJSON(t, h, "PATCH", path, map[string]any{"mode": mode, "expectedRevision": store.SecretScopeRevision(after)})
		if w.Code != 200 {
			t.Fatal(w.Code, w.Body.String())
		}
		after, _ = s.Store.SecretByID(before.ID)
		if s.Store.SecretVisibleToWorker(after, "future") != (mode == "all") {
			t.Fatal("wrong future worker scope")
		}
	}
}

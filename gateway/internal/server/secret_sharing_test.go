package server

import (
	"piso/gateway/internal/store"
	"testing"
)

func TestGroupActivationFailsClosed(t *testing.T) {
	s := testServer(t)
	h := s.ControlHandler()
	rec := store.SecretRec{ID: "staged", Name: "Staged", Placeholder: "piso_staged", Value: "private-credential", EnvKey: "KEY", AllowedHosts: []string{"api.test"}, GatewayOnly: true}
	if err := s.Store.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	cases := []struct {
		body   map[string]any
		status int
	}{
		{map[string]any{"operation": "assign", "groupId": "", "secretIds": []string{"staged"}, "activate": true}, 400},
		{map[string]any{"operation": "assign", "groupId": "group", "secretIds": []string{"missing"}, "activate": true}, 409},
		{map[string]any{"operation": "assign", "groupId": "group", "secretIds": []string{"staged"}, "activate": true}, 502},
		{map[string]any{"operation": "create", "groupId": "group", "name": "New", "workers": []string{"unknown"}}, 404},
	}
	for _, c := range cases {
		result := doJSON(t, h, "POST", "/api/v1/secret-groups", c.body)
		if result.Code != c.status {
			t.Fatalf("status %d: %s", result.Code, result.Body.String())
		}
		saved, _ := s.Store.SecretByID(rec.ID)
		if !saved.GatewayOnly || s.Store.SecretVisibleToWorker(saved, "alpha") {
			t.Fatal("failed group operation broadened access")
		}
	}
	rec.GatewayOnly = false
	rec.Workers = []string{"alpha"}
	if err := s.Store.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	result := doJSON(t, h, "POST", "/api/v1/secret-groups", map[string]any{"operation": "assign", "groupId": "group", "secretIds": []string{"staged"}, "activate": true})
	if result.Code != 409 {
		t.Fatalf("active worker grant accepted: %d %s", result.Code, result.Body.String())
	}
}

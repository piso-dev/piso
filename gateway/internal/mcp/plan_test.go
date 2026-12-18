package mcp

import "testing"

func TestPlanURLUsesWebBase(t *testing.T) {
	h := &Handler{WebBaseURL: func() string { return "https://piso.local/" }}
	if got := h.planURL("plan-1"); got != "https://piso.local/#/deployments/plan-1" {
		t.Fatalf("planURL = %q", got)
	}
	if got := (&Handler{}).planURL("plan-1"); got != "" {
		t.Fatalf("nil base = %q", got)
	}
	h2 := &Handler{WebBaseURL: func() string { return "https://gateway.example.com" }}
	if got := h2.planURL("a b"); got != "https://gateway.example.com/#/deployments/a%20b" {
		t.Fatalf("escaped = %q", got)
	}
}

package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
)

func coolifyStore(t *testing.T, workers []string, gatewayOnly bool) *store.Store {
	t.Helper()
	st := activityStore(t)
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(store.SecretRec{
		ID: "conn", Kind: coolify.Kind, Coolify: &cfg, Value: "real-token",
		Workers: workers, GatewayOnly: gatewayOnly, AllowedHosts: []string{"coolify.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func coolifyTransport(t *testing.T, bodies map[string]string, seen *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*seen = append(*seen, r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer real-token" {
			t.Fatalf("authorization header = %q", got)
		}
		body, ok := bodies[r.URL.Path]
		if !ok {
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"message":"not found"}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoolifyToolSurfaceIsPlanOnly(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	for _, name := range []string{
		"coolify_servers_list", "coolify_global_env_list", "deployment_plan_list",
		"deployment_plan_get", "deployment_plan_validate",
	} {
		tool, ok := h.tools[name]
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if tool.Write {
			t.Fatalf("%s is registered as a write tool", name)
		}
	}
	for _, name := range []string{
		"deployment_plan_create", "deployment_plan_step_add", "deployment_plan_step_edit",
		"deployment_plan_step_remove", "deployment_plan_set_title", "deployment_plan_submit",
		"deployment_plan_withdraw",
	} {
		tool, ok := h.tools[name]
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if !tool.Write {
			t.Fatalf("%s must be a write tool", name)
		}
	}
	// The direct-resource surface is gone: a worker mutates plans only.
	for _, name := range []string{
		"coolify_propose_deploy", "coolify_propose_restart", "coolify_propose_create_app",
		"coolify_applications_list", "coolify_databases_list", "coolify_logs_get",
		"coolify_envs_list", "coolify_deploy_card_create", "coolify_deploy_plan_validate",
	} {
		if _, ok := h.tools[name]; ok {
			t.Fatalf("%s should have been removed", name)
		}
	}
}

func TestCoolifyServersListSummarisesTopologyAndPorts(t *testing.T) {
	st := activityStore(t)
	cfg, err := (coolify.Config{
		BaseURL: "https://coolify.example.com",
		Servers: []coolify.ServerConfig{{
			UUID: "srv-app", PortRange: "8000-8002",
			Roles: []coolify.RoleConfig{{Name: "application", Description: "web"}},
		}},
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(store.SecretRec{
		ID: "conn", Kind: coolify.Kind, Coolify: &cfg, Value: "real-token",
		Workers: []string{"demo"}, GatewayOnly: true, AllowedHosts: []string{"coolify.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/servers":                   `[{"uuid":"srv-app","name":"application-1","ip":"10.0.0.3","settings":{"public_ipv4":"203.0.113.9"}}]`,
		"/api/v1/servers/srv-app/resources": `[{"uuid":"app1","name":"api","type":"application","status":"running"}]`,
		"/api/v1/projects":                  `[{"uuid":"proj-1","name":"acme"}]`,
		"/api/v1/applications":              `[{"uuid":"app1","name":"api","server_id":"srv-app","ports_mappings":"8000:8080","ports_exposes":"8080","description":"storefront API","git_repository":"https://github.com/acme/shop"}]`,
	}, &seen)

	result, rpcErr := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(*coolifyServersListing)
	if !listing.Complete || len(listing.Connections) != 1 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	conn := listing.Connections[0]
	if len(conn.Projects) != 1 || conn.Projects[0].Name != "acme" {
		t.Fatalf("projects missing: %+v", conn.Projects)
	}
	if len(conn.Servers) != 1 {
		t.Fatalf("servers missing: %+v", conn.Servers)
	}
	srv := conn.Servers[0]
	if srv.ID != "srv-app" || !srv.Reachable {
		t.Fatalf("server identity wrong: %+v", srv)
	}
	if len(srv.Roles) != 1 || srv.Roles[0].Name != "application" || len(srv.Capabilities) != 1 || srv.Capabilities[0] != "application" {
		t.Fatalf("roles/capabilities wrong: %+v", srv)
	}
	if srv.Ports.Range != "8000-8002" || len(srv.Ports.Used) != 1 || srv.Ports.Used[0].HostPort != 8000 || srv.Ports.Used[0].ContainerPort != 8080 {
		t.Fatalf("ports wrong: %+v", srv.Ports)
	}
	if len(srv.Ports.Free) != 1 || srv.Ports.Free[0] != "8001-8002" {
		t.Fatalf("free ports wrong: %+v", srv.Ports.Free)
	}
	if len(srv.Applications) != 1 || srv.Applications[0].Name != "api" || srv.Applications[0].Description != "storefront API" {
		t.Fatalf("applications wrong: %+v", srv.Applications)
	}
	if len(srv.Applications[0].Ports) != 1 || srv.Applications[0].Ports[0].HostPort != 8000 {
		t.Fatalf("application ports wrong: %+v", srv.Applications[0].Ports)
	}
	encoded, _ := json.Marshal(listing)
	if strings.Contains(string(encoded), "real-token") {
		t.Fatal("token leaked into the server summary")
	}
	// Coolify's settings.public_ipv4 is not a source: the public IP comes only
	// from host metrics, and this connection has no metrics session.
	if srv.PublicIP != "" || srv.PublicIPSource != "" {
		t.Fatalf("public ip must come only from host metrics: %+v", srv)
	}
	if srv.CoolifyIP != "10.0.0.3" {
		t.Fatalf("coolify ip wrong: %+v", srv)
	}
	if strings.Contains(string(encoded), `"ip"`) {
		t.Fatal("raw ip field present in the server summary")
	}
}

// A private-network server may still be reached by a stable public name. The
// summary derives publicHost from the server ip when the host metrics report no
// public IP; the server ip itself is never used as a public IP, because the
// public IP comes only from host metrics.
func TestCoolifyServersListDerivesPublicHostFromServerName(t *testing.T) {
	st := coolifyStore(t, []string{"demo"}, true)
	var seen []string
	h := New(st, nil, t.TempDir())
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/servers":      `[{"uuid":"srv-1","name":"primary","ip":"server.example.com"},{"uuid":"srv-2","name":"app","ip":"203.0.113.9"},{"uuid":"srv-3","name":"db","ip":"10.0.0.2"},{"uuid":"srv-4","name":"local","ip":"host.docker.internal"}]`,
		"/api/v1/projects":     `[]`,
		"/api/v1/applications": `[]`,
	}, &seen)
	result, rpcErr := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(*coolifyServersListing)
	byName := map[string]coolifyServerView{}
	for _, s := range listing.Connections[0].Servers {
		byName[s.Name] = s
	}
	if s := byName["primary"]; s.PublicHost != "server.example.com" || s.PublicHostSource != "serverHost" || s.PublicIP != "" {
		t.Fatalf("primary = %+v", s)
	}
	if s := byName["app"]; s.PublicIP != "" || s.PublicIPSource != "" || s.PublicHost != "" {
		t.Fatalf("app = %+v", s)
	}
	if s := byName["db"]; s.PublicIP != "" || s.PublicIPSource != "" || s.PublicHost != "" {
		t.Fatalf("db = %+v", s)
	}
	if s := byName["local"]; s.PublicIP != "" || s.PublicHost != "" {
		t.Fatalf("local = %+v", s)
	}
}

func TestCoolifyGlobalEnvListOmitsValues(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/team/envs": `[{"id":1,"key":"SMTP_HOST","comment":"relay"},{"id":2,"key":"STRIPE_KEY","is_shown_once":true}]`,
	}, &seen)
	result, rpcErr := h.tools["coolify_global_env_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(*coolifyGlobalEnvListing)
	if len(listing.Connections) != 1 || len(listing.Connections[0].Variables) != 2 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	if listing.Connections[0].Variables[0].Name != "SMTP_HOST" || listing.Connections[0].Variables[0].Description != "relay" {
		t.Fatalf("description missing: %+v", listing.Connections[0].Variables)
	}
	if !listing.Connections[0].Variables[1].Locked {
		t.Fatalf("a shown-once variable must be marked locked: %+v", listing.Connections[0].Variables[1])
	}
}

func TestCoolifyInternetDisabled(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	if _, err := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo", InternetDisabled: true}, json.RawMessage(`{}`)); err == nil {
		t.Fatal("internet-disabled worker was allowed")
	}
}

// The edit tool patches a step in place and the withdraw tool deletes the
// plan. Both are thin wrappers over the store; this checks the wire shape.
func TestPlanStepEditAndWithdrawTools(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := h.Store.ProposePlan(caller, "mcp-edit", "", "Deploy acme")
	if err != nil {
		t.Fatal(err)
	}
	plan, step, _, err := h.Store.PlanAddStep(caller, plan.ID, plan.Version,
		store.ProviderCoolify, store.ActionCreateProject, "conn", "Create project",
		json.RawMessage(`{"name":"acme"}`), "test step", nil, nil)
	if err != nil {
		t.Fatal(err)
	}

	args, _ := json.Marshal(map[string]any{
		"id": plan.ID, "expectedVersion": plan.Version, "stepId": step.ID,
		"target": map[string]any{"name": "acme-2"},
	})
	result, rpcErr := h.tools["deployment_plan_step_edit"].Call(caller, args)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	edited := result.(map[string]any)
	if edited["ok"] != true || edited["stepId"] != step.ID {
		t.Fatalf("edit result: %+v", edited)
	}

	version, ok := edited["version"].(int)
	if !ok {
		t.Fatalf("edit version type: %T", edited["version"])
	}
	args, _ = json.Marshal(map[string]any{"id": plan.ID, "expectedVersion": version})
	result, rpcErr = h.tools["deployment_plan_withdraw"].Call(caller, args)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	withdrawn := result.(map[string]any)
	if withdrawn["withdrawn"] != true {
		t.Fatalf("withdraw result: %+v", withdrawn)
	}
	if _, ok := h.Store.Plan(plan.ID); ok {
		t.Fatal("plan still present after withdraw")
	}
}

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
		"coolify_servers_list", "coolify_global_env_list", "coolify_deployment_plans_list",
		"coolify_deployment_plan_get", "coolify_deployment_plan_validate",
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
		"coolify_deployment_plan_create", "coolify_deployment_plan_env_set",
		"coolify_deployment_plan_resource_add", "coolify_deployment_plan_resource_remove",
		"coolify_deployment_plan_submit",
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

func planTransport(t *testing.T, seen *[]string) *http.Client {
	t.Helper()
	return coolifyTransport(t, map[string]string{
		"/api/v1/servers":      `[{"uuid":"srv-app","name":"application-1"}]`,
		"/api/v1/team/envs":    `[{"id":1,"key":"DB_IP","comment":"database internal ip"}]`,
		"/api/v1/projects":     `[{"uuid":"proj-1","name":"existing"}]`,
		"/api/v1/applications": `[]`,
	}, seen)
}

func TestCoolifyServersListSummarisesTopologyAndPorts(t *testing.T) {
	st := activityStore(t)
	cfg, err := (coolify.Config{
		BaseURL: "https://coolify.example.com",
		Servers: []coolify.ServerConfig{{
			UUID: "srv-app", IPEnv: "APP_IP", PortRange: "8000-8002",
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
		"/api/v1/servers":      `[{"uuid":"srv-app","name":"application-1","ip":"10.0.0.3"}]`,
		"/api/v1/projects":     `[{"uuid":"proj-1","name":"acme"}]`,
		"/api/v1/applications": `[{"uuid":"app1","name":"api","server_id":"srv-app","ports_mappings":"8000:8080","ports_exposes":"8080","description":"storefront API","git_repository":"https://github.com/acme/shop"}]`,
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
	if srv.ID != "srv-app" || srv.IPEnv != "APP_IP" || !srv.Reachable {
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
	if strings.Contains(string(encoded), "10.0.0.3") {
		t.Fatal("server IP leaked into the server summary")
	}
	if strings.Contains(string(encoded), `"ip"`) {
		t.Fatal("raw ip field present in the server summary")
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

func TestCoolifyDeploymentPlanLifecycle(t *testing.T) {
	st := coolifyStore(t, []string{"demo"}, true)
	h := New(st, nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = planTransport(t, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	create, rpcErr := h.tools["coolify_deployment_plan_create"].Call(caller, json.RawMessage(`{"requestId":"r1","project":{"name":"acme-shop"}}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	out := create.(map[string]any)
	if out["ok"] != true || out["plan"].(map[string]any)["version"] != 1 {
		t.Fatalf("create: %+v", out)
	}
	id := out["plan"].(map[string]any)["id"].(string)

	env := json.RawMessage(`{"id":"` + id + `","expectedVersion":1,"envs":[{"name":"LOG_LEVEL","description":"level","default":"info"}]}`)
	envOut, rpcErr := h.tools["coolify_deployment_plan_env_set"].Call(caller, env)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if envOut.(map[string]any)["plan"].(map[string]any)["version"] != 2 {
		t.Fatalf("env_set: %+v", envOut)
	}

	digest := strings.Repeat("a", 64)
	res := json.RawMessage(`{"id":"` + id + `","expectedVersion":2,"resource":{"name":"api","server":"srv-app","compose":"services:\n  api:\n    image: ghcr.io/acme/api@sha256:` + digest + `\n    environment:\n      LEVEL: ${LOG_LEVEL}\n"}}`)
	resOut, rpcErr := h.tools["coolify_deployment_plan_resource_add"].Call(caller, res)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if resOut.(map[string]any)["ok"] != true || resOut.(map[string]any)["plan"].(map[string]any)["version"] != 3 {
		t.Fatalf("resource_add: %+v", resOut)
	}

	// A stale version returns a conflict that carries the current plan, so the
	// agent can re-read instead of blindly resending.
	stale := json.RawMessage(`{"id":"` + id + `","expectedVersion":1,"resource":{"name":"api","server":"srv-app","compose":"services:\n"}}`)
	staleOut, rpcErr := h.tools["coolify_deployment_plan_resource_add"].Call(caller, stale)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if staleOut.(map[string]any)["conflict"] != true || staleOut.(map[string]any)["currentVersion"] != 3 {
		t.Fatalf("stale write was not a conflict with state: %+v", staleOut)
	}

	validate, rpcErr := h.tools["coolify_deployment_plan_validate"].Call(caller, json.RawMessage(`{"id":"`+id+`"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if validate.(map[string]any)["ok"] != true {
		t.Fatalf("validate: %+v", validate)
	}

	submit, rpcErr := h.tools["coolify_deployment_plan_submit"].Call(caller, json.RawMessage(`{"id":"`+id+`","expectedVersion":3}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if submit.(map[string]any)["plan"].(map[string]any)["status"] != store.PlanStatusSubmitted {
		t.Fatalf("submit: %+v", submit)
	}

	// After submit the plan is frozen even for its owner.
	if _, rpcErr := h.tools["coolify_deployment_plan_env_set"].Call(caller, json.RawMessage(`{"id":"`+id+`","expectedVersion":4,"envs":[]}`)); rpcErr == nil {
		t.Fatal("a submitted plan was edited")
	}
}

func TestCoolifyDeploymentPlanResourceAddReportsProblems(t *testing.T) {
	st := coolifyStore(t, []string{"demo"}, true)
	h := New(st, nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = planTransport(t, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	create, _ := h.tools["coolify_deployment_plan_create"].Call(caller, json.RawMessage(`{"requestId":"r2","project":{"name":"acme-shop"}}`))
	id := create.(map[string]any)["plan"].(map[string]any)["id"].(string)

	// An unknown server is refused before the write, with the plan unchanged.
	bad := json.RawMessage(`{"id":"` + id + `","expectedVersion":1,"resource":{"name":"api","server":"no-such","compose":"services:\n  api:\n    image: ghcr.io/acme/api@sha256:` + strings.Repeat("a", 64) + `\n"}}`)
	out, rpcErr := h.tools["coolify_deployment_plan_resource_add"].Call(caller, bad)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if out.(map[string]any)["ok"] != false || len(out.(map[string]any)["problems"].([]coolify.PlanProblem)) == 0 {
		t.Fatalf("unknown server accepted: %+v", out)
	}
	if out.(map[string]any)["plan"].(map[string]any)["version"] != 1 {
		t.Fatalf("a refused write changed the plan: %+v", out)
	}
}

func TestCoolifyInternetDisabled(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	if _, err := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo", InternetDisabled: true}, json.RawMessage(`{}`)); err == nil {
		t.Fatal("internet-disabled worker was allowed")
	}
}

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
	// A gateway-only credential carries no env key or placeholder: the token is
	// never handed to a worker, so there is nothing to substitute.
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

func TestCoolifyToolsAreRegisteredReadOnly(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	for _, name := range []string{
		"coolify_applications_list", "coolify_servers_list", "coolify_databases_list",
		"coolify_deployments_list", "coolify_application_get", "coolify_deployment_get", "coolify_logs_get",
		"coolify_deploy_plan_validate",
	} {
		tool, ok := h.tools[name]
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if tool.Write {
			t.Fatalf("%s is registered as a write tool", name)
		}
	}
	if _, ok := h.tools["coolify_deploy"]; ok {
		t.Fatal("a deploy tool is registered; mutations must go through the proposal path")
	}
}

func TestCoolifyApplicationsListIsWorkerScoped(t *testing.T) {
	st := coolifyStore(t, []string{"demo"}, true)
	h := New(st, nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/applications": `[{"uuid":"app1","name":"web","config_hash":"h1","git_commit_sha":"abc"}]`,
	}, &seen)

	result, err := h.tools["coolify_applications_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	listing := result.(*CoolifyListing)
	if !listing.Complete || len(listing.Errors) != 0 || len(listing.Connections) != 1 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	if len(listing.Connections[0].Applications) != 1 || listing.Connections[0].Applications[0].UUID != "app1" {
		t.Fatalf("unexpected applications: %+v", listing.Connections[0].Applications)
	}
	encoded, _ := json.Marshal(listing)
	if strings.Contains(string(encoded), "real-token") {
		t.Fatal("token leaked into the tool result")
	}

	// A gateway-only secret is still visible to an assigned worker through the
	// tool, but not to a worker outside its scope. A list tool reports the empty
	// set; a single-resource tool refuses.
	outside, err := h.tools["coolify_applications_list"].Call(store.WorkerRec{Name: "other", Slug: "other"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	if outsideListing := outside.(*CoolifyListing); len(outsideListing.Connections) != 0 {
		t.Fatalf("worker outside the connection scope saw %d connections", len(outsideListing.Connections))
	}
	if _, err := h.tools["coolify_application_get"].Call(store.WorkerRec{Name: "other", Slug: "other"}, json.RawMessage(`{"uuid":"app1"}`)); err == nil {
		t.Fatal("worker outside the connection scope was allowed to read a resource")
	}
}

func TestCoolifyApplicationGetAndUnknownArguments(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/applications/app1": `{"uuid":"app1","name":"web","config_hash":"h1"}`,
	}, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	result, err := h.tools["coolify_application_get"].Call(caller, json.RawMessage(`{"uuid":"app1"}`))
	if err != nil {
		t.Fatal(err)
	}
	if app := result.(coolify.Application); app.UUID != "app1" || app.Revision == "" {
		t.Fatalf("unexpected application: %+v", app)
	}
	if _, err := h.tools["coolify_application_get"].Call(caller, json.RawMessage(`{"uuid":"app1","typo":true}`)); err == nil {
		t.Fatal("unknown argument accepted")
	}
	if _, err := h.tools["coolify_applications_list"].Call(caller, json.RawMessage(`{"uuid":"app1"}`)); err == nil {
		t.Fatal("arguments accepted by a tool that takes none")
	}
}

func TestCoolifyConnectionErrorsAreReportedNotFatal(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	var seen []string
	h.CoolifyHTTPClient = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen = append(seen, r.URL.Path)
		return &http.Response{StatusCode: 500, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"message":"boom"}`))}, nil
	})}
	result, err := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	listing := result.(*CoolifyListing)
	if listing.Complete || len(listing.Errors) != 1 || len(listing.Connections) != 0 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
}

func TestCoolifyServersListCarriesTopology(t *testing.T) {
	st := activityStore(t)
	cfg, err := (coolify.Config{
		BaseURL: "https://coolify.example.com",
		Servers: []coolify.ServerConfig{{UUID: "srv-1", Roles: []coolify.RoleConfig{{Name: "database", Description: "primary"}}, IPEnv: "SERVER_1_IP"}},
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
		"/api/v1/servers": `[{"uuid":"srv-1","name":"db","ip":"10.0.0.1","port":22},{"uuid":"srv-2","name":"web"}]`,
	}, &seen)

	result, rpcErr := h.tools["coolify_servers_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(*CoolifyListing)
	if len(listing.Connections) != 1 || len(listing.Connections[0].Servers) != 2 {
		t.Fatalf("unexpected servers: %+v", listing.Connections)
	}
	first := listing.Connections[0].Servers[0]
	if first.Name != "db" || len(first.Roles) != 1 || first.Roles[0].Name != "database" || first.Roles[0].Description != "primary" || first.IPEnv != "SERVER_1_IP" {
		t.Fatalf("topology missing from server: %+v", first)
	}
	if second := listing.Connections[0].Servers[1]; second.Roles != nil || second.IPEnv != "" {
		t.Fatalf("an unassigned server carried a role: %+v", second)
	}
}

func TestCoolifyDeployPlanValidateScreensAgainstLiveTopology(t *testing.T) {
	st := activityStore(t)
	cfg, err := (coolify.Config{
		BaseURL: "https://coolify.example.com",
		Servers: []coolify.ServerConfig{{UUID: "srv-app", Roles: []coolify.RoleConfig{{Name: "application", Description: "runs apps"}}}},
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
		"/api/v1/servers":      `[{"uuid":"srv-app","name":"application-1"}]`,
		"/api/v1/team/envs":    `[{"id":1,"key":"SERVER_DB_IP","comment":"database-1 internal IP"}]`,
		"/api/v1/applications": `[]`,
		"/api/v1/databases":    `[]`,
	}, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	plan := coolify.DeployPlan{
		Project: "acme-shop",
		EnvVars: []coolify.PlanEnvVar{{Name: "LOG_LEVEL", Description: "level", Default: "info"}},
		Resources: []coolify.PlanResource{{
			Name: "api", Server: "application",
			Compose: "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + strings.Repeat("a", 64) + "\n    environment:\n      DB: ${SERVER_DB_IP}\n      LEVEL: ${LOG_LEVEL}\n",
		}},
	}
	encoded, _ := json.Marshal(plan)
	result, rpcErr := h.tools["coolify_deploy_plan_validate"].Call(caller, json.RawMessage(`{"plan":`+string(encoded)+`}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	out := result.(map[string]any)
	if out["ok"] != true {
		t.Fatalf("a valid plan was refused: %+v", out)
	}
	globals := out["context"].(map[string]any)["globals"].([]coolify.PlanGlobal)
	if len(globals) != 1 || globals[0].Key != "SERVER_DB_IP" || globals[0].Comment != "database-1 internal IP" {
		t.Fatalf("team globals missing from the result: %+v", globals)
	}

	// An unresolved reference must block the plan, and an unknown server must
	// too, so the worker learns before a human is asked to review.
	plan.Resources[0].Compose = "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + strings.Repeat("a", 64) + "\n    environment:\n      DB: ${DATABASE_PASSWORD}\n"
	bad, _ := json.Marshal(plan)
	result, rpcErr = h.tools["coolify_deploy_plan_validate"].Call(caller, json.RawMessage(`{"plan":`+string(bad)+`}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if result.(map[string]any)["ok"] != false {
		t.Fatal("an unresolved reference was accepted")
	}
}

func TestCoolifyDeployCardCreateUpdateRevert(t *testing.T) {
	st := activityStore(t)
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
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
		"/api/v1/servers":      `[{"uuid":"srv-app","name":"application-1"}]`,
		"/api/v1/team/envs":    `[]`,
		"/api/v1/applications": `[]`,
		"/api/v1/databases":    `[]`,
	}, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	plan := coolify.DeployPlan{
		Project: "acme-shop",
		Resources: []coolify.PlanResource{{
			Name: "api", Server: "srv-app",
			Compose: "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + strings.Repeat("a", 64) + "\n",
		}},
	}
	planArg, _ := json.Marshal(plan)
	createArgs := json.RawMessage(`{"requestId":"card-req","plan":` + string(planArg) + `,"rationale":"first deploy"}`)

	result, rpcErr := h.tools["coolify_deploy_card_create"].Call(caller, createArgs)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	out := result.(map[string]any)
	if out["ok"] != true {
		t.Fatalf("valid card was refused: %+v", out)
	}
	card := out["card"].(map[string]any)
	if card["version"] != 1 || card["status"] != store.DeployCardProposed {
		t.Fatalf("unexpected card: %+v", card)
	}
	id := card["id"].(string)

	// A stale version is a conflict the agent must re-read through, not a
	// silent overwrite.
	updateArgs := json.RawMessage(`{"id":"` + id + `","expectedVersion":99,"plan":` + string(planArg) + `,"rationale":"edit"}`)
	stale, rpcErr := h.tools["coolify_deploy_card_update"].Call(caller, updateArgs)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if stale.(map[string]any)["conflict"] != true {
		t.Fatalf("stale update was not a conflict: %+v", stale)
	}

	updateArgs = json.RawMessage(`{"id":"` + id + `","expectedVersion":1,"plan":` + string(planArg) + `,"rationale":"edit"}`)
	updated, rpcErr := h.tools["coolify_deploy_card_update"].Call(caller, updateArgs)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if v := updated.(map[string]any)["card"].(map[string]any)["version"]; v != 2 {
		t.Fatalf("update version = %v, want 2", v)
	}

	revertArgs := json.RawMessage(`{"id":"` + id + `","expectedVersion":2}`)
	reverted, rpcErr := h.tools["coolify_deploy_card_revert"].Call(caller, revertArgs)
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	if v := reverted.(map[string]any)["card"].(map[string]any)["version"]; v != 3 {
		t.Fatalf("revert version = %v, want 3", v)
	}

	// A card is readable only by the worker that wrote it.
	if _, rpcErr := h.tools["coolify_deploy_card_get"].Call(store.WorkerRec{Name: "other", Slug: "other"}, json.RawMessage(`{"id":"`+id+`"}`)); rpcErr == nil {
		t.Fatal("another worker read the card")
	}
}

func TestCoolifyInternetDisabled(t *testing.T) {
	h := New(coolifyStore(t, []string{"demo"}, true), nil, t.TempDir())
	if _, err := h.tools["coolify_applications_list"].Call(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo", InternetDisabled: true}, json.RawMessage(`{}`)); err == nil {
		t.Fatal("internet-disabled worker was allowed")
	}
}

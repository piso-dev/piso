package server

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
)

func saveCoolifyWithWorkers(t *testing.T, s *Server, workers []string) coolifyConnection {
	t.Helper()
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "test-real-token", "workers": workers, "confirmHost": true,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 201 {
		t.Fatalf("save: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in save response")
	}
	var connection coolifyConnection
	if err := json.Unmarshal(w.Body.Bytes(), &connection); err != nil {
		t.Fatal(err)
	}
	return connection
}

func TestCoolifyDeploymentPlansAreListedForReview(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	plan, _, err := s.Store.ProposeDeploymentPlan(
		store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, connection.ID, "req-1", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}

	list := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify-deployment-plans", nil)
	if list.Code != 200 || !strings.Contains(list.Body.String(), plan.ID) || !strings.Contains(list.Body.String(), "acme-shop") {
		t.Fatalf("list: %d %s", list.Code, list.Body.String())
	}
	one := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify-deployment-plans/"+plan.ID, nil)
	if one.Code != 200 || !strings.Contains(one.Body.String(), plan.ID) {
		t.Fatalf("get: %d %s", one.Code, one.Body.String())
	}
	if missing := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify-deployment-plans/nope", nil); missing.Code != 404 {
		t.Fatalf("unknown plan: %d %s", missing.Code, missing.Body.String())
	}
}

func TestCoolifyDeploymentPlanDeployRequiresAProject(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	plan, _, err := s.Store.ProposeDeploymentPlan(
		store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, connection.ID, "req-2", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := s.Store.DeploymentPlanSubmit(store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}, plan.ID, plan.Version); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify-deployment-plans/"+plan.ID+"/deploy", map[string]any{"expectedVersion": 2, "values": map[string]any{}})
	if w.Code != 400 || !strings.Contains(w.Body.String(), "create the project") {
		t.Fatalf("deploy without a project: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyConnectionSaveAndList(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	if connection.ID == "" || connection.Config.BaseURL != "https://coolify.example.com" {
		t.Fatalf("unexpected connection: %+v", connection)
	}
	rec, ok := s.Store.SecretByID(connection.ID)
	if !ok {
		t.Fatal("connection not stored")
	}
	if rec.Kind != coolify.Kind || rec.Coolify == nil || rec.Value != "test-real-token" {
		t.Fatalf("stored record wrong: %+v", rec)
	}
	if !rec.GatewayOnly {
		t.Fatal("Coolify token must be gateway-only; it should never reach a worker environment")
	}
	// A gateway-only credential has no worker-facing material, so it must be
	// usable with an empty env key and placeholder.
	if rec.EnvKey != "" || rec.Placeholder != "" {
		t.Fatalf("gateway-only connection carries worker-facing material: envKey=%q placeholder=%q", rec.EnvKey, rec.Placeholder)
	}
	if !s.Store.SecretAssignedToWorker(rec, "demo") {
		t.Fatal("a scoped gateway-only connection is not assigned to its worker")
	}
	if len(rec.AllowedHosts) != 1 || rec.AllowedHosts[0] != "coolify.example.com" {
		t.Fatalf("destination binding wrong: %v", rec.AllowedHosts)
	}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify", nil)
	if w.Code != 200 {
		t.Fatalf("list: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in list response")
	}
	var listed []coolifyConnection
	if err := json.Unmarshal(w.Body.Bytes(), &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed) != 1 || listed[0].ID != connection.ID {
		t.Fatalf("unexpected listing: %+v", listed)
	}
}

func TestCoolifySaveRejectsMissingConfirmationAndBadConfig(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "k", "confirmHost": false,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 400 {
		t.Fatalf("missing confirmation should be rejected: %d %s", w.Code, w.Body.String())
	}
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify", map[string]any{
		"name": "Coolify", "token": "k", "confirmHost": true,
		"config": coolify.Config{BaseURL: "http://coolify.example.com"},
	})
	if w.Code != 400 {
		t.Fatalf("plain-http instance should be rejected: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyTestEndpointUsesTheToken(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	var sawAuth bool
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "coolify.example.com" || r.URL.Path != "/api/v1/applications" {
			t.Fatalf("call left the pinned origin: %s%s", r.URL.Host, r.URL.Path)
		}
		sawAuth = r.Header.Get("Authorization") == "Bearer test-real-token"
		return &http.Response{
			StatusCode: 200,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(`[{"uuid":"app1","name":"web"}]`)),
		}, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/test", nil)
	if w.Code != 200 {
		t.Fatalf("test: %d %s", w.Code, w.Body.String())
	}
	if !sawAuth {
		t.Fatal("token was not sent as a bearer token")
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in test response")
	}
	if !strings.Contains(w.Body.String(), `"applications":1`) {
		t.Fatalf("unexpected test response: %s", w.Body.String())
	}
}

func TestCoolifyDeleteRemovesConnection(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	w := doJSON(t, s.ControlHandler(), "DELETE", "/api/v1/coolify/"+connection.ID, nil)
	if w.Code != 204 {
		t.Fatalf("delete: %d %s", w.Code, w.Body.String())
	}
	if _, ok := s.Store.SecretByID(connection.ID); ok {
		t.Fatal("connection still present after delete")
	}
}

type coolifyTestTransport func(*http.Request) (*http.Response, error)

func (f coolifyTestTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestCoolifyProbeValidatesTheInstance(t *testing.T) {
	s := testServer(t)
	var auth []string
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		auth = append(auth, r.Header.Get("Authorization"))
		body := "OK"
		if r.URL.Path == "/api/v1/version" {
			body = "v4.0.0"
		}
		return &http.Response{StatusCode: 200, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}

	// Shape check only: no token is sent.
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com"})
	if w.Code != 200 {
		t.Fatalf("probe: %d %s", w.Code, w.Body.String())
	}
	var out map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if out["state"] != "ok" {
		t.Fatalf("unexpected probe result: %s", w.Body.String())
	}
	if _, ok := out["version"]; ok {
		t.Fatal("a tokenless probe returned a version")
	}
	if len(auth) != 1 || auth[0] != "" {
		t.Fatalf("the tokenless probe sent an authorization header: %v", auth)
	}

	// A token without confirmation is refused before any request goes out.
	auth = nil
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com", "token": "tok", "confirmHost": false})
	if w.Code != 400 {
		t.Fatalf("unconfirmed token probe: %d %s", w.Code, w.Body.String())
	}
	if len(auth) != 0 {
		t.Fatal("an unconfirmed probe made a request")
	}

	// Confirmed: the version probe carries the token.
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": "https://coolify.example.com", "token": "tok", "confirmHost": true})
	if w.Code != 200 {
		t.Fatalf("confirmed probe: %d %s", w.Code, w.Body.String())
	}
	out = map[string]any{}
	json.Unmarshal(w.Body.Bytes(), &out)
	if out["version"] != "v4.0.0" {
		t.Fatalf("unexpected confirmed probe: %s", w.Body.String())
	}
	if len(auth) != 2 || auth[1] != "Bearer tok" {
		t.Fatalf("the confirmed probe did not send the token: %v", auth)
	}
}

func TestCoolifyServerTopologyStoresRolesWithDescriptions(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{
			"uuid": "srv-1", "ipEnv": "SERVER_1_IP",
			"roles": []map[string]any{{"name": "database", "description": " primary DB "}, {"name": "database", "description": "dup"}},
		}},
	})
	if w.Code != 200 {
		t.Fatalf("topology: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	topo, ok := rec.Coolify.ServerTopology("srv-1")
	if !ok || topo.IPEnv != "SERVER_1_IP" || len(topo.Roles) != 1 || topo.Roles[0].Name != "database" || topo.Roles[0].Description != "primary DB" {
		t.Fatalf("topology not stored: %+v", rec.Coolify.Servers)
	}
	// A role with no name is a mistake, not an empty role.
	w = doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-1", "roles": []map[string]any{{"name": "  "}}}},
	})
	if w.Code != 400 {
		t.Fatalf("a nameless role must be refused: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyServersListPrefillsIPValue(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-1", "ipEnv": "SERVER_1_IP", "roles": []map[string]any{{"name": "database", "description": "primary"}}}},
	})
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/v1/servers":
			return jsonHTTP(200, `[{"uuid":"srv-1","name":"db"}]`), nil
		case "/api/v1/team/envs":
			return jsonHTTP(200, `[{"id":3,"key":"SERVER_1_IP","value":"10.0.0.2"}]`), nil
		}
		t.Fatalf("unexpected path %s", r.URL.Path)
		return nil, nil
	})}
	w := doJSON(t, s.ControlHandler(), "GET", "/api/v1/coolify/"+connection.ID+"/servers", nil)
	if w.Code != 200 {
		t.Fatalf("servers: %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Servers []struct {
			UUID        string `json:"uuid"`
			IPEnv       string `json:"ipEnv"`
			IPValue     string `json:"ipValue"`
			IPEnvExists bool   `json:"ipEnvExists"`
			Roles       []struct {
				Name        string `json:"name"`
				Description string `json:"description"`
			} `json:"roles"`
		} `json:"servers"`
		IPVariables []struct {
			ID    int    `json:"id"`
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"ipVariables"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Servers) != 1 || out.Servers[0].IPEnv != "SERVER_1_IP" || out.Servers[0].IPValue != "10.0.0.2" || !out.Servers[0].IPEnvExists || len(out.Servers[0].Roles) != 1 || out.Servers[0].Roles[0].Description != "primary" {
		t.Fatalf("unexpected servers: %+v", out.Servers)
	}
	if len(out.IPVariables) != 1 || out.IPVariables[0].Key != "SERVER_1_IP" || out.IPVariables[0].Value != "10.0.0.2" {
		t.Fatalf("the team variables were not returned: %+v", out.IPVariables)
	}
}

func TestCoolifyTeamEnvUpsertRoutes(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	var methods []string
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "coolify.example.com" {
			t.Fatalf("call left the pinned origin: %s", r.URL.Host)
		}
		methods = append(methods, r.Method+" "+r.URL.Path)
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/team/envs":
			return jsonHTTP(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/team/envs":
			return jsonHTTP(201, `{"id":9,"key":"SERVER_1_IP","value":"10.0.0.1"}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/team-envs", map[string]any{"uuid": "srv-1", "key": "SERVER_1_IP", "value": "10.0.0.1"})
	if w.Code != 200 {
		t.Fatalf("upsert: %d %s", w.Code, w.Body.String())
	}
	if strings.Contains(w.Body.String(), "test-real-token") {
		t.Fatal("token leaked in team-env response")
	}
	if len(methods) != 2 || methods[0] != "GET /api/v1/team/envs" || methods[1] != "POST /api/v1/team/envs" {
		t.Fatalf("upsert did not list-then-create: %v", methods)
	}

	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/team-envs", map[string]any{"key": "  "})
	if w.Code != 400 {
		t.Fatalf("blank key must be refused: %d %s", w.Code, w.Body.String())
	}
}

func TestCoolifyEditPreservesTopology(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-1", "roles": []map[string]any{{"name": "database", "description": "primary"}}, "ipEnv": "SERVER_1_IP"}},
	})
	// The connection wizard sends only the URL and hints. A token rotation
	// must not erase the topology that has its own section.
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID, map[string]any{
		"name": "Coolify", "token": "rotated", "confirmHost": true,
		"config": coolify.Config{BaseURL: "https://coolify.example.com"},
	})
	if w.Code != 200 {
		t.Fatalf("edit: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	if rec.Value != "rotated" {
		t.Fatal("token was not rotated")
	}
	if len(rec.Coolify.Servers) != 1 || rec.Coolify.Servers[0].Roles[0].Description != "primary" {
		t.Fatalf("topology lost on token rotation: %+v", rec.Coolify)
	}
}

func jsonHTTP(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}
}

func TestCoolifyProbeRejectsABadURL(t *testing.T) {
	s := testServer(t)
	for _, bad := range []string{"", "http://coolify.example.com", "https://user:pass@coolify.example.com", "https://coolify.example.com/webhooks"} {
		w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/probe", map[string]any{"baseURL": bad})
		if w.Code != 400 {
			t.Fatalf("probe %q: %d %s", bad, w.Code, w.Body.String())
		}
	}
}

// A value-only Set writes to Coolify and changes nothing Piso stores, so the
// bundle used to be byte-identical and the change was skipped: every other
// gateway kept the old value indefinitely. The value stays at Coolify, but the
// topology now carries a tag for it, so the edit is a versioned change.
func TestCoolifySetRecordsTheReferenceAndValueTagInOneWrite(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	// No topology is pre-seeded, deliberately. The dashboard lists a server
	// because Coolify lists it, not because the stored row has an entry for it,
	// so this is the real operator flow: Set on a server with no stored topology.
	// The previous implementation tagged only a server that already referenced
	// the key, and the dashboard's follow-up topology save preserved only a tag
	// that already existed. On this path both did nothing, so the value was
	// written at Coolify and recorded nowhere: nothing to publish, and every peer
	// kept the old value.
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/team/envs":
			return jsonHTTP(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/team/envs":
			return jsonHTTP(201, `{"id":9,"key":"SERVER_9_IP","value":"10.0.0.9"}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/team-envs",
		map[string]any{"uuid": "srv-9", "key": "SERVER_9_IP", "value": "10.0.0.9"})
	if w.Code != 200 {
		t.Fatalf("upsert: %d %s", w.Code, w.Body.String())
	}
	var saved struct {
		Replicated bool `json:"replicated"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &saved); err != nil || !saved.Replicated {
		t.Fatalf("one Set did not record a replicated change: %s", w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	topo, ok := rec.Coolify.ServerTopology("srv-9")
	if !ok || topo.IPEnv != "SERVER_9_IP" || topo.IPValueRev != ipValueRev("10.0.0.9") {
		t.Fatalf("one Set did not record both the reference and the value tag: %+v", rec.Coolify.Servers)
	}
	if strings.Contains(rec.Value, "10.0.0.9") {
		t.Fatal("the team value was copied into the connection record")
	}
	if ipValueRev("10.0.0.9") == ipValueRev("10.0.0.10") {
		t.Fatal("the value revision is not a stable tag of the value")
	}
	// Saving a role does not send the tag; it must survive, or the next Set
	// would look unchanged and never publish.
	w = doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-9", "ipEnv": "SERVER_9_IP", "roles": []map[string]any{{"name": "web"}}}},
	})
	if w.Code != 200 {
		t.Fatalf("topology save: %d %s", w.Code, w.Body.String())
	}
	rec, _ = s.Store.SecretByID(connection.ID)
	topo, _ = rec.Coolify.ServerTopology("srv-9")
	if topo.IPValueRev != ipValueRev("10.0.0.9") || len(topo.Roles) != 1 {
		t.Fatalf("saving a role discarded the value revision or the role: %+v", topo)
	}
	// Clearing the reference clears the tag: it describes a variable that is no
	// longer referenced.
	w = doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-9"}},
	})
	if w.Code != 200 {
		t.Fatalf("topology save: %d %s", w.Code, w.Body.String())
	}
	rec, _ = s.Store.SecretByID(connection.ID)
	if topo, _ := rec.Coolify.ServerTopology("srv-9"); topo.IPValueRev != "" {
		t.Fatalf("an unreferenced value revision survived: %+v", topo)
	}
}

func TestCoolifySetRequiresAServer(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	// Without a server there is nothing to attach the reference to, and guessing
	// one would tag an arbitrary row.
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/team-envs",
		map[string]any{"key": "SERVER_9_IP", "value": "10.0.0.9"})
	if w.Code != 400 {
		t.Fatalf("a Set with no server: %d %s", w.Code, w.Body.String())
	}
}

// A Set on a server that already has a stored topology entry edits that entry.
// The handler must copy the config before it mutates it: a shallow copy shares
// the Servers backing array with the row it read, so editing the entry also
// changed the snapshot ReplaceSecretIfUnchanged compares against and the write
// was rejected as a conflict. The value was written at Coolify and never
// recorded, so nothing published and every peer kept the old value. The test
// above did not catch it because it set the value on a server with no stored
// entry, where append allocates a fresh array.
func TestCoolifySetUpdatesAnExistingTopologyEntry(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	w := doJSON(t, s.ControlHandler(), "PUT", "/api/v1/coolify/"+connection.ID+"/servers", map[string]any{
		"servers": []map[string]any{{"uuid": "srv-9", "ipEnv": "SERVER_9_IP", "roles": []map[string]any{{"name": "web"}}}},
	})
	if w.Code != 200 {
		t.Fatalf("seed topology: %d %s", w.Code, w.Body.String())
	}
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/team/envs":
			return jsonHTTP(200, `[{"id":9,"key":"SERVER_9_IP","value":"10.0.0.9"}]`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/team/envs/9":
			return jsonHTTP(200, `{}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	w = doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify/"+connection.ID+"/team-envs",
		map[string]any{"uuid": "srv-9", "key": "SERVER_9_IP", "value": "10.0.0.10"})
	if w.Code != 200 {
		t.Fatalf("a Set on an existing entry must not lose its conflict check: %d %s", w.Code, w.Body.String())
	}
	rec, _ := s.Store.SecretByID(connection.ID)
	topo, ok := rec.Coolify.ServerTopology("srv-9")
	if !ok || topo.IPEnv != "SERVER_9_IP" || topo.IPValueRev != ipValueRev("10.0.0.10") {
		t.Fatalf("the existing entry did not record the new value tag: %+v", rec.Coolify.Servers)
	}
	if len(topo.Roles) != 1 || topo.Roles[0].Name != "web" {
		t.Fatalf("the Set dropped the stored roles: %+v", topo)
	}
}

func TestCoolifyDeploymentPlanExecutorRunsStages(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	plan, _, err := s.Store.ProposeDeploymentPlan(caller, connection.ID, "req-9", "acme-shop", "")
	if err != nil {
		t.Fatal(err)
	}
	if plan, _, err = s.Store.DeploymentPlanEnvSet(caller, plan.ID, plan.Version, []coolify.PlanEnvVar{
		{Name: "DB_PASS", Description: "database password", Required: true, Secret: true},
	}); err != nil {
		t.Fatal(err)
	}
	digest := strings.Repeat("a", 64)
	if plan, _, err = s.Store.DeploymentPlanResourceAdd(caller, plan.ID, plan.Version, coolify.PlanResource{
		Name: "api", Server: "srv-app",
		Compose: "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + digest + "\n    environment:\n      DB_PASS: ${DB_PASS}\n",
	}); err != nil {
		t.Fatal(err)
	}
	if plan, _, err = s.Store.DeploymentPlanSubmit(caller, plan.ID, plan.Version); err != nil {
		t.Fatal(err)
	}

	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		key := r.Method + " " + r.URL.Path
		switch key {
		case "POST /api/v1/projects":
			return reply(`{"uuid":"proj-1","name":"acme-shop"}`)
		case "GET /api/v1/servers":
			return reply(`[{"uuid":"srv-app","name":"application-1"}]`)
		case "POST /api/v1/applications/dockercompose":
			return reply(`{"uuid":"app-1","name":"api","config_hash":"h","fqdn":"https://api.example.com","build_pack":"dockercompose"}`)
		case "PATCH /api/v1/applications/app-1/envs":
			return reply(`{}`)
		case "POST /api/v1/deploy":
			return reply(`{"deployments":[{"deployment_uuid":"dep-1","resource_uuid":"app-1","message":"queued"}]}`)
		case "GET /api/v1/deployments/dep-1":
			return reply(`{"deployment_uuid":"dep-1","status":"finished"}`)
		case "GET /api/v1/applications/app-1":
			return reply(`{"uuid":"app-1","config_hash":"h","fqdn":"https://api.example.com","build_pack":"dockercompose"}`)
		}
		t.Fatalf("unexpected executor call: %s", key)
		return nil, nil
	})}

	base := "/api/v1/coolify-deployment-plans/" + plan.ID
	created := doJSON(t, s.ControlHandler(), "POST", base+"/create-project", map[string]any{})
	if created.Code != 200 || !strings.Contains(created.Body.String(), `"uuid":"proj-1"`) {
		t.Fatalf("create-project: %d %s", created.Code, created.Body.String())
	}

	deployed := doJSON(t, s.ControlHandler(), "POST", base+"/deploy", map[string]any{"values": map[string]any{"DB_PASS": "s3cret"}})
	if deployed.Code != 200 {
		t.Fatalf("deploy: %d %s", deployed.Code, deployed.Body.String())
	}
	var afterDeploy map[string]any
	if err := json.Unmarshal(deployed.Body.Bytes(), &afterDeploy); err != nil {
		t.Fatal(err)
	}
	res := afterDeploy["resources"].([]any)[0].(map[string]any)
	if res["state"] != "deploying" || res["applicationUuid"] != "app-1" || res["deploymentUuid"] != "dep-1" {
		t.Fatalf("resource not recorded after deploy: %+v (%q)", res, deployed.Body.String())
	}
	if afterDeploy["envVars"].([]any)[0].(map[string]any)["set"] != true {
		t.Fatalf("env value not marked set: %+v", afterDeploy["envVars"])
	}

	refreshed := doJSON(t, s.ControlHandler(), "POST", base+"/refresh", map[string]any{})
	if refreshed.Code != 200 {
		t.Fatalf("refresh: %d %s", refreshed.Code, refreshed.Body.String())
	}
	var afterRefresh map[string]any
	if err := json.Unmarshal(refreshed.Body.Bytes(), &afterRefresh); err != nil {
		t.Fatal(err)
	}
	if got := afterRefresh["resources"].([]any)[0].(map[string]any)["state"]; got != "running" {
		t.Fatalf("resource state after refresh = %v", got)
	}
	if afterRefresh["status"] != "done" {
		t.Fatalf("plan status after refresh = %v", afterRefresh["status"])
	}
}

func TestCoolifyDeploymentPlanDeployRequiresAValueForARequiredSecret(t *testing.T) {
	s := testServer(t)
	connection := saveCoolifyWithWorkers(t, s, []string{"demo"})
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := s.Store.ProposeDeploymentPlan(caller, connection.ID, "req-10", "acme-shop", "proj-1")
	if err != nil {
		t.Fatal(err)
	}
	if plan, _, err = s.Store.DeploymentPlanEnvSet(caller, plan.ID, plan.Version, []coolify.PlanEnvVar{
		{Name: "DB_PASS", Required: true, Secret: true},
	}); err != nil {
		t.Fatal(err)
	}
	if plan, _, err = s.Store.DeploymentPlanResourceAdd(caller, plan.ID, plan.Version, coolify.PlanResource{
		Name: "api", Server: "srv-app",
		Compose: "services:\n  api:\n    image: ghcr.io/acme/api@sha256:" + strings.Repeat("a", 64) + "\n",
	}); err != nil {
		t.Fatal(err)
	}
	if plan, _, err = s.Store.DeploymentPlanSubmit(caller, plan.ID, plan.Version); err != nil {
		t.Fatal(err)
	}
	s.HTTP = &http.Client{Transport: coolifyTestTransport(func(r *http.Request) (*http.Response, error) {
		reply := func(body string) (*http.Response, error) {
			return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
		}
		key := r.Method + " " + r.URL.Path
		switch key {
		case "GET /api/v1/servers":
			return reply(`[{"uuid":"srv-app","name":"application-1"}]`)
		case "POST /api/v1/applications/dockercompose":
			return reply(`{"uuid":"app-1","name":"api","config_hash":"h"}`)
		}
		t.Fatalf("unexpected call: %s", key)
		return nil, nil
	})}
	w := doJSON(t, s.ControlHandler(), "POST", "/api/v1/coolify-deployment-plans/"+plan.ID+"/deploy", map[string]any{"values": map[string]any{}})
	if w.Code != 200 {
		t.Fatalf("deploy: %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), "required variable DB_PASS has no value") {
		t.Fatalf("missing required value was not reported: %s", w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"state":"failed"`) {
		t.Fatalf("resource was not marked failed: %s", w.Body.String())
	}
}

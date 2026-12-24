package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
)

// obsTransport serves canned backend responses so the tests stay off the
// network and on the pinned origin.
type obsTransport func(*http.Request) (*http.Response, error)

func (f obsTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func obsReply(body string) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/json"}},
	}
}

func seedObservability(t *testing.T, st *store.Store, id string, provider observability.Provider, base string, workers []string, services map[string]string) {
	t.Helper()
	cfg := observability.Config{Provider: provider, BaseURL: base, Services: services}
	if provider == observability.ProviderGrafana {
		// Metrics and logs read through the Grafana connection, so a realistic
		// Grafana connection carries both datasource uids.
		cfg.MetricsDatasource, cfg.LogsDatasource = "metrics-uid", "logs-uid"
	}
	if err := st.AddSecret(store.SecretRec{
		ID:            id,
		Name:          string(provider),
		Kind:          observability.Kind,
		Observability: &cfg,
		Value:         "secret-token",
		GatewayOnly:   true,
		Workers:       workers,
	}); err != nil {
		t.Fatal(err)
	}
}

func fixedNow() time.Time { return time.Unix(1700000000, 0).UTC() }

func TestObservabilityMetricsQueryClampsAndSendsTheToken(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	var path string
	var query url.Values
	var auth string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		path, query, auth = r.URL.Path, r.URL.Query(), r.Header.Get("Authorization")
		return obsReply(`{"status":"success","data":{"resultType":"matrix","result":[]}}`), nil
	})}
	result, rpcErr := h.toolMetricsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"up","instant":false,"from":"2023-01-01T00:00:00Z","to":"2023-11-14T22:13:20Z"}`))
	if rpcErr != nil {
		t.Fatalf("metrics_query: %s", rpcErr.Message)
	}
	if auth != "Bearer secret-token" {
		t.Fatalf("Authorization = %q", auth)
	}
	if path != "/api/datasources/proxy/uid/metrics-uid/api/v1/query_range" {
		t.Fatalf("path = %q", path)
	}
	if query.Get("step") == "" || query.Get("step") == "0" {
		t.Fatalf("step was not chosen: %v", query)
	}
	out := result.(map[string]any)
	if out["clamped"] != true {
		t.Fatalf("a 318-day range should have been clamped: %+v", out)
	}
	if step, _ := out["stepSeconds"].(int); step <= 0 {
		t.Fatalf("stepSeconds = %v", out["stepSeconds"])
	}
}

// An estimate of zero entries is not proof that the logs are absent. Loki's
// index/stats has been seen reporting all zeros for a window that plainly
// contains lines, so a query gated on it answers "no logs" for the recent
// window an agent asks about first. The query runs regardless, and an empty
// answer explains itself.
func TestObservabilityLogsQueryRunsDespiteAnEmptyEstimate(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	var paths []string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/index/stats") {
			return obsReply(`{"streams":0,"chunks":0,"entries":0,"bytes":0}`), nil
		}
		return obsReply(`{"status":"success","data":{"resultType":"streams","result":[],"stats":{}}}`), nil
	})}
	result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{app=\"api\"}"}`))
	if rpcErr != nil {
		t.Fatalf("logs_query: %s", rpcErr.Message)
	}
	out := result.(LogsQueryResult)
	if len(out.Lines) != 0 || out.Note == "" {
		t.Fatalf("an empty answer should explain itself: %+v", out)
	}
	if len(paths) != 2 {
		t.Fatalf("the query must run even when the estimate is empty, got %v", paths)
	}
}

// When the estimate says the selector matched but the query returned nothing,
// the note has to blame the pipeline rather than the selector.
func TestObservabilityLogsQueryExplainsAFilterThatMatchedNothing(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/index/stats") {
			return obsReply(`{"streams":1,"chunks":2,"entries":42,"bytes":4096}`), nil
		}
		return obsReply(`{"status":"success","data":{"resultType":"streams","result":[],"stats":{}}}`), nil
	})}
	result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{app=\"api\"} |= \"nothing matches this\""}`))
	if rpcErr != nil {
		t.Fatalf("logs_query: %s", rpcErr.Message)
	}
	out := result.(LogsQueryResult)
	if !strings.Contains(out.Note, "42 entries") {
		t.Fatalf("the note should say how many entries the selector matched: %q", out.Note)
	}
}

func TestObservabilityLogsQueryRefusesAnExpensiveSelector(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return obsReply(`{"streams":5,"chunks":50,"entries":900,"bytes":219902325555200}`), nil
	})}
	_, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{app=\"api\"}"}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("expected the byte guardrail to refuse, got %+v", rpcErr)
	}
	if !strings.Contains(rpcErr.Message, "GiB") {
		t.Fatalf("refusal should name the estimate: %s", rpcErr.Message)
	}
}

func TestObservabilityRefusesToGuessBetweenConnections(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana-a.internal", []string{"demo"}, nil)
	seedObservability(t, st, "g2", observability.ProviderGrafana, "https://grafana-b.internal", []string{"demo"}, nil)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return obsReply(`{"status":"success","data":[]}`), nil
	})}
	_, rpcErr := h.toolLogsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams || !strings.Contains(rpcErr.Message, "connectionId") {
		t.Fatalf("expected an ambiguity refusal, got %+v", rpcErr)
	}
	if _, rpcErr := h.toolLogsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"connectionId":"g2"}`)); rpcErr != nil {
		t.Fatalf("an explicit connection should resolve: %s", rpcErr.Message)
	}
}

// An ambiguity is only recoverable if the error says which connections exist.
// No tool lists connections, and a successful call (which echoes the id) is
// exactly what the ambiguity is blocking, so the refusal has to carry the
// candidates itself.
func TestObservabilityAmbiguityNamesTheConnections(t *testing.T) {
	st := activityStore(t)
	seed := func(id, name string) {
		cfg := observability.Config{Provider: observability.ProviderGrafana, BaseURL: "https://grafana.internal"}
		if err := st.AddSecret(store.SecretRec{
			ID: id, Name: name, Kind: observability.Kind, Observability: &cfg,
			Value: "tok", GatewayOnly: true, Workers: []string{"demo"},
		}); err != nil {
			t.Fatal(err)
		}
	}
	seed("sec_a1", "Production Grafana")
	seed("sec_b2", "Staging Grafana")

	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return obsReply(`{"status":"success","data":[]}`), nil
	})}

	_, rpcErr := h.toolMetricsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("expected an ambiguity refusal, got %+v", rpcErr)
	}
	for _, want := range []string{"connectionId", "sec_a1 (Production Grafana)", "sec_b2 (Staging Grafana)"} {
		if !strings.Contains(rpcErr.Message, want) {
			t.Errorf("message %q should name %q", rpcErr.Message, want)
		}
	}

	_, rpcErr = h.toolMetricsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"connectionId":"sec_gone"}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("an unknown id should be refused, got %+v", rpcErr)
	}
	if !strings.Contains(rpcErr.Message, "sec_a1 (Production Grafana)") {
		t.Errorf("the unknown-id error should list what exists: %q", rpcErr.Message)
	}
}

func TestObservabilityErrorsGetParsesFramesAndTags(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "gt1", observability.ProviderGlitchTip, "https://errors.internal", []string{"demo"}, nil)
	event := `{"id":"9","eventID":"abc","dateCreated":"2026-01-02T03:04:05Z","title":"ValueError","message":"bad input","level":"error","tags":[{"key":"environment","value":"prod"}],"entries":[{"type":"exception","data":{"values":[{"type":"ValueError","value":"bad input","stacktrace":{"frames":[{"filename":"app.py","function":"run","lineNo":12,"context":[[12,"    run()"]]}]}}]}}]}`
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/tags/") {
			return obsReply(`[{"key":"release","values":[{"value":"1.2.3"}]}]`), nil
		}
		if r.URL.Path != "/api/0/issues/7/events/latest/" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return obsReply(event), nil
	})}
	result, rpcErr := h.toolErrorsGet(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"issue":"7"}`))
	if rpcErr != nil {
		t.Fatalf("errors_get: %s", rpcErr.Message)
	}
	out := result.(map[string]any)["event"].(observability.Event)
	if len(out.Exceptions) != 1 || out.Exceptions[0].Frames[0].Filename != "app.py" {
		t.Fatalf("exceptions = %+v", out.Exceptions)
	}
	if out.TagValues["release"][0] != "1.2.3" {
		t.Fatalf("tag values = %+v", out.TagValues)
	}
}

// A glitchtip/create_project plan step needs an existing team slug. No other
// read returns one, so the teams list carries the slug and each team's projects
// so the plan can also reuse a project that already exists.
func TestObservabilityTeamsListReturnsSlugsAndProjects(t *testing.T) {
	st := activityStore(t)
	cfg := observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: "https://errors.internal", Org: "finite-complexity"}
	if err := st.AddSecret(store.SecretRec{
		ID: "gt1", Name: "glitchtip", Kind: observability.Kind, Observability: &cfg,
		Value: "tok", GatewayOnly: true, Workers: []string{"demo"},
	}); err != nil {
		t.Fatal(err)
	}
	var path string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return obsReply(`[{"id":"1","slug":"finite-complexity","dateCreated":"2026-01-01T00:00:00Z","isMember":true,"memberCount":2,"projects":[{"id":"10","slug":"signaltracker","name":"signaltracker"}]}]`), nil
	})}
	// The connection's org is used when the call does not name one.
	result, rpcErr := h.toolGlitchTipTeamsList(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatalf("glitchtip_teams_list: %s", rpcErr.Message)
	}
	if path != "/api/0/organizations/finite-complexity/teams/" {
		t.Fatalf("path = %q", path)
	}
	out := result.(map[string]any)
	teams := out["teams"].([]observability.Team)
	if len(teams) != 1 || teams[0].Slug != "finite-complexity" || len(teams[0].Projects) != 1 || teams[0].Projects[0].Slug != "signaltracker" {
		t.Fatalf("teams = %+v", teams)
	}
	if out["org"] != "finite-complexity" {
		t.Fatalf("org = %v", out["org"])
	}
}

// The deployment tools read the Coolify connector, so the same connection that
// lists servers also answers about applications and history.
func TestDeploymentsListUsesTheCoolifyConnector(t *testing.T) {
	st := coolifyStore(t, []string{"demo"}, true)
	var seen []string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.CoolifyHTTPClient = coolifyTransport(t, map[string]string{
		"/api/v1/applications":                      `[{"uuid":"uuid-123","name":"checkout-api","status":"running"}]`,
		"/api/v1/deployments/applications/uuid-123": `{"count":1,"deployments":[{"deployment_uuid":"dep-1","status":"finished","commit":"abc123"}]}`,
	}, &seen)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	result, rpcErr := h.toolDeploymentsList(caller, json.RawMessage(`{"application":"checkout-api"}`))
	if rpcErr != nil {
		t.Fatalf("deployments_list: %s", rpcErr.Message)
	}
	out := result.(map[string]any)
	if out["count"] != 1 {
		t.Fatalf("count = %v", out["count"])
	}
	// The friendly name resolved to a uuid before the history read.
	resolved := false
	for _, p := range seen {
		if strings.HasSuffix(p, "/deployments/applications/uuid-123") {
			resolved = true
		}
	}
	if !resolved {
		t.Fatalf("service name was not resolved: paths = %v", seen)
	}
}

func TestObservabilityToolsAreRegisteredReadOnly(t *testing.T) {
	h := New(activityStore(t), nil, t.TempDir())
	want := []string{
		"metrics_labels", "metrics_query", "logs_labels", "logs_query",
		"errors_list", "errors_get",
		"glitchtip_teams_list",
		"grafana_annotations", "grafana_alerts", "grafana_dashboards",
		"deployments_list", "deployments_get",
	}
	for _, name := range want {
		tool, ok := h.tools[name]
		if !ok {
			t.Errorf("tool %s is not registered", name)
			continue
		}
		if tool.Write {
			t.Errorf("tool %s is marked as a write; every observability tool is a read", name)
		}
	}
}

func TestObservabilityRejectsUnknownArguments(t *testing.T) {
	h := New(activityStore(t), nil, t.TempDir())
	_, rpcErr := h.toolMetricsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"up","bogus":1}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("expected a strict-argument refusal, got %+v", rpcErr)
	}
}

func TestObservabilityRespectsInternetDisabled(t *testing.T) {
	h := New(activityStore(t), nil, t.TempDir())
	_, rpcErr := h.toolGrafanaAlerts(store.WorkerRec{Slug: "demo", InternetDisabled: true}, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != codeServer {
		t.Fatalf("expected the internet-disabled refusal, got %+v", rpcErr)
	}
}

// A query with a line filter still gets priced, using the selector under the
// pipeline: Loki's index refuses anything but a bare selector.
func TestObservabilityLogsQueryPricesTheSelectorUnderAFilter(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	var paths, queries []string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		paths = append(paths, r.URL.Path)
		queries = append(queries, r.URL.Query().Get("query"))
		if strings.HasSuffix(r.URL.Path, "/index/stats") {
			return obsReply(`{"streams":1,"chunks":1,"entries":5,"bytes":1024}`), nil
		}
		return obsReply(`{"status":"success","data":{"resultType":"streams","result":[{"stream":{"service_name":"gitea"},"values":[["1700000000000000000","boom"]]}],"stats":{"entries":1}}}`), nil
	})}
	result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{service_name=\"gitea\"} |~ \"error\""}`))
	if rpcErr != nil {
		t.Fatalf("logs_query: %s", rpcErr.Message)
	}
	out := result.(LogsQueryResult)
	if len(paths) != 2 || len(out.Lines) != 1 {
		t.Fatalf("paths = %v, lines = %+v", paths, out.Lines)
	}
	if queries[0] != `{service_name="gitea"}` {
		t.Fatalf("the estimate asked for %q, want the bare selector", queries[0])
	}
	if queries[1] != `{service_name="gitea"} |~ "error"` {
		t.Fatalf("the query asked for %q, want the filter intact", queries[1])
	}
}

// An estimate that cannot be read is reported, not turned into a refusal: the
// range clamp and the line cap still bound the query.
func TestObservabilityLogsQueryStillRunsWhenTheEstimateFails(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/index/stats") {
			return &http.Response{StatusCode: 400, Body: io.NopCloser(strings.NewReader(`{"message":"parse error"}`)), Header: http.Header{"Content-Type": []string{"application/json"}}}, nil
		}
		return obsReply(`{"status":"success","data":{"resultType":"streams","result":[{"stream":{"service_name":"gitea"},"values":[["1700000000000000000","boom"]]}],"stats":{}}}`), nil
	})}
	result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{service_name=\"gitea\"}"}`))
	if rpcErr != nil {
		t.Fatalf("logs_query: %s", rpcErr.Message)
	}
	out := result.(LogsQueryResult)
	if !strings.Contains(out.Note, "byte estimate could not be read") {
		t.Fatalf("note = %q", out.Note)
	}
	if len(out.Lines) != 1 {
		t.Fatalf("the query should still have run: %+v", out.Lines)
	}
}

func TestLogSelectorStripsThePipeline(t *testing.T) {
	for _, tc := range []struct{ query, want string }{
		{`{app="api"}`, `{app="api"}`},
		{`{app="api"} |= "timeout"`, `{app="api"}`},
		{`sum by (host) (rate({app="api"} |~ "err" [5m]))`, `{app="api"}`},
		{`  {app="api", msg="}"} | json  `, `{app="api", msg="}"}`},
		{`rate({app="api"}[5m])`, `{app="api"}`},
		{`{}`, `{}`},
		{`up`, `up`},
	} {
		if got := logSelector(tc.query); got != tc.want {
			t.Errorf("logSelector(%q) = %q, want %q", tc.query, got, tc.want)
		}
	}
}

// lineChars is opt-in: leaving it out returns whole records, zero applies the
// default cap, a positive number keeps that many characters, and a nonsense
// value is refused rather than quietly treated as a default.
func TestObservabilityLogsQueryLineChars(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "g1", observability.ProviderGrafana, "https://grafana.internal", []string{"demo"}, nil)
	long := strings.Repeat("y", 1500)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/index/stats") {
			return obsReply(`{"streams":1,"chunks":1,"entries":2,"bytes":2048}`), nil
		}
		return obsReply(`{"status":"success","data":{"resultType":"streams","result":[{"stream":{"service_name":"gitea"},"values":[["1700000000000000000","` + long + `"]]}],"stats":{}}}`), nil
	})}
	for _, tc := range []struct {
		name            string
		args            string
		chars, original int
	}{
		{"omitted returns the whole record", `{"query":"{service_name=\"gitea\"}"}`, 1500, 0},
		{"zero applies the default cap", `{"query":"{service_name=\"gitea\"}","lineChars":0}`, 1000, 1500},
		{"an explicit cap is honoured", `{"query":"{service_name=\"gitea\"}","lineChars":10}`, 10, 1500},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(tc.args))
			if rpcErr != nil {
				t.Fatalf("logs_query: %s", rpcErr.Message)
			}
			out := result.(LogsQueryResult)
			if len(out.Lines) != 1 {
				t.Fatalf("lines = %+v", out.Lines)
			}
			if len(out.Lines[0].Line) != tc.chars || out.Lines[0].OriginalChars != tc.original {
				t.Errorf("kept %d chars with originalChars %d, want %d and %d",
					len(out.Lines[0].Line), out.Lines[0].OriginalChars, tc.chars, tc.original)
			}
		})
	}
	_, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{service_name=\"gitea\"}","lineChars":-5}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams {
		t.Fatalf("a negative lineChars should be refused, got %+v", rpcErr)
	}
}

func TestObservabilityErrorsListDefaultsToTheConnectionScope(t *testing.T) {
	st := activityStore(t)
	cfg := observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: "https://errors.internal", Org: "acme", Project: "web"}
	if err := st.AddSecret(store.SecretRec{
		ID: "gt1", Name: "glitchtip", Kind: observability.Kind, Observability: &cfg,
		Value: "tok", GatewayOnly: true, Workers: []string{"demo"},
	}); err != nil {
		t.Fatal(err)
	}
	var path string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return obsReply(`[]`), nil
	})}
	if _, rpcErr := h.toolErrorsList(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{}`)); rpcErr != nil {
		t.Fatalf("errors_list: %s", rpcErr.Message)
	}
	if path != "/api/0/projects/acme/web/issues/" {
		t.Fatalf("path = %q", path)
	}
}

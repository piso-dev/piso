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
	seedObservability(t, st, "vm1", observability.ProviderVictoriaMetrics, "https://vm.internal", []string{"demo"}, nil)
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
	if path != "/api/v1/query_range" {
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

func TestObservabilityLogsQueryChecksTheIndexBeforeFetching(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "loki1", observability.ProviderLoki, "https://loki.internal", []string{"demo"}, nil)
	calls := []string{}
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		calls = append(calls, r.URL.Path)
		return obsReply(`{"streams":0,"chunks":0,"entries":0,"bytes":0}`), nil
	})}
	result, rpcErr := h.toolLogsQuery(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"query":"{app=\"api\"}"}`))
	if rpcErr != nil {
		t.Fatalf("logs_query: %s", rpcErr.Message)
	}
	out := result.(LogsQueryResult)
	if out.Note == "" || len(out.Lines) != 0 {
		t.Fatalf("an empty selector should explain itself: %+v", out)
	}
	if len(calls) != 1 || calls[0] != "/loki/api/v1/index/stats" {
		t.Fatalf("expected only the index pre-check, got %v", calls)
	}
}

func TestObservabilityLogsQueryRefusesAnExpensiveSelector(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "loki1", observability.ProviderLoki, "https://loki.internal", []string{"demo"}, nil)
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
	seedObservability(t, st, "loki1", observability.ProviderLoki, "https://loki-a.internal", []string{"demo"}, nil)
	seedObservability(t, st, "loki2", observability.ProviderLoki, "https://loki-b.internal", []string{"demo"}, nil)
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(*http.Request) (*http.Response, error) {
		return obsReply(`{"status":"success","data":[]}`), nil
	})}
	_, rpcErr := h.toolLogsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{}`))
	if rpcErr == nil || rpcErr.Code != codeInvalidParams || !strings.Contains(rpcErr.Message, "connectionId") {
		t.Fatalf("expected an ambiguity refusal, got %+v", rpcErr)
	}
	if _, rpcErr := h.toolLogsLabels(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"connectionId":"loki2"}`)); rpcErr != nil {
		t.Fatalf("an explicit connection should resolve: %s", rpcErr.Message)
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

func TestObservabilityDeploymentsResolveTheServiceMap(t *testing.T) {
	st := activityStore(t)
	seedObservability(t, st, "co1", observability.ProviderCoolify, "https://coolify.internal", []string{"demo"}, map[string]string{"checkout-api": "uuid-123"})
	var path string
	h := New(st, nil, t.TempDir())
	h.Now = fixedNow
	h.ObservabilityHTTPClient = &http.Client{Transport: obsTransport(func(r *http.Request) (*http.Response, error) {
		path = r.URL.Path
		return obsReply(`[{"id":5,"uuid":"dep-1","status":"finished","commit":"abc123"}]`), nil
	})}
	result, rpcErr := h.toolDeploymentsList(store.WorkerRec{Slug: "demo"}, json.RawMessage(`{"application":"checkout-api"}`))
	if rpcErr != nil {
		t.Fatalf("deployments_list: %s", rpcErr.Message)
	}
	if path != "/api/v1/deployments/applications/uuid-123" {
		t.Fatalf("path = %q", path)
	}
	out := result.(map[string]any)
	if out["count"] != 1 {
		t.Fatalf("count = %v", out["count"])
	}
}

func TestObservabilityToolsAreRegisteredReadOnly(t *testing.T) {
	h := New(activityStore(t), nil, t.TempDir())
	want := []string{
		"metrics_labels", "metrics_query", "logs_labels", "logs_query",
		"errors_list", "errors_get",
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

package observability

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type fakeTransport struct {
	mu      sync.Mutex
	seen    []*http.Request
	handler func(*http.Request) (*http.Response, error)
}

func (t *fakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	t.mu.Lock()
	t.seen = append(t.seen, r)
	handler := t.handler
	t.mu.Unlock()
	return handler(r)
}

func (t *fakeTransport) last() *http.Request {
	t.mu.Lock()
	defer t.mu.Unlock()
	if len(t.seen) == 0 {
		return nil
	}
	return t.seen[len(t.seen)-1]
}

func jsonResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": {"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func sessionFor(t *testing.T, cfg Config, token string, handler func(*http.Request) (*http.Response, error)) *Session {
	t.Helper()
	// Discovery answers are cached process-wide, so each test starts empty.
	ResetDatasourceCache()
	transport := &fakeTransport{handler: handler}
	s, err := Open(&http.Client{Transport: transport}, cfg, token, func() time.Time {
		return time.Unix(1700000000, 0).UTC()
	})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	return s
}

func baseConfig(provider Provider) Config {
	return Config{Provider: provider, BaseURL: "https://obs.internal"}
}

// grafanaConfig is the shape a real Grafana connection takes once metrics and
// logs are read through datasource uids rather than a direct backend.
func grafanaConfig() Config {
	return Config{
		Provider:          ProviderGrafana,
		BaseURL:           "https://obs.internal",
		MetricsDatasource: "metrics-uid",
		LogsDatasource:    "logs-uid",
	}
}

func TestNormalizeRejectsWhatWouldMisrouteAQuery(t *testing.T) {
	cases := []struct {
		name string
		cfg  Config
	}{
		{"unknown provider", Config{Provider: "prometheus", BaseURL: "https://obs.internal"}},
		{"no scheme", Config{Provider: ProviderGrafana, BaseURL: "obs.internal"}},
		{"credentials in url", Config{Provider: ProviderGrafana, BaseURL: "https://user:pass@obs.internal"}},
		{"unknown auth", Config{Provider: ProviderGrafana, BaseURL: "https://obs.internal", Auth: "digest"}},
		{"datasource uid on another provider", Config{Provider: ProviderGlitchTip, BaseURL: "https://obs.internal", MetricsDatasource: "abc"}},
		{"logs datasource uid on another provider", Config{Provider: ProviderCoolify, BaseURL: "https://obs.internal", LogsDatasource: "abc"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := tc.cfg.Normalize(); err == nil {
				t.Fatalf("expected %+v to be rejected", tc.cfg)
			}
		})
	}
}

func TestEndpointPinsProviderPath(t *testing.T) {
	cases := []struct {
		provider Provider
		base     string
		want     string
	}{
		{ProviderGlitchTip, "https://obs.internal", "https://obs.internal/api/0"},
		{ProviderGrafana, "https://obs.internal/grafana", "https://obs.internal/grafana/api"},
		{ProviderCoolify, "https://obs.internal", "https://obs.internal/api/v1"},
	}
	for _, tc := range cases {
		cfg := Config{Provider: tc.provider, BaseURL: tc.base}
		norm, err := cfg.Normalize()
		if err != nil {
			t.Fatalf("Normalize(%+v): %v", tc, err)
		}
		if got := norm.Endpoint(); got != tc.want {
			t.Errorf("Endpoint(%s) = %q, want %q", tc.provider, got, tc.want)
		}
	}
}

func TestAuthHeaderFollowsTheConfiguredStyle(t *testing.T) {
	cases := []struct {
		name  string
		auth  AuthStyle
		token string
		want  string
	}{
		{"bearer default", "", "tok", "Bearer tok"},
		{"basic", AuthBasic, "u:p", "Basic " + base64.StdEncoding.EncodeToString([]byte("u:p"))},
		{"none", AuthNone, "tok", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			cfg := grafanaConfig()
			cfg.Auth = tc.auth
			s := sessionFor(t, cfg, tc.token, func(*http.Request) (*http.Response, error) {
				return jsonResponse(200, `{"status":"success","data":[]}`), nil
			})
			if _, err := s.LogsLabelNames(context.Background(), "", time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10); err != nil {
				t.Fatalf("LogsLabelNames: %v", err)
			}
			transport := s.client.Transport.(*fakeTransport)
			if got := transport.last().Header.Get("Authorization"); got != tc.want {
				t.Errorf("Authorization = %q, want %q", got, tc.want)
			}
		})
	}
}

func TestGetSanitizesUpstreamFailure(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(401, `{"message":"invalid API key","token":"should-not-leak"}`), nil
	})
	_, err := s.DashboardSearch(context.Background(), "", 10)
	if err == nil {
		t.Fatal("expected an error")
	}
	var apiErr *APIError
	if !asAPIError(err, &apiErr) {
		t.Fatalf("error is %T, want *APIError", err)
	}
	if apiErr.Status != 401 {
		t.Errorf("status = %d, want 401", apiErr.Status)
	}
	if strings.Contains(err.Error(), "should-not-leak") {
		t.Errorf("error leaked the response body: %v", err)
	}
}

func asAPIError(err error, target **APIError) bool {
	apiErr, ok := err.(*APIError)
	if ok {
		*target = apiErr
	}
	return ok
}

func TestMetricsLabelNamesSendsSeconds(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":["__name__","job"]}`), nil
	})
	from, to := time.Unix(1700000000, 0), time.Unix(1700003600, 0)
	got, err := s.MetricsLabelNames(context.Background(), from, to, 50)
	if err != nil {
		t.Fatalf("MetricsLabelNames: %v", err)
	}
	if len(got) != 2 || got[1] != "job" {
		t.Fatalf("labels = %v", got)
	}
	req := s.client.Transport.(*fakeTransport).last()
	if req.URL.Path != "/api/datasources/proxy/uid/metrics-uid/api/v1/labels" {
		t.Errorf("path = %q", req.URL.Path)
	}
	if req.URL.Query().Get("start") != "1700000000" || req.URL.Query().Get("end") != "1700003600" {
		t.Errorf("range = %v", req.URL.Query())
	}
}

func TestMetricsQueryRangeParsesAMatrix(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"job":"api"},"values":[[1700000000,"1"],[1700000060,"2"]]}]}}`), nil
	})
	from, to := time.Unix(1700000000, 0), time.Unix(1700003600, 0)
	step := StepFor(to.Sub(from), MetricsMaxPoints)
	got, err := s.MetricsQuery(context.Background(), `rate(http_requests_total[5m])`, from, to, step, false)
	if err != nil {
		t.Fatalf("MetricsQuery: %v", err)
	}
	if got.ResultType != "matrix" || len(got.Series) != 1 || len(got.Series[0].Samples) != 2 {
		t.Fatalf("result = %+v", got)
	}
	if got.Series[0].Labels["job"] != "api" || got.Series[0].Samples[1].Value != "2" {
		t.Fatalf("series = %+v", got.Series[0])
	}
	req := s.client.Transport.(*fakeTransport).last()
	if req.URL.Path != "/api/datasources/proxy/uid/metrics-uid/api/v1/query_range" || req.URL.Query().Get("step") == "0" {
		t.Errorf("range request = %s?%s", req.URL.Path, req.URL.RawQuery)
	}
}

func TestMetricsQuerySurfacesAPrometheusError(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"error","errorType":"bad_data","error":"invalid parameter"}`), nil
	})
	_, err := s.MetricsQuery(context.Background(), "nonsense(", time.Unix(1700000000, 0), time.Unix(1700003600, 0), time.Minute, true)
	if err == nil || !strings.Contains(err.Error(), "invalid parameter") {
		t.Fatalf("err = %v", err)
	}
}

func TestLogsQueryAsksForOneExtraLineAndNormalizesTime(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"api"},"values":[["1700000000000000000","first"],["1700000001000000000","second"]]}],"stats":{"entries":2}}}`), nil
	})
	got, err := s.LogsQuery(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0), 1, "backward", 0, 0)
	if err != nil {
		t.Fatalf("LogsQuery: %v", err)
	}
	if !got.Truncated || len(got.Lines) != 1 {
		t.Fatalf("result = %+v", got)
	}
	if got.Lines[0].Time != "1700000000000000000" {
		t.Errorf("time = %q, want Unix nanoseconds as digits", got.Lines[0].Time)
	}
	req := s.client.Transport.(*fakeTransport).last()
	if req.URL.Query().Get("limit") != "2" {
		t.Errorf("limit = %q, want the requested 1 plus one for truncation detection", req.URL.Query().Get("limit"))
	}
	if req.URL.Query().Get("start") != "1700000000000000000" {
		t.Errorf("start = %q, want nanoseconds", req.URL.Query().Get("start"))
	}
}

// A log record can be large, so lines are cut to the caller's limit — on
// character boundaries, never splitting a multi-byte character — and the stored
// length is reported so a prefix is never mistaken for the whole line.
func TestLogsQueryTruncatesLinesOnCharacterBoundaries(t *testing.T) {
	// Nine characters, three of which are two bytes in UTF-8.
	line := "abécdéfgh"
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"api"},"values":[["1700000000000000000","`+line+`"]]}],"stats":{}}}`), nil
	})
	got, err := s.LogsQuery(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10, "backward", 0, 5)
	if err != nil {
		t.Fatalf("LogsQuery: %v", err)
	}
	if len(got.Lines) != 1 {
		t.Fatalf("lines = %+v", got.Lines)
	}
	if got.Lines[0].Line != "abécd" {
		t.Errorf("line = %q, want the first five characters", got.Lines[0].Line)
	}
	if got.Lines[0].OriginalChars != 9 {
		t.Errorf("originalChars = %d, want 9", got.Lines[0].OriginalChars)
	}
}

func TestLogsQueryLeavesLinesWholeWhenTheyFit(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"api"},"values":[["1700000000000000000","abcde"]]}],"stats":{}}}`), nil
	})
	for _, tc := range []struct {
		name  string
		limit int
	}{
		{"exactly at the limit", 5},
		{"zero means the whole record", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := s.LogsQuery(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10, "backward", 0, tc.limit)
			if err != nil {
				t.Fatalf("LogsQuery: %v", err)
			}
			if got.Lines[0].Line != "abcde" || got.Lines[0].OriginalChars != 0 {
				t.Errorf("line = %q originalChars = %d, want the whole line and no marker", got.Lines[0].Line, got.Lines[0].OriginalChars)
			}
		})
	}
}

// The timestamp is nanoseconds, so a caller can hand it straight back as from
// and to — that is how it fetches one interesting line again.
func TestLogsTimestampRoundTripsIntoFromAndTo(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"api"},"values":[["1700000000123456789","boom"]]}],"stats":{}}}`), nil
	})
	got, err := s.LogsQuery(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10, "backward", 0, 0)
	if err != nil {
		t.Fatalf("LogsQuery: %v", err)
	}
	entry := got.Lines[0]
	if entry.Time != "1700000000123456789" {
		t.Fatalf("time = %q, want the nanoseconds Loki reported, as digits", entry.Time)
	}
	from, err := ParseTime(entry.Time)
	if err != nil {
		t.Fatalf("ParseTime: %v", err)
	}
	if from.UnixNano() != 1700000000123456789 {
		t.Fatalf("round trip = %d, want 1700000000123456789", from.UnixNano())
	}
	to := from.Add(time.Nanosecond)
	if _, _, _, err := Window(from, to, LogsMaxRange); err != nil {
		t.Fatalf("a one nanosecond window must be usable: %v", err)
	}
}

// A wide query is bounded by bytes, not only by line count: a log record can be
// large, so the result stops accumulating rather than growing without limit —
// and it never comes back empty, because an empty answer is worse than a large
// one.
func TestLogsQueryStopsAtTheResultByteBudget(t *testing.T) {
	line := strings.Repeat("x", 4096)
	values := make([]string, 0, 200)
	for i := 0; i < 200; i++ {
		values = append(values, `["1700000000000000000","`+line+`"]`)
	}
	body := `{"status":"success","data":{"resultType":"streams","result":[{"stream":{"app":"api"},"values":[` + strings.Join(values, ",") + `]}],"stats":{}}}`
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, body), nil
	})
	got, err := s.LogsQuery(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0), 1000, "backward", 0, 0)
	if err != nil {
		t.Fatalf("LogsQuery: %v", err)
	}
	if !got.Truncated {
		t.Fatal("a result over the byte budget should report truncated")
	}
	if len(got.Lines) == 0 {
		t.Fatal("the byte budget must never empty the result")
	}
	if got.ResultBytes > LogsMaxResultBytes {
		t.Errorf("resultBytes = %d, over the %d budget", got.ResultBytes, LogsMaxResultBytes)
	}
}

func TestLogsStatsReadsTheByteEstimate(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"streams":3,"chunks":9,"entries":42,"bytes":1048576}`), nil
	})
	got, err := s.LogsStats(context.Background(), `{app="api"}`, time.Unix(1700000000, 0), time.Unix(1700003600, 0))
	if err != nil {
		t.Fatalf("LogsStats: %v", err)
	}
	if got.Entries != 42 || got.Bytes != 1048576 {
		t.Fatalf("stats = %+v", got)
	}
}

func TestErrorsListScopesToProjectWhenGiven(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGlitchTip), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `[{"id":"7","shortId":"API-7","title":"boom","level":"error","status":"unresolved","count":"3"}]`), nil
	})
	got, err := s.ErrorsList(context.Background(), "acme", "api", "is:unresolved", "prod", time.Time{}, time.Time{}, 20)
	if err != nil {
		t.Fatalf("ErrorsList: %v", err)
	}
	if len(got) != 1 || got[0].ShortID != "API-7" {
		t.Fatalf("issues = %+v", got)
	}
	req := s.client.Transport.(*fakeTransport).last()
	if req.URL.Path != "/api/0/projects/acme/api/issues/" {
		t.Errorf("path = %q", req.URL.Path)
	}
	if req.URL.Query().Get("query") != "is:unresolved" || req.URL.Query().Get("environment") != "prod" {
		t.Errorf("query = %v", req.URL.Query())
	}
}

func TestErrorsListFallsBackToTheConnectionDefaults(t *testing.T) {
	cfg := baseConfig(ProviderGlitchTip)
	cfg.Org, cfg.Project = "acme", "web"
	s := sessionFor(t, cfg, "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `[]`), nil
	})
	if _, err := s.ErrorsList(context.Background(), "", "", "", "", time.Time{}, time.Time{}, 20); err != nil {
		t.Fatalf("ErrorsList: %v", err)
	}
	if got := s.client.Transport.(*fakeTransport).last().URL.Path; got != "/api/0/projects/acme/web/issues/" {
		t.Errorf("path = %q", got)
	}
}

func TestErrorsGetReadsTheLatestEventAndItsTags(t *testing.T) {
	event := `{"id":"9","eventID":"abc","dateCreated":"2026-01-02T03:04:05Z","title":"ValueError","message":"bad input","level":"error","tags":[{"key":"environment","value":"prod"}],"entries":[{"type":"exception","data":{"values":[{"type":"ValueError","value":"bad input","stacktrace":{"frames":[{"filename":"app.py","function":"run","lineNo":12,"context":[[12,"    run()"]]}]}}]}}],"breadcrumbs":{"values":[{"timestamp":"2026-01-02T03:00:00Z","category":"http","level":"info","message":"GET /x"}]}}`
	s := sessionFor(t, baseConfig(ProviderGlitchTip), "tok", func(r *http.Request) (*http.Response, error) {
		if strings.HasSuffix(r.URL.Path, "/tags/") {
			return jsonResponse(200, `[{"key":"release","values":[{"value":"1.2.3"}]}]`), nil
		}
		return jsonResponse(200, event), nil
	})
	got, err := s.ErrorsGet(context.Background(), "7", "")
	if err != nil {
		t.Fatalf("ErrorsGet: %v", err)
	}
	if len(got.Exceptions) != 1 || got.Exceptions[0].Frames[0].Filename != "app.py" {
		t.Fatalf("exceptions = %+v", got.Exceptions)
	}
	if got.Exceptions[0].Frames[0].Context != "    run()" {
		t.Errorf("context line = %q", got.Exceptions[0].Frames[0].Context)
	}
	if got.TagValues["release"][0] != "1.2.3" {
		t.Errorf("tag values = %+v", got.TagValues)
	}
	if got.Tags["environment"] != "prod" {
		t.Errorf("tags = %+v", got.Tags)
	}
}

func TestAnnotationsUseMilliseconds(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `[{"id":1,"text":"deploy 1.2.3","tags":["deploy"],"time":1700000000000}]`), nil
	})
	from, to := time.Unix(1700000000, 0), time.Unix(1700003600, 0)
	got, err := s.Annotations(context.Background(), []string{"deploy"}, from, to, 25)
	if err != nil {
		t.Fatalf("Annotations: %v", err)
	}
	if len(got) != 1 || got[0].Text != "deploy 1.2.3" {
		t.Fatalf("annotations = %+v", got)
	}
	q := s.client.Transport.(*fakeTransport).last().URL.Query()
	if q.Get("from") != "1700000000000" || q.Get("tags") != "deploy" {
		t.Errorf("query = %v", q)
	}
}

func TestAlertsReadGrafanaManagedState(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"status":"success","data":{"alerts":[{"labels":{"alertname":"HighErrorRate"},"state":"firing","value":"5"}]}}`), nil
	})
	got, err := s.Alerts(context.Background())
	if err != nil {
		t.Fatalf("Alerts: %v", err)
	}
	if len(got) != 1 || got[0].State != "firing" || got[0].Labels["alertname"] != "HighErrorRate" {
		t.Fatalf("alerts = %+v", got)
	}
}

func TestDashboardQueriesReadsPanelExpressions(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"dashboard":{"uid":"abc","title":"API","panels":[{"id":1,"title":"Errors","type":"timeseries","targets":[{"refId":"A","expr":"sum(rate(errors[5m]))"}]},{"id":2,"type":"row","panels":[{"id":3,"title":"Nested"}]}]}}`), nil
	})
	got, err := s.DashboardQueries(context.Background(), "abc")
	if err != nil {
		t.Fatalf("DashboardQueries: %v", err)
	}
	if got.Title != "API" || len(got.Panels) != 1 || got.Panels[0].Targets[0].Expr != "sum(rate(errors[5m]))" {
		t.Fatalf("dashboard = %+v", got)
	}
	if path := s.client.Transport.(*fakeTransport).last().URL.Path; path != "/api/dashboards/uid/abc" {
		t.Errorf("path = %q", path)
	}
}

func TestDeploymentsResolveAServiceName(t *testing.T) {
	cfg := baseConfig(ProviderCoolify)
	cfg.Services = map[string]string{"checkout-api": "uuid-123"}
	s := sessionFor(t, cfg, "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `[{"id":5,"uuid":"dep-1","status":"finished","commit":"abc123"}]`), nil
	})
	got, err := s.Deployments(context.Background(), "checkout-api", 0, 10)
	if err != nil {
		t.Fatalf("Deployments: %v", err)
	}
	if len(got) != 1 || got[0].Commit != "abc123" {
		t.Fatalf("deployments = %+v", got)
	}
	req := s.client.Transport.(*fakeTransport).last()
	if req.URL.Path != "/api/v1/deployments/applications/uuid-123" {
		t.Errorf("path = %q", req.URL.Path)
	}
	if req.URL.Query().Get("take") != "10" {
		t.Errorf("take = %q", req.URL.Query().Get("take"))
	}
}

func TestApplicationsListGivesOutUUIDs(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderCoolify), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `[{"uuid":"a","name":"api"},{"uuid":"b","name":"web"}]`), nil
	})
	got, err := s.Applications(context.Background(), 1)
	if err != nil {
		t.Fatalf("Applications: %v", err)
	}
	if len(got) != 1 || got[0].Name != "api" {
		t.Fatalf("applications = %+v", got)
	}
}

func TestVerifyUsesACheapAuthenticatedReadPerProvider(t *testing.T) {
	want := map[Provider]string{
		ProviderGlitchTip: "/api/0/organizations/",
		ProviderGrafana:   "/api/search",
		ProviderCoolify:   "/api/v1/version",
	}
	for provider, path := range want {
		s := sessionFor(t, baseConfig(provider), "tok", func(*http.Request) (*http.Response, error) {
			return jsonResponse(200, `{}`), nil
		})
		if err := s.Verify(context.Background()); err != nil {
			t.Fatalf("Verify(%s): %v", provider, err)
		}
		if got := s.client.Transport.(*fakeTransport).last().URL.Path; got != path {
			t.Errorf("Verify(%s) hit %q, want %q", provider, got, path)
		}
	}
}

// A Grafana connection whose account can see no Prometheus or Loki datasource
// has to name what it can see rather than guess one.
func TestQueryWithoutADatasourceUIDNamesWhatIsAvailable(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/frontend/settings" {
			t.Errorf("a query was sent before a datasource was resolved: %s", r.URL)
		}
		return jsonResponse(200, `{"datasources":{"Tempo":{"uid":"tempo-uid","type":"tempo","name":"Tempo"}}}`), nil
	})
	_, err := s.MetricsLabelNames(context.Background(), time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10)
	if err == nil || !strings.Contains(err.Error(), "no prometheus or victoriametrics datasource") {
		t.Fatalf("metrics err = %v", err)
	}
	if !strings.Contains(err.Error(), "Tempo (tempo)") {
		t.Fatalf("the refusal should name what is available: %v", err)
	}
	if _, err := s.LogsLabelNames(context.Background(), "", time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10); err == nil || !strings.Contains(err.Error(), "no loki datasource") {
		t.Fatalf("logs err = %v", err)
	}
}

// A worker asks for metrics, not for a datasource: the connection resolves the
// uid from Grafana's own frontend settings, which a Viewer account may read.
func TestDatasourceResolutionPicksByTypeAndCaches(t *testing.T) {
	settings := 0
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/frontend/settings":
			settings++
			return jsonResponse(200, `{"datasources":{"VM":{"uid":"vm-uid","type":"prometheus","name":"VM"},"Logs":{"uid":"loki-uid","type":"loki","name":"Logs"}}}`), nil
		case "/api/datasources/proxy/uid/vm-uid/api/v1/labels":
			return jsonResponse(200, `{"status":"success","data":["job"]}`), nil
		case "/api/datasources/proxy/uid/loki-uid/loki/api/v1/labels":
			return jsonResponse(200, `{"status":"success","data":["app"]}`), nil
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		return jsonResponse(404, `{}`), nil
	})
	labels, err := s.MetricsLabelNames(context.Background(), time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10)
	if err != nil || len(labels) != 1 || labels[0] != "job" {
		t.Fatalf("labels = %v, err = %v", labels, err)
	}
	if _, err := s.LogsLabelNames(context.Background(), "", time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10); err != nil {
		t.Fatalf("logs: %v", err)
	}
	if settings != 1 {
		t.Fatalf("frontend settings was read %d times, want one for both tools", settings)
	}
}

// Two datasources of the same type are refused rather than guessed at, and the
// refusal says how to choose.
func TestDatasourceResolutionRefusesToGuessBetweenTwoOfAType(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"datasources":{"A":{"uid":"a-uid","type":"prometheus","name":"A"},"B":{"uid":"b-uid","type":"prometheus","name":"B"}}}`), nil
	})
	_, err := s.MetricsLabelNames(context.Background(), time.Unix(1700000000, 0), time.Unix(1700003600, 0), 10)
	if err == nil || !strings.Contains(err.Error(), "2 datasources match") || !strings.Contains(err.Error(), "datasource uid") {
		t.Fatalf("err = %v", err)
	}
}

// A dashboard may name a datasource template variable. The panel already says
// what type it means, so the adapter can fill in the uid.
func TestDashboardDatasourceVariablesResolveToAUID(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(r *http.Request) (*http.Response, error) {
		switch r.URL.Path {
		case "/api/dashboards/uid/abc":
			return jsonResponse(200, `{"dashboard":{"uid":"abc","title":"Node","panels":[{"id":1,"datasource":{"type":"prometheus","uid":"${ds_prometheus}"},"targets":[{"refId":"A","expr":"up"}]}]}}`), nil
		case "/api/frontend/settings":
			return jsonResponse(200, `{"datasources":{"VM":{"uid":"vm-uid","type":"prometheus","name":"VM"}}}`), nil
		}
		t.Errorf("unexpected path %s", r.URL.Path)
		return jsonResponse(404, `{}`), nil
	})
	got, err := s.DashboardQueries(context.Background(), "abc")
	if err != nil {
		t.Fatalf("DashboardQueries: %v", err)
	}
	if string(got.Panels[0].Datasource) != `{"type":"prometheus","uid":"vm-uid"}` {
		t.Fatalf("datasource = %s", got.Panels[0].Datasource)
	}
}

// A dashboard whose panels already carry uids costs no discovery round trip.
// A panel expression is rarely runnable as it stands, so the dashboard's own
// variable values travel with it.
func TestDashboardVariablesComeBackWithThePanels(t *testing.T) {
	s := sessionFor(t, grafanaConfig(), "tok", func(*http.Request) (*http.Response, error) {
		return jsonResponse(200, `{"dashboard":{"uid":"abc","title":"Node","panels":[{"id":1,"datasource":{"type":"prometheus","uid":"fg6918d9he3uoe"},"targets":[{"refId":"A","expr":"up"}]}],"templating":{"list":[
			{"name":"node","type":"query","label":"Node","current":{"text":"server1","value":"60ea85d54609"}},
			{"name":"job","type":"query","current":{"text":"integrations/unix","value":"integrations/unix"}},
			{"name":"","type":"constant","current":{"value":"ignored"}},
			{"name":"nodes","type":"query","multi":true,"current":{"text":"a, b","value":["a","b"]}}
		]}}}`), nil
	})
	got, err := s.DashboardQueries(context.Background(), "abc")
	if err != nil {
		t.Fatalf("DashboardQueries: %v", err)
	}
	if len(got.Variables) != 3 {
		t.Fatalf("variables = %+v", got.Variables)
	}
	if got.Variables[0].Name != "node" || got.Variables[0].Current != "60ea85d54609" || got.Variables[0].Label != "Node" {
		t.Errorf("variable = %+v", got.Variables[0])
	}
	if got.Variables[2].Name != "nodes" || !got.Variables[2].Multi || got.Variables[2].Current != `["a","b"]` {
		t.Errorf("multi-value variable = %+v", got.Variables[2])
	}
}

func TestDashboardWithLiteralUIDsSkipsDiscovery(t *testing.T) {
	s := sessionFor(t, baseConfig(ProviderGrafana), "tok", func(r *http.Request) (*http.Response, error) {
		if r.URL.Path == "/api/frontend/settings" {
			t.Error("a literal datasource uid still triggered a lookup")
		}
		return jsonResponse(200, `{"dashboard":{"uid":"abc","title":"Node","panels":[{"id":1,"datasource":{"type":"prometheus","uid":"fg6918d9he3uoe"},"targets":[{"refId":"A","expr":"up"}]}]}}`), nil
	})
	got, err := s.DashboardQueries(context.Background(), "abc")
	if err != nil {
		t.Fatalf("DashboardQueries: %v", err)
	}
	if string(got.Panels[0].Datasource) != `{"type":"prometheus","uid":"fg6918d9he3uoe"}` {
		t.Fatalf("datasource = %s", got.Panels[0].Datasource)
	}
}

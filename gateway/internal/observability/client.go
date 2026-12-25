package observability

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// Session is one connection bound to one credential. It is built per call from
// the stored secret and the request's Config, and holds no state between calls.
type Session struct {
	cfg    Config
	token  string
	client *http.Client
	now    func() time.Time
}

// Open validates the configuration and returns a session. now may be nil.
func Open(client *http.Client, cfg Config, token string, now func() time.Time) (*Session, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	if client == nil {
		client = http.DefaultClient
	}
	if now == nil {
		now = time.Now
	}
	return &Session{cfg: norm, token: token, client: client, now: now}, nil
}

// Config returns the normalized configuration this session speaks for.
func (s *Session) Config() Config { return s.cfg }

// Provider returns the backend this session speaks to.
func (s *Session) Provider() Provider { return s.cfg.Provider }

// APIError is a structured upstream failure. It carries the provider, the call,
// the HTTP status and a message; it never carries the credential, the request
// headers, or a raw response body.
type APIError struct {
	Provider Provider
	Method   string
	Path     string
	Status   int
	Message  string
}

func (e *APIError) Error() string {
	where := string(e.Provider) + " " + e.Method + " " + e.Path
	if e.Status != 0 {
		return fmt.Sprintf("%s failed: HTTP %d: %s", where, e.Status, e.Message)
	}
	return fmt.Sprintf("%s failed: %s", where, e.Message)
}

// get performs one GET against the pinned origin. Redirects are never followed,
// the body is bounded, and errors are sanitized.
func (s *Session) get(ctx context.Context, path string, query url.Values) ([]byte, error) {
	target := s.cfg.Endpoint() + path
	if len(query) > 0 {
		target += "?" + query.Encode()
	}
	pinned := *s.client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: "could not build the request"}
	}
	switch s.cfg.Auth {
	case AuthNone:
	case AuthBasic:
		if s.token == "" {
			return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: "credential is missing"}
		}
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(s.token)))
	default:
		if s.token == "" {
			return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: "credential is missing"}
		}
		req.Header.Set("Authorization", "Bearer "+s.token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-observability")
	resp, err := pinned.Do(req)
	if err != nil {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: "request failed; check connectivity or retry"}
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, MaxBody+1))
	if readErr != nil || len(raw) > MaxBody {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Status: resp.StatusCode, Message: "response was too large to read"}
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Status: resp.StatusCode, Message: redact(upstreamMessage(raw, resp.StatusCode), s.token)}
	}
	return raw, nil
}

// redact removes the credential from an upstream message before it becomes an
// error or a log line. A backend that echoes a request header, or a token that
// was pasted into a URL, must not put the secret into the dashboard.
func redact(message, token string) string {
	if token == "" {
		return message
	}
	if out := strings.ReplaceAll(message, token, "[redacted]"); out != message {
		return out
	}
	// Basic auth presents the value base64-encoded, and a backend may echo it
	// in the form it received.
	encoded := base64.StdEncoding.EncodeToString([]byte(token))
	if encoded == "" {
		return message
	}
	return strings.ReplaceAll(message, encoded, "[redacted]")
}

// upstreamMessage pulls a short message out of an error body without echoing it
// verbatim. Every provider here answers with JSON; a non-JSON body is a proxy,
// not the API.
func upstreamMessage(raw []byte, status int) string {
	var envelope struct {
		Error   string `json:"error"`
		Message string `json:"message"`
		Detail  string `json:"detail"`
		Errors  []struct {
			Message string `json:"message"`
		} `json:"errors"`
	}
	if json.Unmarshal(raw, &envelope) == nil {
		for _, candidate := range []string{envelope.Message, envelope.Error, envelope.Detail} {
			if strings.TrimSpace(candidate) != "" {
				return candidate
			}
		}
		if len(envelope.Errors) > 0 && envelope.Errors[0].Message != "" {
			return envelope.Errors[0].Message
		}
	}
	return http.StatusText(status)
}

// ---- metrics (through the Grafana data source proxy) -------------------------

// metricsBase is the Grafana data source proxy prefix for the connection's
// metrics datasource. A Prometheus-compatible datasource answers the same
// /api/v1 paths VictoriaMetrics did, so only the prefix changes. Grafana
// refuses anything but GET on a Prometheus proxy route, which is what keeps
// this package GET-only without relying on convention.
func (s *Session) metricsBase(ctx context.Context) (string, error) {
	uid, err := s.ResolveDatasourceUID(ctx, s.cfg.MetricsDatasource, DatasourcePrometheus, DatasourceVictoriaMetrics)
	if err != nil {
		return "", err
	}
	return "/datasources/proxy/uid/" + url.PathEscape(uid) + "/api/v1", nil
}

type MetricPoint struct {
	Time  float64 `json:"time"`
	Value string  `json:"value"`
}

type MetricSeries struct {
	Labels  map[string]string `json:"labels,omitempty"`
	Value   string            `json:"value,omitempty"`
	Samples []MetricPoint     `json:"samples,omitempty"`
}

type MetricResult struct {
	ResultType  string         `json:"resultType"`
	Series      []MetricSeries `json:"series"`
	Truncated   bool           `json:"truncated,omitempty"`
	StepSeconds int            `json:"stepSeconds,omitempty"`
}

// MetricsLabelNames lists the label names the backend knows.
func (s *Session) MetricsLabelNames(ctx context.Context, from, to time.Time, limit int) ([]string, error) {
	base, err := s.metricsBase(ctx)
	if err != nil {
		return nil, err
	}
	return s.stringList(ctx, base+"/labels", url.Values{
		"start": {UnixSeconds(from)}, "end": {UnixSeconds(to)}, "limit": {strconv.Itoa(limit)},
	})
}

// MetricsLabelValues lists the values of one label. The special name
// "__name__" lists metric names.
func (s *Session) MetricsLabelValues(ctx context.Context, label string, from, to time.Time, limit int) ([]string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, fmt.Errorf("label is required")
	}
	base, err := s.metricsBase(ctx)
	if err != nil {
		return nil, err
	}
	return s.stringList(ctx, base+"/label/"+url.PathEscape(label)+"/values", url.Values{
		"start": {UnixSeconds(from)}, "end": {UnixSeconds(to)}, "limit": {strconv.Itoa(limit)},
	})
}

// MetricsSeries returns the series matching a selector, which answers "does
// {app=\"x\"} exist" before a metric query is run.
func (s *Session) MetricsSeries(ctx context.Context, match string, from, to time.Time, limit int) ([]map[string]string, error) {
	match = strings.TrimSpace(match)
	if match == "" {
		return nil, fmt.Errorf("match is required")
	}
	base, err := s.metricsBase(ctx)
	if err != nil {
		return nil, err
	}
	raw, err := s.get(ctx, base+"/series", url.Values{
		"match[]": {match}, "start": {UnixSeconds(from)}, "end": {UnixSeconds(to)}, "limit": {strconv.Itoa(limit)},
	})
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Status string              `json:"status"`
		Error  string              `json:"error"`
		Data   []map[string]string `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, s.unexpected("/series")
	}
	if envelope.Status == "error" {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: "/series", Message: envelope.Error}
	}
	if envelope.Data == nil {
		envelope.Data = []map[string]string{}
	}
	return envelope.Data, nil
}

// MetricsQuery runs an instant or range PromQL/MetricsQL query. A range query
// is bounded to MetricsMaxRange and MetricsMaxPoints before it is sent.
func (s *Session) MetricsQuery(ctx context.Context, query string, from, to time.Time, step time.Duration, instant bool) (MetricResult, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return MetricResult{}, fmt.Errorf("query is required")
	}
	base, err := s.metricsBase(ctx)
	if err != nil {
		return MetricResult{}, err
	}
	var path string
	params := url.Values{"query": {query}}
	if instant {
		path = base + "/query"
		params.Set("time", UnixSeconds(to))
	} else {
		if _, _, _, err := Window(from, to, 0); err != nil {
			return MetricResult{}, err
		}
		path = base + "/query_range"
		params.Set("start", UnixSeconds(from))
		params.Set("end", UnixSeconds(to))
		params.Set("step", strconv.FormatInt(int64(step/time.Second), 10))
	}
	raw, err := s.get(ctx, path, params)
	if err != nil {
		return MetricResult{}, err
	}
	var envelope struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Metric map[string]string   `json:"metric"`
				Value  []json.RawMessage   `json:"value"`
				Values [][]json.RawMessage `json:"values"`
			} `json:"result"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return MetricResult{}, s.unexpected(path)
	}
	if envelope.Status == "error" {
		return MetricResult{}, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: envelope.Error}
	}
	out := MetricResult{ResultType: envelope.Data.ResultType, Series: []MetricSeries{}}
	if !instant {
		out.StepSeconds = int(step / time.Second)
	}
	for _, row := range envelope.Data.Result {
		series := MetricSeries{Labels: row.Metric}
		if len(row.Value) == 2 {
			series.Value = rawString(row.Value[1])
		}
		for _, pair := range row.Values {
			if len(pair) != 2 {
				continue
			}
			ts, err := rawFloat(pair[0])
			if err != nil {
				continue
			}
			series.Samples = append(series.Samples, MetricPoint{Time: ts, Value: rawString(pair[1])})
		}
		out.Series = append(out.Series, series)
	}
	if len(out.Series) > MaxLimit {
		out.Series = out.Series[:MaxLimit]
		out.Truncated = true
	}
	return out, nil
}

// ---- logs (through the Grafana data source proxy) ----------------------------

// logsBase is the Grafana data source proxy prefix for the connection's Loki
// datasource.
func (s *Session) logsBase(ctx context.Context) (string, error) {
	uid, err := s.ResolveDatasourceUID(ctx, s.cfg.LogsDatasource, DatasourceLoki)
	if err != nil {
		return "", err
	}
	return "/datasources/proxy/uid/" + url.PathEscape(uid) + "/loki/api/v1", nil
}

type LogLine struct {
	// Time is the entry's timestamp in Unix nanoseconds, written as digits rather
	// than a JSON number: a nanosecond epoch is around 1.7e18, past the 2^53 a
	// number survives in JavaScript, and rounding it by a few nanoseconds would
	// make a one-nanosecond window miss the line it names. It reads straight back
	// into from or to. Empty when the backend sent something unparseable.
	Time   string            `json:"time"`
	Line   string            `json:"line"`
	Labels map[string]string `json:"labels,omitempty"`
	// OriginalChars is the length of the stored line in characters, set only
	// when the line above was cut to fit the caller's limit. Its presence is the
	// signal that the line is a prefix; its absence means the line is whole.
	OriginalChars int `json:"originalChars,omitempty"`
}

type LogStats struct {
	Streams int64 `json:"streams"`
	Chunks  int64 `json:"chunks"`
	Entries int64 `json:"entries"`
	Bytes   int64 `json:"bytes"`
}

type LogSet struct {
	Lines     []LogLine `json:"lines"`
	Truncated bool      `json:"truncated,omitempty"`
	Stats     LogStats  `json:"stats,omitempty"`
	// ResultBytes is the line bytes actually returned, so a caller can see how
	// close to LogsMaxResultBytes it came before asking for more.
	ResultBytes int `json:"resultBytes,omitempty"`
}

// LogsLabelNames lists the label names the backend knows, optionally scoped to
// a selector.
func (s *Session) LogsLabelNames(ctx context.Context, query string, from, to time.Time, limit int) ([]string, error) {
	base, err := s.logsBase(ctx)
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"start": {UnixNanos(from)}, "end": {UnixNanos(to)}, "limit": {strconv.Itoa(limit)},
	}
	if strings.TrimSpace(query) != "" {
		params.Set("query", strings.TrimSpace(query))
	}
	return s.stringList(ctx, base+"/labels", params)
}

// LogsLabelValues lists the values of one label, optionally scoped to a
// selector.
func (s *Session) LogsLabelValues(ctx context.Context, label, query string, from, to time.Time, limit int) ([]string, error) {
	label = strings.TrimSpace(label)
	if label == "" {
		return nil, fmt.Errorf("label is required")
	}
	base, err := s.logsBase(ctx)
	if err != nil {
		return nil, err
	}
	params := url.Values{
		"start": {UnixNanos(from)}, "end": {UnixNanos(to)}, "limit": {strconv.Itoa(limit)},
	}
	if strings.TrimSpace(query) != "" {
		params.Set("query", strings.TrimSpace(query))
	}
	return s.stringList(ctx, base+"/label/"+url.PathEscape(label)+"/values", params)
}

// LogsStats asks Loki how much work a selector would do, before the query runs.
// Zero entries means the selector matches nothing, which is how a worker tells
// "wrong label" from "nothing wrong".
func (s *Session) LogsStats(ctx context.Context, query string, from, to time.Time) (LogStats, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return LogStats{}, fmt.Errorf("query is required")
	}
	base, err := s.logsBase(ctx)
	if err != nil {
		return LogStats{}, err
	}
	raw, err := s.get(ctx, base+"/index/stats", url.Values{
		"query": {query}, "start": {UnixNanos(from)}, "end": {UnixNanos(to)},
	})
	if err != nil {
		return LogStats{}, err
	}
	var envelope struct {
		Streams int64 `json:"streams"`
		Chunks  int64 `json:"chunks"`
		Entries int64 `json:"entries"`
		Bytes   int64 `json:"bytes"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return LogStats{}, s.unexpected("/index/stats")
	}
	return LogStats(envelope), nil
}

// LogsQuery runs a LogQL range query. The caller has already checked the byte
// budget with LogsStats; this method bounds the line count and asks for one
// extra line so truncation is detected rather than assumed. lineChars bounds
// each line: 0 returns it whole, a positive number returns at most that many
// characters, and a stored line may be far larger than a caller expects.
func (s *Session) LogsQuery(ctx context.Context, query string, from, to time.Time, limit int, direction string, step time.Duration, lineChars int) (LogSet, error) {
	query = strings.TrimSpace(query)
	if query == "" {
		return LogSet{}, fmt.Errorf("query is required")
	}
	if direction == "" {
		direction = "backward"
	}
	if direction != "forward" && direction != "backward" {
		return LogSet{}, fmt.Errorf("direction must be forward or backward")
	}
	if limit <= 0 {
		limit = LogsDefaultLines
	}
	if limit > LogsMaxLines {
		limit = LogsMaxLines
	}
	base, err := s.logsBase(ctx)
	if err != nil {
		return LogSet{}, err
	}
	params := url.Values{
		"query": {query}, "start": {UnixNanos(from)}, "end": {UnixNanos(to)},
		"limit": {strconv.Itoa(limit + 1)}, "direction": {direction},
	}
	if step > 0 {
		params.Set("step", strconv.FormatInt(int64(step/time.Second), 10)+"s")
	}
	raw, err := s.get(ctx, base+"/query_range", params)
	if err != nil {
		return LogSet{}, err
	}
	var envelope struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			ResultType string `json:"resultType"`
			Result     []struct {
				Stream map[string]string `json:"stream"`
				Values [][]string        `json:"values"`
			} `json:"result"`
			Stats LogStats `json:"stats"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return LogSet{}, s.unexpected("/query_range")
	}
	if envelope.Status == "error" {
		return LogSet{}, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: "/query_range", Message: envelope.Error}
	}
	out := LogSet{Lines: []LogLine{}, Stats: envelope.Data.Stats}
	// The byte budget stops the accumulation rather than the response: it is
	// checked before a line is added, and never leaves the result empty.
	cut := false
	for _, stream := range envelope.Data.Result {
		for _, pair := range stream.Values {
			if len(pair) != 2 {
				continue
			}
			line, originalChars := truncateLine(pair[1], lineChars)
			if len(out.Lines) > 0 && out.ResultBytes+len(line) > LogsMaxResultBytes {
				cut = true
				break
			}
			out.ResultBytes += len(line)
			out.Lines = append(out.Lines, LogLine{
				Time:          nanos(pair[0]),
				Line:          line,
				Labels:        stream.Stream,
				OriginalChars: originalChars,
			})
		}
		if cut {
			break
		}
	}
	if len(out.Lines) > limit {
		out.Lines = out.Lines[:limit]
		cut = true
		// The count includes the lines just dropped, so it is rebuilt for what
		// the caller actually receives.
		out.ResultBytes = 0
		for _, line := range out.Lines {
			out.ResultBytes += len(line.Line)
		}
	}
	out.Truncated = cut
	return out, nil
}

// ---- GlitchTip ---------------------------------------------------------------

type Issue struct {
	ID        string `json:"id"`
	ShortID   string `json:"shortId,omitempty"`
	Title     string `json:"title"`
	Culprit   string `json:"culprit,omitempty"`
	Level     string `json:"level,omitempty"`
	Status    string `json:"status,omitempty"`
	Count     string `json:"count,omitempty"`
	UserCount int    `json:"userCount,omitempty"`
	FirstSeen string `json:"firstSeen,omitempty"`
	LastSeen  string `json:"lastSeen,omitempty"`
	Permalink string `json:"permalink,omitempty"`
}

// Team is one GlitchTip team and the projects it already owns. GlitchTip
// identifies a team by its slug and has no display name, so the slug is what a
// caller needs to name an existing team.
type Team struct {
	ID          string        `json:"id"`
	Slug        string        `json:"slug"`
	DateCreated string        `json:"dateCreated,omitempty"`
	IsMember    bool          `json:"isMember,omitempty"`
	MemberCount int           `json:"memberCount,omitempty"`
	Projects    []TeamProject `json:"projects,omitempty"`
}

// TeamProject is the project summary GlitchTip returns inside a team, so one
// read shows both the team slugs and what each team already holds.
type TeamProject struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name,omitempty"`
}

type Frame struct {
	Filename string `json:"filename,omitempty"`
	Function string `json:"function,omitempty"`
	Module   string `json:"module,omitempty"`
	LineNo   int    `json:"lineNo,omitempty"`
	Context  string `json:"context,omitempty"`
}

type Exception struct {
	Type   string  `json:"type,omitempty"`
	Value  string  `json:"value,omitempty"`
	Frames []Frame `json:"frames,omitempty"`
}

type Breadcrumb struct {
	Timestamp string `json:"timestamp,omitempty"`
	Category  string `json:"category,omitempty"`
	Level     string `json:"level,omitempty"`
	Message   string `json:"message,omitempty"`
}

type Event struct {
	ID          string              `json:"id"`
	EventID     string              `json:"eventId,omitempty"`
	DateCreated string              `json:"dateCreated,omitempty"`
	Title       string              `json:"title,omitempty"`
	Message     string              `json:"message,omitempty"`
	Level       string              `json:"level,omitempty"`
	Tags        map[string]string   `json:"tags,omitempty"`
	Exceptions  []Exception         `json:"exceptions,omitempty"`
	Breadcrumb  []Breadcrumb        `json:"breadcrumbs,omitempty"`
	TagValues   map[string][]string `json:"tagValues,omitempty"`
}

// ErrorsList lists issues for one project, or the whole organisation when no
// project is given.
func (s *Session) ErrorsList(ctx context.Context, org, project, query, environment string, from, to time.Time, limit int) ([]Issue, error) {
	org = strings.TrimSpace(org)
	if org == "" {
		org = s.cfg.Org
	}
	if org == "" {
		return nil, fmt.Errorf("organisation is required; set a default on the connection or pass org")
	}
	project = strings.TrimSpace(project)
	if project == "" {
		project = s.cfg.Project
	}
	params := url.Values{"limit": {strconv.Itoa(limit)}}
	if strings.TrimSpace(query) != "" {
		params.Set("query", strings.TrimSpace(query))
	}
	if strings.TrimSpace(environment) != "" {
		params.Set("environment", strings.TrimSpace(environment))
	}
	if !from.IsZero() {
		params.Set("start", RFC3339(from))
	}
	if !to.IsZero() {
		params.Set("end", RFC3339(to))
	}
	path := "/organizations/" + url.PathEscape(org) + "/issues/"
	if project != "" {
		path = "/projects/" + url.PathEscape(org) + "/" + url.PathEscape(project) + "/issues/"
	}
	raw, err := s.get(ctx, path, params)
	if err != nil {
		return nil, err
	}
	var issues []Issue
	if err := json.Unmarshal(raw, &issues); err != nil {
		var wrapped struct {
			Issues []Issue `json:"issues"`
		}
		if json.Unmarshal(raw, &wrapped) == nil && wrapped.Issues != nil {
			return wrapped.Issues, nil
		}
		return nil, s.unexpected(path)
	}
	if issues == nil {
		issues = []Issue{}
	}
	return issues, nil
}

// TeamsList lists the teams of one organisation and the projects each already
// owns. GlitchTip identifies a team by its slug; there is no display name. A
// deployment plan's glitchtip/create_project step needs an existing team slug,
// and this is the only read that returns one.
func (s *Session) TeamsList(ctx context.Context, org string) ([]Team, error) {
	org = strings.TrimSpace(org)
	if org == "" {
		org = s.cfg.Org
	}
	if org == "" {
		return nil, fmt.Errorf("organisation is required; set a default on the connection or pass org")
	}
	path := "/organizations/" + url.PathEscape(org) + "/teams/"
	raw, err := s.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	var teams []Team
	if err := json.Unmarshal(raw, &teams); err != nil {
		var wrapped struct {
			Teams []Team `json:"teams"`
		}
		if json.Unmarshal(raw, &wrapped) == nil && wrapped.Teams != nil {
			return wrapped.Teams, nil
		}
		return nil, s.unexpected(path)
	}
	if teams == nil {
		teams = []Team{}
	}
	return teams, nil
}

// ErrorsGet returns the latest event of an issue, or a specific event, with its
// exception frames. When no event is named it also reads the issue's aggregated
// tag values, which are cheap context for "which host / release".
func (s *Session) ErrorsGet(ctx context.Context, issueID, eventID string) (Event, error) {
	issueID = strings.TrimSpace(issueID)
	if issueID == "" {
		return Event{}, fmt.Errorf("issue is required")
	}
	path := "/issues/" + url.PathEscape(issueID) + "/events/latest/"
	if strings.TrimSpace(eventID) != "" {
		path = "/issues/" + url.PathEscape(issueID) + "/events/" + url.PathEscape(eventID) + "/"
	}
	raw, err := s.get(ctx, path, nil)
	if err != nil {
		return Event{}, err
	}
	var rawEvent struct {
		ID          string `json:"id"`
		EventID     string `json:"eventID"`
		DateCreated string `json:"dateCreated"`
		Title       string `json:"title"`
		Message     string `json:"message"`
		Level       string `json:"level"`
		Tags        []struct {
			Key   string `json:"key"`
			Value string `json:"value"`
		} `json:"tags"`
		Entries []struct {
			Type string `json:"type"`
			Data struct {
				Values []struct {
					Type       string `json:"type"`
					Value      string `json:"value"`
					Stacktrace struct {
						Frames []struct {
							Filename string          `json:"filename"`
							Function string          `json:"function"`
							Module   string          `json:"module"`
							LineNo   int             `json:"lineNo"`
							Context  json.RawMessage `json:"context"`
						} `json:"frames"`
					} `json:"stacktrace"`
				} `json:"values"`
			} `json:"data"`
		} `json:"entries"`
		Breadcrumbs struct {
			Values []struct {
				Timestamp string `json:"timestamp"`
				Category  string `json:"category"`
				Level     string `json:"level"`
				Message   string `json:"message"`
			} `json:"values"`
		} `json:"breadcrumbs"`
	}
	if err := json.Unmarshal(raw, &rawEvent); err != nil {
		return Event{}, s.unexpected(path)
	}
	out := Event{
		ID: rawEvent.ID, EventID: rawEvent.EventID, DateCreated: rawEvent.DateCreated,
		Title: rawEvent.Title, Message: rawEvent.Message, Level: rawEvent.Level,
		Tags: map[string]string{},
	}
	for _, tag := range rawEvent.Tags {
		out.Tags[tag.Key] = tag.Value
	}
	for _, entry := range rawEvent.Entries {
		if entry.Type != "exception" {
			continue
		}
		for _, value := range entry.Data.Values {
			ex := Exception{Type: value.Type, Value: value.Value}
			for _, frame := range value.Stacktrace.Frames {
				ex.Frames = append(ex.Frames, Frame{
					Filename: frame.Filename, Function: frame.Function, Module: frame.Module,
					LineNo: frame.LineNo, Context: contextLine(frame.Context),
				})
			}
			out.Exceptions = append(out.Exceptions, ex)
		}
	}
	for _, crumb := range rawEvent.Breadcrumbs.Values {
		out.Breadcrumb = append(out.Breadcrumb, Breadcrumb{
			Timestamp: crumb.Timestamp, Category: crumb.Category, Level: crumb.Level, Message: crumb.Message,
		})
	}
	if strings.TrimSpace(eventID) == "" {
		if tags, err := s.errorTagValues(ctx, issueID); err == nil && len(tags) > 0 {
			out.TagValues = tags
		}
	}
	return out, nil
}

// errorTagValues reads the aggregated tag values for an issue. A failure here
// is not worth failing the whole call: the event itself is the answer.
func (s *Session) errorTagValues(ctx context.Context, issueID string) (map[string][]string, error) {
	raw, err := s.get(ctx, "/issues/"+url.PathEscape(issueID)+"/tags/", nil)
	if err != nil {
		return nil, err
	}
	var tags []struct {
		Key    string `json:"key"`
		Values []struct {
			Value string `json:"value"`
		} `json:"values"`
	}
	if err := json.Unmarshal(raw, &tags); err != nil {
		return nil, s.unexpected("/issues/{id}/tags/")
	}
	out := map[string][]string{}
	for _, tag := range tags {
		for _, v := range tag.Values {
			out[tag.Key] = append(out[tag.Key], v.Value)
		}
	}
	return out, nil
}

// ---- Grafana -----------------------------------------------------------------

type Annotation struct {
	ID           int64    `json:"id"`
	AlertID      int64    `json:"alertId,omitempty"`
	DashboardUID string   `json:"dashboardUID,omitempty"`
	PanelID      int64    `json:"panelId,omitempty"`
	Time         int64    `json:"time"`
	TimeEnd      int64    `json:"timeEnd,omitempty"`
	Text         string   `json:"text"`
	Tags         []string `json:"tags,omitempty"`
	Created      int64    `json:"created,omitempty"`
}

type Alert struct {
	Labels      map[string]string `json:"labels,omitempty"`
	Annotations map[string]string `json:"annotations,omitempty"`
	State       string            `json:"state"`
	ActiveAt    string            `json:"activeAt,omitempty"`
	Value       string            `json:"value,omitempty"`
}

// Annotations lists Grafana annotations in a window, optionally filtered by
// tags. Deploy and incident markers are the highest-value signal for
// correlating a symptom with a change.
func (s *Session) Annotations(ctx context.Context, tags []string, from, to time.Time, limit int) ([]Annotation, error) {
	params := url.Values{
		"from": {UnixMillis(from)}, "to": {UnixMillis(to)}, "limit": {strconv.Itoa(limit)},
	}
	if len(tags) > 0 {
		params.Set("tags", strings.Join(tags, ","))
	}
	raw, err := s.get(ctx, "/annotations", params)
	if err != nil {
		return nil, err
	}
	var out []Annotation
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, s.unexpected("/annotations")
	}
	if out == nil {
		out = []Annotation{}
	}
	return out, nil
}

// Alerts reads Grafana-managed alert state: what is firing and what is pending.
func (s *Session) Alerts(ctx context.Context) ([]Alert, error) {
	raw, err := s.get(ctx, "/prometheus/grafana/api/v1/alerts", nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Status string `json:"status"`
		Error  string `json:"error"`
		Data   struct {
			Alerts []Alert `json:"alerts"`
		} `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, s.unexpected("/prometheus/grafana/api/v1/alerts")
	}
	if envelope.Status == "error" {
		return nil, &APIError{Provider: ProviderGrafana, Method: http.MethodGet, Path: "/prometheus/grafana/api/v1/alerts", Message: envelope.Error}
	}
	if envelope.Data.Alerts == nil {
		envelope.Data.Alerts = []Alert{}
	}
	return envelope.Data.Alerts, nil
}

type DashboardSummary struct {
	ID          int64    `json:"id"`
	UID         string   `json:"uid"`
	Title       string   `json:"title"`
	URL         string   `json:"url,omitempty"`
	FolderTitle string   `json:"folderTitle,omitempty"`
	Tags        []string `json:"tags,omitempty"`
}

// DashboardSearch finds dashboards by title or tag.
func (s *Session) DashboardSearch(ctx context.Context, query string, limit int) ([]DashboardSummary, error) {
	params := url.Values{"type": {"dash-db"}, "limit": {strconv.Itoa(limit)}}
	if strings.TrimSpace(query) != "" {
		params.Set("query", strings.TrimSpace(query))
	}
	raw, err := s.get(ctx, "/search", params)
	if err != nil {
		return nil, err
	}
	var out []DashboardSummary
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, s.unexpected("/search")
	}
	if out == nil {
		out = []DashboardSummary{}
	}
	return out, nil
}

type PanelTarget struct {
	RefID        string          `json:"refId,omitempty"`
	Expr         string          `json:"expr,omitempty"`
	LegendFormat string          `json:"legendFormat,omitempty"`
	Datasource   json.RawMessage `json:"datasource,omitempty"`
}

type Panel struct {
	ID          int64  `json:"id"`
	UID         string `json:"uid,omitempty"`
	Title       string `json:"title,omitempty"`
	Type        string `json:"type,omitempty"`
	Description string `json:"description,omitempty"`
	// Datasource is the panel-level default. Grafana sets the datasource here
	// once for a whole panel as often as it sets it per target, and a worker
	// that means to run the query needs to know which one, so both are kept.
	Datasource json.RawMessage `json:"datasource,omitempty"`
	Targets    []PanelTarget   `json:"targets,omitempty"`
}

// DashboardVariable is one template variable a dashboard defines, with the
// value Grafana has selected for it. A panel expression is rarely runnable as it
// stands — instance="$node" needs a value — and the dashboard is the only place
// that value lives, so it travels with the panels instead of being guessed.
// Grafana-computed placeholders such as $__rate_interval are not variables and
// are not listed; the caller chooses those.
type DashboardVariable struct {
	Name    string `json:"name"`
	Type    string `json:"type,omitempty"`
	Label   string `json:"label,omitempty"`
	Current string `json:"current,omitempty"`
	Text    string `json:"text,omitempty"`
	Multi   bool   `json:"multi,omitempty"`
}

type DashboardDetail struct {
	Title     string              `json:"title"`
	UID       string              `json:"uid,omitempty"`
	Panels    []Panel             `json:"panels"`
	Variables []DashboardVariable `json:"variables,omitempty"`
}

// DashboardQueries reads one dashboard's panel queries, so a worker can run the
// same PromQL/LogQL a human would look at, rather than inventing one.
func (s *Session) DashboardQueries(ctx context.Context, uid string) (DashboardDetail, error) {
	uid = strings.TrimSpace(uid)
	if uid == "" {
		return DashboardDetail{}, fmt.Errorf("uid is required")
	}
	raw, err := s.get(ctx, "/dashboards/uid/"+url.PathEscape(uid), nil)
	if err != nil {
		return DashboardDetail{}, err
	}
	var envelope struct {
		Dashboard struct {
			UID    string  `json:"uid"`
			Title  string  `json:"title"`
			Panels []Panel `json:"panels"`
			// A variable's selected value arrives as a string, a number, or an
			// array for a multi-value variable, so it is read raw and rendered.
			Templating struct {
				List []struct {
					Name    string `json:"name"`
					Type    string `json:"type"`
					Label   string `json:"label"`
					Multi   bool   `json:"multi"`
					Current struct {
						Text  string          `json:"text"`
						Value json.RawMessage `json:"value"`
					} `json:"current"`
				} `json:"list"`
			} `json:"templating"`
		} `json:"dashboard"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return DashboardDetail{}, s.unexpected("/dashboards/uid/{uid}")
	}
	out := DashboardDetail{Title: envelope.Dashboard.Title, UID: envelope.Dashboard.UID, Panels: flattenPanels(envelope.Dashboard.Panels)}
	for _, v := range envelope.Dashboard.Templating.List {
		if strings.TrimSpace(v.Name) == "" {
			continue
		}
		out.Variables = append(out.Variables, DashboardVariable{
			Name:    v.Name,
			Type:    v.Type,
			Label:   v.Label,
			Current: rawString(v.Current.Value),
			Text:    v.Current.Text,
			Multi:   v.Multi,
		})
	}
	if out.Panels == nil {
		out.Panels = []Panel{}
	}
	out.Panels = s.resolvePanelDatasources(ctx, out.Panels)
	return out, nil
}

// resolvePanelDatasources fills in datasource references that name a template
// variable, so a worker holding a panel query also holds the uid to run it
// against. It is skipped entirely when every reference is already a uid.
func (s *Session) resolvePanelDatasources(ctx context.Context, panels []Panel) []Panel {
	needsLookup := false
	for _, panel := range panels {
		if hasVariableRef(panel.Datasource) {
			needsLookup = true
			break
		}
		for _, target := range panel.Targets {
			if hasVariableRef(target.Datasource) {
				needsLookup = true
				break
			}
		}
	}
	for i := range panels {
		if needsLookup {
			panels[i].Datasource = s.resolveDatasourceRef(ctx, panels[i].Datasource)
		}
		for j := range panels[i].Targets {
			if needsLookup {
				panels[i].Targets[j].Datasource = s.resolveDatasourceRef(ctx, panels[i].Targets[j].Datasource)
			}
		}
	}
	return panels
}

// flattenPanels walks one level of row panels, which is where Grafana nests the
// panels a person actually sees.
func flattenPanels(panels []Panel) []Panel {
	out := make([]Panel, 0, len(panels))
	for _, panel := range panels {
		if panel.Type == "row" && len(panel.Targets) == 0 {
			continue
		}
		out = append(out, panel)
	}
	return out
}

// ---- Coolify -----------------------------------------------------------------

type Application struct {
	UUID   string `json:"uuid"`
	Name   string `json:"name,omitempty"`
	FQDN   string `json:"fqdn,omitempty"`
	Status string `json:"status,omitempty"`
}

type Deployment struct {
	ID              int64  `json:"id"`
	UUID            string `json:"uuid"`
	ApplicationID   int64  `json:"application_id,omitempty"`
	ApplicationName string `json:"application_name,omitempty"`
	Status          string `json:"status,omitempty"`
	CreatedAt       string `json:"created_at,omitempty"`
	UpdatedAt       string `json:"updated_at,omitempty"`
	FinishedAt      string `json:"finished_at,omitempty"`
	Commit          string `json:"commit,omitempty"`
	CommitMessage   string `json:"commit_message,omitempty"`
	DeploymentURL   string `json:"deployment_url,omitempty"`
}

// Applications lists the Coolify applications, so a worker can discover the
// uuids the deployment tools take.
func (s *Session) Applications(ctx context.Context, limit int) ([]Application, error) {
	raw, err := s.get(ctx, "/applications", nil)
	if err != nil {
		return nil, err
	}
	var out []Application
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, s.unexpected("/applications")
	}
	if len(out) > limit {
		out = out[:limit]
	}
	if out == nil {
		out = []Application{}
	}
	return out, nil
}

// Deployments lists one application's deployment history, newest first. The
// application may be a friendly name from the connection's Services map or a
// raw uuid.
func (s *Session) Deployments(ctx context.Context, application string, skip, take int) ([]Deployment, error) {
	uuid := s.resolveService(application)
	if uuid == "" {
		return nil, fmt.Errorf("application is required; pass a name from the connection's service map or a Coolify uuid")
	}
	raw, err := s.get(ctx, "/deployments/applications/"+url.PathEscape(uuid), url.Values{
		"skip": {strconv.Itoa(skip)}, "take": {strconv.Itoa(take)},
	})
	if err != nil {
		return nil, err
	}
	var out []Deployment
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, s.unexpected("/deployments/applications/{uuid}")
	}
	if out == nil {
		out = []Deployment{}
	}
	return out, nil
}

// Deployment reads one deployment by uuid.
func (s *Session) Deployment(ctx context.Context, uuid string) (Deployment, error) {
	uuid = strings.TrimSpace(uuid)
	if uuid == "" {
		return Deployment{}, fmt.Errorf("deployment uuid is required")
	}
	raw, err := s.get(ctx, "/deployments/"+url.PathEscape(uuid), nil)
	if err != nil {
		return Deployment{}, err
	}
	var out Deployment
	if err := json.Unmarshal(raw, &out); err != nil {
		return Deployment{}, s.unexpected("/deployments/{uuid}")
	}
	return out, nil
}

// resolveService maps a friendly name to a Coolify uuid using the connection's
// Services map. A value that is not a key is returned unchanged, so a raw uuid
// still works.
func (s *Session) resolveService(name string) string {
	name = strings.TrimSpace(name)
	if uuid, ok := s.cfg.Services[name]; ok {
		return uuid
	}
	return name
}

// ---- verify ------------------------------------------------------------------

// Verify runs the cheapest authenticated read for the provider, so the
// dashboard can confirm a credential works without saving it blind.
func (s *Session) Verify(ctx context.Context) error {
	var path string
	var params url.Values
	switch s.cfg.Provider {
	case ProviderGlitchTip:
		path = "/organizations/"
	case ProviderGrafana:
		path, params = "/search", url.Values{"limit": {"1"}}
	case ProviderCoolify:
		path = "/version"
	default:
		return fmt.Errorf("unknown provider")
	}
	_, err := s.get(ctx, path, params)
	return err
}

// ---- helpers -----------------------------------------------------------------

func (s *Session) stringList(ctx context.Context, path string, params url.Values) ([]string, error) {
	raw, err := s.get(ctx, path, params)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Status string   `json:"status"`
		Error  string   `json:"error"`
		Data   []string `json:"data"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, s.unexpected(path)
	}
	if envelope.Status == "error" {
		return nil, &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: envelope.Error}
	}
	if envelope.Data == nil {
		envelope.Data = []string{}
	}
	return envelope.Data, nil
}

func (s *Session) unexpected(path string) *APIError {
	return &APIError{Provider: s.cfg.Provider, Method: http.MethodGet, Path: path, Message: "response was not the expected JSON"}
}

func rawString(raw json.RawMessage) string {
	var out string
	if json.Unmarshal(raw, &out) == nil {
		return out
	}
	return strings.Trim(string(raw), `"`)
}

func rawFloat(raw json.RawMessage) (float64, error) {
	var out float64
	if err := json.Unmarshal(raw, &out); err == nil {
		return out, nil
	}
	var asString string
	if err := json.Unmarshal(raw, &asString); err == nil {
		return strconv.ParseFloat(asString, 64)
	}
	return 0, fmt.Errorf("not a number")
}

// truncateLine keeps the first limit characters of one log line, counting
// characters rather than bytes so a multi-byte character is never cut in half.
// It returns the stored line's length in characters when it had to cut, and 0
// when the line came back whole, so a caller can tell that a line is a prefix
// without a second field saying the same thing.
func truncateLine(line string, limit int) (string, int) {
	// Runes never outnumber bytes, so a line that fits in bytes fits in
	// characters and needs no conversion at all.
	if limit <= 0 || len(line) <= limit {
		return line, 0
	}
	count := 0
	for i := range line {
		if count == limit {
			return line[:i], utf8.RuneCountInString(line)
		}
		count++
	}
	return line, 0
}

// nanos reads a Loki entry timestamp, which arrives as a decimal string of
// nanoseconds since the epoch, and returns it as the same digits.
func nanos(value string) string {
	n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
	if err != nil {
		return ""
	}
	return strconv.FormatInt(n, 10)
}

// contextLine pulls the source line out of a Sentry frame's context, which is
// either [[lineNo, "code"], ...] or {"lineNo": [..]} across versions.
func contextLine(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var rows [][]json.RawMessage
	if json.Unmarshal(raw, &rows) == nil {
		for _, row := range rows {
			if len(row) != 2 {
				continue
			}
			line, err := rawFloat(row[0])
			if err != nil {
				continue
			}
			if int(line) == 0 {
				continue
			}
			return rawString(row[1])
		}
	}
	return ""
}

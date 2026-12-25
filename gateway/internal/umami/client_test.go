package umami

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTripFunc serves canned responses without touching the network, so the
// tests prove the client stays on the pinned endpoint and sends the key only in
// the Authorization header.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonReply(status int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := (Config{APIHost: "https://analytics.example.com/api"}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return cfg
}

const websiteID = "11111111-2222-3333-4444-555555555555"

func TestVerifyReadsAccount(t *testing.T) {
	var path, header string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path, header = r.URL.Path, r.Header.Get("Authorization")
		return jsonReply(200, `{"id":"u1","username":"ops","role":"admin"}`)(r)
	})}
	acct, err := Verify(context.Background(), client, testConfig(t), "umami_key")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if acct.Username != "ops" || acct.ID != "u1" {
		t.Fatalf("unexpected account: %+v", acct)
	}
	if path != "/api/me" {
		t.Fatalf("unexpected path %q", path)
	}
	if header != "Bearer umami_key" {
		t.Fatalf("Authorization header was %q", header)
	}
}

func TestVerifyFallsBackToWebsites(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.URL.Path == "/api/me" {
			return jsonReply(404, `{"message":"not found"}`)(r)
		}
		return jsonReply(200, `{"count":0,"data":[]}`)(r)
	})}
	if _, err := Verify(context.Background(), client, testConfig(t), "umami_key"); err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if calls != 2 {
		t.Fatalf("want 2 calls, got %d", calls)
	}
}

func TestGetWebsiteNotFound(t *testing.T) {
	client := &http.Client{Transport: jsonReply(404, `{"message":"not found"}`)}
	_, err := GetWebsite(context.Background(), client, testConfig(t), "umami_key", websiteID)
	if !IsNotFound(err) {
		t.Fatalf("want IsNotFound, got %v", err)
	}
}

// Umami answers 200 with a body of null (or {}) for an unknown website id, so
// the record is empty rather than an HTTP error. The client must map that to
// ErrNotFound; otherwise a find-or-create reads it as an existing website.
func TestGetWebsiteMissingBodyIsNotFound(t *testing.T) {
	for _, body := range []string{`null`, `{}`} {
		client := &http.Client{Transport: jsonReply(200, body)}
		_, err := GetWebsite(context.Background(), client, testConfig(t), "umami_key", websiteID)
		if !IsNotFound(err) {
			t.Fatalf("body %s: want IsNotFound, got %v", body, err)
		}
	}
}

func TestGetLinkMissingBodyIsNotFound(t *testing.T) {
	client := &http.Client{Transport: jsonReply(200, `null`)}
	_, err := GetLink(context.Background(), client, testConfig(t), "umami_key", websiteID)
	if !IsNotFound(err) {
		t.Fatalf("want IsNotFound, got %v", err)
	}
}

func TestCreateWebsiteSendsPinnedID(t *testing.T) {
	var body string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		return jsonReply(200, `{"id":"`+websiteID+`","name":"App","domain":"app.example.com"}`)(r)
	})}
	website, err := CreateWebsite(context.Background(), client, testConfig(t), "umami_key", WebsiteInput{
		ID: websiteID, Name: "App", Domain: "app.example.com", ShareID: "share-1",
	})
	if err != nil {
		t.Fatalf("CreateWebsite: %v", err)
	}
	if website.ID != websiteID {
		t.Fatalf("unexpected website: %+v", website)
	}
	for _, want := range []string{`"id":"` + websiteID + `"`, `"name":"App"`, `"domain":"app.example.com"`, `"shareId":"share-1"`} {
		if !strings.Contains(body, want) {
			t.Fatalf("request body %s does not contain %s", body, want)
		}
	}
}

func TestIsIDInUse(t *testing.T) {
	client := &http.Client{Transport: jsonReply(400, `{"message":"ID already in use."}`)}
	_, err := CreateWebsite(context.Background(), client, testConfig(t), "umami_key", WebsiteInput{
		ID: websiteID, Name: "App", Domain: "app.example.com",
	})
	if !IsIDInUse(err) {
		t.Fatalf("want IsIDInUse, got %v", err)
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != 400 {
		t.Fatalf("want an APIError with status 400, got %v", err)
	}
}

func TestErrorRedactsKey(t *testing.T) {
	client := &http.Client{Transport: jsonReply(401, `{"message":"bad key umami_key"}`)}
	_, err := GetAccount(context.Background(), client, testConfig(t), "umami_key")
	if err == nil || strings.Contains(err.Error(), "umami_key") {
		t.Fatalf("key was not redacted: %v", err)
	}
}

// Umami nests the message: {"error":{"message":"Unauthorized",...}}. The flat
// shape was parsed, the nested one was not, so a real 401 lost its message and
// read as a generic rejection. The nested message must survive.
func TestErrorReadsNestedUmamiShape(t *testing.T) {
	client := &http.Client{Transport: jsonReply(401, `{"error":{"message":"Unauthorized","code":"unauthorized","status":401}}`)}
	_, err := GetAccount(context.Background(), client, testConfig(t), "umami_key")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != http.StatusUnauthorized || apiErr.Message != "Unauthorized" {
		t.Fatalf("err = %v", err)
	}
}

func TestListWebsitesBoundsQuery(t *testing.T) {
	var query string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		query = r.URL.RawQuery
		return jsonReply(200, `{"count":1,"data":[{"id":"`+websiteID+`","name":"App","domain":"app.example.com"}]}`)(r)
	})}
	list, err := ListWebsites(context.Background(), client, testConfig(t), "umami_key", WebsiteQuery{Page: 2, PageSize: 10, Search: "app", IncludeTeams: true})
	if err != nil {
		t.Fatalf("ListWebsites: %v", err)
	}
	if list.Count != 1 || len(list.Data) != 1 || list.Data[0].ID != websiteID {
		t.Fatalf("unexpected list: %+v", list)
	}
	for _, want := range []string{"page=2", "pageSize=10", "search=app", "includeTeams=true"} {
		if !strings.Contains(query, want) {
			t.Fatalf("query %q does not contain %s", query, want)
		}
	}
}

func TestStatsAndMetrics(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/stats"):
			return jsonReply(200, `{"pageviews":10,"visitors":4,"visits":5,"bounces":1,"totaltime":120}`)(r)
		case strings.HasSuffix(r.URL.Path, "/metrics"):
			return jsonReply(200, `[{"x":"/","y":3}]`)(r)
		}
		return jsonReply(404, `{}`)(r)
	})}
	stats, err := GetStats(context.Background(), client, testConfig(t), "umami_key", websiteID, Range{Period: "7d"})
	if err != nil {
		t.Fatalf("GetStats: %v", err)
	}
	if stats.Pageviews != 10 || stats.Visitors != 4 {
		t.Fatalf("unexpected stats: %+v", stats)
	}
	metrics, err := GetMetrics(context.Background(), client, testConfig(t), "umami_key", websiteID, "path", Range{Period: "7d"}, 10)
	if err != nil {
		t.Fatalf("GetMetrics: %v", err)
	}
	if len(metrics) != 1 || metrics[0].X != "/" {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
}

package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/store"
	"piso/gateway/internal/umami"
)

func umamiStore(t *testing.T, workers []string, gatewayOnly bool) *store.Store {
	t.Helper()
	st := activityStore(t)
	cfg, err := (umami.Config{APIHost: "https://analytics.example.com/api"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(store.SecretRec{
		ID: "conn", Kind: umami.Kind, Umami: &cfg, Value: "umami_key",
		Workers: workers, GatewayOnly: gatewayOnly, AllowedHosts: []string{"analytics.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func umamiTransport(t *testing.T, bodies map[string]string, seen *[]string) *http.Client {
	t.Helper()
	return &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		*seen = append(*seen, r.Method+" "+r.URL.Path)
		if got := r.Header.Get("Authorization"); got != "Bearer umami_key" {
			t.Fatalf("authorization header = %q", got)
		}
		body, ok := bodies[r.URL.Path]
		if !ok {
			return &http.Response{StatusCode: 404, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(`{"message":"not found"}`))}, nil
		}
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
}

func TestUmamiToolSurfaceIsReadOnly(t *testing.T) {
	h := New(umamiStore(t, []string{"demo"}, true), nil, t.TempDir())
	for _, name := range []string{
		"umami_websites_list", "umami_website_get", "umami_website_stats",
		"umami_website_pageviews", "umami_website_metrics", "umami_website_active",
		"umami_website_daterange", "umami_account_get",
	} {
		tool, ok := h.tools[name]
		if !ok {
			t.Fatalf("%s not registered", name)
		}
		if tool.Write {
			t.Fatalf("%s is registered as a write tool", name)
		}
	}
}

const umamiTestWebsiteID = "11111111-2222-3333-4444-555555555555"

func TestUmamiWebsitesListAndGet(t *testing.T) {
	h := New(umamiStore(t, []string{"demo"}, true), nil, t.TempDir())
	var seen []string
	h.UmamiHTTPClient = umamiTransport(t, map[string]string{
		"/api/websites":                       `{"count":1,"data":[{"id":"` + umamiTestWebsiteID + `","name":"App","domain":"app.example.com"}]}`,
		"/api/websites/" + umamiTestWebsiteID: `{"id":"` + umamiTestWebsiteID + `","name":"App","domain":"app.example.com","shareId":"share-1"}`,
	}, &seen)
	worker := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	result, rpcErr := h.tools["umami_websites_list"].Call(worker, json.RawMessage(`{}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(UmamiWebsiteListing)
	if !listing.Complete || len(listing.Connections) != 1 || len(listing.Connections[0].Websites) != 1 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	if listing.Connections[0].Websites[0].ID != umamiTestWebsiteID {
		t.Fatalf("unexpected website: %+v", listing.Connections[0].Websites[0])
	}

	result, rpcErr = h.tools["umami_website_get"].Call(worker, json.RawMessage(`{"websiteId":"`+umamiTestWebsiteID+`"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	detail := result.(map[string]any)
	website, ok := detail["website"].(umami.Website)
	if !ok || website.ID != umamiTestWebsiteID || website.ShareID != "share-1" {
		t.Fatalf("unexpected website: %+v", detail)
	}
	if len(seen) != 2 {
		t.Fatalf("unexpected calls: %v", seen)
	}
}

func TestUmamiStatsRequiresTypeForMetrics(t *testing.T) {
	h := New(umamiStore(t, []string{"demo"}, true), nil, t.TempDir())
	var seen []string
	h.UmamiHTTPClient = umamiTransport(t, map[string]string{
		"/api/websites/" + umamiTestWebsiteID + "/stats":   `{"pageviews":10,"visitors":4,"visits":5,"bounces":1,"totaltime":120}`,
		"/api/websites/" + umamiTestWebsiteID + "/metrics": `[{"x":"/","y":3}]`,
	}, &seen)
	worker := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}

	result, rpcErr := h.tools["umami_website_stats"].Call(worker, json.RawMessage(`{"websiteId":"`+umamiTestWebsiteID+`","period":"7d"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	stats := result.(map[string]any)["stats"].(umami.Stats)
	if stats.Pageviews != 10 {
		t.Fatalf("unexpected stats: %+v", stats)
	}

	if _, rpcErr := h.tools["umami_website_metrics"].Call(worker, json.RawMessage(`{"websiteId":"`+umamiTestWebsiteID+`"}`)); rpcErr == nil {
		t.Fatal("want an error when type is missing")
	}

	result, rpcErr = h.tools["umami_website_metrics"].Call(worker, json.RawMessage(`{"websiteId":"`+umamiTestWebsiteID+`","type":"path","period":"7d","limit":10}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	metrics := result.(map[string]any)["metrics"].([]umami.Metric)
	if len(metrics) != 1 || metrics[0].X != "/" {
		t.Fatalf("unexpected metrics: %+v", metrics)
	}
}

func TestUmamiRejectsUnknownArguments(t *testing.T) {
	h := New(umamiStore(t, []string{"demo"}, true), nil, t.TempDir())
	worker := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	if _, rpcErr := h.tools["umami_websites_list"].Call(worker, json.RawMessage(`{"bogus":1}`)); rpcErr == nil {
		t.Fatal("want an error for an unknown argument")
	}
}

func TestUmamiInternetDisabled(t *testing.T) {
	h := New(umamiStore(t, []string{"demo"}, true), nil, t.TempDir())
	worker := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo", InternetDisabled: true}
	if _, rpcErr := h.tools["umami_websites_list"].Call(worker, json.RawMessage(`{}`)); rpcErr == nil {
		t.Fatal("want an error when internet is disabled")
	}
}

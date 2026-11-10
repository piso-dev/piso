package server

import (
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/store"
)

type pricingTransport func(*http.Request) (*http.Response, error)

func (f pricingTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

const pricingBase = "https://openrouter.ai/api/v1"

func TestProviderCatalogPricing(t *testing.T) {
	s := &Server{HTTP: &http.Client{Transport: pricingTransport(func(r *http.Request) (*http.Response, error) {
		if r.URL.String() != pricingBase+"/models" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("wrong catalog request")
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"model","pricing":{"prompt":"0.000002","completion":"0.000006","input_cache_read":"0.0000002"}},{"id":"free","pricing":{"prompt":"0","completion":"0"}},{"id":"unknown"}]}`))}, nil
	})}}
	ids, prices, err := s.providerCatalog(context.Background(), "test-key", pricingBase)
	if err != nil || len(ids) != 3 || len(prices) != 2 {
		t.Fatalf("%v %v %v", ids, prices, err)
	}
	if prices[0].Input != 2 || prices[0].Output != 6 || math.Abs(*prices[0].CacheRead-.2) > 1e-12 || prices[0].Source != "openrouter" || prices[0].FetchedAt == 0 {
		t.Fatalf("bad conversion %+v", prices[0])
	}
	if prices[1].Input != 0 {
		t.Fatal("free should be explicit zero")
	}
	for _, base := range []string{"https://api.aimlapi.com/v1", "https://openrouter.ai.evil.test/api/v1", "http://openrouter.ai/api/v1"} {
		if automaticPricing(base) {
			t.Fatalf("unexpected adapter %s", base)
		}
	}
	for _, raw := range []string{`null`, `"NaN"`, `"-1"`, `"Inf"`, `"1e309"`, `"oops"`} {
		if catalogRate(json.RawMessage(raw)) != nil {
			t.Errorf("accepted %s", raw)
		}
	}
	var fields map[string]json.RawMessage
	_ = json.Unmarshal([]byte(`{"prompt":"0","completion":"0","web_search":"0.01"}`), &fields)
	p := openRouterPrice(pricingBase, "search", fields)
	u := store.RequestUsage{Status: "unknown", Price: p}
	u.Estimate()
	if !p.Incomplete || u.CostUSD != nil {
		t.Fatal("extra charges treated as free")
	}
}

func TestBackgroundPricingRefresh(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "state"), filepath.Join(dir, "log"), "", filepath.Join(dir, "activities"), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.AddSecret(store.SecretRec{ID: "key", Placeholder: "piso_test", Value: "test"}); err != nil {
		t.Fatal(err)
	}
	if err := st.UpsertPiProvider(store.PiProviderRec{ID: "piso-test", BaseURL: pricingBase, SecretID: "key"}); err != nil {
		t.Fatal(err)
	}
	calls := 0
	s := &Server{Store: st, HTTP: &http.Client{Transport: pricingTransport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"data":[{"id":"m","pricing":{"prompt":"0.000002","completion":"0.000006"}}]}`))}, nil
	})}}
	s.refreshDueProviderPrices(context.Background())
	s.refreshDueProviderPrices(context.Background())
	if calls != 1 || st.UsagePrice(pricingBase, "m") == nil {
		t.Fatalf("startup refresh/cooldown calls=%d", calls)
	}
	state := st.UsageCatalog(pricingBase)
	state.CheckedAt = time.Now().Add(-25 * time.Hour).UnixMilli()
	state.FetchedAt = state.CheckedAt
	if err := st.SaveUsageCatalog(state, nil); err != nil {
		t.Fatal(err)
	}
	s.refreshDueProviderPrices(context.Background())
	if calls != 2 {
		t.Fatal("daily refresh skipped")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	s.RunProviderPricing(ctx)
	if calls != 2 {
		t.Fatal("cancelled refresh ran")
	}
}

func TestProviderPricingAPIAndCache(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "state"), filepath.Join(dir, "log"), "", filepath.Join(dir, "activity"), 5)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.UpsertPiProvider(store.PiProviderRec{ID: "piso-test", BaseURL: pricingBase}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	initial := store.UsagePrice{Provider: pricingBase, Model: "m", Input: 2, Output: 6, Source: "openrouter", FetchedAt: now}
	state := store.UsageCatalogState{Provider: pricingBase, CheckedAt: now, FetchedAt: now}
	if err := st.SaveUsageCatalog(state, []store.UsagePrice{initial}); err != nil {
		t.Fatal(err)
	}
	snapshot := st.UsagePrice(pricingBase, "m")
	s := &Server{Store: st}
	request := func(method, body string) *httptest.ResponseRecorder {
		t.Helper()
		w := httptest.NewRecorder()
		s.handleProviderPricing(w, httptest.NewRequest(method, "/api/v1/pi-provider/pricing?id=piso-test", strings.NewReader(body)))
		if w.Code != 200 {
			t.Fatalf("%d: %s", w.Code, w.Body.String())
		}
		return w
	}
	w := httptest.NewRecorder()
	s.handleProviderPricing(w, httptest.NewRequest("PUT", "/api/v1/pi-provider/pricing?id=piso-test", strings.NewReader(`{"model":"m"}`)))
	if w.Code != 400 {
		t.Fatal("missing rates accepted as free")
	}
	request("PUT", `{"model":"m","input":9,"output":12,"provider":"https://other.test/v1"}`)
	if p := st.UsagePrice(pricingBase, "m"); p.Input != 9 || p.Source != "manual" {
		t.Fatalf("override %+v", p)
	}
	if st.UsagePrice("https://other.test/v1", "m") != nil {
		t.Fatal("client changed provider binding")
	}
	initial.Input = 3
	if err := st.SaveUsageCatalog(state, []store.UsagePrice{initial}); err != nil {
		t.Fatal(err)
	}
	if st.UsagePrice(pricingBase, "m").Input != 9 {
		t.Fatal("refresh erased override")
	}
	request("DELETE", `{"model":"m"}`)
	if st.UsagePrice(pricingBase, "m").Input != 3 || snapshot.Input != 2 {
		t.Fatal("reset or snapshot failed")
	}
	state.Error = "catalog unavailable"
	if err := st.SaveUsageCatalog(state, nil); err != nil {
		t.Fatal(err)
	}
	if p := st.UsagePrice(pricingBase, "m"); p.Input != 3 || !p.Stale {
		t.Fatalf("failed refresh lost cache %+v", p)
	}
	if !strings.Contains(request("GET", "").Body.String(), "catalog unavailable") {
		t.Fatal("missing error")
	}
	// A recent failed attempt must not trigger another network request.
	s.HTTP = &http.Client{Transport: pricingTransport(func(*http.Request) (*http.Response, error) { t.Fatal("retried before cooldown"); return nil, nil })}
	s.refreshDueProviderPrices(context.Background())
	state.Error = ""
	if err := st.SaveUsageCatalog(state, nil); err != nil {
		t.Fatal(err)
	}
	if st.UsagePrice(pricingBase, "m") != nil {
		t.Fatal("successful removal kept obsolete rate")
	}
}

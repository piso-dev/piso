package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/store"
)

func TestUsageAPI(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), "", filepath.Join(dir, "activities.db"), 5)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	s := &Server{Store: st}
	if err := st.SetUsagePrice(store.UsagePrice{Provider: "https://api.example.test/v1", Model: "m", Input: 2, Output: 6}); err != nil {
		t.Fatal(err)
	}
	cost := .25
	if err := st.SaveUsage(store.RequestUsage{RequestID: "r1", Worker: "demo", Provider: "https://api.example.test/v1", Model: "m", StartedAt: 1000, CostUSD: &cost, Status: "estimated"}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.handleUsage(rec, httptest.NewRequest(http.MethodGet, "/api/v1/usage?from=0&to=2000&worker=demo", nil))
	if rec.Code != 200 {
		t.Fatalf("usage: %d %s", rec.Code, rec.Body.String())
	}
	var got struct{ Totals []store.UsageTotal }
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Totals) != 1 || got.Totals[0].CostUSD != .25 {
		t.Fatalf("totals %+v", got.Totals)
	}

	rec = httptest.NewRecorder()
	s.handleUsage(rec, httptest.NewRequest(http.MethodGet, "/api/v1/usage?from=bad&to=2000", nil))
	if rec.Code != 400 {
		t.Fatalf("bad range: %d", rec.Code)
	}
	rec = httptest.NewRecorder()
	s.handleUsage(rec, httptest.NewRequest(http.MethodGet, "/api/v1/usage?from=2000&to=1000", nil))
	if rec.Code != 400 {
		t.Fatalf("inverted range: %d", rec.Code)
	}

	body := `{"provider":" https://api.example.test/v1/ ","model":"m","input":3,"output":9,"cacheRead":0.3}`
	rec = httptest.NewRecorder()
	s.handleUsagePrices(rec, httptest.NewRequest(http.MethodPut, "/api/v1/usage/prices", strings.NewReader(body)))
	if rec.Code != 200 {
		t.Fatalf("price put: %d %s", rec.Code, rec.Body.String())
	}
	p := st.UsagePrice("https://api.example.test/v1", "m")
	if p == nil || p.Input != 3 || p.CacheRead == nil || *p.CacheRead != .3 {
		t.Fatalf("price %+v", p)
	}

	rec = httptest.NewRecorder()
	s.handleUsagePrices(rec, httptest.NewRequest(http.MethodGet, "/api/v1/usage/prices", nil))
	if rec.Code != 200 {
		t.Fatalf("price get: %d", rec.Code)
	}
}

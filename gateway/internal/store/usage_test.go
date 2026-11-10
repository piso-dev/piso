package store

import (
	"path/filepath"
	"testing"
)

func TestNormalizeProviderKey(t *testing.T) {
	for raw, want := range map[string]string{
		" https://api.example.test/v1/ ": "https://api.example.test/v1",
		"HTTPS://API.Example.COM/v1":     "https://api.example.com/v1",
		"https://API.example.com":        "https://api.example.com",
		"https://api.example.com/v1?x=1": "https://api.example.com/v1?x=1",
		"https://api.example.com/#frag":  "https://api.example.com/#frag",
	} {
		if got := NormalizeProviderKey(raw); got != want {
			t.Errorf("NormalizeProviderKey(%q) = %q, want %q", raw, got, want)
		}
	}
}

// A price written under a hand-typed key must be readable under its canonical
// form and under the same raw form; otherwise the dashboard saves a price the
// proxy then never finds.
func TestUsagePriceKeyRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), "", filepath.Join(dir, "activities.db"), 1)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetUsagePrice(UsagePrice{Provider: " https://api.example.test/v1/ ", Model: " m ", Input: 2, Output: 6}); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"https://api.example.test/v1", " https://api.example.test/v1/ "} {
		if p := st.UsagePrice(key, "m"); p == nil || p.Input != 2 {
			t.Errorf("UsagePrice(%q) = %+v, want stored price", key, p)
		}
	}
	if p := st.UsagePrice("https://api.example.test/v1", "m"); p.Model != "m" {
		t.Errorf("model not trimmed: %q", p.Model)
	}
}
func TestUsagePersistenceBoundariesAndDedup(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		t.Helper()
		s, e := New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), "", filepath.Join(dir, "activities.db"), 1)
		if e != nil {
			t.Fatal(e)
		}
		return s
	}
	s := open()
	cost := .5
	for _, u := range []RequestUsage{
		{RequestID: "a", Worker: "one", Provider: "p", Model: "m", StartedAt: 100, CostUSD: &cost, Status: "reported"},
		{RequestID: "b", Worker: "one", Provider: "p", Model: "m", StartedAt: 200, Status: "unknown"},
		{RequestID: "c", Worker: "two", Provider: "p", Model: "n", StartedAt: 150, Status: "pending"},
	} {
		if e := s.SaveUsage(u); e != nil {
			t.Fatal(e)
		}
		if e := s.SaveUsage(u); e != nil {
			t.Fatal(e)
		}
	}
	totals, e := s.UsageTotals(100, 200, "one", "", "", "", "")
	if e != nil {
		t.Fatal(e)
	}
	if len(totals) != 1 || totals[0].Requests != 1 || totals[0].CostUSD != .5 {
		t.Fatalf("boundary/dedup %+v", totals)
	}
	if e := s.SetUsagePrice(UsagePrice{Provider: "p", Model: "m", Input: 2, Output: 3}); e != nil {
		t.Fatal(e)
	}
	s.Close()
	s = open()
	defer s.Close()
	totals, e = s.UsageTotals(0, 300, "", "", "", "", "")
	if e != nil {
		t.Fatal(e)
	}
	if len(totals) != 2 || totals[0].Requests != 2 || totals[0].Unknown != 1 || totals[1].Unknown != 1 || totals[1].Pending != 0 {
		t.Fatalf("restart totals %+v", totals)
	}
	if s.UsagePrice("p", "m") == nil {
		t.Fatal("price lost")
	}
	totals, e = s.UsageTotals(0, 300, "", "p", "n", "", "")
	if e != nil || len(totals) != 1 || totals[0].Worker != "two" {
		t.Fatalf("filter %+v %v", totals, e)
	}
}

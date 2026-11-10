package store

import (
	"path/filepath"
	"testing"
	"time"
)

func TestUsageCatalogPersistsWithoutChangingSnapshots(t *testing.T) {
	dir := t.TempDir()
	open := func() *Store {
		t.Helper()
		s, err := New(filepath.Join(dir, "state"), filepath.Join(dir, "log"), "", filepath.Join(dir, "activity"), 1)
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	s := open()
	base := "https://openrouter.ai/api/v1"
	now := time.Now().UnixMilli()
	state := UsageCatalogState{Provider: base, CheckedAt: now, FetchedAt: now}
	price := UsagePrice{Provider: base, Model: "m", Input: 2, Output: 6, Source: "openrouter", FetchedAt: now}
	if err := s.SaveUsageCatalog(state, []UsagePrice{price}); err != nil {
		t.Fatal(err)
	}
	u := RequestUsage{RequestID: "r", Worker: "w", Provider: base, Model: "m", StartedAt: now, Input: 1000, Output: 500, Status: "unknown", Price: s.UsagePrice(base, "m")}
	u.Estimate()
	if err := s.SaveUsage(u); err != nil {
		t.Fatal(err)
	}
	price.Input = 10
	if err := s.SaveUsageCatalog(state, []UsagePrice{price}); err != nil {
		t.Fatal(err)
	}
	s.Close()
	s = open()
	defer s.Close()
	if p := s.UsagePrice(base, "m"); p == nil || p.Input != 10 || p.Source != "openrouter" {
		t.Fatalf("lost catalog %+v", p)
	}
	if got := s.UsageCatalog(base); got.FetchedAt != now {
		t.Fatalf("lost metadata %+v", got)
	}
	totals, err := s.UsageTotals(now, now+1, "w", "", "", "", "")
	if err != nil || len(totals) != 1 || totals[0].CostUSD != .005 {
		t.Fatalf("historical cost changed: %+v %v", totals, err)
	}
	if u.Price.Input != 2 {
		t.Fatal("snapshot changed")
	}
	if s.UsagePrice("https://other.example/v1", "m") != nil {
		t.Fatal("price crossed provider boundary")
	}
}

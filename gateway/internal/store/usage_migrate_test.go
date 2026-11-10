package store

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"
)

// A gateway that predates attribution has a request_usage table with eight
// columns and no project/branch/git_commit. Opening it must add the columns in
// place and keep the existing rows, not fail or silently drop the upgrade.
func TestUsageAttributionMigration(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "activities.db")
	db, err := sql.Open("sqlite", "file:"+path)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`CREATE TABLE request_usage (
		request_id TEXT PRIMARY KEY, worker TEXT NOT NULL, provider TEXT NOT NULL,
		model TEXT NOT NULL, started_at INTEGER NOT NULL, cost_usd REAL,
		status TEXT NOT NULL, detail TEXT NOT NULL)`); err != nil {
		t.Fatal(err)
	}
	// An old row written before the columns existed, cost already billed.
	if _, err := db.Exec(`INSERT INTO request_usage VALUES('old','w','p','m',1,0.25,'reported','{}')`); err != nil {
		t.Fatal(err)
	}
	db.Close()

	s, err := New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), "", path, 5)
	if err != nil {
		t.Fatalf("open migrated store: %v", err)
	}
	defer s.Close()
	// The pre-existing row survives and reads as unknown attribution, not error.
	totals, err := s.UsageTotals(0, 2, "", "", "", "", "")
	if err != nil || len(totals) != 1 || totals[0].CostUSD != 0.25 {
		t.Fatalf("old row lost after migration: %+v %v", totals, err)
	}
	// New writes can carry attribution and be filtered by it.
	now := time.Now().UnixMilli()
	if err := s.SaveUsage(RequestUsage{RequestID: "new", Worker: "w", Project: "api", Branch: "main", Commit: "abc", Provider: "p", Model: "m", StartedAt: now, Status: "reported"}); err != nil {
		t.Fatal(err)
	}
	totals, err = s.UsageTotals(0, now+1, "", "", "", "api", "main")
	if err != nil || len(totals) != 1 {
		t.Fatalf("attribution filter after migration: %+v %v", totals, err)
	}
}

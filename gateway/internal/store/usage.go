package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"strings"
	"time"
)

// Prices are USD per million tokens. Input excludes cache reads/writes.
// A nil cache rate means unknown, not free.
type UsagePrice struct {
	Provider   string   `json:"provider"`
	Model      string   `json:"model"`
	Input      float64  `json:"input"`
	Output     float64  `json:"output"`
	CacheRead  *float64 `json:"cacheRead,omitempty"`
	CacheWrite *float64 `json:"cacheWrite,omitempty"`
	Source     string   `json:"source,omitempty"`
	FetchedAt  int64    `json:"fetchedAt,omitempty"`
	Incomplete bool     `json:"incomplete,omitempty"` // catalog advertises charges we cannot quantify
	Stale      bool     `json:"stale,omitempty"`
}

type RequestUsage struct {
	RequestID string `json:"requestId"`
	Worker    string `json:"worker"`
	// Project/Branch/Commit are the origin worker's git context at request time
	// (a snapshot, like the request-log labels). Empty means unknown; they are
	// never guessed later from a worker's current checkout.
	Project    string      `json:"project,omitempty"`
	Branch     string      `json:"branch,omitempty"`
	Commit     string      `json:"commit,omitempty"`
	Provider   string      `json:"provider"`
	Model      string      `json:"model"`
	StartedAt  int64       `json:"startedAt"`
	Input      int64       `json:"input"`
	Output     int64       `json:"output"`
	CacheRead  int64       `json:"cacheRead"`
	CacheWrite int64       `json:"cacheWrite"`
	CostUSD    *float64    `json:"costUsd"`
	Status     string      `json:"status"` // pending, unknown, reported, estimated
	Price      *UsagePrice `json:"price,omitempty"`
}

type UsageTotal struct {
	Worker    string  `json:"worker"`
	Provider  string  `json:"provider"`
	Model     string  `json:"model"`
	CostUSD   float64 `json:"costUsd"`
	Requests  int64   `json:"requests"`
	Unknown   int64   `json:"unknown"`
	Pending   int64   `json:"pending"`
	Estimated int64   `json:"estimated"`
}

const usageSchema = `
CREATE TABLE IF NOT EXISTS request_usage (
 request_id TEXT PRIMARY KEY, worker TEXT NOT NULL, provider TEXT NOT NULL,
 model TEXT NOT NULL, started_at INTEGER NOT NULL, cost_usd REAL,
 status TEXT NOT NULL, detail TEXT NOT NULL,
 project TEXT NOT NULL DEFAULT '', branch TEXT NOT NULL DEFAULT '', git_commit TEXT NOT NULL DEFAULT ''
);
CREATE INDEX IF NOT EXISTS usage_worker_time ON request_usage(worker, started_at);
CREATE INDEX IF NOT EXISTS usage_time ON request_usage(started_at);
CREATE TABLE IF NOT EXISTS usage_prices (
 provider TEXT NOT NULL, model TEXT NOT NULL, detail TEXT NOT NULL,
 PRIMARY KEY(provider, model)
);
CREATE TABLE IF NOT EXISTS usage_catalog_prices (
 provider TEXT NOT NULL, model TEXT NOT NULL, detail TEXT NOT NULL,
 PRIMARY KEY(provider, model)
);
CREATE TABLE IF NOT EXISTS usage_catalogs (
 provider TEXT PRIMARY KEY, detail TEXT NOT NULL
);
`

// usageMigrations add columns an existing request_usage table predates.
// CREATE TABLE IF NOT EXISTS cannot add them, so each is applied only when
// PRAGMA table_info says it is missing (the same idempotent pattern as the
// activities table).
var usageMigrations = []struct{ column, ddl string }{
	{"project", `ALTER TABLE request_usage ADD COLUMN project TEXT NOT NULL DEFAULT ''`},
	{"branch", `ALTER TABLE request_usage ADD COLUMN branch TEXT NOT NULL DEFAULT ''`},
	{"git_commit", `ALTER TABLE request_usage ADD COLUMN git_commit TEXT NOT NULL DEFAULT ''`},
}

func (s *Store) applyUsageMigrations() error {
	rows, err := s.activitiesDB.Query(`PRAGMA table_info(request_usage)`)
	if err != nil {
		return err
	}
	present := map[string]bool{}
	for rows.Next() {
		var (
			cid, notnull, pk int
			name, typ        string
			dflt             any
		)
		if err := rows.Scan(&cid, &name, &typ, &notnull, &dflt, &pk); err != nil {
			rows.Close()
			return err
		}
		present[name] = true
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, m := range usageMigrations {
		if present[m.column] {
			continue
		}
		if _, err := s.activitiesDB.Exec(m.ddl); err != nil {
			return fmt.Errorf("usage column %s: %w", m.column, err)
		}
	}
	return nil
}

// usageIndexes are created after the attribution columns are guaranteed to
// exist: an index on a column a pre-upgrade table lacks would fail the open.
const usageIndexes = `
CREATE INDEX IF NOT EXISTS usage_project_time ON request_usage(project, started_at);
`

func (s *Store) initUsage() error {
	if _, err := s.activitiesDB.Exec(usageSchema); err != nil {
		return err
	}
	if err := s.applyUsageMigrations(); err != nil {
		return err
	}
	if _, err := s.activitiesDB.Exec(usageIndexes); err != nil {
		return err
	}
	// A restart interrupted these responses; never leave them pending forever.
	_, err := s.activitiesDB.Exec(`UPDATE request_usage SET status='unknown', detail=json_set(detail,'$.status','unknown') WHERE status='pending'`)
	return err
}

func (s *Store) SaveUsage(u RequestUsage) error {
	if s.activitiesDB == nil {
		return errors.New("usage storage unavailable")
	}
	if u.RequestID == "" {
		return errors.New("request ID required")
	}
	b, err := json.Marshal(u)
	if err != nil {
		return err
	}
	_, err = s.activitiesDB.Exec(`INSERT INTO request_usage(request_id,worker,provider,model,started_at,cost_usd,status,detail,project,branch,git_commit)
 VALUES(?,?,?,?,?,?,?,?,?,?,?)
 ON CONFLICT(request_id) DO UPDATE SET model=excluded.model,cost_usd=excluded.cost_usd,status=excluded.status,detail=excluded.detail,project=excluded.project,branch=excluded.branch,git_commit=excluded.git_commit`,
		u.RequestID, u.Worker, u.Provider, u.Model, u.StartedAt, u.CostUSD, u.Status, string(b), u.Project, u.Branch, u.Commit)
	if err != nil {
		return err
	}
	// Update the existing log row; SSE consumers replace by record ID.
	s.mu.Lock()
	var updated *Record
	for i := range s.records {
		if s.records[i].RequestID == u.RequestID {
			s.records[i].Usage = &u
			r := s.records[i]
			updated = &r
			break
		}
	}
	s.mu.Unlock()
	if updated != nil {
		s.broadcast(*updated)
	}
	return nil
}

func (s *Store) UsageTotals(from, to int64, worker, provider, model, project, branch string) ([]UsageTotal, error) {
	if s.activitiesDB == nil {
		return nil, errors.New("usage storage unavailable")
	}
	q := `SELECT worker,provider,model,COALESCE(SUM(cost_usd),0),COUNT(*),
 SUM(status='unknown'),SUM(status='pending'),SUM(status='estimated')
 FROM request_usage WHERE started_at>=? AND started_at<?`
	args := []any{from, to}
	for _, f := range []struct{ k, v string }{{"worker", worker}, {"provider", provider}, {"model", model}, {"project", project}, {"branch", branch}} {
		if f.v != "" {
			q += " AND " + f.k + "=?"
			args = append(args, f.v)
		}
	}
	q += " GROUP BY worker,provider,model ORDER BY worker,provider,model"
	rows, err := s.activitiesDB.Query(q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsageTotal{}
	for rows.Next() {
		var t UsageTotal
		if err := rows.Scan(&t.Worker, &t.Provider, &t.Model, &t.CostUSD, &t.Requests, &t.Unknown, &t.Pending, &t.Estimated); err != nil {
			return nil, err
		}
		out = append(out, t)
	}
	return out, rows.Err()
}

func (s *Store) UsagePrices() ([]UsagePrice, error) {
	if s.activitiesDB == nil {
		return nil, errors.New("usage storage unavailable")
	}
	rows, err := s.activitiesDB.Query(`SELECT detail FROM usage_prices ORDER BY provider,model`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []UsagePrice{}
	for rows.Next() {
		var b string
		var p UsagePrice
		if err := rows.Scan(&b); err != nil {
			return nil, err
		}
		if err := json.Unmarshal([]byte(b), &p); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}
func (s *Store) UsagePrice(provider, model string) *UsagePrice {
	if s.activitiesDB == nil {
		return nil
	}
	provider, model = NormalizeProviderKey(provider), strings.TrimSpace(model)
	var b string
	manual := s.activitiesDB.QueryRow(`SELECT detail FROM usage_prices WHERE provider=? AND model=?`, provider, model).Scan(&b) == nil
	if !manual && s.activitiesDB.QueryRow(`SELECT detail FROM usage_catalog_prices WHERE provider=? AND model=?`, provider, model).Scan(&b) != nil {
		return nil
	}
	var p UsagePrice
	if json.Unmarshal([]byte(b), &p) != nil {
		return nil
	}
	if manual {
		p.Source = "manual"
	} else {
		state := s.UsageCatalog(provider)
		p.Stale = state.Error != "" || time.Now().UnixMilli()-p.FetchedAt > (24*time.Hour).Milliseconds()
	}
	return &p
}

// UsagePrice keys on the provider endpoint prefix. Callers hand-write it
// (dashboard dialog, API), so every write and lookup normalizes: trim space,
// drop a trailing slash, lowercase scheme/host. Without this the same provider
// saves twice under two keys and lookups miss.
func NormalizeProviderKey(provider string) string {
	p := strings.TrimSpace(provider)
	p = strings.TrimSuffix(p, "/")
	if i := strings.Index(p, "://"); i >= 0 {
		scheme := strings.ToLower(p[:i])
		rest := p[i+3:]
		if j := strings.IndexAny(rest, "/?#"); j >= 0 {
			rest = strings.ToLower(rest[:j]) + rest[j:]
		} else {
			rest = strings.ToLower(rest)
		}
		p = scheme + "://" + rest
	}
	return p
}

func (s *Store) SetUsagePrice(p UsagePrice) error {
	if s.activitiesDB == nil {
		return errors.New("usage storage unavailable")
	}
	p.Provider = NormalizeProviderKey(p.Provider)
	p.Model = strings.TrimSpace(p.Model)
	if p.Provider == "" || p.Model == "" || len(p.Provider) > 512 || len(p.Model) > 256 {
		return fmt.Errorf("provider and model required (max 512/256 characters)")
	}
	p.Source, p.FetchedAt, p.Incomplete, p.Stale = "manual", 0, false, false
	for _, v := range []*float64{&p.Input, &p.Output, p.CacheRead, p.CacheWrite} {
		if v != nil && (*v < 0 || math.IsNaN(*v) || math.IsInf(*v, 0)) {
			return errors.New("prices must be finite nonnegative USD per million tokens")
		}
	}
	b, err := json.Marshal(p)
	if err != nil {
		return err
	}
	_, err = s.activitiesDB.Exec(`INSERT INTO usage_prices VALUES(?,?,?) ON CONFLICT(provider,model) DO UPDATE SET detail=excluded.detail`, p.Provider, p.Model, string(b))
	return err
}

func (u *RequestUsage) Estimate() {
	p := u.Price
	if p == nil || p.Incomplete || u.CacheRead > 0 && p.CacheRead == nil || u.CacheWrite > 0 && p.CacheWrite == nil {
		return
	}
	cost := float64(u.Input)*p.Input + float64(u.Output)*p.Output
	if p.CacheRead != nil {
		cost += float64(u.CacheRead) * *p.CacheRead
	}
	if p.CacheWrite != nil {
		cost += float64(u.CacheWrite) * *p.CacheWrite
	}
	cost /= 1e6
	if math.IsInf(cost, 0) || math.IsNaN(cost) {
		return
	}
	u.CostUSD = &cost
	u.Status = "estimated"
}

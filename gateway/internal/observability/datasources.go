package observability

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Grafana's /api/frontend/settings is the discovery endpoint this adapter uses.
// Unlike GET /api/datasources, which needs datasources:read, it carries no
// authorization check beyond being signed in, so a service account with the
// Viewer role can read it. It lists only the datasources that account may
// query, which is exactly the set a tool is allowed to reach.
//
// The lookup stays inside the adapter on purpose. A worker asks for metrics,
// not for a datasource: it has no uid argument to get wrong, cannot name a
// datasource the connection was not wired for, and never sees a uid it could
// reuse elsewhere. An operator who needs to pin the choice still can, with the
// connection's datasource uid.

// Datasource is one entry from the frontend settings payload.
type Datasource struct {
	ID        int64  `json:"id,omitempty"`
	UID       string `json:"uid,omitempty"`
	Type      string `json:"type"`
	Name      string `json:"name"`
	IsDefault bool   `json:"isDefault"`
}

// Datasource types the tools look for. VictoriaMetrics registers its plugin
// under its own type but answers the Prometheus API, so either type serves a
// metrics query.
const (
	DatasourcePrometheus      = "prometheus"
	DatasourceVictoriaMetrics = "victoriametrics"
	DatasourceLoki            = "loki"
)

// DatasourceCacheTTL bounds how long a discovery answer is reused. Short,
// because a datasource added or removed in Grafana should show up quickly, and
// long enough that a burst of queries pays for one round trip rather than one
// per call.
var DatasourceCacheTTL = 5 * time.Minute

type datasourceEntry struct {
	datasources []Datasource
	at          time.Time
}

var datasourceCache = struct {
	mu      sync.Mutex
	entries map[string]datasourceEntry
}{entries: map[string]datasourceEntry{}}

// ResetDatasourceCache drops every cached discovery answer. The connection
// handlers call it when a connection is saved or removed, so a replaced
// credential is never answered from its predecessor's view of Grafana.
func ResetDatasourceCache() {
	datasourceCache.mu.Lock()
	datasourceCache.entries = map[string]datasourceEntry{}
	datasourceCache.mu.Unlock()
}

// cacheKey identifies a credential without keeping the credential itself: the
// same origin plus a hash of the token. Rotating the token therefore starts a
// fresh lookup instead of reusing the old token's answer.
func (s *Session) cacheKey() string {
	sum := sha256.Sum256([]byte(s.token))
	return s.cfg.BaseURL + "|" + hex.EncodeToString(sum[:12])
}

// Datasources returns the datasources this connection may query, from cache
// when a recent answer exists.
func (s *Session) Datasources(ctx context.Context) ([]Datasource, error) {
	key := s.cacheKey()
	now := s.now()
	datasourceCache.mu.Lock()
	entry, cached := datasourceCache.entries[key]
	datasourceCache.mu.Unlock()
	if cached && now.Sub(entry.at) < DatasourceCacheTTL {
		return entry.datasources, nil
	}
	raw, err := s.get(ctx, "/frontend/settings", nil)
	if err != nil {
		return nil, err
	}
	var envelope struct {
		Datasources map[string]Datasource `json:"datasources"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		return nil, s.unexpected("/frontend/settings")
	}
	out := make([]Datasource, 0, len(envelope.Datasources))
	for name, ds := range envelope.Datasources {
		if ds.Name == "" {
			ds.Name = name
		}
		// An entry without a uid cannot be addressed through the proxy, so it
		// is not something a tool could use.
		if ds.UID == "" {
			continue
		}
		out = append(out, ds)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	datasourceCache.mu.Lock()
	datasourceCache.entries[key] = datasourceEntry{datasources: out, at: now}
	datasourceCache.mu.Unlock()
	return out, nil
}

// ResolveDatasourceUID answers which datasource a query should run against.
//
// A uid pinned on the connection wins: it was chosen by an operator and is
// still authorized by Grafana when the query runs. Otherwise the datasource is
// the single one of the wanted types, or the default among them. Two
// unlabelled candidates are refused rather than guessed, because a metrics
// query answered from the wrong datasource is worse than an error.
func (s *Session) ResolveDatasourceUID(ctx context.Context, pinned string, types ...string) (string, error) {
	if uid := strings.TrimSpace(pinned); uid != "" {
		return uid, nil
	}
	datasources, err := s.Datasources(ctx)
	if err != nil {
		return "", err
	}
	var matches []Datasource
	for _, ds := range datasources {
		for _, want := range types {
			if ds.Type == want {
				matches = append(matches, ds)
				break
			}
		}
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no %s datasource is available to this Grafana connection; it can query %s",
			strings.Join(types, " or "), describeDatasources(datasources))
	case 1:
		return matches[0].UID, nil
	}
	for _, ds := range matches {
		if ds.IsDefault {
			return ds.UID, nil
		}
	}
	return "", fmt.Errorf("%d datasources match %s (%s); set the connection's datasource uid to choose one",
		len(matches), strings.Join(types, " or "), describeDatasources(matches))
}

// resolveDatasourceRef rewrites a dashboard datasource reference that is not a
// concrete uid. A dashboard may name a template variable ("${ds_prometheus}")
// or, in older files, a datasource by name; either resolves to the datasource
// of the type the panel already declares. It is best effort: reading a
// dashboard never fails because discovery did, and an unresolved reference is
// handed back exactly as it was found.
func (s *Session) resolveDatasourceRef(ctx context.Context, raw json.RawMessage) json.RawMessage {
	if len(raw) == 0 {
		return raw
	}
	var ref struct {
		Type string `json:"type"`
		UID  string `json:"uid"`
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		// A bare string is a datasource name.
		var name string
		if json.Unmarshal(raw, &name) == nil {
			if ds, ok := s.lookupDatasource(ctx, func(d Datasource) bool { return d.Name == strings.TrimSpace(name) }); ok {
				return marshalRef(ds)
			}
		}
		return raw
	}
	if ref.Type == "" || ref.Type == "datasource" || ref.Type == "mixed" {
		return raw
	}
	if ref.UID != "" && !strings.Contains(ref.UID, "$") {
		return raw
	}
	if ds, ok := s.lookupDatasource(ctx, func(d Datasource) bool { return d.Type == ref.Type }); ok {
		return marshalRef(ds)
	}
	return raw
}

// hasVariableRef reports whether a dashboard datasource reference is anything
// other than a concrete uid: a template variable, a missing uid that names only
// a type, or a legacy datasource name.
func hasVariableRef(raw json.RawMessage) bool {
	if len(raw) == 0 {
		return false
	}
	var ref struct {
		Type string `json:"type"`
		UID  string `json:"uid"`
	}
	if err := json.Unmarshal(raw, &ref); err != nil {
		return true
	}
	if ref.Type == "" || ref.Type == "datasource" || ref.Type == "mixed" {
		return false
	}
	return ref.UID == "" || strings.Contains(ref.UID, "$")
}

// lookupDatasource is the shared best-effort lookup behind variable resolution.
func (s *Session) lookupDatasource(ctx context.Context, match func(Datasource) bool) (Datasource, bool) {
	datasources, err := s.Datasources(ctx)
	if err != nil {
		return Datasource{}, false
	}
	var fallback Datasource
	found := false
	for _, ds := range datasources {
		if !match(ds) {
			continue
		}
		if ds.IsDefault {
			return ds, true
		}
		if !found {
			fallback, found = ds, true
		}
	}
	return fallback, found
}

func marshalRef(ds Datasource) json.RawMessage {
	raw, err := json.Marshal(map[string]string{"type": ds.Type, "uid": ds.UID})
	if err != nil {
		return nil
	}
	return raw
}

func describeDatasources(datasources []Datasource) string {
	if len(datasources) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(datasources))
	for _, ds := range datasources {
		parts = append(parts, fmt.Sprintf("%s (%s)", ds.Name, ds.Type))
	}
	return strings.Join(parts, ", ")
}

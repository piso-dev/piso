package store

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/model"
	"slices"
	"sort"
	"strings"
	"unicode"
)

// PlaceholdersEnvName is the worker-safe env file next to state.json.
const PlaceholdersEnvName = "placeholders.env"

// PlaceholdersEnvPath is $PISO_DATA/placeholders.env given the state file path.
func PlaceholdersEnvPath(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), PlaceholdersEnvName)
}

// DeriveEnvKey derives a POSIX env var name from a human secret name:
// uppercase; keep [A-Z0-9_], map every other rune to '_'; trim edge '_';
// prefix '_' if it would start with a digit. Empty result returns "" so the
// caller can ask for an explicit key.
func DeriveEnvKey(name string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(name) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '_' {
			b.WriteRune(r)
		} else {
			b.WriteByte('_')
		}
	}
	out := strings.Trim(b.String(), "_")
	if out == "" {
		return ""
	}
	if out[0] >= '0' && out[0] <= '9' {
		out = "_" + out
	}
	return out
}

// ValidEnvKey reports a POSIX-ish exported name: [A-Za-z_][A-Za-z0-9_]*.
func ValidEnvKey(key string) bool {
	if key == "" {
		return false
	}
	for i, r := range key {
		if i == 0 {
			if r != '_' && !unicode.IsLetter(r) {
				return false
			}
			continue
		}
		if r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// SecretVisibleToWorker reports whether rec should appear in slug's env file
// and be substitutable for that worker. Empty Workers or a "*" entry means
// all workers (the default). A gateway-qualified entry
// "label@gateway:<id>" grants access only through a user-confirmed secret
// link whose source matches that identity; the linked set includes future
// additions to the source side.
func (s *Store) SecretVisibleToWorker(rec SecretRec, slug string) bool {
	if s == nil {
		return secretMatchesWorker(rec, slug, nil, "")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.secretVisibleLocked(rec, slug)
}

// Secret-scope precedence for one worker. A direct worker grant outranks group
// membership, which outranks a global grant, so the most specific grant wins
// when a worker receives the same environment key more than once.
const (
	secretRankInvisible = -1
	secretRankGlobal    = 0
	secretRankGroup     = 1
	secretRankWorker    = 2
)

// secretWorkerRank is the pure matching and precedence core; acc is the
// caller's resolved identities (Access). It never touches the store, so it is
// safe under the store lock. The result is secretRankInvisible when the secret
// is not visible to the caller.
//
// This is the substitution and env path, so a record that carries no
// worker-facing material (an env key and a placeholder) is not a secret a
// worker can hold.
func secretWorkerRank(rec SecretRec, acc Access) int {
	if rec.ScopeUnresolved || rec.GatewayOnly || rec.Revoked || rec.EnvKey == "" || rec.Placeholder == "" {
		return secretRankInvisible
	}
	return secretScopeRank(rec, acc)
}

// secretScopeRank resolves only worker, group, and global scope. The assigned
// path uses it because a gateway-only credential carries no worker-facing
// material, yet a tool acting for a worker still has to know whether that
// worker may use the connection.
func secretScopeRank(rec SecretRec, acc Access) int {
	rank := secretRankInvisible
	if rec.GroupID != "" && slices.Contains(acc.Groups, rec.GroupID) {
		rank = secretRankGroup
	}
	if len(rec.Workers) == 0 {
		// An empty scope means every worker, unless the row is scoped to a
		// group this caller is not in.
		if rec.GroupID == "" {
			return secretRankGlobal
		}
		return rank
	}
	for _, w := range rec.Workers {
		if w == "" || w == "*" {
			if rank < secretRankGlobal {
				rank = secretRankGlobal
			}
			continue
		}
		for _, slug := range acc.Workers {
			if strings.EqualFold(w, slug) {
				rank = secretRankWorker
			}
		}
		ref, ok := model.ParseWorkerRef(w)
		if !ok {
			continue
		}
		for _, allowed := range acc.Refs {
			if ref.WorkerLabel == allowed.WorkerLabel && ref.GatewayID == allowed.GatewayID {
				rank = secretRankWorker
			}
		}
	}
	return rank
}

func secretMatchesWorker(rec SecretRec, slug string, refs []model.WorkerRef, groupID string) bool {
	acc := Access{Workers: []string{slug}, Refs: refs}
	if groupID != "" {
		acc.Groups = []string{groupID}
	}
	return secretWorkerRank(rec, acc) != secretRankInvisible
}

// secretAssignedMatchesWorker is secretMatchesWorker without the env-material
// gate, for a secret a gateway tool uses on a worker's behalf.
func secretAssignedMatchesWorker(rec SecretRec, slug string, refs []model.WorkerRef, groupID string) bool {
	if rec.ScopeUnresolved || rec.Revoked {
		return false
	}
	acc := Access{Workers: []string{slug}, Refs: refs}
	if groupID != "" {
		acc.Groups = []string{groupID}
	}
	return secretScopeRank(rec, acc) != secretRankInvisible
}

// RenderPlaceholdersEnvForWorker writes KEY=piso_… lines visible to slug.
// st may be nil (standalone/test use); nil disables gateway-qualified entries.
func RenderPlaceholdersEnvForWorker(st *Store, secrets []SecretRec, slug string) string {
	if st == nil {
		return renderForWorker(secrets, slug, nil, "")
	}
	return renderForWorkerAccess(secrets, st.AccessFor(slug))
}

// WorkerPlaceholdersEnv returns the exact placeholders.env body this worker
// receives on a local hull: the same renderer the gateway's own atomic
// tmp+rename write uses, with secret links resolved against this store. Only
// placeholders are included, never a real value, which is what makes it safe to
// hand back to the worker over the worker API. A cloud ship has no gateway on
// its host to write the file, so worker/placeholders-sync.py fetches this body
// instead of reading an empty mount (see docs/design.md).
func (s *Store) WorkerPlaceholdersEnv(slug string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return renderForWorkerAccess(s.state.Secrets, s.accessLocked(slug))
}

// VisiblePlaceholdersForWorker returns the placeholders the worker's
// environment actually exposes: the highest-precedence secret per env key,
// matching renderForWorker. An unscoped list here would report a placeholder
// the worker never receives when a scoped grant overrides a broader one.
func (s *Store) VisiblePlaceholdersForWorker(slug string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	acc := s.accessLocked(slug)
	best := map[string]struct {
		rank int
		ph   string
	}{}
	for _, rec := range s.state.Secrets {
		rank := secretWorkerRank(rec, acc)
		if rank == secretRankInvisible {
			continue
		}
		if cur, ok := best[rec.EnvKey]; !ok || rank > cur.rank {
			best[rec.EnvKey] = struct {
				rank int
				ph   string
			}{rank, rec.Placeholder}
		}
	}
	out := make([]string, 0, len(best))
	for _, v := range best {
		out = append(out, v.ph)
	}
	sort.Strings(out)
	return out
}

func renderForWorker(secrets []SecretRec, slug string, refs []model.WorkerRef, groupID string) string {
	acc := Access{Workers: []string{slug}, Refs: refs}
	if groupID != "" {
		acc.Groups = []string{groupID}
	}
	return renderForWorkerAccess(secrets, acc)
}

func renderForWorkerAccess(secrets []SecretRec, acc Access) string {
	// A caller can be granted the same environment key directly, through its
	// group, and globally. Resolve the winner per key by specificity so a
	// scoped grant overrides a broader one instead of insertion order deciding.
	ranks := make([]int, len(secrets))
	best := map[string]int{}
	for i, rec := range secrets {
		ranks[i] = secretWorkerRank(rec, acc)
		if ranks[i] == secretRankInvisible {
			continue
		}
		if cur, ok := best[rec.EnvKey]; !ok || ranks[i] > cur {
			best[rec.EnvKey] = ranks[i]
		}
	}
	var filtered []SecretRec
	for i, rec := range secrets {
		if ranks[i] == secretRankInvisible || ranks[i] < best[rec.EnvKey] {
			continue
		}
		filtered = append(filtered, rec)
	}
	body := RenderPlaceholdersEnv(filtered)
	type connection struct {
		ID          string `json:"id"`
		Provider    string `json:"provider"`
		BaseURL     string `json:"baseURL"`
		EnvKey      string `json:"envKey"`
		Placeholder string `json:"placeholder"`
	}
	rows := []connection{}
	for _, rec := range filtered {
		if rec.Kind == gitaccess.Kind && rec.Git != nil {
			rows = append(rows, connection{rec.ID, rec.Git.Provider, rec.Git.BaseURL, rec.EnvKey, rec.Placeholder})
		}
	}
	encoded, _ := json.Marshal(rows)
	return body + "PISO_GIT_CONNECTIONS=" + base64.StdEncoding.EncodeToString(encoded) + "\n"
}

// WorkersDir is $PISO_DATA/workers next to state.json.
func WorkersDir(statePath string) string {
	return filepath.Join(filepath.Dir(statePath), "workers")
}

// WorkerPlaceholdersEnvPath is $PISO_DATA/workers/<slug>/placeholders.env.
func WorkerPlaceholdersEnvPath(statePath, slug string) string {
	return filepath.Join(WorkersDir(statePath), slug, PlaceholdersEnvName)
}

// ListWorkerSlugs returns directory names under workers/.
func ListWorkerSlugs(statePath string) ([]string, error) {
	dir := WorkersDir(statePath)
	ents, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var out []string
	for _, e := range ents {
		if e.IsDir() && e.Name() != "" && e.Name() != "." && e.Name() != ".." {
			out = append(out, e.Name())
		}
	}
	sort.Strings(out)
	return out, nil
}

// WriteWorkerPlaceholdersEnv writes one slug's env file (placeholders only).
// It cannot resolve secret links; the store method writeWorkerEnvsLocked is
// the authoritative writer.
func WriteWorkerPlaceholdersEnv(statePath, slug string, secrets []SecretRec) error {
	path := WorkerPlaceholdersEnvPath(statePath, slug)
	body := renderForWorker(secrets, slug, nil, "")
	if strings.Contains(body, "\x00") {
		return fmt.Errorf("placeholders env: invalid content")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// WriteAllWorkerEnvs rewrites every workers/<slug>/placeholders.env without
// secret-link resolution. The store method writeWorkerEnvsLocked is the
// authoritative writer; this remains for callers outside a store.
func WriteAllWorkerEnvs(statePath string, secrets []SecretRec) error {
	slugs, err := ListWorkerSlugs(statePath)
	if err != nil {
		return err
	}
	for _, slug := range slugs {
		body := renderForWorker(secrets, slug, nil, "")
		if err := writeEnvFile(WorkerPlaceholdersEnvPath(statePath, slug), body); err != nil {
			return err
		}
	}
	if err := republishGatewayPin(statePath); err != nil {
		return err
	}
	return nil
}

// writeWorkerEnvsLocked is the authoritative env rewrite: it resolves
// gateway-qualified entries against this store's confirmed secret links.
func (s *Store) writeWorkerEnvsLocked() error {
	slugs, err := ListWorkerSlugs(s.path)
	if err != nil {
		return err
	}
	for _, slug := range slugs {
		body := renderForWorkerAccess(s.state.Secrets, s.accessLocked(slug))
		if err := writeEnvFile(WorkerPlaceholdersEnvPath(s.path, slug), body); err != nil {
			return err
		}
	}
	return republishGatewayPin(s.path)
}

// writeEnvFile atomically writes one placeholders env file.
func writeEnvFile(path, body string) error {
	if strings.Contains(body, "\x00") {
		return fmt.Errorf("placeholders env: invalid content")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// republishGatewayPin rewrites gateway.json next to each placeholders.env
// when the gateway identity is already on disk. A missing identity is fine:
// boot publishes the pin once LoadOrCreate has run.
func republishGatewayPin(statePath string) error {
	if gatewayPin == nil {
		return nil
	}
	return WriteAllWorkerPins(statePath, *gatewayPin)
}

// RenderPlaceholdersEnv writes KEY=piso_… lines. Real secret values are never
// included. Duplicate env keys keep the first secret (stable by EnvKey sort).
func RenderPlaceholdersEnv(secrets []SecretRec) string {
	type pair struct {
		key string
		val string
	}
	seen := map[string]bool{}
	var rows []pair
	for _, rec := range secrets {
		if rec.GatewayOnly || rec.Revoked || rec.EnvKey == "" || rec.Placeholder == "" {
			continue
		}
		if !ValidEnvKey(rec.EnvKey) {
			continue
		}
		if seen[rec.EnvKey] {
			continue
		}
		seen[rec.EnvKey] = true
		rows = append(rows, pair{key: rec.EnvKey, val: rec.Placeholder})
	}
	sort.Slice(rows, func(i, j int) bool { return rows[i].key < rows[j].key })
	var b strings.Builder
	b.WriteString("# piso placeholders only — never real secrets. Sourced by piso attach.\n")
	for _, row := range rows {
		b.WriteString(row.key)
		b.WriteString("=")
		b.WriteString(row.val)
		b.WriteString("\n")
	}
	return b.String()
}

// WritePlaceholdersEnv writes the worker env file beside state.json at 0600.
func WritePlaceholdersEnv(statePath string, secrets []SecretRec) error {
	path := PlaceholdersEnvPath(statePath)
	body := RenderPlaceholdersEnv(secrets)
	if strings.Contains(body, "\x00") {
		return fmt.Errorf("placeholders env: invalid content")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, []byte(body), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func (s *Store) writePlaceholdersEnvLocked() error {
	return s.writeWorkerEnvsLocked()
}

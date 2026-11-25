package store

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
)

var ErrSecretConflict = errors.New("secret changed; refresh and retry")
var ErrSecretNotFound = errors.New("secret not found")

// SecretScopeRevision covers only public configuration, never credential bytes.
// It also detects destination/env-key changes that could invalidate a grant.
func SecretScopeRevision(rec SecretRec) string {
	b, _ := json.Marshal(struct {
		Workers     []string
		Unresolved  bool
		GatewayOnly bool
		Hosts       []string
		EnvKey      string
	}{rec.Workers, rec.ScopeUnresolved, rec.GatewayOnly, rec.AllowedHosts, rec.EnvKey})
	hash := sha256.Sum256(b)
	return hex.EncodeToString(hash[:])
}

// UpdateSecretScope performs a compare-and-swap under the store lock. The
// current record is edited in place, so concurrent rotation is never undone.
// No captured requests are replayed as a side effect of changing access.
func (s *Store) UpdateSecretScope(id, expected, mode string, workers []string) (SecretRec, error) {
	if mode != "gateway" && mode != "selected" && mode != "all" {
		return SecretRec{}, fmt.Errorf("choose gateway, selected, or all scope")
	}
	if mode != "selected" && len(workers) > 0 {
		return SecretRec{}, fmt.Errorf("worker list only allowed with selected scope")
	}
	normalized := []string{}
	seen := map[string]bool{}
	for _, w := range workers {
		w = strings.TrimSpace(w)
		if w == "" || w == "*" || strings.ContainsAny(w, "/\\\r\n\x00") {
			return SecretRec{}, fmt.Errorf("invalid selected worker")
		}
		key := strings.ToLower(w)
		if !seen[key] {
			normalized = append(normalized, w)
			seen[key] = true
		}
	}
	if mode == "selected" && len(normalized) == 0 {
		return SecretRec{}, fmt.Errorf("select at least one worker or choose gateway only")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, current := range s.state.Secrets {
		if current.ID != id || current.Revoked {
			continue
		}
		if expected == "" || SecretScopeRevision(current) != expected {
			return SecretRec{}, ErrSecretConflict
		}
		if mode != "gateway" && len(CanonicalRuleHosts(current.AllowedHosts)) == 0 {
			return SecretRec{}, fmt.Errorf("configure allowed destinations before granting worker access")
		}
		rec := current
		rec.GatewayOnly = mode == "gateway"
		rec.ScopeVersion, rec.ScopeUnresolved = 1, false
		rec.ScopePending = true
		rec.Workers = s.qualifyWorkersLocked(normalized)
		oldRules := append([]RuleRec(nil), s.state.Rules...)
		s.state.Secrets[i] = rec
		s.syncRulesForSecretLocked(rec)
		if err := s.save(); err != nil {
			s.state.Secrets[i] = current
			s.state.Rules = oldRules
			return SecretRec{}, err
		}
		if err := s.writePlaceholdersEnvLocked(); err != nil {
			return SecretRec{}, err
		}
		return rec, nil
	}
	return SecretRec{}, ErrSecretNotFound
}

// SyncCurrentSecretRules avoids reseeding rules from a stale administration
// snapshot when a scope-only update runs concurrently.
func (s *Store) SyncCurrentSecretRules(id string) (SecretRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.state.Secrets {
		if rec.ID == id && !rec.Revoked {
			s.syncRulesForSecretLocked(rec)
			return rec, s.save()
		}
	}
	return SecretRec{}, ErrSecretNotFound
}

// ReplaceSecretIfUnchanged protects the legacy administration endpoint against
// overwriting a scope change made while it was validating a credential edit.
func (s *Store) ReplaceSecretIfUnchanged(before, rec SecretRec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, current := range s.state.Secrets {
		if current.ID != rec.ID || current.Revoked {
			continue
		}
		if !reflect.DeepEqual(current, before) {
			return ErrSecretConflict
		}
		rec.Workers = s.qualifyWorkersLocked(rec.Workers)
		rec.GroupID = s.secretGroupForResourceLocked(rec.TechnocoreID)
		oldRules := append([]RuleRec(nil), s.state.Rules...)
		s.state.Secrets[i] = rec
		s.syncRulesForSecretLocked(rec)
		if err := s.save(); err != nil {
			s.state.Secrets[i] = current
			s.state.Rules = oldRules
			return err
		}
		return s.writePlaceholdersEnvLocked()
	}
	return ErrSecretNotFound
}

package store

import (
	"fmt"
	"strings"

	"piso/gateway/internal/model"
)

// ConfigureSecretSharing records gateway identity. It never repairs ambiguous
// old scopes automatically: migration marks those records unresolved.
func (s *Store) ConfigureSecretSharing(id, name string, names map[string]string) error {
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.state
	s.state.GatewayID, s.state.GatewayName = id, name
	if names != nil {
		s.state.GatewayNames = names
	}
	recs := copyRecs(s.state.Secrets)
	for i := range recs {
		if !recs[i].ScopeUnresolved {
			recs[i].Workers = s.qualifyWorkersLocked(recs[i].Workers)
		}
	}
	s.state.Secrets = recs
	if err := s.save(); err != nil {
		s.state = old
		return err
	}
	return s.writePlaceholdersEnvLocked()
}

func (s *Store) qualifyWorkersLocked(workers []string) []string {
	out := append([]string(nil), workers...)
	if s.state.GatewayID == "" {
		return out
	}
	for i, w := range out {
		if w == "" || w == "*" {
			continue
		}
		if _, ok := model.ParseWorkerRef(w); !ok {
			out[i] = (model.WorkerRef{GatewayID: s.state.GatewayID, WorkerLabel: w}).Encode()
		}
	}
	return out
}
func (s *Store) QualifyWorkers(workers []string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.qualifyWorkersLocked(workers)
}

func (s *Store) workerGroupLocked(slug string) string {
	for _, w := range s.state.Workers {
		if w.Slug != slug || w.PrincipalID == "" {
			continue
		}
		for _, g := range s.state.SecretGroups {
			for _, m := range g.Members {
				if m.GatewayID == s.state.GatewayID && m.WorkerID == w.PrincipalID {
					return g.ID
				}
			}
		}
	}
	return ""
}
func (s *Store) WorkerSecretGroup(slug string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.workerGroupLocked(slug)
}
func (s *Store) secretGroupForResourceLocked(resource string) string {
	if resource == "" {
		return ""
	}
	for _, g := range s.state.SecretGroups {
		for _, id := range g.SecretIDs {
			if id == resource {
				return g.ID
			}
		}
	}
	return ""
}
func (s *Store) secretAccessRefsLocked(slug string) []model.WorkerRef {
	refs := []model.WorkerRef{}
	if s.state.GatewayID != "" {
		refs = append(refs, model.WorkerRef{GatewayID: s.state.GatewayID, WorkerLabel: slug})
	}
	return refs
}
func (s *Store) SecretAccessRefs(slug string) []model.WorkerRef {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.secretAccessRefsLocked(slug)
}
func (s *Store) secretVisibleLocked(rec SecretRec, slug string) bool {
	return secretMatchesWorker(rec, slug, s.secretAccessRefsLocked(slug), s.workerGroupLocked(slug))
}

func (s *Store) SecretVisibleOnGateway(rec SecretRec) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if rec.Revoked {
		return false
	}
	// Unresolved records must remain visible to the human migration UI, never
	// to workers or substitution.
	if rec.ScopeUnresolved || rec.GatewayOnly {
		return true
	}
	if rec.GroupID == "" && len(rec.Workers) == 0 {
		return true
	}
	for _, w := range rec.Workers {
		if w == "*" || w == "" {
			return true
		}
	}
	for _, w := range s.state.Workers {
		if s.secretVisibleLocked(rec, w.Slug) {
			return true
		}
	}
	return false
}
func (s *Store) DisplaySecretWorkers(workers []string) []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := append([]string(nil), workers...)
	for i, w := range out {
		if r, ok := model.ParseWorkerRef(w); ok && r.GatewayID == s.state.GatewayID {
			out[i] = r.WorkerLabel
		}
	}
	return out
}

// ApplySecretGroups replaces a complete authoritative snapshot. Assignment is
// not accepted from secret envelope metadata or local edits.
func (s *Store) ApplySecretGroups(groups []model.SecretGroup) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	members := map[string]bool{}
	resources := map[string]bool{}
	for _, g := range groups {
		if g.ID == "" {
			return fmt.Errorf("invalid secret group")
		}
		for _, m := range g.Members {
			key := m.GatewayID + "/" + m.WorkerID
			if members[key] {
				return fmt.Errorf("worker belongs to multiple groups")
			}
			members[key] = true
		}
		for _, id := range g.SecretIDs {
			if resources[id] {
				return fmt.Errorf("secret belongs to multiple groups")
			}
			resources[id] = true
		}
	}
	oldGroups, oldSecrets := s.state.SecretGroups, s.state.Secrets
	s.state.SecretGroups = groups
	s.state.Secrets = copyRecs(oldSecrets)
	for i := range s.state.Secrets {
		s.state.Secrets[i].GroupID = s.secretGroupForResourceLocked(s.state.Secrets[i].TechnocoreID)
	}
	if err := s.save(); err != nil {
		s.state.SecretGroups, s.state.Secrets = oldGroups, oldSecrets
		return err
	}
	return s.writePlaceholdersEnvLocked()
}

type SecretGroupsView struct {
	Version      int                 `json:"version"`
	Groups       []model.SecretGroup `json:"groups"`
	GroupID      string              `json:"groupId"`
	Skipped      bool                `json:"skipped"`
	LegacyLinks  []SecretLink        `json:"legacyLinks"`
	GatewayNames map[string]string   `json:"gatewayNames"`
}

func (s *Store) SecretGroupsView(slug string) SecretGroupsView {
	s.mu.RLock()
	defer s.mu.RUnlock()
	groups := append([]model.SecretGroup{}, s.state.SecretGroups...)
	names := map[string]string{}
	for id, name := range s.state.GatewayNames {
		names[id] = name
	}
	return SecretGroupsView{1, groups, s.workerGroupLocked(slug), s.state.SecretGroupSkips[slug], append([]SecretLink{}, s.state.SecretLinks...), names}
}
func (s *Store) SkipSecretGroup(slug string, skip bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.state.SecretGroupSkips
	next := map[string]bool{}
	for k, v := range old {
		next[k] = v
	}
	next[slug] = skip
	s.state.SecretGroupSkips = next
	if err := s.save(); err != nil {
		s.state.SecretGroupSkips = old
		return err
	}
	return nil
}

// CompleteGroupConversion only discards the legacy proposal after the
// coordinator has committed the explicitly selected members and secrets.
func (s *Store) CompleteGroupConversion(dest string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	old := s.state.SecretLinks
	next := []SecretLink{}
	for _, l := range old {
		if !strings.EqualFold(l.DestLabel, dest) {
			next = append(next, l)
		}
	}
	s.state.SecretLinks = next
	if err := s.save(); err != nil {
		s.state.SecretLinks = old
		return err
	}
	return nil
}

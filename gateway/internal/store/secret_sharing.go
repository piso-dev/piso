package store

import (
	"fmt"
	"slices"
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

// applyGroupMembershipLocked derives a secret's group from the synced snapshot.
// A credential that belongs to a group is shared with that group's members, so
// a stale gateway-only flag or private worker list left by an interrupted
// stage-then-activate must not keep it hidden from the members the coordinator
// already granted. The invariant is enforced everywhere GroupID is derived.
func (s *Store) applyGroupMembershipLocked(rec *SecretRec) {
	rec.GroupID = s.secretGroupForResourceLocked(rec.TechnocoreID)
	if rec.GroupID != "" {
		rec.GatewayOnly = false
		rec.Workers = nil
	}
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
	return secretWorkerRank(rec, s.accessLocked(slug)) != secretRankInvisible
}

// Access is the identity set a caller's grants resolve against. A local worker
// is a single identity; an application sidecar unions its project worker's, so
// the app has the same access as the worker it belongs to. It is the one
// source used by the env renderer, capabilities and proxy substitution.
type Access struct {
	Workers []string
	Groups  []string
	Refs    []model.WorkerRef
}

// AccessFor resolves slug's access identities.
func (s *Store) AccessFor(slug string) Access {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.accessLocked(slug)
}

func (s *Store) accessLocked(slug string) Access {
	acc := Access{
		Workers: []string{slug},
		Refs:    append([]model.WorkerRef(nil), s.secretAccessRefsLocked(slug)...),
	}
	if g := s.workerGroupLocked(slug); g != "" {
		acc.Groups = append(acc.Groups, g)
	}
	// An application sidecar shares the project worker's grants: same direct
	// grants, same group, same confirmed refs.
	if owner := s.appOwnerLocked(slug); owner != "" && owner != slug {
		acc.Workers = append(acc.Workers, owner)
		if g := s.workerGroupLocked(owner); g != "" && !slices.Contains(acc.Groups, g) {
			acc.Groups = append(acc.Groups, g)
		}
		acc.Refs = append(acc.Refs, s.secretAccessRefsLocked(owner)...)
	}
	return acc
}

// appOwnerLocked returns the project worker an application sidecar belongs to,
// or "" when slug is not an application. The app slug is derived from the
// worker slug ("<project>-app"), so the owner is the matching non-application
// worker.
func (s *Store) appOwnerLocked(slug string) string {
	isApp := false
	for _, w := range s.state.Workers {
		if w.Slug == slug && w.Application {
			isApp = true
			break
		}
	}
	if !isApp {
		return ""
	}
	owner := strings.TrimSuffix(slug, "-app")
	if owner == "" || owner == slug {
		return ""
	}
	for _, w := range s.state.Workers {
		if w.Slug == owner && !w.Application {
			return owner
		}
	}
	return ""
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

// SecretAssignedToWorker reports whether a worker is in the secret's scope,
// ignoring GatewayOnly and the worker-facing env material. A gateway-only
// credential is never substituted into worker traffic and renders no
// placeholder, but a gateway tool acting for an assigned worker still needs to
// know whether that worker may use the connection. Scope semantics are
// otherwise identical to SecretVisibleToWorker.
func (s *Store) SecretAssignedToWorker(rec SecretRec, slug string) bool {
	if rec.ScopeUnresolved || rec.Revoked {
		return false
	}
	if s == nil {
		return secretAssignedMatchesWorker(rec, slug, nil, "")
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.secretAssignedLocked(rec, slug)
}

// secretAssignedLocked is SecretAssignedToWorker for a caller that already
// holds the store lock.
func (s *Store) secretAssignedLocked(rec SecretRec, slug string) bool {
	if rec.ScopeUnresolved || rec.Revoked {
		return false
	}
	return secretScopeRank(rec, s.accessLocked(slug)) != secretRankInvisible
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
		s.applyGroupMembershipLocked(&s.state.Secrets[i])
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

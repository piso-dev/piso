package store

import (
	"crypto/subtle"
	"fmt"
	"time"
)

// EnsureApplication is host-only provisioning. Repeated setup must prove the
// same token; it cannot overwrite another worker or claim an existing slug.
func (s *Store) EnsureApplication(name, slug, dir, hash string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.Workers {
		if r.Name != name && r.Slug != slug {
			continue
		}
		if !r.Application || r.Name != name || r.Slug != slug || r.Dir != dir || subtle.ConstantTimeCompare([]byte(r.TokenHash), []byte(hash)) != 1 {
			return fmt.Errorf("application identity conflicts with an existing worker; preserve its token or choose another project name")
		}
		return s.writePlaceholdersEnvLocked()
	}
	s.state.Workers = append(s.state.Workers, WorkerRec{Name: name, Slug: slug, Dir: dir, TokenHash: hash, Application: true, UpdatedAt: time.Now().UTC()})
	if err := s.save(); err != nil {
		s.state.Workers = s.state.Workers[:len(s.state.Workers)-1]
		return err
	}
	return s.writePlaceholdersEnvLocked()
}

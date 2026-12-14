package store

import (
	"reflect"
	"time"
)

// RepairSealedAt returns when the sealed-connection repair last ran, or "" when
// it never has. It is the operator's one-shot marker.
func (s *Store) RepairSealedAt() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.RepairSealedAt
}

// MarkRepairSealed records that the sealed-connection repair ran.
func (s *Store) MarkRepairSealed(at time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.state.RepairSealedAt = at.UTC().Format(time.RFC3339)
	return s.save()
}

// RewriteRuleSecretID points every substitution rule at newID. It is used when
// a duplicate row is removed but rules created against it must keep resolving.
// It returns the number of rules changed.
func (s *Store) RewriteRuleSecretID(oldID, newID string) (int, error) {
	if oldID == "" || oldID == newID {
		return 0, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for i := range s.state.Rules {
		if s.state.Rules[i].SecretID == oldID {
			s.state.Rules[i].SecretID = newID
			n++
		}
	}
	if n == 0 {
		return 0, nil
	}
	return n, s.save()
}

// DeleteSecretIfUnchanged removes a row only if it still matches the copy the
// caller read. A concurrent edit returns ErrSecretConflict instead of being
// deleted, so a repair cannot silently drop a dashboard save.
func (s *Store) DeleteSecretIfUnchanged(before SecretRec) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, current := range s.state.Secrets {
		if current.ID != before.ID {
			continue
		}
		if !reflect.DeepEqual(current, before) {
			return ErrSecretConflict
		}
		s.state.Secrets = append(s.state.Secrets[:i], s.state.Secrets[i+1:]...)
		s.state.Rules = filterRules(s.state.Rules, func(r RuleRec) bool { return r.SecretID != before.ID })
		if err := s.save(); err != nil {
			return err
		}
		return s.writePlaceholdersEnvLocked()
	}
	return ErrSecretNotFound
}

package technocore

import (
	"strings"
	"testing"

	"piso/gateway/internal/store"
)

// A row that cannot be wrapped for other gateways must fail with a message
// that names the row and the reason, instead of a bare "secret has no local
// value" that leaves an operator guessing which lifecycle state it hit.
func TestPublishSecretNamesWhyItCannotPublish(t *testing.T) {
	st := testStore(t)
	cases := []struct {
		name string
		rec  store.SecretRec
		want string
	}{
		{"revoked", store.SecretRec{ID: "r", Name: "Gone", Placeholder: "piso_gone", Revoked: true}, "revoked"},
		{"empty", store.SecretRec{ID: "e", Name: "Empty", Placeholder: "piso_empty"}, "no local value"},
		{"unresolved", store.SecretRec{ID: "u", Name: "Legacy", Placeholder: "piso_legacy", Value: "v", ScopeUnresolved: true}, "unresolved legacy scope"},
		{"retired", store.SecretRec{ID: "t", Name: "Old", Placeholder: "piso_old", Value: "v", Kind: "github-app"}, "retired credential format"},
	}
	for _, c := range cases {
		_, err := PublishSecret(st, "", c.rec, nil)
		if err == nil || !strings.Contains(err.Error(), c.want) || !strings.Contains(err.Error(), c.rec.Placeholder) {
			t.Fatalf("%s: error = %v, want %q and %s", c.name, err, c.want, c.rec.Placeholder)
		}
	}
}

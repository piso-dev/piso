package technocore

import (
	"path/filepath"
	"testing"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
)

// A Coolify connection must publish its instance URL with the token, so a peer
// gateway can use the replicated credential instead of holding an inert one.
func TestCoolifyConnectionSealsConfig(t *testing.T) {
	st, err := store.New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "sec_c", Kind: coolify.Kind, Coolify: &cfg, Value: "tok", Workers: []string{"alpha"}, GatewayOnly: true}
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		t.Fatal("Coolify connection was not published")
	}
	b, err := coolify.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "tok" || b.Config.BaseURL != "https://coolify.example.com" || len(b.Workers) != 1 || b.Workers[0] != "alpha" {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	// A connection with no config cannot carry its URL, so it is not published.
	if _, ok := sharePlaintext(st, store.SecretRec{ID: "sec_c", Kind: coolify.Kind, Value: "tok"}); ok {
		t.Fatal("a configless Coolify connection was published")
	}
}

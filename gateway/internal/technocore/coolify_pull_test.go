package technocore

import (
	"encoding/base64"
	"testing"

	"piso/gateway/internal/coolify"
	tc "piso/internal/technocore"
)

// coolifyEnvelope builds a sealed Coolify connection envelope.
func coolifyEnvelope(t *testing.T, id tc.Identity, resourceID string, cfg coolify.Config, token string) envelope {
	t.Helper()
	bundle, err := coolify.Encode(cfg, token, nil)
	if err != nil {
		t.Fatal(err)
	}
	dek, nonce, ct, err := tc.SealPayload([]byte(bundle))
	if err != nil {
		t.Fatal(err)
	}
	wrap, err := tc.WrapDEK(id.EncryptionPublicKey, dek)
	if err != nil {
		t.Fatal(err)
	}
	return envelope{
		ResourceID:     resourceID,
		Name:           "Coolify",
		Metadata:       map[string]any{"kind": coolify.Kind, "gatewayOnly": true},
		Algorithm:      tc.EnvelopeAlg,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
}

// A topology edit is a config-only change: the sealed token is untouched, so
// Value is identical and only the bundle bytes differ. The pull that runs
// before the publish pass must not treat the coordinator's unchanged envelope
// as newer and erase the edit.
func TestCoolifyTopologySurvivesAStalePull(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	obj := coolifyEnvelope(t, id, "rid-c", cfg, "tok")
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	local, ok := st.SecretByTechnocoreID("rid-c")
	if !ok || local.Coolify == nil {
		t.Fatal("row missing")
	}
	local.Coolify.Servers = []coolify.ServerConfig{{UUID: "srv-1", PortRange: "8000-8002", Roles: []coolify.RoleConfig{{Name: "database", Description: "primary"}}}}
	if err := st.ReplaceSecret(local); err != nil {
		t.Fatal(err)
	}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByTechnocoreID("rid-c")
	if got.Coolify == nil || len(got.Coolify.Servers) != 1 || got.Coolify.Servers[0].PortRange != "8000-8002" {
		t.Fatalf("a stale pull erased the local topology: %+v", got.Coolify)
	}
}

// A version bump with unchanged sealed bytes: revocation and revival are
// status changes, so they move content_version even though the bundle is
// byte-identical. An unpublished topology edit must survive that pull: the
// versions differ, so the same-version check above cannot see it.
func TestCoolifyTopologySurvivesARecipientBump(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	first := coolifyEnvelope(t, id, "rid-c", cfg, "tok")
	first.ContentVersion = 1
	if _, err := applyEnvelope(st, id, first); err != nil {
		t.Fatal(err)
	}
	local, ok := st.SecretByTechnocoreID("rid-c")
	if !ok || local.Coolify == nil {
		t.Fatal("row missing")
	}
	local.Coolify.Servers = []coolify.ServerConfig{{UUID: "srv-1", PortRange: "8000-8002", Roles: []coolify.RoleConfig{{Name: "database", Description: "primary"}}}}
	if err := st.ReplaceSecret(local); err != nil {
		t.Fatal(err)
	}
	second := coolifyEnvelope(t, id, "rid-c", cfg, "tok")
	second.ContentVersion = 2
	if _, err := applyEnvelope(st, id, second); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByTechnocoreID("rid-c")
	if got.Coolify == nil || len(got.Coolify.Servers) != 1 || got.Coolify.Servers[0].PortRange != "8000-8002" {
		t.Fatalf("a recipient bump erased the local topology: %+v", got.Coolify)
	}
}

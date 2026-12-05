package technocore

import (
	"encoding/base64"
	"testing"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

// A peer that predates a sealed-bundle kind stores the bundle JSON as Value
// with a nil config pointer, so the row is present but invisible to the adapter
// API. Healing decodes it in place, with no coordinator round-trip.
func TestHealDecodesStoredAdapterBundles(t *testing.T) {
	cases := []struct {
		name   string
		kind   string
		value  func(t *testing.T) string
		config func(store.SecretRec) bool
		host   string
		token  string
	}{
		{
			name: "coolify", kind: coolify.Kind,
			value: func(t *testing.T) string {
				cfg, err := (coolify.Config{BaseURL: "https://coolify.example.test"}).Normalize()
				if err != nil {
					t.Fatal(err)
				}
				s, err := coolify.Encode(cfg, "cf-token", []string{"alpha"})
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
			config: func(r store.SecretRec) bool {
				return r.Coolify != nil && r.Coolify.BaseURL == "https://coolify.example.test"
			},
			host:  "coolify.example.test",
			token: "cf-token",
		},
		{
			name: "namecheap", kind: namecheap.Kind,
			value: func(t *testing.T) string {
				s, err := namecheap.Encode(namecheapConfig(t), "nc-key", []string{"alpha"})
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
			config: func(r store.SecretRec) bool { return r.Namecheap != nil && r.Namecheap.ApiUser == "acct" },
			host:   "api.namecheap.com",
			token:  "nc-key",
		},
		{
			name: "observability", kind: observability.Kind,
			value: func(t *testing.T) string {
				s, err := observability.Encode(testObservabilityConfig(t), "obs-token", []string{"alpha"})
				if err != nil {
					t.Fatal(err)
				}
				return s
			},
			config: func(r store.SecretRec) bool {
				return r.Observability != nil && r.Observability.Provider == observability.ProviderGrafana
			},
			host:  "grafana.example.test",
			token: "obs-token",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			st := testStore(t)
			if err := st.AddSecret(store.SecretRec{
				ID: "sec_legacy", Name: c.name, Kind: c.kind, Value: c.value(t),
				AllowedHosts: []string{c.host}, Workers: []string{"alpha"},
			}); err != nil {
				t.Fatal(err)
			}
			healBundles(st)
			got, ok := st.SecretByID("sec_legacy")
			if !ok {
				t.Fatal("legacy row disappeared")
			}
			if !c.config(got) {
				t.Fatalf("config not materialized: %+v", got)
			}
			if got.Value != c.token {
				t.Fatalf("value = %q, want %q", got.Value, c.token)
			}
			if len(got.Workers) != 1 || got.Workers[0] != "alpha" {
				t.Fatalf("workers = %v", got.Workers)
			}
		})
	}
}

// A token-only legacy row has no bundle to decode, so it is left untouched
// rather than guessed at. Only the origin gateway can republish the sealed
// config; the peer must not invent one.
func TestHealLeavesPlainTokenAdapterRowsUntouched(t *testing.T) {
	st := testStore(t)
	for i, kind := range []string{coolify.Kind, namecheap.Kind, observability.Kind} {
		if err := st.AddSecret(store.SecretRec{
			ID: "sec_" + string(rune('a'+i)), Name: kind, Kind: kind, Value: "raw-token",
		}); err != nil {
			t.Fatal(err)
		}
	}
	healBundles(st)
	for _, rec := range st.Secrets() {
		if rec.Value != "raw-token" {
			t.Fatalf("%s: heal mutated a plain-token row: %+v", rec.Kind, rec)
		}
	}
}

// A same-version apply must not preserve a stale bundle-format row as if it
// were an unpublished local edit. A direct Pull with no heal pass still
// converges.
func TestApplySameVersionHealsLegacyAdapterRow(t *testing.T) {
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.test"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := coolify.Encode(cfg, "cf-token", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}

	st := testStore(t)
	if err := st.AddSecret(store.SecretRec{
		ID: "tc_rid", Name: "Coolify", Kind: coolify.Kind, Value: bundle,
		GatewayOnly: true, TechnocoreID: "rid", ContentVersion: 1,
		PublishedHash: plaintextHash(bundle), CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	id, err := tc.Generate("https://s", "gw")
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
	obj := envelope{
		ResourceID: "rid", Name: "Coolify", Status: "active",
		Metadata:       map[string]any{"kind": coolify.Kind, "gatewayOnly": true, "allowedHosts": []any{"coolify.example.test"}},
		Algorithm:      tc.EnvelopeAlg,
		ContentVersion: 1,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByTechnocoreID("rid")
	if got.Coolify == nil {
		t.Fatalf("same-version apply did not heal the legacy row: %+v", got)
	}
	if got.Value != "cf-token" {
		t.Fatalf("value = %q, want the decoded token", got.Value)
	}
}

// A sealed bundle is authoritative for its own worker scope. An envelope whose
// metadata workers list is stale or empty must not clear a scope the sealed
// config carries.
func TestSealedBundleScopeBeatsStaleMetadata(t *testing.T) {
	cfg, err := (namecheap.Config{
		ApiUser:  "acct",
		ClientIP: "203.0.113.10",
		Allow:    []string{namecheap.OpRead},
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	bundle, err := namecheap.Encode(cfg, "nc-key", []string{"alpha"})
	if err != nil {
		t.Fatal(err)
	}

	st := testStore(t)
	if err := st.AddSecret(store.SecretRec{
		ID: "tc_rid", Name: "Namecheap", Kind: namecheap.Kind, Namecheap: &cfg,
		Value: "nc-key", Workers: []string{"alpha"}, GatewayOnly: true,
		TechnocoreID: "rid", ContentVersion: 1, PublishedHash: plaintextHash(bundle),
		CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	id, err := tc.Generate("https://s", "gw")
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
	obj := envelope{
		ResourceID: "rid", Name: "Namecheap", Status: "active",
		Metadata:       map[string]any{"kind": namecheap.Kind, "gatewayOnly": true, "workers": []any{}},
		Algorithm:      tc.EnvelopeAlg,
		ContentVersion: 1,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByTechnocoreID("rid")
	if len(got.Workers) != 1 || got.Workers[0] != "alpha" {
		t.Fatalf("stale metadata cleared the sealed worker scope: %v", got.Workers)
	}
}

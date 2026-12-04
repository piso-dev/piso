package technocore

import (
	"encoding/base64"
	"testing"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

func namecheapConfig(t *testing.T) namecheap.Config {
	t.Helper()
	cfg, err := (namecheap.Config{
		ApiUser:  "acct",
		ClientIP: "203.0.113.10",
		Allow:    []string{namecheap.OpDNSWrite, namecheap.OpRegister},
		Registrant: &namecheap.Contact{
			Name:       "Ada Lovelace",
			Address1:   "1 Analytical Way",
			City:       "London",
			State:      "London",
			PostalCode: "EC1A",
			Country:    "GB",
			Phone:      "+44.2079460958",
			Email:      "ada@example.com",
		},
		MaxPriceUSD: 25,
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func namecheapEnvelope(t *testing.T, id tc.Identity, resourceID, key string) envelope {
	t.Helper()
	bundle, err := namecheap.Encode(namecheapConfig(t), key, []string{"alpha"})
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
		Name:           "Namecheap",
		Metadata:       map[string]any{"kind": namecheap.Kind, "gatewayOnly": true},
		Algorithm:      tc.EnvelopeAlg,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
}

// A Namecheap connection must publish the whole config with the key, so a peer
// gateway can call the API and propose a registration, not just hold a key.
func TestNamecheapConnectionSealsConfig(t *testing.T) {
	st := testStore(t)
	rec := store.SecretRec{ID: "sec_n", Kind: namecheap.Kind, Namecheap: ptr(namecheapConfig(t)), Value: "key", Workers: []string{"alpha"}, GatewayOnly: true}
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		t.Fatal("Namecheap connection was not published")
	}
	b, err := namecheap.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.APIKey != "key" || b.Config.ApiUser != "acct" || len(b.Config.Allow) != 2 {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	if b.Config.Registrant == nil || b.Config.Registrant.Email != "ada@example.com" {
		t.Fatalf("registrant did not travel: %+v", b.Config.Registrant)
	}
	if len(b.Workers) != 1 || b.Workers[0] != "alpha" {
		t.Fatalf("workers did not travel: %+v", b.Workers)
	}
	// A connection with no config cannot carry the account, so it is not published.
	if _, ok := sharePlaintext(st, store.SecretRec{ID: "sec_n", Kind: namecheap.Kind, Value: "key"}); ok {
		t.Fatal("a configless Namecheap connection was published")
	}
}

// A peer that pulls the envelope gets a usable connection: the key, the account,
// the granted operations, the registrant and the worker scope.
func TestApplyNamecheapEnvelopeCarriesConfigAndRegistrant(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyEnvelope(st, id, namecheapEnvelope(t, id, "rid-nc", "key")); err != nil {
		t.Fatal(err)
	}
	got, ok := st.SecretByTechnocoreID("rid-nc")
	if !ok {
		t.Fatal("row was not stored")
	}
	if got.Kind != namecheap.Kind || got.Namecheap == nil {
		t.Fatalf("config did not arrive: %+v", got)
	}
	if got.Value != "key" || got.Namecheap.ApiUser != "acct" || got.Namecheap.ClientIP != "203.0.113.10" {
		t.Fatalf("config mismatch: %+v", got.Namecheap)
	}
	if got.Namecheap.Registrant == nil || got.Namecheap.Registrant.Email != "ada@example.com" {
		t.Fatalf("registrant did not arrive: %+v", got.Namecheap.Registrant)
	}
	if len(got.Namecheap.Allow) != 2 || len(got.Workers) != 1 || got.Workers[0] != "alpha" {
		t.Fatalf("grants or workers did not arrive: %+v", got)
	}
}

func ptr[T any](v T) *T { return &v }

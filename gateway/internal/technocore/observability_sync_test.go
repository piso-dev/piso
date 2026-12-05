package technocore

import (
	"encoding/base64"
	"testing"

	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

func testObservabilityConfig(t *testing.T) observability.Config {
	t.Helper()
	cfg, err := (observability.Config{
		Provider:          observability.ProviderGrafana,
		BaseURL:           "https://grafana.example.test",
		MetricsDatasource: "metrics-uid",
	}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func observabilityEnvelope(t *testing.T, id tc.Identity, resourceID string, cfg observability.Config, token string, workers []string) envelope {
	t.Helper()
	bundle, err := observability.Encode(cfg, token, workers)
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
		Name:           "Grafana",
		Metadata:       map[string]any{"kind": observability.Kind, "gatewayOnly": true},
		Algorithm:      tc.EnvelopeAlg,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
}

// An observability connection must publish the provider and origin with the
// token, so a peer can call the backend instead of holding an inert token.
func TestObservabilityConnectionSealsConfig(t *testing.T) {
	st := testStore(t)
	rec := store.SecretRec{ID: "sec_o", Kind: observability.Kind, Observability: ptr(testObservabilityConfig(t)), Value: "tok", Workers: []string{"alpha"}, GatewayOnly: true}
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		t.Fatal("observability connection was not published")
	}
	b, err := observability.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Token != "tok" || b.Config.Provider != observability.ProviderGrafana || b.Config.BaseURL != "https://grafana.example.test" {
		t.Fatalf("unexpected bundle: %+v", b)
	}
	if len(b.Workers) != 1 || b.Workers[0] != "alpha" {
		t.Fatalf("workers did not travel: %+v", b.Workers)
	}
	// A connection with no config cannot carry its origin, so it is not published.
	if _, ok := sharePlaintext(st, store.SecretRec{ID: "sec_o", Kind: observability.Kind, Value: "tok"}); ok {
		t.Fatal("a configless observability connection was published")
	}
}

// An AuthNone connection has no token; the config alone must still publish, or
// a peer cannot reach an unauthenticated backend.
func TestObservabilityAuthNonePublishesConfig(t *testing.T) {
	st := testStore(t)
	cfg, err := (observability.Config{Provider: observability.ProviderGlitchTip, BaseURL: "https://errors.example.test", Auth: observability.AuthNone}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "sec_o", Kind: observability.Kind, Observability: &cfg, GatewayOnly: true}
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		t.Fatal("auth-none observability connection was not published")
	}
	b, err := observability.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if b.Config.Auth != observability.AuthNone || b.Token != "" {
		t.Fatalf("unexpected auth-none bundle: %+v", b)
	}
}

// A peer that pulls the envelope gets a usable connection: the provider, the
// origin, the pinned datasource and the worker scope.
func TestApplyObservabilityEnvelopeCarriesConfig(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := applyEnvelope(st, id, observabilityEnvelope(t, id, "rid-obs", testObservabilityConfig(t), "tok", []string{"alpha"})); err != nil {
		t.Fatal(err)
	}
	got, ok := st.SecretByTechnocoreID("rid-obs")
	if !ok {
		t.Fatal("row was not stored")
	}
	if got.Kind != observability.Kind || got.Observability == nil {
		t.Fatalf("config did not arrive: %+v", got)
	}
	if got.Value != "tok" || got.Observability.Provider != observability.ProviderGrafana || got.Observability.BaseURL != "https://grafana.example.test" {
		t.Fatalf("config mismatch: %+v", got.Observability)
	}
	if got.Observability.MetricsDatasource != "metrics-uid" {
		t.Fatalf("datasource did not arrive: %+v", got.Observability)
	}
	if len(got.Workers) != 1 || got.Workers[0] != "alpha" {
		t.Fatalf("workers did not arrive: %+v", got.Workers)
	}
	if !got.GatewayOnly {
		t.Fatalf("gateway-only flag did not arrive: %+v", got)
	}
}

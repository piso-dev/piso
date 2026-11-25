package technocore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

// A migrated credential has no scope publication stamp. A human's explicit
// grant must survive a legacy pull, including a newer credential rotation.
func TestLegacyPullPreservesConfirmedScope(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://coordinator.test", "gateway")
	if err != nil {
		t.Fatal(err)
	}
	if err := st.ConfigureSecretSharing("local-gateway", "Local", nil); err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "tc_resource", TechnocoreID: "resource", Value: "old-value", Placeholder: "piso_recovery", EnvKey: "K", AllowedHosts: []string{"api.test"}, ContentVersion: 1, ScopeVersion: 1, ScopeUnresolved: true}
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	before, _ := st.SecretByID(rec.ID)
	if _, err := st.UpdateSecretScope(rec.ID, store.SecretScopeRevision(before), "selected", []string{"bkind"}); err != nil {
		t.Fatal(err)
	}
	obj := testEnvelope(t, id, "resource", "credential", "piso_recovery", "rotated-value")
	obj.ContentVersion = 2
	// Old writers may carry bare labels but no authoritative scope version.
	obj.Metadata["workers"] = []string{"other-worker"}
	obj.Metadata["allowedHosts"] = []string{"api.test"}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID(rec.ID)
	if got.ScopeUnresolved || !st.SecretVisibleToWorker(got, "bkind") || st.SecretVisibleToWorker(got, "other-worker") {
		t.Fatalf("legacy pull undid confirmed scope: unresolved=%v workers=%v", got.ScopeUnresolved, got.Workers)
	}
	if got.Value != "rotated-value" || got.ContentVersion != 2 {
		t.Fatal("credential rotation was not applied")
	}
	// A newer, versioned scope is an actual authorization update and must win.
	obj.ContentVersion = 3
	obj.Metadata["scopeVersion"] = float64(1)
	obj.Metadata["workers"] = []string{"other-worker@gateway:local-gateway"}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ = st.SecretByID(rec.ID)
	if st.SecretVisibleToWorker(got, "bkind") || !st.SecretVisibleToWorker(got, "other-worker") || got.ScopePending {
		t.Fatal("authoritative scope did not win")
	}
	// Revocation takes precedence even after a fresh pending confirmation.
	if _, err := st.UpdateSecretScope(rec.ID, store.SecretScopeRevision(got), "selected", []string{"bkind"}); err != nil {
		t.Fatal(err)
	}
	obj.Status, obj.ContentVersion = statusRevoked, 4
	delete(obj.Metadata, "scopeVersion")
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ = st.SecretByID(rec.ID)
	if !got.Revoked || st.SecretVisibleToWorker(got, "bkind") {
		t.Fatal("pending confirmation bypassed revocation")
	}
}

func TestConfirmedLegacyScopePublishesAndStaysConfirmed(t *testing.T) {
	coord := &fakeCoord{resourceID: "resource"}
	srv := httptest.NewServer(coord.handler())
	defer srv.Close()
	st, dataDir, id := enrolledShareEnv(t, srv.URL)
	coord.setGateways([]remoteGateway{{PrincipalID: id.PrincipalID, Name: "gw", Status: "active", EncryptionPubKey: id.EncryptionPublicKey}})
	old := serverHTTP
	serverHTTP = srv.Client()
	defer func() { serverHTTP = old }()
	if err := st.ConfigureSecretSharing(id.PrincipalID, "gw", nil); err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "s", TechnocoreID: "resource", Value: "credential", PublishedHash: plaintextHash("credential"), ContentVersion: 1, EnvKey: "K", Placeholder: "piso_recovery", AllowedHosts: []string{"api.test"}, ScopeVersion: 1, ScopeUnresolved: true}
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	before, _ := st.SecretByID("s")
	if _, err := st.UpdateSecretScope("s", store.SecretScopeRevision(before), "selected", []string{"bkind"}); err != nil {
		t.Fatal(err)
	}
	obj := testEnvelope(t, id, "resource", "credential", "piso_recovery", "credential")
	obj.ContentVersion = 1
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	posts, puts := coord.counts()
	if posts != 0 || puts != 1 {
		t.Fatalf("confirmation must update existing resource: posts=%d puts=%d", posts, puts)
	}
	got, _ := st.SecretByID("s")
	if got.ScopePending || got.ScopeUnresolved {
		t.Fatal("publication not acknowledged")
	}
	meta := coord.lastBody(t)["metadata"].(map[string]any)
	if meta["scopeVersion"] != float64(1) || !equalStringsAny(meta["workers"], []string{"bkind@gateway:" + id.PrincipalID}) {
		t.Fatal("confirmed scope not published")
	}
	// The coordinator echoes the versioned scope. No repeated publication.
	obj.Metadata, obj.ContentVersion = meta, 2
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	_, puts = coord.counts()
	if puts != 1 {
		t.Fatal("confirmed scope republishes indefinitely")
	}
	// Even a later legacy rotation cannot remove confirmed restrictions.
	obj = testEnvelope(t, id, "resource", "credential", "piso_recovery", "rotated")
	obj.ContentVersion = 3
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ = st.SecretByID("s")
	if got.ScopeUnresolved || !got.ScopePending || !st.SecretVisibleToWorker(got, "bkind") || st.SecretVisibleToWorker(got, "other") {
		t.Fatal("legacy rotation erased acknowledged authorization")
	}
}

func TestLegacyPullCannotBroadenGatewayOnlyScope(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://coordinator.test", "gw")
	if err != nil {
		t.Fatal(err)
	}
	rec := store.SecretRec{ID: "s", TechnocoreID: "resource", ScopeVersion: 1, GatewayOnly: true, Value: "old", EnvKey: "K", Placeholder: "piso_gateway", ContentVersion: 1}
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
	obj := testEnvelope(t, id, "resource", "credential", "piso_gateway", "rotated")
	obj.ContentVersion = 2
	obj.Metadata["workers"] = []string{"*"}
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID("s")
	if !got.GatewayOnly || got.ScopeUnresolved || st.SecretVisibleToWorker(got, "bkind") {
		t.Fatal("legacy rotation broadened gateway-only scope")
	}
}

func TestReconcilePublishesDespiteUnavailableGroups(t *testing.T) {
	coord := &fakeCoord{resourceID: "resource"}
	providerRead := false
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v1/sync/secrets":
			json.NewEncoder(w).Encode(map[string]any{"objects": []any{}})
		case "/api/v1/sync/workers":
			json.NewEncoder(w).Encode(map[string]any{"workers": []any{}})
		case "/api/v1/secret-groups":
			http.NotFound(w, r)
		case "/api/v1/pi-provider":
			providerRead = true
			http.NotFound(w, r)
		default:
			coord.handler()(w, r)
		}
	}))
	defer srv.Close()
	st, dataDir, id := enrolledShareEnv(t, srv.URL)
	coord.setGateways([]remoteGateway{{PrincipalID: id.PrincipalID, Name: "gw", Status: "active", EncryptionPubKey: id.EncryptionPublicKey}})
	old := serverHTTP
	serverHTTP = srv.Client()
	defer func() { serverHTTP = old }()
	if err := st.AddSecret(store.SecretRec{ID: "s", Value: "credential", EnvKey: "K", Placeholder: "piso_recovery", AllowedHosts: []string{"api.test"}}); err != nil {
		t.Fatal(err)
	}
	err := newReconciler(st, dataDir).once()
	if err == nil || !strings.Contains(err.Error(), "secret groups coordinator HTTP 404") {
		t.Fatalf("group failure not reported: %v", err)
	}
	if coord.postCount() != 1 || !providerRead {
		t.Fatal("group outage blocked secret/provider recovery")
	}
}

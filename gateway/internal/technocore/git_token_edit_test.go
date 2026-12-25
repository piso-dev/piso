package technocore

import (
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

func gitEnvelope(t *testing.T, id tc.Identity, resourceID, token string) envelope {
	t.Helper()
	return gitEnvelopeTokens(t, id, resourceID, token, "")
}

func gitEnvelopeTokens(t *testing.T, id tc.Identity, resourceID, token, adminToken string) envelope {
	t.Helper()
	cfg := gitaccess.Config{Provider: "gitea", TokenType: "user", BaseURL: "https://git.example.test"}
	bundle, err := gitaccess.Encode(cfg, token, adminToken, []string{"demo"})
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
		ResourceID: resourceID, Name: "Gitea",
		Metadata:       map[string]any{"kind": gitaccess.Kind, "placeholder": "piso_git_x", "envKey": "TEA_TOKEN"},
		Algorithm:      tc.EnvelopeAlg,
		ContentHash:    plaintextHash(bundle),
		Ciphertext:     base64.StdEncoding.EncodeToString(ct),
		Nonce:          base64.StdEncoding.EncodeToString(nonce),
		WrappedDataKey: base64.StdEncoding.EncodeToString(wrap),
	}
}

func TestGitAdminTokenReplicatesToAPeer(t *testing.T) {
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	obj := gitEnvelopeTokens(t, id, "rid-admin", "user-token", "admin-token")
	obj.ContentVersion = 1
	peer := testStore(t)
	if _, err := applyEnvelope(peer, id, obj); err != nil {
		t.Fatal(err)
	}
	rec, ok := peer.SecretByID("tc_rid-admin")
	if !ok || rec.Value != "user-token" || rec.AdminValue != "admin-token" {
		t.Fatalf("peer tokens = %q / %q (ok=%v)", rec.Value, rec.AdminValue, ok)
	}
}

// A newer coordinator version whose bundle carries no admin token must not
// erase one this gateway already holds. This is the pull half of the clobber
// that lost the admin token across gateways.
func TestGitAdminTokenSurvivesNewerRewrap(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	gcfg := gitaccess.Config{Provider: "gitea", TokenType: "user", BaseURL: "https://git.example.test"}
	oldBundle, _ := gitaccess.Encode(gcfg, "user-token", "admin-token", []string{"demo"})
	if err := st.AddSecret(store.SecretRec{
		ID: "tc_rid-2", Name: "Gitea", Kind: gitaccess.Kind, Git: &gcfg,
		Placeholder: "piso_git_y", EnvKey: "TEA_TOKEN", Workers: []string{"demo"},
		Value: "user-token", AdminValue: "admin-token", AdminTokenKnown: true, TechnocoreID: "rid-2",
		PublishedHash: plaintextHash(oldBundle), ContentVersion: 3, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}

	// The coordinator is one version ahead but its bundle carries no admin token.
	obj := gitEnvelope(t, id, "rid-2", "user-token")
	obj.ContentVersion = 4
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID("tc_rid-2")
	if got.AdminValue != "admin-token" {
		t.Fatalf("admin token lost on newer rewrap: %q", got.AdminValue)
	}
	if !got.AdminTokenKnown {
		t.Fatal("admin token presence not recorded")
	}
}

// The envelope metadata must carry the admin-token presence so a gateway can
// see it without opening the sealed bundle. The token value never travels here.
func TestGitAdminTokenPresenceRidesMetadata(t *testing.T) {
	body := baseShareBody(ShareInput{Kind: gitaccess.Kind, AdminTokenSet: true}, nil, nil, nil, nil)
	meta, ok := body["metadata"].(map[string]any)
	if !ok || meta["adminToken"] != true {
		t.Fatalf("metadata %+v", body["metadata"])
	}
	body = baseShareBody(ShareInput{Kind: gitaccess.Kind}, nil, nil, nil, nil)
	meta, _ = body["metadata"].(map[string]any)
	if meta["adminToken"] != false {
		t.Fatalf("empty admin token must be false, got %+v", meta["adminToken"])
	}
}

func TestGitTokenEditSurvivesNewerRewrap(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	cfg := gitaccess.Config{Provider: "gitea", TokenType: "user", BaseURL: "https://git.example.test"}
	oldBundle, _ := gitaccess.Encode(cfg, "old-token", "", []string{"demo"})
	if err := st.AddSecret(store.SecretRec{
		ID: "tc_rid-1", Name: "Gitea", Kind: gitaccess.Kind, Git: &cfg,
		Placeholder: "piso_git_x", EnvKey: "TEA_TOKEN", Workers: []string{"demo"},
		Value: "old-token", TechnocoreID: "rid-1",
		PublishedHash: plaintextHash(oldBundle), ContentVersion: 3, CreatedAt: time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	// Simulate the dashboard edit: same version, new token, PublishedHash stale.
	rec, _ := st.SecretByID("tc_rid-1")
	rec.Value = "new-token"
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}

	// Reconcile at the SAME version the coordinator still holds (old token).
	obj := gitEnvelope(t, id, "rid-1", "old-token")
	obj.ContentVersion = 3
	if _, err := applyEnvelope(st, id, obj); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID("tc_rid-1")
	if got.Value != "new-token" {
		t.Fatalf("SAME-VERSION CLOBBER: value=%q", got.Value)
	}

	// Reconcile at a NEWER version carrying the old token.
	obj2 := gitEnvelope(t, id, "rid-1", "old-token")
	obj2.ContentVersion = 4
	if _, err := applyEnvelope(st, id, obj2); err != nil {
		t.Fatal(err)
	}
	got2, _ := st.SecretByID("tc_rid-1")
	if got2.Value != "new-token" || got2.ContentVersion != 4 {
		t.Fatal("newer rewrap erased the unpublished token replacement or failed to advance its base")
	}
	if got2.PublishedHash != plaintextHash(oldBundle) {
		t.Fatal("pending replacement was incorrectly marked published")
	}
	// A genuine remote rotation remains authoritative; do not blindly
	// rebase the local token over another gateway's changed credential.
	remote := gitEnvelope(t, id, "rid-1", "remote-rotation")
	remote.ContentVersion = 5
	if _, err := applyEnvelope(st, id, remote); err != nil {
		t.Fatal(err)
	}
	got3, _ := st.SecretByID("tc_rid-1")
	if got3.Value != "remote-rotation" {
		t.Fatal("real remote rotation was ignored")
	}
}

// Exercise the production pull/publish sequence against an encrypted fake
// coordinator: replacement -> newer rewrap -> PUT -> same snapshot -> discovery.
func TestGitTokenEditPullPublishRoundTrip(t *testing.T) {
	var snapshot envelope
	var id tc.Identity
	puts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /api/v1/gateways":
			json.NewEncoder(w).Encode(map[string]any{"gateways": []remoteGateway{{PrincipalID: id.PrincipalID, EncryptionPubKey: id.EncryptionPublicKey}}})
		case "GET /api/v1/sync/secrets":
			json.NewEncoder(w).Encode(map[string]any{"objects": []envelope{snapshot}})
		case "PUT /api/v1/secrets/rid-1":
			var body struct {
				BaseVersion int    `json:"base_version"`
				Ciphertext  string `json:"ciphertext"`
				Nonce       string `json:"nonce"`
				Hash        string `json:"content_hash"`
				Wraps       []struct {
					Wrapped string `json:"wrapped_data_key"`
				} `json:"wraps"`
			}
			if json.NewDecoder(r.Body).Decode(&body) != nil || body.BaseVersion != 4 || len(body.Wraps) != 1 {
				t.Error("replacement not published against the rebased version")
				w.WriteHeader(409)
				return
			}
			puts++
			snapshot.ContentVersion = 5
			snapshot.Ciphertext, snapshot.Nonce, snapshot.ContentHash = body.Ciphertext, body.Nonce, body.Hash
			snapshot.WrappedDataKey = body.Wraps[0].Wrapped
			json.NewEncoder(w).Encode(map[string]any{"resource_id": "rid-1", "content_version": 5})
		default:
			t.Errorf("unexpected coordinator request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(404)
		}
	}))
	defer srv.Close()
	st, dir, identity := enrolledShareEnv(t, srv.URL)
	id = identity
	oldHTTP := serverHTTP
	serverHTTP = srv.Client()
	defer func() { serverHTTP = oldHTTP }()
	snapshot = gitEnvelope(t, id, "rid-1", "old-token")
	snapshot.ContentVersion = 3
	if err := Pull(st, dir); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.SecretByID("tc_rid-1")
	rec.Value = "replacement-token"
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	snapshot.ContentVersion = 4 // unchanged ciphertext, newly wrapped recipient set
	if err := Pull(st, dir); err != nil {
		t.Fatal(err)
	}
	if err := PublishNow(st, dir); err != nil {
		t.Fatal(err)
	}
	if puts != 1 {
		t.Fatalf("replacement PUT count = %d, want 1", puts)
	}
	if err := Pull(st, dir); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID("tc_rid-1")
	if got.Value != "replacement-token" || got.ContentVersion != 5 {
		t.Fatal("replacement did not survive round trip")
	}
	if err := PublishNow(st, dir); err != nil {
		t.Fatal(err)
	}
	if puts != 1 {
		t.Fatal("unchanged token republished")
	}
	// A different gateway receives the encrypted replacement, not just the
	// editor's locally cached value.
	peer := testStore(t)
	if _, err := applyEnvelope(peer, id, snapshot); err != nil {
		t.Fatal(err)
	}
	remote, _ := peer.SecretByID("tc_rid-1")
	if remote.Value != "replacement-token" {
		t.Fatal("peer received the old token")
	}
}

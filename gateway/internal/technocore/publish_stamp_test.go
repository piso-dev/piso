package technocore

import (
	"bytes"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

// stampEnv wires a store and a fake coordinator for one enrolled gateway and
// returns the pieces every stamp test needs.
func stampEnv(t *testing.T) (*store.Store, string, tc.Identity, *fakeCoord, *httptest.Server) {
	t.Helper()
	coord := &fakeCoord{resourceID: "rid-c"}
	srv := httptest.NewServer(coord.handler())
	t.Cleanup(srv.Close)
	st, dataDir, id := enrolledShareEnv(t, srv.URL)
	coord.setGateways([]remoteGateway{{
		PrincipalID:      id.PrincipalID,
		Name:             "gw",
		Status:           "active",
		EncryptionPubKey: id.EncryptionPublicKey,
		Fingerprint:      id.Fingerprint(),
	}})
	old := serverHTTP
	serverHTTP = srv.Client()
	t.Cleanup(func() { serverHTTP = old })
	return st, dataDir, id, coord, srv
}

func addCoolifyRow(t *testing.T, st *store.Store, cfg coolify.Config) store.SecretRec {
	t.Helper()
	if err := st.AddSecret(store.SecretRec{
		ID:          "sec_cool",
		Name:        "Coolify",
		Kind:        coolify.Kind,
		GatewayOnly: true,
		Coolify:     &cfg,
		Value:       "tok",
		CreatedAt:   time.Now().UTC(),
	}); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.SecretByID("sec_cool")
	return rec
}

// An edit round trip: the first publish POSTs and stamps version 1. A topology
// edit then PUTs that resource with base_version 1, and the row is stamped at
// version 2. A later pull does not create a second row.
func TestSealedPublishEditRoundTrip(t *testing.T) {
	st, dataDir, id, coord, _ := stampEnv(t)
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	addCoolifyRow(t, st, cfg)

	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	posts, puts := coord.counts()
	if posts != 1 || puts != 0 {
		t.Fatalf("first publish: posts=%d puts=%d", posts, puts)
	}
	rec, _ := st.SecretByID("sec_cool")
	if rec.TechnocoreID != "rid-c" || rec.PublishedHash == "" || rec.ContentVersion != 1 {
		t.Fatalf("first publish did not stamp: %+v", rec)
	}

	// The dashboard's topology edit: same token, new server.
	rec.Coolify.Servers = []coolify.ServerConfig{{UUID: "srv-1", IPEnv: "SERVER_1_IP", IPValueRev: "rev1"}}
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	posts, puts = coord.counts()
	if posts != 1 || puts != 1 {
		t.Fatalf("second publish: posts=%d puts=%d", posts, puts)
	}
	body := coord.lastBody(t)
	if body["base_version"] != float64(1) {
		t.Fatalf("topology edit did not carry base_version 1: %+v", body["base_version"])
	}
	rec, _ = st.SecretByID("sec_cool")
	if rec.ContentVersion != 2 || rec.TechnocoreID != "rid-c" {
		t.Fatalf("second publish did not stamp version 2: %+v", rec)
	}

	// The coordinator hands the same resource back. Matching by id keeps one row.
	env := coolifyEnvelope(t, id, "rid-c", *rec.Coolify, "tok")
	env.ContentVersion = 2
	if _, err := applyEnvelope(st, id, env); err != nil {
		t.Fatal(err)
	}
	if rows := st.Secrets(); len(rows) != 1 {
		t.Fatalf("pull created a duplicate: %d rows", len(rows))
	}
}

// A second gateway pulls the topology, edits something unrelated, and the IP
// variable survives on its row.
func TestSealedTopologySurvivesAConcurrentEdit(t *testing.T) {
	st, dataDir, id, coord, _ := stampEnv(t)
	oldCfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	newCfg := oldCfg
	newCfg.Servers = []coolify.ServerConfig{{UUID: "srv-1", IPEnv: "SERVER_1_IP", IPValueRev: "rev1"}}
	rec := addCoolifyRow(t, st, oldCfg)
	// B already published the connection once, so the pull matches by id.
	oldPlain, _ := coolify.Encode(oldCfg, "tok", nil)
	rec.TechnocoreID, rec.ContentVersion, rec.PublishedHash = "rid-c", 1, plaintextHash(oldPlain)
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}

	// Gateway A publishes the topology; B receives it.
	env := coolifyEnvelope(t, id, "rid-c", newCfg, "tok")
	env.ContentVersion = 2
	if _, err := applyEnvelope(st, id, env); err != nil {
		t.Fatal(err)
	}
	rec, _ = st.SecretByID("sec_cool")
	if rec.Coolify == nil || len(rec.Coolify.Servers) != 1 || rec.Coolify.Servers[0].IPEnv != "SERVER_1_IP" {
		t.Fatalf("B did not keep the pulled topology: %+v", rec.Coolify)
	}

	// B makes an unrelated edit: a role on a second server.
	rec.Coolify.Servers = append(rec.Coolify.Servers, coolify.ServerConfig{UUID: "srv-2", Roles: []coolify.RoleConfig{{Name: "worker", Description: "extra"}}})
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	rec, _ = st.SecretByID("sec_cool")
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		t.Fatal("row has no publishable plaintext")
	}
	bundle, err := coolify.Decode(plain)
	if err != nil {
		t.Fatal(err)
	}
	if len(bundle.Config.Servers) != 2 || bundle.Config.Servers[0].IPEnv != "SERVER_1_IP" {
		t.Fatalf("an unrelated edit dropped the IP variable: %+v", bundle.Config.Servers)
	}
	_ = coord
}

// When the stamp cannot complete, the publish is not reported as a success: the
// failure is recorded and a previous count is not cleared.
func TestStampFailureIsRecordedNotCleared(t *testing.T) {
	var id tc.Identity
	// A coordinator that accepts the envelope but returns no resource id.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/gateways":
			_ = jsonEncode(w, map[string]any{"gateways": []remoteGateway{{
				PrincipalID:      id.PrincipalID,
				Name:             "gw",
				Status:           "active",
				EncryptionPubKey: id.EncryptionPublicKey,
				Fingerprint:      id.Fingerprint(),
			}}})
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/secrets":
			w.WriteHeader(http.StatusCreated)
			_ = jsonEncode(w, map[string]any{})
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	var st *store.Store
	var dataDir string
	st, dataDir, id = enrolledShareEnv(t, srv.URL)
	old := serverHTTP
	serverHTTP = srv.Client()
	defer func() { serverHTTP = old }()

	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	addCoolifyRow(t, st, cfg)
	// A previous failure the pass must not clear.
	rec, _ := st.SecretByID("sec_cool")
	rec.PublishFailures, rec.PublishError = 2, "old failure"
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}

	if err := publishAllSecrets(st, dataDir); err == nil {
		t.Fatal("a stamp failure did not surface as an error")
	}
	rec, _ = st.SecretByID("sec_cool")
	if rec.PublishFailures != 3 || rec.PublishError == "" {
		t.Fatalf("stamp failure was not recorded: failures=%d error=%q", rec.PublishFailures, rec.PublishError)
	}
	if rec.TechnocoreID != "" {
		t.Fatalf("a failed stamp wrote a resource id: %q", rec.TechnocoreID)
	}
}

// stampAfterShare reports a missing row instead of returning silently.
func TestStampMissingRowIsAnError(t *testing.T) {
	st := testStore(t)
	err := stampAfterShare(st, ShareInput{ID: "missing", Name: "x", Plaintext: "plain"}, map[string]any{"resource_id": "rid"}, nil)
	if !errors.Is(err, errNoLocalRowForStamp) {
		t.Fatalf("missing row did not report errNoLocalRowForStamp: %v", err)
	}
}

// A topology save that lands while the publish is in flight survives the stamp.
func TestTopologySaveDuringPublishSurvives(t *testing.T) {
	coord := &fakeCoord{resourceID: "rid-c"}
	base := coord.handler()
	var st *store.Store
	// The hook is the coordinator itself, so the concurrent save lands between
	// shareWith and the stamp. The identity must point at this server.
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/api/v1/secrets" && st != nil {
			cur, ok := st.SecretByID("sec_cool")
			if ok {
				cur.Coolify.Servers = []coolify.ServerConfig{{UUID: "srv-9", IPEnv: "SERVER_9_IP"}}
				_ = st.ReplaceSecret(cur)
			}
		}
		base(w, r)
	}))
	defer srv.Close()

	var dataDir string
	var id tc.Identity
	st, dataDir, id = enrolledShareEnv(t, srv.URL)
	coord.setGateways([]remoteGateway{{
		PrincipalID:      id.PrincipalID,
		Name:             "gw",
		Status:           "active",
		EncryptionPubKey: id.EncryptionPublicKey,
		Fingerprint:      id.Fingerprint(),
	}})
	old := serverHTTP
	serverHTTP = srv.Client()
	defer func() { serverHTTP = old }()

	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	addCoolifyRow(t, st, cfg)

	if err := publishAllSecrets(st, dataDir); err != nil {
		t.Fatal(err)
	}
	rec, _ := st.SecretByID("sec_cool")
	if rec.Coolify == nil || len(rec.Coolify.Servers) != 1 || rec.Coolify.Servers[0].IPEnv != "SERVER_9_IP" {
		t.Fatalf("a save during the publish was lost: %+v", rec.Coolify)
	}
	if rec.TechnocoreID != "rid-c" {
		t.Fatalf("the stamp was not applied after the concurrent save: %+v", rec)
	}
}

// A newer coordinator version replaces an unpublished local edit. The discard
// is logged and a stale publish failure is cleared.
func TestPullOverUnpublishedEditDiscardsAndClears(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://s", "gw")
	if err != nil {
		t.Fatal(err)
	}
	baseCfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	// The coordinator holds baseCfg. The local row has an unpublished edit
	// (srv-1), and the coordinator's newer version carries a different change
	// (srv-2), so this is a genuine discard and not a rebase of unchanged bytes.
	published, _ := coolify.Encode(baseCfg, "tok", nil)
	edited := baseCfg
	edited.Servers = []coolify.ServerConfig{{UUID: "srv-1", IPEnv: "SERVER_1_IP"}}
	newer := baseCfg
	newer.Servers = []coolify.ServerConfig{{UUID: "srv-2", IPEnv: "SERVER_2_IP"}}

	rec := store.SecretRec{
		ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true,
		Coolify: &edited, Value: "tok", CreatedAt: time.Now().UTC(),
		TechnocoreID: "rid-c", ContentVersion: 1, PublishedHash: plaintextHash(published),
		PublishFailures: 3, PublishError: "stale content_version",
	}
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}

	var buf bytes.Buffer
	oldOut := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(oldOut)

	env := coolifyEnvelope(t, id, "rid-c", newer, "tok")
	env.ContentVersion = 2
	if _, err := applyEnvelope(st, id, env); err != nil {
		t.Fatal(err)
	}
	got, _ := st.SecretByID("sec_cool")
	if got.Coolify == nil || len(got.Coolify.Servers) != 1 || got.Coolify.Servers[0].UUID != "srv-2" {
		t.Fatalf("the newer coordinator copy did not replace the edit: %+v", got.Coolify)
	}
	if got.PublishFailures != 0 || got.PublishError != "" {
		t.Fatalf("a stale publish failure survived the overwrite: %+v", got)
	}
	if !strings.Contains(buf.String(), "discard unpublished local edit") {
		t.Fatalf("the discard was not logged: %q", buf.String())
	}
}

// Nudge is safe before a reconciler installs the hook.
func TestNudgeBeforeHookIsANoOp(t *testing.T) {
	SetNudgeHook(nil)
	Nudge() // must not panic
}

func jsonEncode(w http.ResponseWriter, v any) error {
	w.Header().Set("Content-Type", "application/json")
	return json.NewEncoder(w).Encode(v)
}

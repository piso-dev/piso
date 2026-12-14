package technocore

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"piso/gateway/internal/coolify"
	"piso/gateway/internal/store"
	tc "piso/internal/technocore"
)

// repairCoord serves the two coordinator reads the repair pass makes and
// records the resource deletions it asks for.
type repairCoord struct {
	mu       sync.Mutex
	gateways []remoteGateway
	objects  []envelope
	deleted  []string
}

func (f *repairCoord) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/gateways":
			_ = json.NewEncoder(w).Encode(map[string]any{"gateways": f.gateways})
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/sync/secrets":
			_ = json.NewEncoder(w).Encode(map[string]any{"objects": f.objects})
		case r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, "/api/v1/secrets/"):
			f.deleted = append(f.deleted, strings.TrimPrefix(r.URL.Path, "/api/v1/secrets/"))
			_ = json.NewEncoder(w).Encode(map[string]any{"content_version": 9})
		default:
			http.NotFound(w, r)
		}
	}
}

func repairEnv(t *testing.T) (*store.Store, string, tc.Identity, *repairCoord) {
	t.Helper()
	coord := &repairCoord{}
	srv := httptest.NewServer(coord.handler())
	t.Cleanup(srv.Close)
	st, dataDir, id := enrolledShareEnv(t, srv.URL)
	coord.gateways = []remoteGateway{{
		PrincipalID:      id.PrincipalID,
		Name:             "gw",
		Status:           "active",
		EncryptionPubKey: id.EncryptionPublicKey,
		Fingerprint:      id.Fingerprint(),
	}}
	old := serverHTTP
	serverHTTP = srv.Client()
	t.Cleanup(func() { serverHTTP = old })
	return st, dataDir, id, coord
}

func at(ts string) *time.Time {
	t, err := time.Parse(time.RFC3339, ts)
	if err != nil {
		panic(err)
	}
	return &t
}

func addCoolify(t *testing.T, st *store.Store, rec store.SecretRec) {
	t.Helper()
	if err := st.AddSecret(rec); err != nil {
		t.Fatal(err)
	}
}

// A dry run reports the plan and changes nothing.
func TestRepairDryRunChangesNothing(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	oldCfg, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	oldCfg.Servers = []coolify.ServerConfig{{UUID: "srv-1", PortRange: "8000-8002"}}
	oldPlain, _ := coolify.Encode(oldCfg, "tok", nil)
	newPlain, _ := coolify.Encode(oldCfg, "tok", nil)

	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &oldCfg, Value: "tok", CreatedAt: time.Now().UTC()})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid1", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &oldCfg, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(oldPlain)})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid2", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &oldCfg, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid2", ContentVersion: 2, PublishedHash: plaintextHash(newPlain)})
	env1 := coolifyEnvelope(t, id, "rid1", oldCfg, "tok")
	env1.ContentVersion, env1.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	env2 := coolifyEnvelope(t, id, "rid2", oldCfg, "tok")
	env2.ContentVersion, env2.ContentUpdatedAt = 2, at("2026-02-01T00:00:00Z")
	coord.objects = []envelope{env1, env2}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if !report.DryRun || report.Applied {
		t.Fatalf("dry run reported apply: %+v", report)
	}
	if len(report.Connections) != 1 || report.Connections[0].Action != "plan" {
		t.Fatalf("dry run did not plan: %+v", report.Connections)
	}
	plan := report.Connections[0]
	if plan.Kept != "rid2" || len(plan.Revoke) != 1 || plan.Revoke[0] != "rid1" || len(plan.DeleteRows) != 2 {
		t.Fatalf("dry run plan wrong: %+v", plan)
	}
	if len(coord.deleted) != 0 {
		t.Fatalf("dry run revoked: %v", coord.deleted)
	}
	if len(st.Secrets()) != 3 {
		t.Fatalf("dry run deleted rows: %d", len(st.Secrets()))
	}
	if st.RepairSealedAt() != "" {
		t.Fatalf("dry run set the marker: %q", st.RepairSealedAt())
	}
}

// Apply keeps the newest copy even when it is smaller: the edit that removed a
// server must not be reverted by an older, larger copy.
func TestRepairApplyKeepsNewestEvenWhenSmaller(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	older, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	older.Servers = []coolify.ServerConfig{
		{UUID: "srv-1", PortRange: "8000-8002"},
		{UUID: "srv-2", Roles: []coolify.RoleConfig{{Name: "database"}}},
	}
	newer := older
	newer.Servers = []coolify.ServerConfig{{UUID: "srv-1", PortRange: "8000-8002"}} // srv-2 removed
	olderPlain, _ := coolify.Encode(older, "tok", nil)
	newerPlain, _ := coolify.Encode(newer, "tok", nil)

	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &older, Value: "tok", CreatedAt: time.Now().UTC()})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid1", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &older, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 5, PublishedHash: plaintextHash(olderPlain)})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid2", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &newer, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid2", ContentVersion: 1, PublishedHash: plaintextHash(newerPlain)})
	env1 := coolifyEnvelope(t, id, "rid1", older, "tok")
	env1.ContentVersion, env1.ContentUpdatedAt = 5, at("2026-01-01T00:00:00Z")
	env2 := coolifyEnvelope(t, id, "rid2", newer, "tok")
	env2.ContentVersion, env2.ContentUpdatedAt = 1, at("2026-03-01T00:00:00Z")
	coord.objects = []envelope{env1, env2}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true, ConfirmAllGatewaysUpgraded: true})
	if err != nil {
		t.Fatal(err)
	}
	if !report.Applied || !report.Connections[0].Stamped {
		t.Fatalf("apply did not stamp: %+v", report.Connections[0])
	}
	if report.Connections[0].Kept != "rid2" {
		t.Fatalf("the newer, smaller copy did not win: %+v", report.Connections[0])
	}
	if len(coord.deleted) != 1 || coord.deleted[0] != "rid1" {
		t.Fatalf("wrong revoke set: %v", coord.deleted)
	}
	rows := st.Secrets()
	if len(rows) != 1 || rows[0].ID != "sec_cool" {
		t.Fatalf("duplicates not removed: %+v", rows)
	}
	got := rows[0]
	if got.TechnocoreID != "rid2" || got.ContentVersion != 1 {
		t.Fatalf("survivor not stamped with the kept resource: %+v", got)
	}
	if got.Coolify == nil || len(got.Coolify.Servers) != 1 {
		t.Fatalf("the newer (smaller) topology was not kept: %+v", got.Coolify)
	}
	if st.RepairSealedAt() == "" {
		t.Fatal("apply did not record the marker")
	}
}

// A local unpublished edit outranks every published copy.
func TestRepairKeepsLocalUnpublishedEdit(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	published, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	edited := published
	edited.Servers = []coolify.ServerConfig{{UUID: "srv-9", PortRange: "9000"}}
	publishedPlain, _ := coolify.Encode(published, "tok", nil)
	editedPlain, _ := coolify.Encode(edited, "tok", nil)

	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &edited, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(publishedPlain)})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid2", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &published, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid2", ContentVersion: 9, PublishedHash: plaintextHash(publishedPlain)})
	env1 := coolifyEnvelope(t, id, "rid1", published, "tok")
	env1.ContentVersion, env1.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	env2 := coolifyEnvelope(t, id, "rid2", published, "tok")
	env2.ContentVersion, env2.ContentUpdatedAt = 9, at("2026-05-01T00:00:00Z")
	coord.objects = []envelope{env1, env2}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true, ConfirmAllGatewaysUpgraded: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Connections[0].Reason != "keeping an unpublished local edit" {
		t.Fatalf("the local edit was not preferred: %+v", report.Connections[0])
	}
	got, _ := st.SecretByID("sec_cool")
	if got.Coolify == nil || len(got.Coolify.Servers) != 1 || got.Coolify.Servers[0].UUID != "srv-9" {
		t.Fatalf("the unpublished edit was lost: %+v", got.Coolify)
	}
	// The survivor keeps the kept resource id but its hash differs, so the next
	// publish will push the edit.
	if got.TechnocoreID != "rid2" || got.PublishedHash == plaintextHash(editedPlain) {
		t.Fatalf("stamp is not set up to republish the edit: %+v", got)
	}
	_ = coord
}

// Two conflicting local edits are left for a human.
func TestRepairSkipsConflictingLocalEdits(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	base, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	published, _ := coolify.Encode(base, "tok", nil)
	editA, editB := base, base
	editA.Servers = []coolify.ServerConfig{{UUID: "a"}}
	editB.Servers = []coolify.ServerConfig{{UUID: "b"}}
	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &editA, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(published)})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid2", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &editB, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid2", ContentVersion: 2, PublishedHash: plaintextHash(published)})
	env := coolifyEnvelope(t, id, "rid1", base, "tok")
	env.ContentVersion, env.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	coord.objects = []envelope{env}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true, ConfirmAllGatewaysUpgraded: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Connections[0].Action != "skipped" {
		t.Fatalf("conflicting edits were not skipped: %+v", report.Connections[0])
	}
	if len(st.Secrets()) != 2 || len(coord.deleted) != 0 {
		t.Fatalf("a skipped connection was changed: rows=%d deleted=%v", len(st.Secrets()), coord.deleted)
	}
}

// Apply without the rollout confirmation is refused and changes nothing.
func TestRepairRefusesApplyWithoutConfirmation(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	cfg, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	plain, _ := coolify.Encode(cfg, "tok", nil)
	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC()})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid1", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(plain)})
	env := coolifyEnvelope(t, id, "rid1", cfg, "tok")
	env.ContentVersion, env.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	coord.objects = []envelope{env}

	if _, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true}); err == nil {
		t.Fatal("apply without confirmation was allowed")
	}
	if len(coord.deleted) != 0 || len(st.Secrets()) != 2 {
		t.Fatalf("a refused apply changed state: deleted=%v rows=%d", coord.deleted, len(st.Secrets()))
	}
}

// Rules that point at a deleted duplicate are rewritten to the survivor.
func TestRepairRewritesRuleReferences(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	cfg, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	plain, _ := coolify.Encode(cfg, "tok", nil)
	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC()})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid1", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(plain)})
	if err := st.AddRule(store.RuleRec{ID: "rule_1", SecretID: "tc_rid1", Placeholder: "piso_x", Host: "example.com"}); err != nil {
		t.Fatal(err)
	}
	env := coolifyEnvelope(t, id, "rid1", cfg, "tok")
	env.ContentVersion, env.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	coord.objects = []envelope{env}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true, ConfirmAllGatewaysUpgraded: true})
	if err != nil {
		t.Fatal(err)
	}
	if report.Connections[0].RewrittenRules != 1 {
		t.Fatalf("rule rewrite not reported: %+v", report.Connections[0])
	}
	rules := st.Rules()
	if len(rules) != 1 || rules[0].SecretID != "sec_cool" {
		t.Fatalf("rule still points at the deleted row: %+v", rules)
	}
}

// Active resources with no local row are listed, not revoked.
func TestRepairListsUnmatchedResources(t *testing.T) {
	st, dataDir, id, coord := repairEnv(t)
	cfg, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	plain, _ := coolify.Encode(cfg, "tok", nil)
	addCoolify(t, st, store.SecretRec{ID: "sec_cool", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC()})
	addCoolify(t, st, store.SecretRec{ID: "tc_rid1", Name: "Coolify", Kind: coolify.Kind, GatewayOnly: true, Coolify: &cfg, Value: "tok", CreatedAt: time.Now().UTC(), TechnocoreID: "rid1", ContentVersion: 1, PublishedHash: plaintextHash(plain)})
	// rid2 is active but no local row references it, and its connection key
	// (a different token) matches no local group: a rotation leftover.
	other, _ := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	env1 := coolifyEnvelope(t, id, "rid1", cfg, "tok")
	env1.ContentVersion, env1.ContentUpdatedAt = 1, at("2026-01-01T00:00:00Z")
	env2 := coolifyEnvelope(t, id, "rid2", other, "rotated")
	env2.ContentVersion, env2.ContentUpdatedAt = 4, at("2026-02-01T00:00:00Z")
	coord.objects = []envelope{env1, env2}

	report, err := RepairSealedConnections(st, dataDir, id, RepairOptions{Apply: true, ConfirmAllGatewaysUpgraded: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Unmatched) != 1 || report.Unmatched[0].ResourceID != "rid2" {
		t.Fatalf("rotation leftover not listed: %+v", report.Unmatched)
	}
	for _, d := range coord.deleted {
		if d == "rid2" {
			t.Fatal("an unmatched resource was revoked")
		}
	}
}

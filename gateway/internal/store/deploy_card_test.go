package store

import (
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"

	"piso/gateway/internal/coolify"
)

func deployCardStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "conn", Kind: coolify.Kind, Coolify: &cfg, Value: "real-token",
		Workers: []string{"demo"}, GatewayOnly: true, AllowedHosts: []string{"coolify.example.com"},
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func planJSON(t *testing.T, project string) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(map[string]any{"project": project, "resources": []map[string]any{{"name": "api", "server": "s1", "compose": "services:\n"}}})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestDeployCardCreateIsIdempotentByRequestID(t *testing.T) {
	st := deployCardStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan := planJSON(t, "acme-shop")

	card, created, err := st.ProposeDeployCard(caller, "conn", "req-1", "acme-shop", "", plan, "first deploy")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if card.Version != 1 || card.Status != DeployCardProposed || card.ID == "" {
		t.Fatalf("unexpected card: %+v", card)
	}
	// The same requestId and payload is the same card, not a second one. A
	// different payload under the same requestId is a mistake.
	again, created, err := st.ProposeDeployCard(caller, "conn", "req-1", "acme-shop", "", plan, "first deploy")
	if err != nil || created || again.ID != card.ID {
		t.Fatalf("retry created=%v id=%q err=%v", created, again.ID, err)
	}
	if _, _, err := st.ProposeDeployCard(caller, "conn", "req-1", "acme-shop", "", planJSON(t, "other"), "first deploy"); err == nil {
		t.Fatal("a changed payload under the same requestId was accepted")
	}
}

func TestDeployCardUpdateIsVersionFenced(t *testing.T) {
	st := deployCardStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	card, _, err := st.ProposeDeployCard(caller, "conn", "req-2", "acme-shop", "", planJSON(t, "acme-shop"), "first")
	if err != nil {
		t.Fatal(err)
	}

	// A stale version is refused, so an agent cannot overwrite a change it did
	// not see.
	if _, err := st.UpdateDeployCard(caller, card.ID, card.Version+1, "acme-shop", "", planJSON(t, "acme-shop"), "second"); !errors.Is(err, ErrDeployCardConflict) {
		t.Fatalf("stale update err=%v, want conflict", err)
	}

	updated, err := st.UpdateDeployCard(caller, card.ID, card.Version, "acme-shop", "", planJSON(t, "acme-shop-v2"), "second")
	if err != nil {
		t.Fatal(err)
	}
	if updated.Version != 2 || len(updated.History) != 1 {
		t.Fatalf("unexpected update: %+v", updated)
	}

	reverted, err := st.RevertDeployCard(caller, card.ID, updated.Version)
	if err != nil {
		t.Fatal(err)
	}
	if reverted.Version != 3 || len(reverted.History) != 0 {
		t.Fatalf("unexpected revert: %+v", reverted)
	}
	if string(reverted.Plan) != string(card.Plan) {
		t.Fatalf("revert restored %s, want %s", reverted.Plan, card.Plan)
	}
}

func TestDeployCardIsWorkerScoped(t *testing.T) {
	st := deployCardStore(t)
	owner := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	card, _, err := st.ProposeDeployCard(owner, "conn", "req-3", "acme-shop", "", planJSON(t, "acme-shop"), "first")
	if err != nil {
		t.Fatal(err)
	}
	intruder := WorkerRec{Name: "piso-worker-other", Slug: "other"}
	if _, err := st.UpdateDeployCard(intruder, card.ID, 1, "acme-shop", "", planJSON(t, "acme-shop"), "x"); err == nil {
		t.Fatal("a worker outside the card's owner updated it")
	}
}

func TestDeployCardRefusesAnUnassignedConnection(t *testing.T) {
	st := deployCardStore(t)
	outside := WorkerRec{Name: "piso-worker-other", Slug: "other"}
	if _, _, err := st.ProposeDeployCard(outside, "conn", "req-4", "acme-shop", "", planJSON(t, "acme-shop"), "first"); err == nil {
		t.Fatal("a worker outside the connection scope created a card")
	}
}

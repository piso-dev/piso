package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/namecheap"
)

func dnsTestStore(t *testing.T) *Store {
	t.Helper()
	dir := t.TempDir()
	st, err := New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), filepath.Join(dir, "patterns.json"), filepath.Join(dir, "activities.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"}
	// Gateway-only, as the save handler writes it: no placeholder and no env
	// key, so worker scope has to be resolved without any env material.
	if err := st.AddSecret(SecretRec{ID: "nc1", Name: "namecheap", Kind: namecheap.Kind, Namecheap: &cfg, Value: "key", GatewayOnly: true, Workers: []string{"demo"}}); err != nil {
		t.Fatal(err)
	}
	return st
}

var dnsLive = []namecheap.Record{{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800}}

func TestProposeDNSChangeIsIdempotentAndScoped(t *testing.T) {
	st := dnsTestStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	want := append(append([]namecheap.Record(nil), dnsLive...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com.", TTL: 3600})
	first, created, err := st.ProposeDNSChange(caller, "req-1", "nc1", "example.com", namecheap.Revision(dnsLive), want, namecheap.Changes(dnsLive, want), "Point www at the new host")
	if err != nil || !created || first.Status != "proposed" {
		t.Fatalf("%+v %v %v", first, created, err)
	}
	again, created, err := st.ProposeDNSChange(caller, "req-1", "nc1", "example.com", namecheap.Revision(dnsLive), want, namecheap.Changes(dnsLive, want), "Point www at the new host")
	if err != nil || created || again.ID != first.ID || len(st.DNSChanges()) != 1 {
		t.Fatalf("retry was not a read: %+v %v %v", again, created, err)
	}
	if _, _, err := st.ProposeDNSChange(caller, "req-1", "nc1", "example.com", namecheap.Revision(dnsLive), dnsLive, nil, "Point www at the new host"); err == nil {
		t.Fatal("a reused requestId with a different payload was accepted")
	}
	if _, _, err := st.ProposeDNSChange(WorkerRec{Name: "piso-worker-other", Slug: "other"}, "req-2", "nc1", "example.com", namecheap.Revision(dnsLive), want, nil, "x"); err == nil {
		t.Fatal("another worker used a connection it cannot see")
	}
	if _, _, err := st.ProposeDNSChange(caller, "req-3", "nc1", "example.com", "base", []namecheap.Record{{Name: "@", Type: "BOGUS", Address: "x"}}, nil, "x"); err == nil {
		t.Fatal("a record type the client cannot write was accepted")
	}
	if _, _, err := st.ProposeDNSChange(caller, "req-4", "nc1", "example.com", "base", want, nil, "  "); err == nil {
		t.Fatal("an empty rationale was accepted")
	}
}

func TestDNSChangeRecoveryMarksInFlightWriteUnknown(t *testing.T) {
	st := dnsTestStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	want := append(append([]namecheap.Record(nil), dnsLive...), namecheap.Record{Name: "www", Type: "CNAME", Address: "example.com."})
	rec, _, err := st.ProposeDNSChange(caller, "req-1", "nc1", "example.com", namecheap.Revision(dnsLive), want, namecheap.Changes(dnsLive, want), "Point www at the new host")
	if err != nil {
		t.Fatal(err)
	}
	// Simulate a gateway that stopped mid-write: the durable row says applying.
	data, err := os.ReadFile(st.path)
	if err != nil {
		t.Fatal(err)
	}
	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		t.Fatal(err)
	}
	if len(state.ExternalActions) != 1 || state.ExternalActions[0].ID != rec.ID {
		t.Fatalf("proposal not persisted: %+v", state.ExternalActions)
	}
	state.ExternalActions[0].Status = "applying"
	patched, _ := json.MarshalIndent(&state, "", "  ")
	if err := os.WriteFile(st.path, patched, 0o600); err != nil {
		t.Fatal(err)
	}
	reopened, err := New(st.path, st.logPath, st.patternsPath, filepath.Join(filepath.Dir(st.path), "activities.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	row, ok := reopened.DNSChange(rec.ID)
	if !ok || row.Status != "unknown" || row.Retryable {
		t.Fatalf("in-flight write was not quarantined: %+v", row)
	}
	if !strings.Contains(row.Error, "restarted") {
		t.Fatalf("quarantine not explained: %q", row.Error)
	}
}

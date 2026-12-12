package store

import (
	"encoding/json"
	"fmt"
	"testing"

	"piso/gateway/internal/namecheap"
)

func TestNameserverChangeValidateAndGrant(t *testing.T) {
	p := nameserverChangeProvider{}
	if _, ok := lookupActionProvider(ProviderNamecheap, ActionSetNameservers); !ok {
		t.Fatal("the nameserver plan step is not registered")
	}
	cfg, err := (namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpRead, namecheap.OpNSWrite}}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	host := cfg.AllowedHost()
	custom := json.RawMessage(fmt.Sprintf(`{"domain":"example.com","host":%q,"mode":"custom","nameservers":["ns1.x.com","ns2.x.com"],"baseRevision":"r"}`, host))
	if err := p.Validate(custom); err != nil {
		t.Fatalf("custom refused: %v", err)
	}
	def := json.RawMessage(fmt.Sprintf(`{"domain":"example.com","host":%q,"mode":"default","baseRevision":"r"}`, host))
	if err := p.Validate(def); err != nil {
		t.Fatalf("default refused: %v", err)
	}
	single := json.RawMessage(fmt.Sprintf(`{"domain":"example.com","host":%q,"mode":"custom","nameservers":["only.one.com"],"baseRevision":"r"}`, host))
	if err := p.Validate(single); err == nil {
		t.Fatal("a single nameserver was accepted")
	}

	readOnly := SecretRec{Kind: namecheap.Kind, Namecheap: &namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpRead}}}
	if err := p.Revalidate(readOnly, ExternalActionRec{Target: custom, Approved: true}, false); err == nil {
		t.Fatal("the nsWrite grant was not required")
	}
	granted := SecretRec{Kind: namecheap.Kind, Namecheap: &cfg}
	if err := p.Revalidate(granted, ExternalActionRec{Target: custom, Approved: true}, false); err != nil {
		t.Fatalf("a granted connection was refused: %v", err)
	}
	if err := p.Revalidate(granted, ExternalActionRec{Target: custom}, false); err == nil {
		t.Fatal("an unapproved change was allowed")
	}
}

func TestProposeNameserverChangeIdempotent(t *testing.T) {
	st := planStore(t)
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpRead, namecheap.OpNSWrite}}
	if err := st.AddSecret(SecretRec{ID: "nc", Kind: namecheap.Kind, Namecheap: &cfg, Value: "key", Workers: []string{"demo"}, GatewayOnly: true}); err != nil {
		t.Fatal(err)
	}
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	rec, created, err := st.ProposeNameserverChange(caller, "req-ns", "nc", "example.com", "custom", "rev", []string{"ns1.x.com", "ns2.x.com"}, "move to cloudflare")
	if err != nil || !created {
		t.Fatalf("created=%v err=%v", created, err)
	}
	if rec.Mode != "custom" || len(rec.Nameservers) != 2 || rec.BaseRevision != "rev" {
		t.Fatalf("proposal = %+v", rec)
	}
	again, createdAgain, err := st.ProposeNameserverChange(caller, "req-ns", "nc", "example.com", "custom", "rev", []string{"ns1.x.com", "ns2.x.com"}, "move to cloudflare")
	if err != nil || createdAgain || again.ID != rec.ID {
		t.Fatalf("not idempotent: created=%v id=%q err=%v", createdAgain, again.ID, err)
	}
}

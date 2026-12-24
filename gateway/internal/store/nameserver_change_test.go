package store

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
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

func TestExpandNameserverPlanStepTargetPinsRevision(t *testing.T) {
	st := planStore(t)
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpRead, namecheap.OpNSWrite}}
	if err := st.AddSecret(SecretRec{ID: "nc", Kind: namecheap.Kind, Namecheap: &cfg, Value: "key", Workers: []string{"demo"}, GatewayOnly: true}); err != nil {
		t.Fatal(err)
	}
	const getList = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSGetListResult Domain="example.com" IsUsingOurDNS="false"><Nameserver>ns1.old.com</Nameserver><Nameserver>ns2.old.com</Nameserver></DomainDNSGetListResult></CommandResponse></ApiResponse>`
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(getList)), Header: http.Header{}}, nil
	})}
	target := json.RawMessage(`{"domain":"example.com","mode":"custom","nameservers":["ns1.cloudflare.com","ns2.cloudflare.com"]}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderNamecheap, ActionSetNameservers, "nc", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if rev, _ := got["baseRevision"].(string); rev == "" {
		t.Fatalf("baseRevision not pinned: %s", out)
	}
	if got["host"] != cfg.AllowedHost() {
		t.Fatalf("host not pinned: %s", out)
	}
	if err := (nameserverChangeProvider{}).Validate(out); err != nil {
		t.Fatalf("the expanded step is still refused: %v", err)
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

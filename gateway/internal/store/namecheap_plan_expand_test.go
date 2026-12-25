package store

import (
	"context"
	"encoding/json"
	"testing"

	"piso/gateway/internal/namecheap"
)

// The direct proposal path (ProposeDNSChange, ProposeNameserverChange,
// ProposeDomainRegistration) pins the connection host into the stored target.
// A plan step has no such path, so the authoring hook must pin it. Without
// that, the provider's own Validate refuses the step with "the connection host
// was not pinned" and no Namecheap step can ever be added to a plan.

func namecheapPlanHost(t *testing.T) string {
	t.Helper()
	cfg, err := (namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	return cfg.AllowedHost()
}

func TestExpandDNSPlanStepPinsHost(t *testing.T) {
	st := dnsTestStore(t)
	target := json.RawMessage(`{"domain":"example.com","records":[{"name":"@","type":"A","address":"203.0.113.1","ttl":1800}]}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), nil, ProviderNamecheap, ActionSetHosts, "nc1", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["host"] != namecheapPlanHost(t) {
		t.Fatalf("host not pinned: %s", out)
	}
	if err := (dnsSetHostsProvider{}).Validate(out); err != nil {
		t.Fatalf("the expanded step is still refused: %v", err)
	}
}

func TestExpandRegistrationPlanStepPinsHost(t *testing.T) {
	st := registrationStore(t, []string{namecheap.OpRegister}, adaContact(), 25)
	target := json.RawMessage(`{"domain":"newdomain.com","years":1,"priceAmount":"10.87","price":10.87,"priceCurrency":"USD"}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), nil, ProviderNamecheap, ActionRegisterDomain, "nc1", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["host"] != namecheapPlanHost(t) {
		t.Fatalf("host not pinned: %s", out)
	}
	if err := (domainRegisterProvider{}).Validate(out); err != nil {
		t.Fatalf("the expanded step is still refused: %v", err)
	}
}

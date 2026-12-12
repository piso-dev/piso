package store

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/cloudflare"
)

// The DNS plan steps accept a delta (ops) as well as the legacy full set. The
// gateway reads the zone and applies the ops at execution.
func TestProposePlanStoresSession(t *testing.T) {
	st := planStore(t)
	caller := WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	plan, _, err := st.ProposePlan(caller, "s1", "tg-abc123", "DNS change")
	if err != nil {
		t.Fatal(err)
	}
	if plan.Session != "tg-abc123" {
		t.Fatalf("session = %q", plan.Session)
	}
}

// The authoring hook reads the live zone and stores the full pinned set, so the
// approval is of the exact resulting records rather than the delta.
func TestExpandPlanStepTargetExpandsCloudflareDelta(t *testing.T) {
	st := planStore(t)
	acct := strings.Repeat("a", 32)
	zoneID := strings.Repeat("b", 32)
	cfg := cloudflare.Config{AccountID: acct, Allow: []string{cloudflare.OpDNSWrite}}
	if err := st.AddSecret(SecretRec{ID: "cf", Kind: cloudflare.Kind, Cloudflare: &cfg, Value: "tok", Workers: []string{"demo"}, GatewayOnly: true}); err != nil {
		t.Fatal(err)
	}
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return jsonHTTP(200, `{"success":true,"result":[{"id":"r1","type":"A","name":"app.example.com","content":"1.1.1.1","ttl":1}],"result_info":{"total_count":1,"count":1}}`), nil
	})}
	target := json.RawMessage(`{"accountId":"` + acct + `","zoneId":"` + zoneID + `","zone":"example.com","ops":[{"op":"set","type":"A","name":"app.example.com","value":"9.9.9.9"}]}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCloudflare, ActionDNSRecords, "cf", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got["baseRevision"] == nil || got["baseRevision"] == "" {
		t.Fatalf("baseRevision not pinned: %s", out)
	}
	if _, stillOps := got["ops"]; stillOps {
		t.Fatalf("ops were not expanded: %s", out)
	}
	records, _ := got["records"].([]any)
	if len(records) != 1 {
		t.Fatalf("records = %v", got["records"])
	}
}

func TestDNSPlanStepsAcceptDeltas(t *testing.T) {
	zoneID := strings.Repeat("a", 32)
	cf := json.RawMessage(`{"accountId":"acct","zoneId":"` + zoneID + `","baseRevision":"rev","ops":[{"op":"set","type":"A","name":"app.example.com","value":"1.2.3.4"}]}`)
	if err := (cfDNSRecordsProvider{}).Validate(cf); err != nil {
		t.Fatalf("cloudflare ops target refused: %v", err)
	}
	nc := json.RawMessage(`{"domain":"example.com","baseRevision":"rev","host":"api.namecheap.com","ops":[{"op":"add","type":"A","name":"app","address":"1.2.3.4"}]}`)
	if err := (dnsSetHostsProvider{}).Validate(nc); err != nil {
		t.Fatalf("namecheap ops target refused: %v", err)
	}
	bad := json.RawMessage(`{"accountId":"acct","zoneId":"` + zoneID + `","baseRevision":"rev","ops":[{"op":"bogus","type":"A","name":"x","value":"1"}]}`)
	if err := (cfDNSRecordsProvider{}).Validate(bad); err == nil {
		t.Fatal("an unknown cloudflare op was accepted")
	}
	badNC := json.RawMessage(`{"domain":"example.com","baseRevision":"rev","host":"api.namecheap.com","ops":[{"op":"add","type":"A","name":"app"}]}`)
	if err := (dnsSetHostsProvider{}).Validate(badNC); err == nil {
		t.Fatal("a namecheap op with no address was accepted")
	}
}

package mcp

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/cloudflare"
	"piso/gateway/internal/store"
)

func cfResponse(status int, body string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: http.Header{}}
}

func TestCloudflareDNSGetReturnsManagedRecordsAndRevision(t *testing.T) {
	st := activityStore(t)
	zoneID := strings.Repeat("b", 32)
	cfg := cloudflare.Config{AccountID: strings.Repeat("a", 32), Allow: []string{cloudflare.OpDNSWrite}}
	if err := st.AddSecret(store.SecretRec{
		ID: "cf", Kind: cloudflare.Kind, Cloudflare: &cfg, Value: "tok",
		Workers: []string{"demo"}, GatewayOnly: true, AllowedHosts: []string{"api.cloudflare.com"},
	}); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, t.TempDir())
	h.CloudflareHTTPClient = &http.Client{Transport: gitTransport(func(r *http.Request) (*http.Response, error) {
		switch {
		case strings.HasSuffix(r.URL.Path, "/zones"):
			return cfResponse(200, `{"success":true,"result":[{"id":"`+zoneID+`","name":"example.com","status":"active","name_servers":["ns1.example.com"]}],"result_info":{"total_count":1,"count":1}}`), nil
		case strings.Contains(r.URL.Path, "/dns_records"):
			return cfResponse(200, `{"success":true,"result":[{"id":"r1","type":"A","name":"app.example.com","content":"1.2.3.4"},{"id":"r2","type":"NS","name":"example.com","content":"ns1.example.com"}],"result_info":{"total_count":2,"count":2}}`), nil
		}
		return cfResponse(404, `{"success":false,"errors":[{"message":"no"}]}`), nil
	})}
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	tool, ok := h.tools["cloudflare_dns_get"]
	if !ok || tool.Write {
		t.Fatal("cloudflare_dns_get is not registered as read-only")
	}
	result, rpcErr := tool.Call(caller, json.RawMessage(`{"zone":"example.com"}`))
	if rpcErr != nil {
		t.Fatal(rpcErr)
	}
	listing := result.(CloudflareDNSListing)
	if !listing.Complete || len(listing.Zones) != 1 {
		t.Fatalf("unexpected listing: %+v", listing)
	}
	z := listing.Zones[0]
	if z.ZoneID != zoneID || z.Zone != "example.com" {
		t.Fatalf("zone identity wrong: %+v", z)
	}
	if z.Revision == "" {
		t.Fatal("the revision must be returned for a plan step to pin")
	}
	// The zone's own NS record is excluded from the desired managed set.
	if len(z.Records) != 1 || z.Records[0].Type != "A" || z.Records[0].Content != "1.2.3.4" {
		t.Fatalf("managed records wrong: %+v", z.Records)
	}
	if z.Truncated {
		t.Fatal("a small zone must not be reported truncated")
	}
}

func TestCloudflareDNSGetRequiresZone(t *testing.T) {
	st := activityStore(t)
	h := New(st, nil, t.TempDir())
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	if _, rpcErr := h.tools["cloudflare_dns_get"].Call(caller, json.RawMessage(`{}`)); rpcErr == nil {
		t.Fatal("a call without zone or zoneId was accepted")
	}
	if _, rpcErr := h.tools["cloudflare_dns_get"].Call(caller, json.RawMessage(`{"bogus":1}`)); rpcErr == nil {
		t.Fatal("an unknown argument was accepted")
	}
}

func TestCloudflareR2ProposalToolsRemoved(t *testing.T) {
	st := activityStore(t)
	h := New(st, nil, t.TempDir())
	if _, ok := h.tools["cloudflare_r2_bucket_propose"]; ok {
		t.Fatal("cloudflare_r2_bucket_propose should be removed")
	}
	if _, ok := h.tools["cloudflare_r2_bucket_status"]; ok {
		t.Fatal("cloudflare_r2_bucket_status should be removed")
	}
}

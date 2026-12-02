package mcp

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/store"
)

// namecheapTransport serves canned API responses so the tests stay off the
// network and on the pinned endpoint.
type namecheapTransport func(*http.Request) (*http.Response, error)

func (f namecheapTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func namecheapReply(body string) *http.Response {
	return &http.Response{
		StatusCode: 200,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{"Content-Type": []string{"application/xml"}},
	}
}

const namecheapDomainList = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.domains.getList">
    <DomainGetListResult>
      <Domain ID="1" Name="example.com" Expires="01/01/2027" IsExpired="false" IsLocked="true" AutoRenew="true" IsOurDNS="true" />
    </DomainGetListResult>
  </CommandResponse>
</ApiResponse>`

const namecheapHosts = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <Host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`

func seedNamecheap(t *testing.T, st *store.Store, workers []string) {
	t.Helper()
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"}
	// A real Namecheap connection is gateway-only: no placeholder and no env
	// key, so this also proves the tools find it by assignment alone.
	if err := st.AddSecret(store.SecretRec{
		ID:          "nc1",
		Name:        "namecheap",
		Kind:        namecheap.Kind,
		Namecheap:   &cfg,
		Value:       "secret-key",
		GatewayOnly: true,
		Workers:     workers,
	}); err != nil {
		t.Fatal(err)
	}
}

func TestNamecheapDomainsListUsesTheSecretKey(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	var sawKey bool
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		form := string(body)
		sawKey = strings.Contains(form, "ApiKey=secret-key") && strings.Contains(form, "ClientIp=203.0.113.10")
		if r.URL.Host != "api.namecheap.com" {
			t.Fatalf("call left the pinned endpoint: %s", r.URL)
		}
		return namecheapReply(namecheapDomainList), nil
	})}
	result, rpcErr := h.toolNamecheapDomainsList(store.WorkerRec{Slug: "demo"}, nil)
	if rpcErr != nil {
		t.Fatalf("domains_list: %s", rpcErr.Message)
	}
	out := result.(NamecheapListing)
	if !sawKey {
		t.Fatal("API key or client IP was not sent as a form field")
	}
	if !out.Complete || len(out.Connections) != 1 || len(out.Connections[0].Domains) != 1 {
		t.Fatalf("unexpected listing: %+v", out)
	}
	if out.Connections[0].Domains[0].Name != "example.com" || !out.Connections[0].Domains[0].UsingDNS {
		t.Fatalf("domain not parsed: %+v", out.Connections[0].Domains[0])
	}
}

func TestNamecheapHidesOtherWorkersConnections(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"other"})
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(*http.Request) (*http.Response, error) {
		t.Fatal("out-of-scope connection was used")
		return nil, nil
	})}
	result, rpcErr := h.toolNamecheapDomainsList(store.WorkerRec{Slug: "demo"}, nil)
	if rpcErr != nil {
		t.Fatalf("domains_list: %s", rpcErr.Message)
	}
	out := result.(NamecheapListing)
	if len(out.Connections) != 0 || !out.Complete {
		t.Fatalf("another worker's connection leaked: %+v", out)
	}
	if _, rpcErr := h.toolNamecheapDNSGet(store.WorkerRec{Slug: "demo"}, []byte(`{"domain":"example.com"}`)); rpcErr == nil {
		t.Fatal("dns_get should report that no connection is assigned")
	}
}

func TestNamecheapDNSGetReturnsRevision(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(r *http.Request) (*http.Response, error) {
		if !strings.Contains(r.URL.Path, "xml.response") {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		return namecheapReply(namecheapHosts), nil
	})}
	result, rpcErr := h.toolNamecheapDNSGet(store.WorkerRec{Slug: "demo"}, []byte(`{"domain":"example.com"}`))
	if rpcErr != nil {
		t.Fatalf("dns_get: %s", rpcErr.Message)
	}
	set := result.(namecheap.RecordSet)
	if len(set.Records) != 1 || set.Records[0].Address != "203.0.113.1" {
		t.Fatalf("records not parsed: %+v", set)
	}
	if len(set.Revision) != 64 {
		t.Fatalf("revision missing: %q", set.Revision)
	}
}

func TestNamecheapRefusesUnknownArguments(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	h := New(st, nil, t.TempDir())
	if _, rpcErr := h.toolNamecheapDNSGet(store.WorkerRec{Slug: "demo"}, []byte(`{"domain":"example.com","extra":true}`)); rpcErr == nil {
		t.Fatal("unknown field should be rejected")
	}
	if _, rpcErr := h.toolNamecheapDomainsList(store.WorkerRec{Slug: "demo"}, []byte(`{"x":1}`)); rpcErr == nil {
		t.Fatal("domains_list should take no arguments")
	}
}

func TestNamecheapReportsInternetDisabled(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	h := New(st, nil, t.TempDir())
	if _, rpcErr := h.toolNamecheapDomainsList(store.WorkerRec{Slug: "demo", InternetDisabled: true}, nil); rpcErr == nil {
		t.Fatal("internet-disabled worker should be refused")
	}
}

// namecheapProposeHarness seeds a connection whose zone read returns
// namecheapHosts, and returns the handler, store, and the live revision.
func namecheapProposeHarness(t *testing.T) (*Handler, *store.Store, string) {
	t.Helper()
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(*http.Request) (*http.Response, error) {
		return namecheapReply(namecheapHosts), nil
	})}
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"}
	set, err := namecheap.GetHosts(context.Background(), h.NamecheapHTTPClient, cfg, "secret-key", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	return h, st, set.Revision
}

func TestNamecheapDNSProposeShowsTheDiffAndIsScoped(t *testing.T) {
	h, st, revision := namecheapProposeHarness(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	args := fmt.Sprintf(`{"domain":"example.com","baseRevision":%q,"rationale":"Point www at the new host","requestId":"req-1","records":[{"name":"@","type":"A","address":"203.0.113.1","ttl":1800},{"name":"www","type":"CNAME","address":"example.com.","ttl":3600}]}`, revision)
	result, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(args))
	if rpcErr != nil {
		t.Fatalf("propose: %s", rpcErr.Message)
	}
	proposal := result.(NamecheapDNSProposal)
	if proposal.Status != "proposed" {
		t.Fatalf("unexpected proposal: %+v", proposal)
	}
	// The diff reports the untouched record too, so a reviewer sees that the
	// write rewrites it unchanged rather than deleting it.
	actions := map[string]int{}
	for _, c := range proposal.Changes {
		actions[c.Action]++
	}
	if actions["add"] != 1 || actions["unchanged"] != 1 {
		t.Fatalf("unexpected diff: %+v", proposal.Changes)
	}
	// A worker that restarted under the same slug still sees its proposal.
	status, rpcErr := h.toolNamecheapDNSStatus(store.WorkerRec{Name: "other", Slug: "demo"}, []byte(fmt.Sprintf(`{"requestId":"req-1"}`)))
	if rpcErr != nil {
		t.Fatalf("status: %s", rpcErr.Message)
	}
	if got := status.(map[string]any)["changes"].([]NamecheapDNSProposal); len(got) != 1 || got[0].ID != proposal.ID {
		t.Fatalf("proposal not visible to its slug: %+v", got)
	}
	// Another worker cannot even ask about it.
	if _, rpcErr := h.toolNamecheapDNSStatus(store.WorkerRec{Name: "piso-worker-other", Slug: "other"}, []byte(`{"id":"`+proposal.ID+`"}`)); rpcErr == nil {
		t.Fatal("another worker read this proposal")
	}
	if len(st.DNSChanges()) != 1 {
		t.Fatalf("proposal not stored: %+v", st.DNSChanges())
	}
}

func TestNamecheapDNSProposeRefusesStaleOrEmptyChanges(t *testing.T) {
	h, st, revision := namecheapProposeHarness(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	stale := fmt.Sprintf(`{"domain":"example.com","baseRevision":"deadbeef","rationale":"x","requestId":"req-1","records":[{"name":"www","type":"A","address":"203.0.113.9"}]}`)
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(stale)); rpcErr == nil {
		t.Fatal("a stale baseRevision was accepted")
	}
	noop := fmt.Sprintf(`{"domain":"example.com","baseRevision":%q,"rationale":"x","requestId":"req-2","records":[{"name":"@","type":"A","address":"203.0.113.1","ttl":1800}]}`, revision)
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(noop)); rpcErr == nil {
		t.Fatal("an unchanged record set was proposed")
	}
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(`{"domain":"example.com","baseRevision":"x","rationale":"x","requestId":"req-3","records":[{"name":"www","type":"BOGUS","address":"x"}]}`)); rpcErr == nil {
		t.Fatal("an unwritable record type was accepted")
	}
	if len(st.DNSChanges()) != 0 {
		t.Fatal("a refused proposal was stored")
	}
}

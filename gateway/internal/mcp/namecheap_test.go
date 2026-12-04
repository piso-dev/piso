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
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{namecheap.OpDNSWrite}}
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

const namecheapDDNSHosts = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" IsDDNSEnabled="true" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`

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
	h, st, _ := namecheapProposeHarness(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	args := `{"domain":"example.com","rationale":"Point www at the new host","requestId":"req-1","ops":[{"op":"add","name":"www","type":"CNAME","address":"example.com.","ttl":3600}]}`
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

func TestNamecheapDNSProposeRefusesBadDeltas(t *testing.T) {
	h, st, _ := namecheapProposeHarness(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	// add of the record that is already there exactly is a no-op.
	noop := `{"domain":"example.com","rationale":"x","requestId":"req-1","ops":[{"op":"add","name":"@","type":"A","address":"203.0.113.1","ttl":1800}]}`
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(noop)); rpcErr == nil {
		t.Fatal("an unchanged record set was proposed")
	}
	// A remove that matches nothing means the worker's view is stale.
	missing := `{"domain":"example.com","rationale":"x","requestId":"req-2","ops":[{"op":"remove","name":"old","type":"CNAME"}]}`
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(missing)); rpcErr == nil {
		t.Fatal("a remove that matched nothing was accepted")
	}
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(`{"domain":"example.com","rationale":"x","requestId":"req-3","ops":[{"op":"add","name":"www","type":"BOGUS","address":"x"}]}`)); rpcErr == nil {
		t.Fatal("an unwritable record type was accepted")
	}
	if len(st.DNSChanges()) != 0 {
		t.Fatal("a refused proposal was stored")
	}
}

func TestNamecheapDNSProposeRequiresTheWriteGrant(t *testing.T) {
	st := activityStore(t)
	// Same connection, but without dnsWrite in the granted operations.
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10"}
	if err := st.AddSecret(store.SecretRec{ID: "nc1", Name: "namecheap", Kind: namecheap.Kind, Namecheap: &cfg, Value: "secret-key", GatewayOnly: true, Workers: []string{"demo"}}); err != nil {
		t.Fatal(err)
	}
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(*http.Request) (*http.Response, error) {
		return namecheapReply(namecheapHosts), nil
	})}
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	args := `{"domain":"example.com","rationale":"x","requestId":"req-1","ops":[{"op":"add","name":"www","type":"CNAME","address":"example.com."}]}`
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(args)); rpcErr == nil {
		t.Fatal("a connection without dnsWrite proposed a DNS write")
	}
}

func TestNamecheapDNSProposeRefusesDynamicDNS(t *testing.T) {
	st := activityStore(t)
	seedNamecheap(t, st, []string{"demo"})
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = &http.Client{Transport: namecheapTransport(func(*http.Request) (*http.Response, error) {
		return namecheapReply(namecheapDDNSHosts), nil
	})}
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	args := `{"domain":"example.com","rationale":"x","requestId":"req-1","ops":[{"op":"add","name":"www","type":"CNAME","address":"example.com."}]}`
	if _, rpcErr := h.toolNamecheapDNSPropose(caller, []byte(args)); rpcErr == nil {
		t.Fatal("a zone with a Dynamic DNS record was proposed to")
	}
	if len(st.DNSChanges()) != 0 {
		t.Fatal("a refused proposal was stored")
	}
}

// --- domain registration ---------------------------------------------------

const namecheapCheckReply = `<?xml version="1.0"?><ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.domains.check"><DomainCheckResult Domain="newdomain.com" Available="true" ErrorNo="0" Description="" IsPremiumName="false" PremiumRegistrationPrice="0" /></CommandResponse></ApiResponse>`

const namecheapPricingReply = `<?xml version="1.0"?><ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response"><Errors /><CommandResponse Type="namecheap.UserGetPricing"><UserGetPricingResult><ProductType Name="DOMAIN"><ProductCategory Name="REGISTER"><Product Name="com"><Price Duration="1" DurationType="YEAR" Price="10.87" YourPrice="10.87" Currency="USD" /></Product></ProductCategory></ProductType></UserGetPricingResult></CommandResponse></ApiResponse>`

func namecheapQuoteTransport(t *testing.T) *http.Client {
	t.Helper()
	return &http.Client{Transport: namecheapTransport(func(r *http.Request) (*http.Response, error) {
		switch r.FormValue("Command") {
		case "namecheap.domains.check":
			return namecheapReply(namecheapCheckReply), nil
		case "namecheap.users.getPricing":
			return namecheapReply(namecheapPricingReply), nil
		}
		t.Fatalf("unexpected command %q", r.FormValue("Command"))
		return nil, nil
	})}
}

func seedNamecheapRegistrar(t *testing.T, st *store.Store, allow []string, profile *namecheap.Contact, limit float64) {
	t.Helper()
	cfg := namecheap.Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: allow, Registrant: profile, MaxPriceUSD: limit}
	if err := st.AddSecret(store.SecretRec{
		ID: "nc1", Name: "namecheap", Kind: namecheap.Kind, Namecheap: &cfg,
		Value: "secret-key", GatewayOnly: true, Workers: []string{"demo"},
	}); err != nil {
		t.Fatal(err)
	}
}

func adaProfile() *namecheap.Contact {
	return &namecheap.Contact{Name: "Ada Lovelace", Address1: "1 Analytical Way", City: "Austin", State: "TX", PostalCode: "78701", Country: "US", Phone: "+1.5555555555", Email: "ada@example.com"}
}

func TestNamecheapDomainCheckExplainsWhatIsMissing(t *testing.T) {
	cases := []struct {
		name    string
		allow   []string
		profile *namecheap.Contact
		limit   float64
		reason  string
	}{
		{"no grant", nil, adaProfile(), 25, "does not permit registrations"},
		{"no profile", []string{namecheap.OpRegister}, nil, 25, "no registrant profile"},
		{"no limit", []string{namecheap.OpRegister}, adaProfile(), 0, "no registration price limit"},
		{"above the limit", []string{namecheap.OpRegister}, adaProfile(), 5, "above this connection's limit"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := activityStore(t)
			seedNamecheapRegistrar(t, st, tc.allow, tc.profile, tc.limit)
			h := New(st, nil, t.TempDir())
			h.NamecheapHTTPClient = namecheapQuoteTransport(t)
			result, rpcErr := h.toolNamecheapDomainCheck(store.WorkerRec{Slug: "demo"}, []byte(`{"domain":"newdomain.com"}`))
			if rpcErr != nil {
				t.Fatalf("domain_check: %s", rpcErr.Message)
			}
			out := result.(NamecheapDomainCheck)
			if out.CanRegister || !strings.Contains(out.Reason, tc.reason) {
				t.Fatalf("want a refusal mentioning %q, got %+v", tc.reason, out)
			}
			if !out.Available || out.PriceAmount != 10.87 {
				t.Fatalf("the quote was not reported: %+v", out)
			}
		})
	}
	// With all three in place the same call says yes.
	st := activityStore(t)
	seedNamecheapRegistrar(t, st, []string{namecheap.OpRegister}, adaProfile(), 25)
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = namecheapQuoteTransport(t)
	result, rpcErr := h.toolNamecheapDomainCheck(store.WorkerRec{Slug: "demo"}, []byte(`{"domain":"NewDomain.com"}`))
	if rpcErr != nil {
		t.Fatalf("domain_check: %s", rpcErr.Message)
	}
	out := result.(NamecheapDomainCheck)
	if !out.CanRegister || out.Reason != "" || out.MaxPrice != 25 || out.Domain != "newdomain.com" {
		t.Fatalf("a ready connection was not reported as ready: %+v", out)
	}
}

func TestNamecheapDomainProposePinsThePriceAndIsScoped(t *testing.T) {
	st := activityStore(t)
	seedNamecheapRegistrar(t, st, []string{namecheap.OpRegister}, adaProfile(), 25)
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = namecheapQuoteTransport(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	result, rpcErr := h.toolNamecheapDomainPropose(caller, []byte(`{"domain":"newdomain.com","years":2,"nameservers":["kate.ns.cloudflare.com"],"rationale":"Sell widgets","requestId":"req-1"}`))
	if rpcErr != nil {
		t.Fatalf("domain_propose: %s", rpcErr.Message)
	}
	proposal := result.(NamecheapRegistrationProposal)
	if proposal.Status != "proposed" || proposal.Price != 10.87 || proposal.Years != 2 || !proposal.Whoisguard {
		t.Fatalf("proposal not pinned: %+v", proposal)
	}
	// The registrant never reaches the worker's view of the proposal.
	if strings.Contains(fmt.Sprintf("%+v", proposal), "ada@example.com") {
		t.Fatal("the registrant profile leaked into the proposal view")
	}
	// The same requestId is a read, not a second proposal.
	again, rpcErr := h.toolNamecheapDomainPropose(caller, []byte(`{"domain":"newdomain.com","years":2,"nameservers":["kate.ns.cloudflare.com"],"rationale":"Sell widgets","requestId":"req-1"}`))
	if rpcErr != nil || again.(NamecheapRegistrationProposal).ID != proposal.ID || len(st.DomainRegistrations()) != 1 {
		t.Fatalf("retry was not a read: %v %v", again, rpcErr)
	}
	status, rpcErr := h.toolNamecheapDomainStatus(caller, []byte(`{"requestId":"req-1"}`))
	if rpcErr != nil {
		t.Fatalf("domain_status: %s", rpcErr.Message)
	}
	if got := status.(map[string]any)["registrations"].([]NamecheapRegistrationProposal); len(got) != 1 || got[0].ID != proposal.ID {
		t.Fatalf("proposal not visible to its slug: %+v", got)
	}
	// Another worker cannot ask about it, and cannot propose on a connection it
	// cannot see.
	other := store.WorkerRec{Name: "piso-worker-other", Slug: "other"}
	if _, rpcErr := h.toolNamecheapDomainStatus(other, []byte(`{"id":"`+proposal.ID+`"}`)); rpcErr == nil {
		t.Fatal("another worker read this proposal")
	}
	if _, rpcErr := h.toolNamecheapDomainPropose(other, []byte(`{"domain":"newdomain.com","rationale":"x","requestId":"req-2"}`)); rpcErr == nil {
		t.Fatal("another worker proposed on a connection it cannot see")
	}
}

func TestNamecheapDomainProposeRefusesAnUnbuyableName(t *testing.T) {
	st := activityStore(t)
	seedNamecheapRegistrar(t, st, nil, adaProfile(), 25)
	h := New(st, nil, t.TempDir())
	h.NamecheapHTTPClient = namecheapQuoteTransport(t)
	caller := store.WorkerRec{Name: "piso-worker-demo", Slug: "demo"}
	// No grant: refused before any network call would be needed.
	if _, rpcErr := h.toolNamecheapDomainPropose(caller, []byte(`{"domain":"newdomain.com","rationale":"x","requestId":"req-1"}`)); rpcErr == nil || !strings.Contains(rpcErr.Message, "does not permit registrations") {
		t.Fatalf("a connection without the grant proposed: %v", rpcErr)
	}
	if _, rpcErr := h.toolNamecheapDomainPropose(caller, []byte(`{"domain":"newdomain.com","years":11,"rationale":"x","requestId":"req-2"}`)); rpcErr == nil {
		t.Fatal("an eleven year term was accepted")
	}
	if _, rpcErr := h.toolNamecheapDomainPropose(caller, []byte(`{"domain":"newdomain.com","rationale":"x","requestId":"req-3","bogus":true}`)); rpcErr == nil {
		t.Fatal("an unknown argument was accepted")
	}
	if len(st.DomainRegistrations()) != 0 {
		t.Fatal("a refused proposal was stored")
	}
}

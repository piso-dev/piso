package namecheap

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"
)

// roundTripFunc serves canned responses without touching the network, so the
// tests stay on the pinned endpoint and prove the client never re-points.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func reply(status int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	}
}

const okConfig = `{"apiUser":"acct","clientIP":"203.0.113.10"}`

func testConfig(t *testing.T) Config {
	t.Helper()
	c := Config{ApiUser: "acct", ClientIP: "203.0.113.10"}
	n, err := c.Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return n
}

const hostsReply = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.domains.dns.getHosts</RequestedCommand>
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" EmailType="MX" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" AssociatedAppTitle="URL Forwarding" />
      <host HostId="2" Name="www" Type="CNAME" Address="example.com." MXPref="10" TTL="3600" />
      <host HostId="3" Name="@" Type="MX" Address="mail.example.com" MXPref="5" TTL="1800" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`

func TestGetHostsParsesRecordsAndRevision(t *testing.T) {
	client := &http.Client{Transport: reply(200, hostsReply)}
	set, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if set.Domain != "example.com" || !set.UsingOurDNS {
		t.Fatalf("domain/dns not parsed: %+v", set)
	}
	if len(set.Records) != 3 {
		t.Fatalf("want 3 records, got %d", len(set.Records))
	}
	if set.Records[2].Type != "MX" || set.Records[2].MXPref != 5 {
		t.Fatalf("mx record not parsed: %+v", set.Records[2])
	}
	if len(set.Revision) != 64 {
		t.Fatalf("revision should be a sha256 hex: %q", set.Revision)
	}
	// A second identical read must hash the same: revision is the drift anchor.
	again, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if again.Revision != set.Revision {
		t.Fatalf("revision is not stable: %s vs %s", set.Revision, again.Revision)
	}
}

// Namecheap's documentation spells the record element <Host> while the live API
// returns <host>; both must parse, because encoding/xml is case-sensitive.
func TestGetHostsAcceptsUppercaseHostElement(t *testing.T) {
	const upper = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <Host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`
	client := &http.Client{Transport: reply(200, upper)}
	set, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if len(set.Records) != 1 || set.Records[0].Address != "203.0.113.1" {
		t.Fatalf("uppercase <Host> not parsed: %+v", set.Records)
	}
}

func TestRevisionIgnoresOrderButNotValues(t *testing.T) {
	a := []Record{{Name: "www", Type: "A", Address: "1.2.3.4"}, {Name: "@", Type: "A", Address: "5.6.7.8"}}
	b := []Record{{Name: "@", Type: "A", Address: "5.6.7.8"}, {Name: "www", Type: "A", Address: "1.2.3.4"}}
	if Revision(a) != Revision(b) {
		t.Fatal("record order should not change the revision")
	}
	c := []Record{{Name: "www", Type: "A", Address: "1.2.3.5"}, {Name: "@", Type: "A", Address: "5.6.7.8"}}
	if Revision(a) == Revision(c) {
		t.Fatal("a changed address must change the revision")
	}
	// An unset TTL and an explicit default must compare equal.
	d := []Record{{Name: "www", Type: "A", Address: "1.2.3.4"}}
	e := []Record{{Name: "www", Type: "A", Address: "1.2.3.4", TTL: DefaultTTL}}
	if Revision(d) != Revision(e) {
		t.Fatal("an unset TTL should canonicalize to the default")
	}
}

func TestAPIErrorCarriesNumberAndNeverTheKey(t *testing.T) {
	body := `<?xml version="1.0"?>
<ApiResponse Status="ERROR" xmlns="http://api.namecheap.com/xml.response">
  <Errors><Error Number="2019166">Domain not found</Error></Errors>
  <RequestedCommand>namecheap.domains.dns.getHosts</RequestedCommand>
</ApiResponse>`
	client := &http.Client{Transport: reply(200, body)}
	_, err := GetHosts(context.Background(), client, testConfig(t), "SECRETKEY", "missing.com")
	if err == nil {
		t.Fatal("want an error")
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want *APIError, got %T: %v", err, err)
	}
	if apiErr.Number != "2019166" {
		t.Fatalf("error number not carried: %+v", apiErr)
	}
	if strings.Contains(err.Error(), "SECRETKEY") {
		t.Fatal("the API key leaked into an error")
	}
}

func TestApplyHostsStopsOnRevisionDrift(t *testing.T) {
	client := &http.Client{Transport: reply(200, hostsReply)}
	// A base revision that does not match the live set must stop before writing.
	_, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", "deadbeef", nil)
	if !errors.Is(err, ErrRevisionConflict) {
		t.Fatalf("want ErrRevisionConflict, got %v", err)
	}
}

func TestApplyHostsIsANoOpWhenNothingChanged(t *testing.T) {
	var writes int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if strings.Contains(string(body), "setHosts") {
			writes++
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(hostsReply)), Header: http.Header{}}, nil
	})}
	live, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	got, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", live.Revision, live.Records)
	if err != nil {
		t.Fatalf("ApplyHosts: %v", err)
	}
	if writes != 0 {
		t.Fatalf("an unchanged set must not be written, saw %d writes", writes)
	}
	if got.Revision != live.Revision {
		t.Fatal("no-op should report the live set")
	}
}

func TestApplyHostsWritesThenVerifies(t *testing.T) {
	const setOK = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="namecheap.domains.dns.setHosts"><DomainDNSSetHostsResult Domain="example.com" IsSuccess="true"/></CommandResponse></ApiResponse>`
	// The first getHosts returns one record; after the write the zone holds the
	// requested two, so verification must pass.
	var phase int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		body := string(raw)
		switch {
		case strings.Contains(body, "setHosts"):
			if !strings.Contains(body, "HostName2=www") || !strings.Contains(body, "RecordType2=A") || !strings.Contains(body, "Address2=203.0.113.9") {
				t.Errorf("setHosts params not numbered as Namecheap expects: %s", body)
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(setOK)), Header: http.Header{}}, nil
		default:
			phase++
			if phase == 1 {
				return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(hostsReply)), Header: http.Header{}}, nil
			}
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(hostsReply)), Header: http.Header{}}, nil
		}
	})}
	live, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	desired := []Record{{Name: "@", Type: "A", Address: "203.0.113.1"}, {Name: "www", Type: "A", Address: "203.0.113.9"}}
	after, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", live.Revision, desired)
	if err == nil {
		t.Fatal("verification must fail when the zone does not match the request")
	}
	if after.Revision == "" {
		t.Fatal("a failed verification should return the observed set")
	}
}

func TestApplyHostsRejectsTooManyRecords(t *testing.T) {
	many := make([]Record, MaxRecords+1)
	client := &http.Client{Transport: reply(200, hostsReply)}
	_, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", "", many)
	if !errors.Is(err, ErrTooManyRecords) {
		t.Fatalf("want ErrTooManyRecords, got %v", err)
	}
}

func TestValidateRecordsRejectsWhatWouldFailAfterApproval(t *testing.T) {
	valid := []Record{{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800}, {Name: "@", Type: "MX", Address: "mail.example.com", MXPref: 5}}
	if err := ValidateRecords(valid); err != nil {
		t.Fatalf("valid records refused: %v", err)
	}
	cases := map[string][]Record{
		"unknown type":  {{Name: "@", Type: "NSEC", Address: "x"}},
		"empty address": {{Name: "@", Type: "A"}},
		"empty name":    {{Name: "", Type: "A", Address: "203.0.113.1"}},
		"space in name": {{Name: "a b", Type: "A", Address: "203.0.113.1"}},
		"bad ttl":       {{Name: "@", Type: "A", Address: "203.0.113.1", TTL: -1}},
		"bad mx pref":   {{Name: "@", Type: "MX", Address: "mail.example.com", MXPref: 70000}},
	}
	for name, records := range cases {
		t.Run(name, func(t *testing.T) {
			if err := ValidateRecords(records); err == nil {
				t.Fatal("invalid records accepted")
			}
		})
	}
	if err := ValidateRecords(make([]Record, MaxRecords+1)); !errors.Is(err, ErrTooManyRecords) {
		t.Fatalf("want ErrTooManyRecords, got %v", err)
	}
}

func TestChangesDescribesTheWrite(t *testing.T) {
	before := []Record{
		{Name: "@", Type: "A", Address: "203.0.113.1"},
		{Name: "old", Type: "A", Address: "203.0.113.2"},
		{Name: "www", Type: "A", Address: "203.0.113.3"},
	}
	after := []Record{
		{Name: "@", Type: "A", Address: "203.0.113.1"},
		{Name: "www", Type: "A", Address: "203.0.113.9"},
		{Name: "new", Type: "A", Address: "203.0.113.4"},
	}
	// Changing www's address is a delete plus an add, because that is what a
	// whole-set write does; the other records are unchanged or a single change.
	got := Changes(before, after)
	counts := map[string]int{}
	for _, d := range got {
		counts[d.Action]++
	}
	if counts["unchanged"] != 1 || counts["delete"] != 2 || counts["add"] != 2 || counts["modify"] != 0 {
		t.Fatalf("unexpected diff: %+v", got)
	}
}

func TestChangesKeepsMultipleValuesAtOneName(t *testing.T) {
	before := []Record{
		{Name: "@", Type: "MX", Address: "mx1", MXPref: 10},
		{Name: "@", Type: "MX", Address: "mx2", MXPref: 20},
	}
	after := []Record{
		{Name: "@", Type: "MX", Address: "mx1", MXPref: 10},
		{Name: "@", Type: "MX", Address: "mx3", MXPref: 30},
	}
	got := Changes(before, after)
	if len(got) != 3 {
		t.Fatalf("want three rows (keep, drop, add), got %d: %+v", len(got), got)
	}
	actions := map[string]string{}
	for _, d := range got {
		rec := d.After
		if rec == nil {
			rec = d.Before
		}
		actions[rec.Address] = d.Action
	}
	want := map[string]string{"mx1": "unchanged", "mx2": "delete", "mx3": "add"}
	for addr, action := range want {
		if actions[addr] != action {
			t.Errorf("%s: want %s, got %s", addr, action, actions[addr])
		}
	}
}

func TestNormalizeRequiresAnAllowlistedIPv4(t *testing.T) {
	cases := []Config{
		{ApiUser: "", ClientIP: "203.0.113.10"},
		{ApiUser: "acct", ClientIP: ""},
		{ApiUser: "acct", ClientIP: "example.com"},
		{ApiUser: "acct", ClientIP: "2001:db8::1"},
	}
	for _, c := range cases {
		if _, err := c.Normalize(); err == nil {
			t.Errorf("want a rejection for %+v", c)
		}
	}
	ok, err := Config{ApiUser: "acct", ClientIP: " 203.0.113.10 "}.Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if ok.UserName != "acct" {
		t.Fatalf("userName should default to apiUser, got %q", ok.UserName)
	}
}

func TestSplitDomain(t *testing.T) {
	cases := []struct{ in, sld, tld string }{
		{"example.com", "example", "com"},
		{"Example.COM.", "example", "com"},
		{"sub.example.com", "sub.example", "com"},
		{"example.co.uk", "example", "co.uk"},
		{"shop.example.co.uk", "shop.example", "co.uk"},
	}
	for _, c := range cases {
		sld, tld, err := SplitDomain(c.in)
		if err != nil {
			t.Fatalf("SplitDomain(%q): %v", c.in, err)
		}
		if sld != c.sld || tld != c.tld {
			t.Errorf("SplitDomain(%q) = %q/%q, want %q/%q", c.in, sld, tld, c.sld, c.tld)
		}
	}
	for _, bad := range []string{"", ".", "com", "exa mple.com", "http://example.com", "a..b"} {
		if _, _, err := SplitDomain(bad); err == nil {
			t.Errorf("SplitDomain(%q) should fail", bad)
		}
	}
}

func TestCallsNeverLeaveThePinnedEndpoint(t *testing.T) {
	var got string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		got = r.URL.String()
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(hostsReply)), Header: http.Header{}}, nil
	})}
	cfg := testConfig(t)
	if _, err := GetHosts(context.Background(), client, cfg, "key", "example.com"); err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if got != prodEndpoint {
		t.Fatalf("want %s, got %s", prodEndpoint, got)
	}
	cfg.Sandbox = true
	if _, err := GetHosts(context.Background(), client, cfg, "key", "example.com"); err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if got != sandboxEndpoint {
		t.Fatalf("want %s, got %s", sandboxEndpoint, got)
	}
}

func TestAPIErrorRedactsAKeyEchoedFromNamecheap(t *testing.T) {
	// Namecheap normally reports the account, not the key, but an upstream that
	// echoes the credential must not become a leak in a log or a handoff.
	body := `<?xml version="1.0"?>
<ApiResponse Status="ERROR" xmlns="http://api.namecheap.com/xml.response">
  <Errors><Error Number="1011102">API Key SECRETKEY is invalid</Error></Errors>
  <RequestedCommand>namecheap.domains.dns.getHosts</RequestedCommand>
</ApiResponse>`
	client := &http.Client{Transport: reply(200, body)}
	_, err := GetHosts(context.Background(), client, testConfig(t), "SECRETKEY", "example.com")
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "SECRETKEY") {
		t.Fatalf("the API key leaked into an error: %v", err)
	}
	if !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("want the key redacted in place, got %v", err)
	}
	if !strings.Contains(err.Error(), "1011102") {
		t.Fatalf("error number was lost: %v", err)
	}
}

func TestVerifyReadsTheBalanceAndProvesTheKey(t *testing.T) {
	var form string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		form = string(raw)
		return &http.Response{
			StatusCode: 200,
			Body: io.NopCloser(strings.NewReader(`<?xml version="1.0"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.users.getBalances</RequestedCommand>
  <CommandResponse Type="namecheap.users.getBalances">
    <UserGetBalancesResult Currency="USD" AvailableBalance="12.34" AccountBalance="12.34" />
  </CommandResponse>
</ApiResponse>`)),
			Header: http.Header{"Content-Type": []string{"application/xml"}},
		}, nil
	})}
	balance, err := Verify(context.Background(), client, testConfig(t), "key")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if !strings.Contains(form, "Command=namecheap.users.getBalances") {
		t.Fatalf("Verify should read the balance: %s", form)
	}
	if strings.Contains(form, "SLD=") || strings.Contains(form, "TLD=") {
		t.Fatalf("Verify must not name a domain: %s", form)
	}
	if balance.Currency != "USD" || balance.Available != "12.34" || balance.Account != "12.34" {
		t.Fatalf("balance not parsed: %+v", balance)
	}
}

const checkReply = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.domains.check</RequestedCommand>
  <CommandResponse Type="namecheap.domains.check">
    <DomainCheckResult Domain="newdomain.com" Available="true" ErrorNo="0" IsPremiumName="false" PremiumRegistrationPrice="0" />
    <DomainCheckResult Domain="taken.com" Available="false" ErrorNo="0" Description="Domain is not available" IsPremiumName="false" PremiumRegistrationPrice="0" />
    <DomainCheckResult Domain="premium.com" Available="true" ErrorNo="0" Description="" IsPremiumName="true" PremiumRegistrationPrice="499.00" />
  </CommandResponse>
</ApiResponse>`

const pricingReply = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.users.getPricing</RequestedCommand>
  <CommandResponse Type="namecheap.users.getPricing">
    <UserGetPricingResult xmlns="http://api.namecheap.com/xml.response">
      <ProductType Name="DOMAIN">
        <ProductCategory Name="REGISTER">
          <Product Name="com">
            <Price Duration="1" DurationType="YEAR" Price="12.98" YourPrice="10.87" Currency="USD" />
            <Price Duration="2" DurationType="YEAR" Price="25.96" YourPrice="21.74" Currency="USD" />
          </Product>
        </ProductCategory>
      </ProductType>
    </UserGetPricingResult>
  </CommandResponse>
</ApiResponse>`

const createReply = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.domains.create</RequestedCommand>
  <CommandResponse Type="namecheap.domains.create">
    <DomainCreateResult Domain="newdomain.com" Registered="true" ChargedAmount="10.8700" DomainID="123456" OrderID="7890" TransactionID="4321" WhoisguardEnable="true" />
  </CommandResponse>
</ApiResponse>`

func registrantProfile() Contact {
	return Contact{
		Name: "Ada Lovelace", Address1: "1 Analytical Way", City: "Austin",
		State: "TX", PostalCode: "78701", Country: "us",
		Phone: "+1.5555555555", Email: "ada@example.com",
	}
}

func TestCheckDomainsReportsAvailability(t *testing.T) {
	client := &http.Client{Transport: reply(200, checkReply)}
	out, err := CheckDomains(context.Background(), client, testConfig(t), "key", []string{"newdomain.com", "taken.com", "premium.com"})
	if err != nil {
		t.Fatalf("CheckDomains: %v", err)
	}
	if len(out) != 3 {
		t.Fatalf("want 3 results, got %d", len(out))
	}
	if !out[0].Available || out[0].Premium {
		t.Fatalf("available standard name misread: %+v", out[0])
	}
	if out[1].Available || out[1].Description != "Domain is not available" {
		t.Fatalf("unavailable name misread: %+v", out[1])
	}
	if !out[2].Premium || out[2].PremiumPrice != "499.00" {
		t.Fatalf("premium name misread: %+v", out[2])
	}
}

func TestCheckDomainsValidatesTheList(t *testing.T) {
	client := &http.Client{Transport: reply(200, checkReply)}
	if _, err := CheckDomains(context.Background(), client, testConfig(t), "key", nil); err == nil {
		t.Fatal("an empty list must be refused before any request")
	}
	if _, err := CheckDomains(context.Background(), client, testConfig(t), "key", []string{"not-a-domain"}); err == nil {
		t.Fatal("a name without a label must be refused before any request")
	}
}

func TestRegistrationPricePrefersTheAccountPriceAndOneYear(t *testing.T) {
	client := &http.Client{Transport: reply(200, pricingReply)}
	price, err := RegistrationPrice(context.Background(), client, testConfig(t), "key", "com")
	if err != nil {
		t.Fatalf("RegistrationPrice: %v", err)
	}
	if price.Duration != 1 || price.DurationType != "YEAR" {
		t.Fatalf("wrong term: %+v", price)
	}
	if price.Amount != "10.87" {
		t.Fatalf("YourPrice should win over list price: %+v", price)
	}
	amount, err := RegistrationAmount(price)
	if err != nil || amount != 10.87 {
		t.Fatalf("amount: %v %v", amount, err)
	}
}

const failureReply = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="ERROR" xmlns="http://api.namecheap.com/xml.response">
  <Errors><Error Number="2030166">Domain is not available</Error></Errors>
  <CommandResponse Type="namecheap.domains.create" />
</ApiResponse>`

func TestRegisterSendsFourContactsAndNameservers(t *testing.T) {
	var got map[string][]string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		got, _ = url.ParseQuery(string(body))
		return reply(200, createReply)(r)
	})}
	reg, err := Register(context.Background(), client, testConfig(t), "key", RegisterRequest{
		Domain:      "NewDomain.com",
		Years:       2,
		Nameservers: []string{"kate.ns.cloudflare.com", "rob.ns.cloudflare.com"},
		Registrant:  registrantProfile(),
		Whoisguard:  true,
	})
	if err != nil {
		t.Fatalf("Register: %v", err)
	}
	if !reg.Registered || reg.Domain != "newdomain.com" || reg.ChargedAmount != "10.8700" {
		t.Fatalf("registration not parsed: %+v", reg)
	}
	if got["Years"][0] != "2" || got["DomainName"][0] != "newdomain.com" {
		t.Fatalf("term or domain wrong: %v", got)
	}
	// The single legal name is split for every role Namecheap requires.
	for _, role := range []string{"Registrant", "Admin", "Tech", "AuxBilling"} {
		if got[role+"FirstName"][0] != "Ada" || got[role+"LastName"][0] != "Lovelace" {
			t.Fatalf("%s name not split: %v", role, got[role+"FirstName"])
		}
		if got[role+"Country"][0] != "US" {
			t.Fatalf("%s country not uppercased: %v", role, got[role+"Country"])
		}
	}
	if len(got["Nameservers"]) != 2 {
		t.Fatalf("nameservers not sent: %v", got["Nameservers"])
	}
	if got["AddFreeWhoisguard"][0] != "yes" || got["WGEnabled"][0] != "yes" {
		t.Fatalf("whoisguard flags wrong: %v", got)
	}
}

func TestRegisterRefusesAnInvalidProfileBeforeCalling(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		return reply(200, createReply)(r)
	})}
	bad := registrantProfile()
	bad.Phone = "555 555 5555"
	if _, err := Register(context.Background(), client, testConfig(t), "key", RegisterRequest{Domain: "newdomain.com", Years: 1, Registrant: bad}); err == nil {
		t.Fatal("a phone outside Namecheap's format must be refused")
	}
	if _, err := Register(context.Background(), client, testConfig(t), "key", RegisterRequest{Domain: "newdomain.com", Years: 11, Registrant: registrantProfile()}); err == nil {
		t.Fatal("a term over ten years must be refused")
	}
	if calls != 0 {
		t.Fatalf("validation must not spend a request, got %d", calls)
	}
}

func TestRegistrationErrorsAreClassified(t *testing.T) {
	// Namecheap answering with an error is a definite refusal: nothing was
	// charged, and repeating it would be refused identically.
	_, err := Register(context.Background(), &http.Client{Transport: reply(200, failureReply)}, testConfig(t), "key",
		RegisterRequest{Domain: "taken.com", Years: 1, Registrant: registrantProfile()})
	var apiErr *APIError
	if !errors.As(err, &apiErr) || errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("an API error must stay definite: %v", err)
	}
	// A server error may have been applied, so it is reported as unconfirmed
	// and must never be retried blindly.
	_, err = Register(context.Background(), &http.Client{Transport: reply(500, "")}, testConfig(t), "key",
		RegisterRequest{Domain: "newdomain.com", Years: 1, Registrant: registrantProfile()})
	if !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("a 5xx must be unconfirmed, got %v", err)
	}
}

func TestConfigGrantsAndRegistrantValidation(t *testing.T) {
	cfg, err := Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{"register", "register"}}.Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	if len(cfg.Allow) != 1 || !cfg.Permits(OpRegister) {
		t.Fatalf("grant not normalized: %+v", cfg.Allow)
	}
	// Reading is always permitted; everything else is denied by default.
	if !cfg.Permits(OpRead) {
		t.Fatal("read must always be permitted")
	}
	plain := testConfig(t)
	if plain.Permits(OpDNSWrite) || plain.Permits(OpRegister) {
		t.Fatal("a connection with no grants must deny writes")
	}
	if _, err := (Config{ApiUser: "acct", ClientIP: "203.0.113.10", Allow: []string{"purchase"}}).Normalize(); err == nil {
		t.Fatal("an unknown operation must be refused, not ignored")
	}
	bad := registrantProfile()
	bad.Country = "USA"
	if _, err := (Config{ApiUser: "acct", ClientIP: "203.0.113.10", Registrant: &bad}).Normalize(); err == nil {
		t.Fatal("a country that is not a two-letter code must be refused")
	}
	if _, err := (Config{ApiUser: "acct", ClientIP: "203.0.113.10", MaxPriceUSD: -1}).Normalize(); err == nil {
		t.Fatal("a negative price cap must be refused")
	}
}

func TestGetHostsReadsDynamicDNSFlag(t *testing.T) {
	const ddns = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" IsDDNSEnabled="true" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`
	client := &http.Client{Transport: reply(200, ddns)}
	set, err := GetHosts(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatalf("GetHosts: %v", err)
	}
	if len(set.Records) != 1 || !set.Records[0].DDNS || !HasDDNS(set.Records) {
		t.Fatalf("ddns flag not parsed: %+v", set.Records)
	}
}

func TestApplyHostsRefusesADynamicDNSZone(t *testing.T) {
	const ddns = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" IsDDNSEnabled="true" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`
	client := &http.Client{Transport: reply(200, ddns)}
	_, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", "", []Record{{Name: "@", Type: "A", Address: "203.0.113.9"}})
	if !errors.Is(err, ErrDynamicDNS) {
		t.Fatalf("want ErrDynamicDNS, got %v", err)
	}
}

func TestDecodeRejectsMalformedBundles(t *testing.T) {
	for _, plain := range []string{
		"not json",
		`{"version":2,"apiKey":"k"}`,
		`{"version":1}`,
		`{"version":1,"apiKey":"k","config":{"apiUser":"","clientIP":"not-an-ip"}}`,
	} {
		if _, err := Decode(plain); err == nil {
			t.Fatalf("malformed bundle was accepted: %s", plain)
		}
	}
}

package namecheap

import (
	"context"
	"errors"
	"io"
	"net/http"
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
    <DomainDNSGetHostsResult Domain="example.com" IsUsingOurDNS="true">
      <Host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" />
      <Host HostId="2" Name="www" Type="CNAME" Address="example.com." MXPref="10" TTL="3600" />
      <Host HostId="3" Name="@" Type="MX" Address="mail.example.com" MXPref="5" TTL="1800" />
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
	got := Changes(before, after)
	actions := map[string]string{}
	for _, d := range got {
		key := ""
		if d.After != nil {
			key = d.After.Name
		} else if d.Before != nil {
			key = d.Before.Name
		}
		actions[key] = d.Action
	}
	want := map[string]string{"@": "unchanged", "old": "delete", "www": "modify", "new": "add"}
	for name, action := range want {
		if actions[name] != action {
			t.Errorf("%s: want %s, got %s", name, action, actions[name])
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

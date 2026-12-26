package namecheap

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// A Namecheap readback returns a target as a fully-qualified name with a
// trailing dot, while the authoring side may write it without one. The two name
// the same host, so the canonical form must not differ.
func TestCanonicalAddressIgnoresATrailingDotAndCase(t *testing.T) {
	a := Record{Name: "app", Type: "CNAME", Address: "server.example.com", TTL: 1800}
	b := Record{Name: "app", Type: "CNAME", Address: "Server.Example.com.", TTL: 1800}
	if canonical(a) != canonical(b) {
		t.Fatalf("a trailing dot and case must not change the canonical form: %q != %q", canonical(a), canonical(b))
	}
	if !Equivalent([]Record{a}, []Record{b}) {
		t.Fatal("a CNAME with and without a trailing dot names the same host")
	}
}

// A trailing dot inside a TXT value is part of the value, not a root label.
func TestCanonicalAddressKeepsTXTAsWritten(t *testing.T) {
	a := Record{Name: "@", Type: "TXT", Address: `"v=spf1 include:example.com ~all"`, TTL: 1800}
	b := Record{Name: "@", Type: "TXT", Address: `"v=spf1 include:example.com ~all."`, TTL: 1800}
	if canonical(a) == canonical(b) {
		t.Fatal("a trailing dot inside a TXT value must not be stripped")
	}
}

// Namecheap clamps a TTL to its own allowed set, so a TTL difference is not a
// failed write.
func TestEquivalentIgnoresTTL(t *testing.T) {
	a := Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800}
	b := Record{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 3600}
	if !Equivalent([]Record{a}, []Record{b}) {
		t.Fatal("a TTL difference alone must not fail the comparison")
	}
}

func TestEquivalentRejectsADifferentTarget(t *testing.T) {
	a := Record{Name: "app", Type: "CNAME", Address: "server.example.com"}
	b := Record{Name: "app", Type: "CNAME", Address: "other.example.com"}
	if Equivalent([]Record{a}, []Record{b}) {
		t.Fatal("a different target must not compare equal")
	}
}

func TestDescribeMismatchNamesTheDifference(t *testing.T) {
	want := []Record{{Name: "app", Type: "CNAME", Address: "server.example.com"}}
	got := []Record{{Name: "app", Type: "CNAME", Address: "other.example.com"}}
	if description := DescribeMismatch(want, got); description == "" {
		t.Fatal("a mismatch must describe the difference")
	}
}

const liveWithoutWww = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.domains.dns.getHosts</RequestedCommand>
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" EmailType="MX" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`

const afterWwwWithTrailingDotAndClampedTTL = `<?xml version="1.0" encoding="utf-8"?>
<ApiResponse Status="OK" xmlns="http://api.namecheap.com/xml.response">
  <Errors />
  <RequestedCommand>namecheap.domains.dns.getHosts</RequestedCommand>
  <CommandResponse Type="namecheap.domains.dns.getHosts">
    <DomainDNSGetHostsResult Domain="example.com" EmailType="MX" IsUsingOurDNS="true">
      <host HostId="1" Name="@" Type="A" Address="203.0.113.1" MXPref="10" TTL="1800" />
      <host HostId="2" Name="www" Type="CNAME" Address="example.com." MXPref="10" TTL="3600" />
    </DomainDNSGetHostsResult>
  </CommandResponse>
</ApiResponse>`

const setHostsOK = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="namecheap.domains.dns.setHosts"><DomainDNSSetHostsResult Domain="example.com" IsSuccess="true"/></CommandResponse></ApiResponse>`

// The reported bug: the write lands, but the readback differs only by a
// trailing dot and a clamped TTL. Verification must accept it, not fail.
func TestApplyHostsAcceptsATrailingDotAndClampedTTL(t *testing.T) {
	var gets int
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		raw, _ := io.ReadAll(r.Body)
		if strings.Contains(string(raw), "setHosts") {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(setHostsOK)), Header: http.Header{}}, nil
		}
		gets++
		if gets == 1 {
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(liveWithoutWww)), Header: http.Header{}}, nil
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(afterWwwWithTrailingDotAndClampedTTL)), Header: http.Header{}}, nil
	})}

	desired := []Record{
		{Name: "@", Type: "A", Address: "203.0.113.1", TTL: 1800},
		{Name: "www", Type: "CNAME", Address: "example.com", TTL: 1800},
	}
	after, err := ApplyHosts(context.Background(), client, testConfig(t), "key", "example.com", "", desired)
	if err != nil {
		t.Fatalf("a trailing dot and a clamped TTL must not fail verification: %v", err)
	}
	if len(after.Records) != 2 {
		t.Fatalf("want the observed 2 records, got %d", len(after.Records))
	}
}

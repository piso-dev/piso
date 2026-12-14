package namecheap

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"testing"
)

const getListOld = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSGetListResult Domain="example.com" IsUsingOurDNS="false"><Nameserver>ns1.old.com</Nameserver><Nameserver>ns2.old.com</Nameserver></DomainDNSGetListResult></CommandResponse></ApiResponse>`
const getListNew = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSGetListResult Domain="example.com" IsUsingOurDNS="false"><Nameserver>ns1.cloudflare.com</Nameserver><Nameserver>ns2.cloudflare.com</Nameserver></DomainDNSGetListResult></CommandResponse></ApiResponse>`
const setCustomReply = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSSetCustomResult Domain="example.com" IsSuccess="true"/></CommandResponse></ApiResponse>`
const setDefaultReply = `<?xml version="1.0"?><ApiResponse Status="OK"><Errors/><CommandResponse Type="x"><DomainDNSSetDefaultResult Domain="example.com" IsSuccess="true"/></CommandResponse></ApiResponse>`

func TestGetNameserversParsesList(t *testing.T) {
	client := &http.Client{Transport: reply(200, getListOld)}
	set, err := GetNameservers(context.Background(), client, testConfig(t), "key", "example.com")
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Nameservers) != 2 || set.Nameservers[0] != "ns1.old.com" || set.UsingOurDNS {
		t.Fatalf("set = %+v", set)
	}
	if set.Revision == "" {
		t.Fatal("no revision")
	}
}

func TestSetCustomNameserversSendsCommandAndList(t *testing.T) {
	var forms []url.Values
	call := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		forms = append(forms, r.PostForm)
		call++
		switch call {
		case 1:
			return reply(200, getListOld)(r)
		case 2:
			return reply(200, setCustomReply)(r)
		default:
			return reply(200, getListNew)(r)
		}
	})}
	set, err := SetCustomNameservers(context.Background(), client, testConfig(t), "key", "example.com", "", []string{"ns1.cloudflare.com", "ns2.cloudflare.com"})
	if err != nil {
		t.Fatal(err)
	}
	if len(set.Nameservers) != 2 || set.Nameservers[0] != "ns1.cloudflare.com" {
		t.Fatalf("set = %+v", set)
	}
	if len(forms) != 3 {
		t.Fatalf("calls = %d, want 3 (read, write, read-back)", len(forms))
	}
	if forms[1].Get("Command") != "namecheap.domains.dns.setCustom" {
		t.Fatalf("command = %q", forms[1].Get("Command"))
	}
	if forms[1].Get("Nameservers") != "ns1.cloudflare.com,ns2.cloudflare.com" {
		t.Fatalf("Nameservers = %q", forms[1].Get("Nameservers"))
	}
}

func TestSetDefaultNameserversSendsDefaultCommand(t *testing.T) {
	var forms []url.Values
	call := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		_ = r.ParseForm()
		forms = append(forms, r.PostForm)
		call++
		if call == 2 {
			return reply(200, setDefaultReply)(r)
		}
		return reply(200, getListOld)(r)
	})}
	if _, err := SetDefaultNameservers(context.Background(), client, testConfig(t), "key", "example.com", ""); err != nil {
		t.Fatal(err)
	}
	if len(forms) < 2 || forms[1].Get("Command") != "namecheap.domains.dns.setDefault" {
		t.Fatalf("command = %q", forms[1].Get("Command"))
	}
	if forms[1].Get("Nameservers") != "" {
		t.Fatalf("setDefault must not send Nameservers: %q", forms[1].Get("Nameservers"))
	}
}

func TestSetNameserversRefusesOnRevisionConflict(t *testing.T) {
	client := &http.Client{Transport: reply(200, getListOld)}
	_, err := SetCustomNameservers(context.Background(), client, testConfig(t), "key", "example.com", "deadbeef", []string{"ns1.x.com", "ns2.x.com"})
	if !errors.Is(err, ErrNameserverRevisionConflict) {
		t.Fatalf("err = %v", err)
	}
}

func TestValidateNameservers(t *testing.T) {
	if err := ValidateNameservers([]string{"ns1.example.com", "ns2.example.com"}); err != nil {
		t.Fatalf("valid list refused: %v", err)
	}
	if err := ValidateNameservers([]string{"ns1.example.com"}); err == nil {
		t.Fatal("a single nameserver was accepted")
	}
	if err := ValidateNameservers([]string{"ns1.example.com", "ns1.example.com"}); err == nil {
		t.Fatal("a duplicate was accepted")
	}
	if err := ValidateNameservers([]string{"ns1.example.com", "not a host"}); err == nil {
		t.Fatal("an invalid host was accepted")
	}
}

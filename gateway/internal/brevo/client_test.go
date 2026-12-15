package brevo

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
)

// roundTripFunc serves canned responses without touching the network, so the
// tests prove the client stays on the pinned endpoint and sends the key only in
// the api-key header.
type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonReply(status int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func testConfig(t *testing.T) Config {
	t.Helper()
	cfg, err := (Config{}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return cfg
}

const accountReply = `{"email":"ops@example.com","firstName":"Ops","lastName":"Team","companyName":"Example","relay":{"enabled":true,"data":{"relay":"smtp-relay.brevo.com","port":587,"userName":"ops@example.com"}}}`

func TestVerifyReadsAccount(t *testing.T) {
	var path, header string
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		path, header = r.URL.Path, r.Header.Get("api-key")
		return jsonReply(200, accountReply)(r)
	})}
	acct, err := Verify(context.Background(), client, testConfig(t), "xkeysib-test")
	if err != nil {
		t.Fatalf("Verify: %v", err)
	}
	if acct.CompanyName != "Example" || acct.Relay.Data.Relay != "smtp-relay.brevo.com" {
		t.Fatalf("unexpected account: %+v", acct)
	}
	if path != "/v3/account" {
		t.Fatalf("unexpected path %q", path)
	}
	if header != "xkeysib-test" {
		t.Fatalf("api-key header was %q", header)
	}
}

func TestGetDomainsWrapperAndArray(t *testing.T) {
	for _, reply := range []string{
		// The real list shape: the id is a string and provider is present.
		`{"domains":[{"id":"67e57b40130375f045064c45","domain_name":"example.com","authenticated":true,"verified":true,"provider":"Cloudflare"}],"count":1}`,
		`[{"id":1,"domain_name":"example.com","authenticated":true}]`,
	} {
		client := &http.Client{Transport: jsonReply(200, reply)}
		domains, err := GetDomains(context.Background(), client, testConfig(t), "k")
		if err != nil {
			t.Fatalf("GetDomains: %v", err)
		}
		if len(domains) != 1 || domains[0].DomainName != "example.com" || !domains[0].Authenticated {
			t.Fatalf("unexpected domains for %s: %+v", reply, domains)
		}
	}
}

func TestGetDomainReadsDomainKey(t *testing.T) {
	reply := `{"domain":"example.com","verified":true,"authenticated":false,"dns_records":{"dkim_record":{"type":"TXT","value":"k=rsa;p=abc","host_name":"mail._domainkey."},"brevo_code":{"type":"TXT","value":"brevo-code:abc","host_name":""},"dmarc_record":{"type":"TXT","value":"v=DMARC1; p=none","host_name":"_dmarc"}}}`
	client := &http.Client{Transport: jsonReply(200, reply)}
	detail, err := GetDomain(context.Background(), client, testConfig(t), "k", "example.com")
	if err != nil {
		t.Fatalf("GetDomain: %v", err)
	}
	if detail.DomainName != "example.com" || !detail.Verified {
		t.Fatalf("unexpected detail %+v", detail)
	}
	if len(detail.Records()) != 3 {
		t.Fatalf("want 3 records, got %d", len(detail.Records()))
	}
}

func TestGetDomainReadsRecords(t *testing.T) {
	reply := `{"id":1,"domain_name":"example.com","authenticated":false,"dns_records":{"dkim_record":{"type":"TXT","value":"k=rsa;p=abc","host_name":"mail._domainkey."},"brevo_code":{"type":"TXT","value":"brevo-code:abc","host_name":""},"dmarc_record":{"type":"TXT","value":"v=DMARC1; p=none","host_name":"_dmarc"}}}`
	client := &http.Client{Transport: jsonReply(200, reply)}
	detail, err := GetDomain(context.Background(), client, testConfig(t), "k", "example.com")
	if err != nil {
		t.Fatalf("GetDomain: %v", err)
	}
	recs := detail.Records()
	if len(recs) != 3 {
		t.Fatalf("want 3 records, got %d", len(recs))
	}
	if recs[0].Host() != "mail._domainkey" || recs[0].Value != "k=rsa;p=abc" {
		t.Fatalf("unexpected DKIM record: %+v", recs[0])
	}
}

func TestCreateDomainFallsBackWhenAlreadyExists(t *testing.T) {
	var sawGet bool
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodPost:
			return jsonReply(400, `{"code":"duplicate_parameter","message":"Domain already exists"}`)(r)
		case r.Method == http.MethodGet:
			sawGet = true
			return jsonReply(200, `{"id":1,"domain_name":"example.com"}`)(r)
		}
		return jsonReply(404, `{}`)(r)
	})}
	detail, existed, err := CreateDomain(context.Background(), client, testConfig(t), "k", "example.com")
	if err != nil {
		t.Fatalf("CreateDomain: %v", err)
	}
	if !existed || !sawGet || detail.DomainName != "example.com" {
		t.Fatalf("want an idempotent read-back, got existed=%v sawGet=%v detail=%+v", existed, sawGet, detail)
	}
}

func TestAuthenticateDomainNotReady(t *testing.T) {
	client := &http.Client{Transport: jsonReply(400, `{"code":"invalid_parameter","message":"Domain not authenticated"}`)}
	err := AuthenticateDomain(context.Background(), client, testConfig(t), "k", "example.com")
	if err == nil {
		t.Fatal("want an error")
	}
	if !NotReady(err) {
		t.Fatalf("a 400 must read as not ready: %v", err)
	}
}

func TestCreateSender(t *testing.T) {
	client := &http.Client{Transport: jsonReply(201, `{"id":7}`)}
	s, existed, err := CreateSender(context.Background(), client, testConfig(t), "k", "no-reply@example.com", "Example")
	if err != nil {
		t.Fatalf("CreateSender: %v", err)
	}
	if existed || s.ID != 7 || s.Email != "no-reply@example.com" || s.Name != "Example" {
		t.Fatalf("unexpected sender %+v existed=%v", s, existed)
	}
}

func TestCreateSenderDuplicateIsReadBack(t *testing.T) {
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			return jsonReply(400, `{"code":"duplicate_parameter","message":"Sender already exists"}`)(r)
		}
		return jsonReply(200, `{"senders":[{"id":7,"name":"Example","email":"no-reply@example.com"}]}`)(r)
	})}
	s, existed, err := CreateSender(context.Background(), client, testConfig(t), "k", "no-reply@example.com", "Example")
	if err != nil {
		t.Fatalf("CreateSender: %v", err)
	}
	if !existed || s.ID != 7 {
		t.Fatalf("want an idempotent read-back, got %+v existed=%v", s, existed)
	}
}

func TestNormalizeEmail(t *testing.T) {
	if got, err := NormalizeEmail(" No-Reply@Example.COM "); err != nil || got != "no-reply@example.com" {
		t.Fatalf("want no-reply@example.com, got %q (%v)", got, err)
	}
	for _, bad := range []string{"", "nope", "a@b", "a b@example.com"} {
		if _, err := NormalizeEmail(bad); err == nil {
			t.Fatalf("want an error for %q", bad)
		}
	}
}

func TestCallRedactsKey(t *testing.T) {
	client := &http.Client{Transport: jsonReply(401, `{"code":"unauthorized","message":"key xkeysib-secret is not valid"}`)}
	_, err := GetAccount(context.Background(), client, testConfig(t), "xkeysib-secret")
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), "xkeysib-secret") {
		t.Fatalf("error leaked the key: %v", err)
	}
}

func TestCallUnconfirmedOnServerError(t *testing.T) {
	client := &http.Client{Transport: jsonReply(503, `{}`)}
	_, err := GetAccount(context.Background(), client, testConfig(t), "k")
	if err == nil || !errors.Is(err, ErrUnconfirmed) {
		t.Fatalf("a 5xx must read as unconfirmed: %v", err)
	}
}

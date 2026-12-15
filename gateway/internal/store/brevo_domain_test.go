package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/brevo"
)

type brevoRT func(*http.Request) (*http.Response, error)

func (f brevoRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func brevoReply(status int, body string) brevoRT {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func brevoSecret(t *testing.T, host string) SecretRec {
	t.Helper()
	cfg, err := (brevo.Config{APIHost: host, Allow: []string{brevo.OpDomainWrite}}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return SecretRec{ID: "bv1", Name: "brevo", Kind: brevo.Kind, Brevo: &cfg, Value: "xkeysib-test", GatewayOnly: true}
}

const brevoDomainReply = `{"id":1,"domain_name":"example.com","authenticated":false,"dns_records":{"dkim_record":{"type":"TXT","value":"k=rsa;p=abc","host_name":"mail._domainkey."},"brevo_code":{"type":"TXT","value":"brevo-code:abc","host_name":""},"dmarc_record":{"type":"TXT","value":"v=DMARC1; p=none","host_name":"_dmarc"}}}`

func TestBrevoDomainAddPinsHostAndRuns(t *testing.T) {
	secret := brevoSecret(t, "")
	p := brevoDomainAddProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"domain":"example.com"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	var target brevoDomainAddTarget
	if err := json.Unmarshal(expanded, &target); err != nil {
		t.Fatalf("target: %v", err)
	}
	if target.Host != "api.brevo.com" {
		t.Fatalf("host was not pinned: %+v", target)
	}
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionDomainAdd, ConnectionID: secret.ID, Target: expanded, Approved: true}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	client := &http.Client{Transport: brevoReply(200, brevoDomainReply)}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result brevoDomainAddResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Domain != "example.com" || len(result.Records) != 3 {
		t.Fatalf("unexpected result: %+v", result)
	}
	if result.DNSRecords.DKIM.Value != "k=rsa;p=abc" {
		t.Fatalf("record set was not kept: %+v", result.DNSRecords)
	}
}

func TestBrevoDomainAddRequiresApprovalAndHostMatch(t *testing.T) {
	secret := brevoSecret(t, "")
	p := brevoDomainAddProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"domain":"example.com"}`))

	// No approval and no human: refused.
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionDomainAdd, Target: expanded}
	if err := p.Revalidate(secret, rec, false); err == nil {
		t.Fatal("an unapproved add was accepted")
	}
	// The connection was repointed at another host after review.
	other := brevoSecret(t, "https://api.example.com/v3")
	rec.Approved = true
	if err := p.Revalidate(other, rec, false); err == nil {
		t.Fatal("a repointed connection was accepted")
	}
	// The connection no longer grants the write.
	revoked, _ := (brevo.Config{}).Normalize()
	noGrant := SecretRec{ID: "bv1", Kind: brevo.Kind, Brevo: &revoked, Value: "k"}
	if err := p.Revalidate(noGrant, rec, false); err == nil {
		t.Fatal("a connection without the grant was accepted")
	}
}

func TestBrevoDomainAddValidate(t *testing.T) {
	p := brevoDomainAddProvider{}
	if err := p.Validate(json.RawMessage(`{"domain":"example.com","host":"api.brevo.com"}`)); err != nil {
		t.Fatalf("valid target rejected: %v", err)
	}
	for _, bad := range []string{
		`{"domain":"not a domain","host":"api.brevo.com"}`,
		`{"domain":"example.com"}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Fatalf("invalid target accepted: %s", bad)
		}
	}
}

func TestBrevoDomainAuthGatePollsReadAndVerifies(t *testing.T) {
	secret := brevoSecret(t, "")
	p := brevoDomainAuthProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"domain":"example.com","timeoutSeconds":60}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionDomainAuth, ConnectionID: secret.ID, Target: expanded}
	handle, err := p.Submit(context.Background(), nil, secret, rec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}

	// Not authenticated yet, and the verify call says the records are not
	// visible: still running, not failed.
	var sawPut bool
	client := &http.Client{Transport: brevoRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut {
			sawPut = true
			return brevoReply(400, `{"code":"invalid_parameter","message":"Domain not authenticated"}`)(r)
		}
		return brevoReply(200, `{"id":1,"domain_name":"example.com","authenticated":false}`)(r)
	})}
	state, err := p.Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !state.Running || !sawPut {
		t.Fatalf("expected a pending gate that re-verifies: %+v sawPut=%v", state, sawPut)
	}

	// Brevo now reports the domain authenticated: the gate opens.
	client = &http.Client{Transport: brevoReply(200, `{"id":1,"domain_name":"example.com","authenticated":true}`)}
	state, err = p.Poll(context.Background(), client, secret, rec, handle)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if state.Running || state.Failed || !strings.Contains(string(state.Result), `"authenticated":true`) {
		t.Fatalf("gate did not open: %+v", state)
	}
}

func TestBrevoDomainAuthGateDeadlineFails(t *testing.T) {
	secret := brevoSecret(t, "")
	p := brevoDomainAuthProvider{}
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionDomainAuth, ConnectionID: secret.ID}
	past, _ := json.Marshal(brevoDomainAuthHandle{Domain: "example.com", Deadline: time.Now().Add(-time.Minute)})
	client := &http.Client{Transport: brevoRT(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut {
			return brevoReply(400, `{"code":"invalid_parameter","message":"Domain not authenticated"}`)(r)
		}
		return brevoReply(200, `{"id":1,"domain_name":"example.com","authenticated":false}`)(r)
	})}
	state, err := p.Poll(context.Background(), client, secret, rec, past)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !state.Failed {
		t.Fatalf("an expired gate must fail: %+v", state)
	}
}

func TestBrevoActionErrorClassification(t *testing.T) {
	definite := brevoActionError(&brevo.APIError{Method: "POST", Path: "/senders/domains", Status: 400, Message: "bad"})
	var ae *ActionError
	if !errors.As(definite, &ae) || ae.Retryable || ae.Ambiguous {
		t.Fatalf("an API answer must be definite: %+v", definite)
	}
	ambiguous := brevoActionError(brevo.ErrUnconfirmed)
	if !errors.As(ambiguous, &ae) || !ae.Ambiguous {
		t.Fatalf("a transport failure must be ambiguous: %+v", ambiguous)
	}
}

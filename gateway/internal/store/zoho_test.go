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

	"piso/gateway/internal/zohomail"
)

type zohoRT func(*http.Request) (*http.Response, error)

func (f zohoRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func zohoJSON(status int, body string) zohoRT {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func zohoTestSecret(t *testing.T) SecretRec {
	t.Helper()
	cfg, err := (zohomail.Config{
		ClientID: "1000.test", DataCenter: "com", OrgID: "699103332",
		Allow: []string{zohomail.OpDomainWrite, zohomail.OpMailboxCreate},
	}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	cred, err := zohomail.EncodeCredential(zohomail.Credential{ClientSecret: "s", RefreshToken: "r"})
	if err != nil {
		t.Fatalf("EncodeCredential: %v", err)
	}
	return SecretRec{ID: "zh1", Name: "zoho", Kind: zohomail.Kind, Zoho: &cfg, Value: cred, GatewayOnly: true}
}

func zohoClient(api zohoRT) *http.Client {
	return &http.Client{Transport: zohoRT(func(r *http.Request) (*http.Response, error) {
		if strings.Contains(r.URL.Host, "accounts.") {
			return zohoJSON(200, `{"access_token":"tok","expires_in":3600}`)(r)
		}
		return api(r)
	})}
}

func TestZohoDomainAddPinsHostAndRuns(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoDomainAddProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"domain":"example.com"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	var target zohoDomainAddTarget
	if err := json.Unmarshal(expanded, &target); err != nil {
		t.Fatalf("target: %v", err)
	}
	if target.Host != "mail.zoho.com" {
		t.Fatalf("host was not pinned: %+v", target)
	}
	rec := ExternalActionRec{Provider: ProviderZoho, Action: ActionDomainAdd, ConnectionID: secret.ID, Target: expanded, Approved: true}
	api := func(r *http.Request) (*http.Response, error) {
		if r.Method != http.MethodPost {
			t.Fatalf("unexpected method %s", r.Method)
		}
		return zohoJSON(200, `{"status":{"code":200},"data":{"domainName":"example.com","CNAMEVerificationCode":"zb1"}}`)(r)
	}
	out, err := p.Execute(context.Background(), zohoClient(api), secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result zohoDomainAddResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Domain != "example.com" || len(result.Records) != 5 {
		t.Fatalf("want 4 mail records + 1 verification record, got %+v", result)
	}
	if result.Detail.CNAMEVerificationCode != "zb1" {
		t.Fatalf("verification code lost: %+v", result.Detail)
	}
}

func TestZohoProvidersRequireApproval(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoDomainAddProvider{}
	rec := ExternalActionRec{Provider: ProviderZoho, Action: ActionDomainAdd, Target: json.RawMessage(`{"domain":"example.com","host":"mail.zoho.com"}`)}
	if err := p.Revalidate(secret, rec, false); err == nil {
		t.Fatal("an unapproved domain add was accepted")
	}
	rec.Approved = true
	other, _ := (zohomail.Config{ClientID: "x", DataCenter: "eu", OrgID: "699103332", Allow: []string{zohomail.OpDomainWrite}}).Normalize()
	otherSecret := SecretRec{ID: "zh1", Kind: zohomail.Kind, Zoho: &other, Value: secret.Value}
	if err := p.Revalidate(otherSecret, rec, false); err == nil {
		t.Fatal("a repointed connection was accepted")
	}
}

func TestZohoVerifyGatePollsReadAndVerifies(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoVerifyProvider{spec: zohoSPFVerifySpec}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"domain":"example.com","timeoutSeconds":60}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	rec := ExternalActionRec{Provider: ProviderZoho, Action: ActionSPFVerify, ConnectionID: secret.ID, Target: expanded}
	handle, err := p.Submit(context.Background(), nil, secret, rec)
	if err != nil {
		t.Fatalf("Submit: %v", err)
	}
	// Not verified yet: the gate re-issues the verify call and stays running.
	var sawPut bool
	api := func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPut {
			sawPut = true
			return zohoJSON(200, `{"status":{"code":200},"data":{}}`)(r)
		}
		return zohoJSON(200, `{"status":{"code":200},"data":{"domainName":"example.com","spfstatus":false}}`)(r)
	}
	state, err := p.Poll(context.Background(), zohoClient(api), secret, rec, handle)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !state.Running || !sawPut {
		t.Fatalf("expected a pending gate that re-verifies: %+v sawPut=%v", state, sawPut)
	}
	// Zoho now reports SPF verified: the gate opens.
	api = func(r *http.Request) (*http.Response, error) {
		return zohoJSON(200, `{"status":{"code":200},"data":{"domainName":"example.com","spfstatus":true}}`)(r)
	}
	state, err = p.Poll(context.Background(), zohoClient(api), secret, rec, handle)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if state.Running || state.Failed {
		t.Fatalf("gate did not open: %+v", state)
	}
}

func TestZohoVerifyDeadlineFails(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoVerifyProvider{spec: zohoMXVerifySpec}
	rec := ExternalActionRec{Provider: ProviderZoho, Action: ActionMXVerify, ConnectionID: secret.ID, Target: json.RawMessage(`{"domain":"example.com","host":"mail.zoho.com"}`)}
	past, _ := json.Marshal(zohoVerifyHandle{Domain: "example.com", Deadline: time.Now().Add(-time.Minute)})
	api := func(r *http.Request) (*http.Response, error) {
		return zohoJSON(200, `{"status":{"code":200},"data":{"domainName":"example.com","mxstatus":"expired"}}`)(r)
	}
	state, err := p.Poll(context.Background(), zohoClient(api), secret, rec, past)
	if err != nil {
		t.Fatalf("Poll: %v", err)
	}
	if !state.Failed {
		t.Fatalf("an expired gate must fail: %+v", state)
	}
}

func TestZohoMailboxValidateRawTargetRefusesPlaintext(t *testing.T) {
	p := zohoMailboxCreateProvider{}
	base := `{"domain":"example.com","host":"mail.zoho.com","primaryEmailAddress":"user@example.com"`
	if err := p.ValidateRawTarget(json.RawMessage(base + `,"password":"hunter2"}`)); err == nil {
		t.Fatal("a plaintext password was accepted")
	}
	if err := p.ValidateRawTarget(json.RawMessage(base + `,"password":"$input:password"}`)); err != nil {
		t.Fatalf("a $input: reference was refused: %v", err)
	}
	if err := p.ValidateRawTarget(json.RawMessage(base + `,"oneTimePassword":true}`)); err != nil {
		t.Fatalf("oneTimePassword with no password was refused: %v", err)
	}
	if err := p.ValidateRawTarget(json.RawMessage(base + `}`)); err == nil {
		t.Fatal("a missing password was accepted")
	}
}

func TestZohoMailboxCreateRunsAndHidesPassword(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoMailboxCreateProvider{}
	target := json.RawMessage(`{"domain":"example.com","host":"mail.zoho.com","primaryEmailAddress":"user@example.com","password":"hunter2","displayName":"User"}`)
	rec := ExternalActionRec{Provider: ProviderZoho, Action: ActionMailboxCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	api := func(r *http.Request) (*http.Response, error) {
		body, _ := io.ReadAll(r.Body)
		if !strings.Contains(string(body), "hunter2") {
			t.Fatalf("the resolved password was not sent: %s", body)
		}
		return zohoJSON(200, `{"status":{"code":200},"data":{"primaryEmailAddress":"user@example.com","status":true,"displayName":"User"}}`)(r)
	}
	out, err := p.Execute(context.Background(), zohoClient(api), secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	if strings.Contains(string(out), "hunter2") {
		t.Fatalf("the result leaked the password: %s", out)
	}
	var result zohoMailboxCreateResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Address != "user@example.com" || !result.Status {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestZohoMailboxExpandDerivesDomain(t *testing.T) {
	secret := zohoTestSecret(t)
	p := zohoMailboxCreateProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"primaryEmailAddress":"user@example.com","password":"$input:password"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	var t2 zohoMailboxCreateTarget
	if err := json.Unmarshal(expanded, &t2); err != nil {
		t.Fatalf("target: %v", err)
	}
	if t2.Domain != "example.com" || t2.Host != "mail.zoho.com" {
		t.Fatalf("domain/host not derived: %+v", t2)
	}
}

func TestZohoActionErrorClassification(t *testing.T) {
	definite := zohoActionError(&zohomail.APIError{Method: "POST", Path: "/domains", Status: 400, Description: "bad"})
	var ae *ActionError
	if !errors.As(definite, &ae) || ae.Retryable || ae.Ambiguous {
		t.Fatalf("an API answer must be definite: %+v", definite)
	}
	ambiguous := zohoActionError(zohomail.ErrUnconfirmed)
	if !errors.As(ambiguous, &ae) || !ae.Ambiguous {
		t.Fatalf("a transport failure must be ambiguous: %+v", ambiguous)
	}
}

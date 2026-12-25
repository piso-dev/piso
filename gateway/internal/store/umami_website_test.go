package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/umami"
)

func umamiReply(status int, body string) roundTripFunc {
	return func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: status,
			Body:       io.NopCloser(strings.NewReader(body)),
			Header:     http.Header{"Content-Type": []string{"application/json"}},
		}, nil
	}
}

func umamiSecret(t *testing.T, allow ...string) SecretRec {
	t.Helper()
	cfg, err := (umami.Config{APIHost: "https://analytics.example.com/api", Allow: allow}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return SecretRec{ID: "um1", Name: "umami", Kind: umami.Kind, Umami: &cfg, Value: "umami_key", GatewayOnly: true}
}

const umamiWebsiteID = "11111111-2222-3333-4444-555555555555"

// A 401 is an auth failure, not an existing website with empty fields. The
// find-or-create must surface it instead of reconciling the error body as a
// zero-value record, which produced a misleading "already exists with name \"\""
// conflict and left the plan stuck.
func TestUmamiWebsiteEnsureSurfacesAnAuthFailure(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"signaltracker","domain":"www.signaltracker.news"}`))
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	client := &http.Client{Transport: umamiReply(401, `{"error":{"message":"Unauthorized","code":"unauthorized","status":401}}`)}
	_, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err == nil {
		t.Fatal("a 401 was treated as an existing website")
	}
	if strings.Contains(err.Error(), "already exists") {
		t.Fatalf("a 401 was misread as a conflict: %v", err)
	}
	if !strings.Contains(err.Error(), "Unauthorized") {
		t.Fatalf("the auth failure lost its message: %v", err)
	}
}

func TestUmamiWebsiteEnsurePinsHostAndCreates(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	var target umamiWebsiteEnsureTarget
	if err := json.Unmarshal(expanded, &target); err != nil {
		t.Fatalf("target: %v", err)
	}
	if target.Host != "analytics.example.com" {
		t.Fatalf("host was not pinned: %+v", target)
	}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	// GET answers 404, POST answers 200: the website is created under the pinned id.
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method == http.MethodGet {
			return umamiReply(404, `{"message":"not found"}`)(r)
		}
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com","shareId":"share-1"}`)(r)
	})}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result umamiWebsiteEnsureResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.WebsiteID != umamiWebsiteID || !result.Created || result.Reused {
		t.Fatalf("unexpected result %+v", result)
	}
	if calls != 2 {
		t.Fatalf("want a read then a create, got %d calls", calls)
	}
}

// A missing website answers 200 null, not 404. The find-or-create must read
// that as absent and create, not as an existing website with empty fields,
// which produced the empty-name/domain conflict.
func TestUmamiWebsiteEnsureCreatesWhenTheReadIsNull(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"signaltracker","domain":"www.signaltracker.news"}`))
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method == http.MethodGet {
			return umamiReply(200, `null`)(r)
		}
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"signaltracker","domain":"www.signaltracker.news"}`)(r)
	})}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result umamiWebsiteEnsureResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if !result.Created || result.WebsiteID != umamiWebsiteID {
		t.Fatalf("unexpected result %+v", result)
	}
	if calls != 2 {
		t.Fatalf("want a read then a create, got %d calls", calls)
	}
}

func TestUmamiWebsiteEnsureReusesMatchingWebsite(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`))
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	client := &http.Client{Transport: umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`)}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result umamiWebsiteEnsureResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Created || !result.Reused {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestUmamiWebsiteEnsureRefusesDrift(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`))
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	client := &http.Client{Transport: umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"Other","domain":"other.example.com"}`)}
	if _, err := p.Execute(context.Background(), client, secret, rec, nil); err == nil {
		t.Fatal("want an error for a drifted website")
	}
}

func TestUmamiWebsiteEnsureReconcilesConcurrentCreate(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	p := umamiWebsiteEnsureProvider{}
	expanded, _ := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`))
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, ConnectionID: secret.ID, Target: expanded, Approved: true}
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		calls++
		switch {
		case r.Method == http.MethodGet && calls == 1:
			return umamiReply(404, `{"message":"not found"}`)(r)
		case r.Method == http.MethodPost:
			return umamiReply(400, `{"message":"ID already in use."}`)(r)
		default:
			return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`)(r)
		}
	})}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result umamiWebsiteEnsureResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Created || !result.Reused {
		t.Fatalf("unexpected result %+v", result)
	}
	if calls != 3 {
		t.Fatalf("want a read, a create and a re-read, got %d calls", calls)
	}
}

func TestUmamiWebsiteEnsureValidateAndGrants(t *testing.T) {
	p := umamiWebsiteEnsureProvider{}
	valid := `{"id":"` + umamiWebsiteID + `","name":"App","domain":"app.example.com","host":"analytics.example.com"}`
	if err := p.Validate(json.RawMessage(valid)); err != nil {
		t.Fatalf("valid target rejected: %v", err)
	}
	for _, bad := range []string{
		`{"id":"not-a-uuid","name":"App","domain":"app.example.com","host":"analytics.example.com"}`,
		`{"id":"` + umamiWebsiteID + `","name":"  ","domain":"app.example.com","host":"analytics.example.com"}`,
		`{"id":"` + umamiWebsiteID + `","name":"App","domain":"not a domain","host":"analytics.example.com"}`,
		`{"id":"` + umamiWebsiteID + `","name":"App","domain":"app.example.com"}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Fatalf("invalid target accepted: %s", bad)
		}
	}
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteEnsure, Target: json.RawMessage(valid)}
	// No approval.
	if err := p.Revalidate(secret, rec, false); err == nil {
		t.Fatal("an unapproved website ensure was accepted")
	}
	// No grant.
	rec.Approved = true
	if err := p.Revalidate(umamiSecret(t), rec, false); err == nil {
		t.Fatal("a connection without websiteWrite was accepted")
	}
	// Repointed host.
	other, _ := (umami.Config{APIHost: "https://other.example.com/api", Allow: []string{umami.OpWebsiteWrite}}).Normalize()
	if err := p.Revalidate(SecretRec{ID: "um1", Kind: umami.Kind, Umami: &other, Value: "k"}, rec, false); err == nil {
		t.Fatal("a repointed connection was accepted")
	}
}

func TestUmamiWebsiteUpdateShareResetDeleteTransfer(t *testing.T) {
	secret := umamiSecret(t, umami.OpWebsiteWrite)
	client := &http.Client{Transport: umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","domain":"app.example.com"}`)}

	update := umamiWebsiteUpdateProvider{}
	expanded, err := update.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"websiteId":"`+umamiWebsiteID+`","name":"App"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteUpdate, Target: expanded, Approved: true}
	if err := update.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	if _, err := update.Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("Execute update: %v", err)
	}

	share := umamiWebsiteShareCreateProvider{}
	expanded, _ = share.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"websiteId":"`+umamiWebsiteID+`","name":"Public"}`))
	rec = ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteShareCreate, Target: expanded, Approved: true}
	if err := share.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate share: %v", err)
	}
	if _, err := share.Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("Execute share: %v", err)
	}

	for _, p := range []interface {
		ExpandTarget(context.Context, *http.Client, SecretRec, json.RawMessage) (json.RawMessage, error)
		Revalidate(SecretRec, ExternalActionRec, bool) error
		Execute(context.Context, *http.Client, SecretRec, ExternalActionRec, func(string) (string, bool)) (json.RawMessage, error)
	}{umamiWebsiteResetProvider{}, umamiWebsiteDeleteProvider{}} {
		expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"websiteId":"`+umamiWebsiteID+`"}`))
		if err != nil {
			t.Fatalf("ExpandTarget: %v", err)
		}
		rec := ExternalActionRec{Target: expanded, Approved: true}
		if err := p.Revalidate(secret, rec, false); err != nil {
			t.Fatalf("Revalidate: %v", err)
		}
		if _, err := p.Execute(context.Background(), client, secret, rec, nil); err != nil {
			t.Fatalf("Execute: %v", err)
		}
	}

	transfer := umamiWebsiteTransferProvider{}
	expanded, _ = transfer.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"websiteId":"`+umamiWebsiteID+`","teamId":"team-1"}`))
	rec = ExternalActionRec{Provider: ProviderUmami, Action: ActionWebsiteTransfer, Target: expanded, Approved: true}
	if err := transfer.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate transfer: %v", err)
	}
	if _, err := transfer.Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("Execute transfer: %v", err)
	}
	if err := transfer.Validate(json.RawMessage(`{"websiteId":"` + umamiWebsiteID + `","host":"analytics.example.com"}`)); err == nil {
		t.Fatal("a transfer with neither userId nor teamId was accepted")
	}
	if err := transfer.Validate(json.RawMessage(`{"websiteId":"` + umamiWebsiteID + `","userId":"u1","teamId":"t1","host":"analytics.example.com"}`)); err == nil {
		t.Fatal("a transfer with both userId and teamId was accepted")
	}
}

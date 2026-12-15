package store

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"piso/gateway/internal/brevo"
)

func brevoSenderSecret(t *testing.T, allow ...string) SecretRec {
	t.Helper()
	cfg, err := (brevo.Config{Allow: allow}).Normalize()
	if err != nil {
		t.Fatalf("Normalize: %v", err)
	}
	return SecretRec{ID: "bv1", Name: "brevo", Kind: brevo.Kind, Brevo: &cfg, Value: "xkeysib-test", GatewayOnly: true}
}

func TestBrevoSenderAddPinsHostAndRuns(t *testing.T) {
	secret := brevoSenderSecret(t, brevo.OpSenderWrite)
	p := brevoSenderAddProvider{}
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(`{"email":"no-reply@example.com","name":"Example"}`))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	var target brevoSenderAddTarget
	if err := json.Unmarshal(expanded, &target); err != nil {
		t.Fatalf("target: %v", err)
	}
	if target.Host != "api.brevo.com" {
		t.Fatalf("host was not pinned: %+v", target)
	}
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionSenderAdd, ConnectionID: secret.ID, Target: expanded, Approved: true}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	client := &http.Client{Transport: brevoReply(201, `{"id":7}`)}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var result brevoSenderAddResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.Email != "no-reply@example.com" || result.Name != "Example" || result.ID != 7 {
		t.Fatalf("unexpected result %+v", result)
	}
}

func TestBrevoSenderAddValidateAndGrants(t *testing.T) {
	p := brevoSenderAddProvider{}
	if err := p.Validate(json.RawMessage(`{"email":"no-reply@example.com","name":"Example","host":"api.brevo.com"}`)); err != nil {
		t.Fatalf("valid target rejected: %v", err)
	}
	for _, bad := range []string{
		`{"email":"nope","name":"Example","host":"api.brevo.com"}`,
		`{"email":"a@example.com","name":"  ","host":"api.brevo.com"}`,
		`{"email":"a@example.com","name":"Example"}`,
	} {
		if err := p.Validate(json.RawMessage(bad)); err == nil {
			t.Fatalf("invalid target accepted: %s", bad)
		}
	}
	secret := brevoSenderSecret(t, brevo.OpSenderWrite)
	rec := ExternalActionRec{Provider: ProviderBrevo, Action: ActionSenderAdd, Target: json.RawMessage(`{"email":"a@example.com","name":"Example","host":"api.brevo.com"}`)}
	// No approval.
	if err := p.Revalidate(secret, rec, false); err == nil {
		t.Fatal("an unapproved sender add was accepted")
	}
	// No grant.
	rec.Approved = true
	if err := p.Revalidate(brevoSenderSecret(t), rec, false); err == nil {
		t.Fatal("a connection without senderWrite was accepted")
	}
	// Repointed host.
	other, _ := (brevo.Config{APIHost: "https://api.example.com/v3", Allow: []string{brevo.OpSenderWrite}}).Normalize()
	if err := p.Revalidate(SecretRec{ID: "bv1", Kind: brevo.Kind, Brevo: &other, Value: "k"}, rec, false); err == nil {
		t.Fatal("a repointed connection was accepted")
	}
}

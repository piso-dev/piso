package store

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"piso/gateway/internal/umami"
)

func umamiLinkPin(t *testing.T, p interface {
	ExpandTarget(context.Context, *http.Client, SecretRec, json.RawMessage) (json.RawMessage, error)
}, secret SecretRec, raw string) json.RawMessage {
	t.Helper()
	expanded, err := p.ExpandTarget(context.Background(), nil, secret, json.RawMessage(raw))
	if err != nil {
		t.Fatalf("ExpandTarget: %v", err)
	}
	return expanded
}

func TestUmamiLinkCreateReusesMatching(t *testing.T) {
	secret := umamiSecret(t, umami.OpLinkWrite)
	p := umamiLinkCreateProvider{}
	target := umamiLinkPin(t, p, secret, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)
	posts := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodPost {
			posts++
		}
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)(r)
	})}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	if err := p.Revalidate(secret, rec, false); err != nil {
		t.Fatalf("Revalidate: %v", err)
	}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got umamiLinkCreateResult
	if json.Unmarshal(out, &got) != nil || !got.Reused || got.Created {
		t.Fatalf("result = %s", out)
	}
	if posts != 0 {
		t.Fatalf("a matching link must not be created again; posts=%d", posts)
	}
}

func TestUmamiLinkCreateCreatesWhenAbsent(t *testing.T) {
	secret := umamiSecret(t, umami.OpLinkWrite)
	p := umamiLinkCreateProvider{}
	target := umamiLinkPin(t, p, secret, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return umamiReply(404, `{"message":"not found"}`)(r)
		}
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)(r)
	})}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got umamiLinkCreateResult
	if json.Unmarshal(out, &got) != nil || !got.Created || got.Reused {
		t.Fatalf("result = %s", out)
	}
}

// A missing link answers 200 null, not 404. The create must read that as
// absent and create, not as an existing link with empty fields.
func TestUmamiLinkCreateCreatesWhenTheReadIsNull(t *testing.T) {
	secret := umamiSecret(t, umami.OpLinkWrite)
	p := umamiLinkCreateProvider{}
	target := umamiLinkPin(t, p, secret, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet {
			return umamiReply(200, `null`)(r)
		}
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)(r)
	})}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("Execute: %v", err)
	}
	var got umamiLinkCreateResult
	if json.Unmarshal(out, &got) != nil || !got.Created || got.Reused {
		t.Fatalf("result = %s", out)
	}
}

func TestUmamiLinkCreateRequiresGrant(t *testing.T) {
	secret := umamiSecret(t) // read-only connection
	p := umamiLinkCreateProvider{}
	target := umamiLinkPin(t, p, secret, `{"id":"`+umamiWebsiteID+`","name":"App","url":"https://x","slug":"abcdefgh"}`)
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	if err := p.Revalidate(secret, rec, false); err == nil {
		t.Fatal("a connection without linkWrite must refuse the create")
	}
}

func TestUmamiLinkUpdateAndDelete(t *testing.T) {
	secret := umamiSecret(t, umami.OpLinkWrite)
	up := umamiLinkUpdateProvider{}
	target := umamiLinkPin(t, up, secret, `{"linkId":"`+umamiWebsiteID+`","name":"New"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return umamiReply(200, `{"id":"`+umamiWebsiteID+`","name":"New","url":"https://x","slug":"abcdefgh"}`)(r)
	})}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkUpdate, ConnectionID: secret.ID, Target: target, Approved: true}
	if _, err := up.Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("update: %v", err)
	}

	del := umamiLinkDeleteProvider{}
	delTarget := umamiLinkPin(t, del, secret, `{"linkId":"`+umamiWebsiteID+`"}`)
	gone := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return umamiReply(404, `{"message":"not found"}`)(r)
	})}
	rec = ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkDelete, ConnectionID: secret.ID, Target: delTarget, Approved: true}
	out, err := del.Execute(context.Background(), gone, secret, rec, nil)
	if err != nil {
		t.Fatalf("delete gone: %v", err)
	}
	var got map[string]any
	if json.Unmarshal(out, &got) != nil || got["alreadyGone"] != true {
		t.Fatalf("delete result = %s", out)
	}
}

func TestUmamiLinkShareCreate(t *testing.T) {
	secret := umamiSecret(t, umami.OpLinkWrite)
	p := umamiLinkShareCreateProvider{}
	target := umamiLinkPin(t, p, secret, `{"linkId":"`+umamiWebsiteID+`","name":"Share"}`)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return umamiReply(200, `{"id":"s1","slug":"pubslug","name":"Share"}`)(r)
	})}
	rec := ExternalActionRec{Provider: ProviderUmami, Action: ActionLinkShareCreate, ConnectionID: secret.ID, Target: target, Approved: true}
	out, err := p.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("share: %v", err)
	}
	var got umami.LinkShare
	if json.Unmarshal(out, &got) != nil || got.Slug != "pubslug" {
		t.Fatalf("share result = %s", out)
	}
}

package store

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"piso/gateway/internal/coolify"
)

const domainsAppReply = `{"uuid":"srv-app","updated_at":"t1","docker_compose_raw":"services:\n  ui:\n    image: x\n  api:\n    image: y\n","docker_compose_domains":"{\"ui\":{\"domain\":\"https://www.example.com:3000\",\"redirect\":\"both\"},\"api\":{\"domain\":\"https://api.example.com:3000\"}}"}`

func TestApplyCoolifyDomainOpsMergesAndPreserves(t *testing.T) {
	live := map[string]coolify.ComposeDomain{
		"ui":  {Domain: "https://www.example.com:3000", Redirect: "both"},
		"api": {Domain: "https://api.example.com:3000"},
	}
	ops := []coolifyDomainOp{
		{Op: "add", Service: "ui", Domain: "https://example.com:3000"},
		{Op: "set", Service: "api", Domain: "https://api.example.com:3000,https://api2.example.com:3000"},
	}
	out, changes, err := applyCoolifyDomainOps(live, []string{"ui", "api"}, ops)
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if out["ui"].Domain != "https://www.example.com:3000,https://example.com:3000" || out["ui"].Redirect != "both" {
		t.Fatalf("ui = %+v", out["ui"])
	}
	if out["api"].Domain != "https://api.example.com:3000,https://api2.example.com:3000" {
		t.Fatalf("api = %+v", out["api"])
	}
	if len(changes) != 2 {
		t.Fatalf("changes = %+v", changes)
	}
	// The original live map must not be mutated.
	if live["ui"].Domain != "https://www.example.com:3000" {
		t.Fatal("live map was mutated")
	}
}

func TestApplyCoolifyDomainOpsRefusesUnknownServiceAndDeadRemove(t *testing.T) {
	live := map[string]coolify.ComposeDomain{"ui": {Domain: "https://example.com:3000"}}
	if _, _, err := applyCoolifyDomainOps(live, []string{"ui"}, []coolifyDomainOp{{Op: "add", Service: "ghost", Domain: "https://x.example.com"}}); err == nil {
		t.Fatal("an unknown service was accepted")
	}
	if _, _, err := applyCoolifyDomainOps(live, []string{"ui"}, []coolifyDomainOp{{Op: "remove", Service: "ui", Domain: "https://nope.example.com"}}); err == nil {
		t.Fatal("a remove that matched nothing was accepted")
	}
}

// When the API did not return docker_compose_raw, the service list is unknown.
// A plan that routes a service created earlier in the same run must still work,
// so a service not already in the map is taken on trust.
func TestApplyCoolifyDomainOpsAllowsNewServiceWhenComposeUnknown(t *testing.T) {
	out, _, err := applyCoolifyDomainOps(nil, nil, []coolifyDomainOp{{Op: "set", Service: "ui", Domain: "https://example.com:3000"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if out["ui"].Domain != "https://example.com:3000" {
		t.Fatalf("ui = %+v", out["ui"])
	}
}

func TestApplyCoolifyDomainOpsRemoveLastDropsTheService(t *testing.T) {
	live := map[string]coolify.ComposeDomain{"ui": {Domain: "https://www.example.com:3000"}}
	out, _, err := applyCoolifyDomainOps(live, []string{"ui"}, []coolifyDomainOp{{Op: "remove", Service: "ui", Domain: "https://www.example.com:3000"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, ok := out["ui"]; ok {
		t.Fatalf("empty service entry kept: %+v", out)
	}
}

func TestCoolifySetDomainsExpandPinsTheFullMap(t *testing.T) {
	st := planStore(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/srv-app" {
			return jsonHTTP(200, domainsAppReply), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	target := json.RawMessage(`{"applicationUuid":"srv-app","ops":[{"op":"add","service":"ui","domain":"https://example.com:3000"}]}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCoolify, ActionSetDomains, "conn", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got coolifySetDomainsTarget
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.BaseRevision == "" {
		t.Fatalf("baseRevision not pinned: %s", out)
	}
	if len(got.Ops) != 0 {
		t.Fatalf("ops were not cleared: %s", out)
	}
	if got.Domains["ui"].Domain != "https://www.example.com:3000,https://example.com:3000" {
		t.Fatalf("ui = %+v", got.Domains["ui"])
	}
	if got.Domains["api"].Domain != "https://api.example.com:3000" {
		t.Fatalf("api was not preserved: %+v", got.Domains["api"])
	}
}

func TestCoolifySetDomainsExecuteWritesTheFullMap(t *testing.T) {
	st := planStore(t)
	var patched []byte
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/srv-app":
			return jsonHTTP(200, domainsAppReply), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/srv-app":
			patched, _ = io.ReadAll(r.Body)
			return jsonHTTP(200, `{"message":"ok"}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	expanded := expandDomainsTarget(t, st, client, `{"applicationUuid":"srv-app","ops":[{"op":"add","service":"ui","domain":"https://example.com:3000"}]}`)
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	secret := SecretRec{Kind: coolify.Kind, Coolify: &cfg, Value: "tok"}
	rec := ExternalActionRec{Provider: ProviderCoolify, Action: ActionSetDomains, Target: expanded}
	if _, err := (coolifySetDomainsProvider{}).Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	var body struct {
		Domains []struct {
			Name   string `json:"name"`
			Domain string `json:"domain"`
		} `json:"docker_compose_domains"`
	}
	if err := json.Unmarshal(patched, &body); err != nil {
		t.Fatalf("patch body: %v %s", err, patched)
	}
	if len(body.Domains) != 2 || body.Domains[0].Name != "api" || body.Domains[1].Name != "ui" {
		t.Fatalf("patch body does not carry the full sorted map: %s", patched)
	}
}

func TestCoolifySetDomainsExecuteRefusesDrift(t *testing.T) {
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	secret := SecretRec{Kind: coolify.Kind, Coolify: &cfg, Value: "tok"}
	st := planStore(t)
	calls := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/srv-app" {
			calls++
			if calls > 1 {
				return jsonHTTP(200, strings.Replace(domainsAppReply, `"t1"`, `"t2"`, 1)), nil
			}
			return jsonHTTP(200, domainsAppReply), nil
		}
		if r.Method == http.MethodPatch {
			t.Fatal("a drifted map must not be written")
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	target := expandDomainsTarget(t, st, client, `{"applicationUuid":"srv-app","ops":[{"op":"set","service":"ui","domain":"https://example.com:3000"}]}`)
	_, err = (coolifySetDomainsProvider{}).Execute(context.Background(), client, secret, ExternalActionRec{Target: target}, nil)
	if err == nil {
		t.Fatal("a changed map was overwritten")
	}
	var ae *ActionError
	if !asActionError(err, &ae) || ae.Retryable {
		t.Fatalf("drift must be a non-retryable action error: %v", err)
	}
}

func TestCoolifySetDomainsValidate(t *testing.T) {
	ops := json.RawMessage(`{"applicationUuid":"srv-app","ops":[{"op":"set","service":"ui","domain":"https://a.example.com,https://b.example.com"}]}`)
	if err := (coolifySetDomainsProvider{}).Validate(ops); err != nil {
		t.Fatalf("ops target refused: %v", err)
	}
	full := json.RawMessage(`{"applicationUuid":"srv-app","baseRevision":"rev","domains":{"ui":{"domain":"https://a.example.com:3000"}}}`)
	if err := (coolifySetDomainsProvider{}).Validate(full); err != nil {
		t.Fatalf("full target refused: %v", err)
	}
	bad := json.RawMessage(`{"applicationUuid":"srv-app","ops":[{"op":"bogus","service":"ui","domain":"https://a.example.com"}]}`)
	if err := (coolifySetDomainsProvider{}).Validate(bad); err == nil {
		t.Fatal("an unknown op was accepted")
	}
	badURL := json.RawMessage(`{"applicationUuid":"srv-app","ops":[{"op":"set","service":"ui","domain":"not-a-url"}]}`)
	if err := (coolifySetDomainsProvider{}).Validate(badURL); err == nil {
		t.Fatal("a non-URL domain was accepted")
	}
}

// A plan routes a service it is about to create, so the application is named by
// a $step: reference. The connector must keep the ops and expand at execute
// rather than read a literal reference at authoring.
func TestCoolifySetDomainsDefersAReferenceTarget(t *testing.T) {
	st := planStore(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("a reference target must not be read at authoring: %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	target := json.RawMessage(`{"applicationUuid":"$step:compose.uuid","ops":[{"op":"set","service":"ui","domain":"https://example.com:3000"}]}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCoolify, ActionSetDomains, "conn", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var got coolifySetDomainsTarget
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	if got.ApplicationUUID != "$step:compose.uuid" || len(got.Ops) != 1 || got.BaseRevision != "" {
		t.Fatalf("a reference target must be left as ops: %s", out)
	}
	if err := (coolifySetDomainsProvider{}).Validate(out); err != nil {
		t.Fatalf("deferred target refused: %v", err)
	}
}

// The deferred ops form is expanded at execution, once the reference has
// resolved to a real application.
func TestCoolifySetDomainsExecuteAppliesDeferredOps(t *testing.T) {
	var patched []byte
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/srv-app":
			return jsonHTTP(200, domainsAppReply), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/applications/srv-app":
			patched, _ = io.ReadAll(r.Body)
			return jsonHTTP(200, `{"message":"ok"}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	cfg, err := (coolify.Config{BaseURL: "https://coolify.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	secret := SecretRec{Kind: coolify.Kind, Coolify: &cfg, Value: "tok"}
	rec := ExternalActionRec{Target: json.RawMessage(`{"applicationUuid":"srv-app","ops":[{"op":"add","service":"ui","domain":"https://example.com:3000"}]}`)}
	if _, err := (coolifySetDomainsProvider{}).Execute(context.Background(), client, secret, rec, nil); err != nil {
		t.Fatalf("execute: %v", err)
	}
	if !strings.Contains(string(patched), "https://www.example.com:3000,https://example.com:3000") || !strings.Contains(string(patched), "https://api.example.com:3000") {
		t.Fatalf("deferred ops were not merged into the full map: %s", patched)
	}
}

// expandDomainsTarget runs the authoring-time hook against a fake client and
// returns the pinned full-map target.
func expandDomainsTarget(t *testing.T, st *Store, client *http.Client, target string) json.RawMessage {
	t.Helper()
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCoolify, ActionSetDomains, "conn", json.RawMessage(target))
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	return out
}

// asActionError is errors.As without pulling errors into every test file.
func asActionError(err error, target **ActionError) bool {
	for err != nil {
		if ae, ok := err.(*ActionError); ok {
			*target = ae
			return true
		}
		u, ok := err.(interface{ Unwrap() error })
		if !ok {
			return false
		}
		err = u.Unwrap()
	}
	return false
}

func TestApplyCoolifyDomainOpsRenameMovesEveryURL(t *testing.T) {
	live := map[string]coolify.ComposeDomain{
		"api": {Domain: "https://api.example.com:3000,https://api2.example.com:3000", Redirect: "both"},
	}
	out, changes, err := applyCoolifyDomainOps(live, []string{"signaltracker-api"}, []coolifyDomainOp{{Op: "rename", From: "api", To: "signaltracker-api"}})
	if err != nil {
		t.Fatalf("apply: %v", err)
	}
	if _, ok := out["api"]; ok {
		t.Fatal("the old service key was kept")
	}
	if out["signaltracker-api"].Domain != live["api"].Domain || out["signaltracker-api"].Redirect != "both" {
		t.Fatalf("renamed service = %+v", out["signaltracker-api"])
	}
	if len(changes) != 2 {
		t.Fatalf("a rename must report both keys changed: %+v", changes)
	}
	if live["api"].Domain != "https://api.example.com:3000,https://api2.example.com:3000" {
		t.Fatal("the live map was mutated")
	}
}

func TestApplyCoolifyDomainOpsRenameRefusals(t *testing.T) {
	live := map[string]coolify.ComposeDomain{"api": {Domain: "https://api.example.com"}}
	if _, _, err := applyCoolifyDomainOps(live, []string{"signaltracker-api"}, []coolifyDomainOp{{Op: "rename", From: "ghost", To: "signaltracker-api"}}); err == nil {
		t.Fatal("a rename from a service with no domains was accepted")
	}
	both := map[string]coolify.ComposeDomain{"api": {Domain: "https://api.example.com"}, "ui": {Domain: "https://ui.example.com"}}
	if _, _, err := applyCoolifyDomainOps(both, []string{"ui"}, []coolifyDomainOp{{Op: "rename", From: "api", To: "ui"}}); err == nil {
		t.Fatal("a rename onto a key that already has domains was accepted")
	}
	if _, _, err := applyCoolifyDomainOps(live, []string{"other"}, []coolifyDomainOp{{Op: "rename", From: "api", To: "signaltracker-api"}}); err == nil {
		t.Fatal("a rename to a service not in the compose was accepted")
	}
}

func TestValidateCoolifyDomainOpsRenameShape(t *testing.T) {
	if err := validateCoolifyDomainOps([]coolifyDomainOp{{Op: "rename", From: "api", To: "signaltracker-api"}}); err != nil {
		t.Fatalf("a valid rename was refused: %v", err)
	}
	if err := validateCoolifyDomainOps([]coolifyDomainOp{{Op: "rename", From: "api"}}); err == nil {
		t.Fatal("a rename without to was accepted")
	}
	if err := validateCoolifyDomainOps([]coolifyDomainOp{{Op: "rename", From: "api", To: "api"}}); err == nil {
		t.Fatal("a rename to the same service was accepted")
	}
	if err := validateCoolifyDomainOps([]coolifyDomainOp{{Op: "rename", From: "api", To: "x", Service: "api"}}); err == nil {
		t.Fatal("a rename carrying service was accepted")
	}
}

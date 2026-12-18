package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"testing"

	"piso/gateway/internal/coolify"
)

// appNamingReply is a single-application read with the settings relation, the
// shape the show endpoint returns.
func appNamingReply(name, prefix string, consistent bool) string {
	return `{"uuid":"app","config_hash":"cfg-1","settings":{"custom_internal_name":"` + name +
		`","custom_container_name_prefix":"` + prefix +
		`","is_consistent_container_name_enabled":` + map[bool]string{true: "true", false: "false"}[consistent] + `}}`
}

func decodeNamingTarget(t *testing.T, raw json.RawMessage) coolifySetContainerNamingTarget {
	t.Helper()
	var target coolifySetContainerNamingTarget
	if err := json.Unmarshal(raw, &target); err != nil {
		t.Fatalf("decode target: %v", err)
	}
	return target
}

func TestCoolifyContainerNamingNormalizesAliasesAndRefusesEmpty(t *testing.T) {
	target := coolifySetContainerNamingTarget{ApplicationUUID: "app", InternalNameSnake: strptr("signaltracker-api")}
	patch, err := target.namingPatch()
	if err != nil {
		t.Fatalf("namingPatch: %v", err)
	}
	if patch.InternalName == nil || *patch.InternalName != "signaltracker-api" {
		t.Fatalf("internal name = %+v", patch.InternalName)
	}
	if target.InternalNameSnake != nil {
		t.Fatal("alias was not cleared")
	}
	if _, err := (&coolifySetContainerNamingTarget{ApplicationUUID: "app"}).namingPatch(); err == nil {
		t.Fatal("an empty target was accepted")
	}
	off := false
	if _, err := (&coolifySetContainerNamingTarget{ApplicationUUID: "app", Consistent: &off, InternalName: strptr("x")}).namingPatch(); err == nil {
		t.Fatal("a name with consistent off was accepted")
	}
}

func TestCoolifySetContainerNamingValidateRequiresApp(t *testing.T) {
	p := coolifySetContainerNamingProvider{}
	if err := p.Validate(json.RawMessage(`{"internalName":"x"}`)); err == nil {
		t.Fatal("a missing applicationUuid was accepted")
	}
	if err := p.Validate(json.RawMessage(`{"applicationUuid":"app","internalName":"signaltracker-api"}`)); err != nil {
		t.Fatalf("valid target refused: %v", err)
	}
}

func TestCoolifySetContainerNamingExpandPinsRevision(t *testing.T) {
	st := planStore(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/app" {
			return jsonHTTP(200, appNamingReply("", "", false)), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	target := json.RawMessage(`{"applicationUuid":"app","internalName":"signaltracker-api"}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCoolify, ActionSetContainerNaming, "conn", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	got := decodeNamingTarget(t, out)
	if got.BaseRevision == "" {
		t.Fatal("base revision was not pinned")
	}
	if got.InternalName == nil || *got.InternalName != "signaltracker-api" {
		t.Fatalf("internal name = %+v", got.InternalName)
	}
}

func TestCoolifySetContainerNamingExpandSkipsPlanReference(t *testing.T) {
	st := planStore(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("expand must not read for a $step: reference, got %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	target := json.RawMessage(`{"applicationUuid":"$step:create.uuid","prefix":"signaltracker"}`)
	out, err := st.ExpandPlanStepTarget(context.Background(), client, ProviderCoolify, ActionSetContainerNaming, "conn", target)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	if got := decodeNamingTarget(t, out); got.BaseRevision != "" {
		t.Fatalf("a reference was pinned: %q", got.BaseRevision)
	}
}

func TestCoolifySetContainerNamingExecuteWritesAndReadsBack(t *testing.T) {
	secret := coolifyStepFixture(t)
	var patchBody map[string]any
	gets := 0
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != "/api/v1/applications/app" {
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
		switch r.Method {
		case http.MethodGet:
			gets++
			if gets == 1 {
				return jsonHTTP(200, appNamingReply("", "", false)), nil
			}
			return jsonHTTP(200, appNamingReply("signaltracker-api", "", true)), nil
		case http.MethodPatch:
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &patchBody); err != nil {
				t.Fatalf("patch body: %v", err)
			}
			return jsonHTTP(200, `{}`), nil
		}
		t.Fatalf("unexpected method %s", r.Method)
		return nil, nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"applicationUuid":"app","internalName":"signaltracker-api"}`)}
	out, err := coolifySetContainerNamingProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if err != nil {
		t.Fatalf("execute: %v", err)
	}
	if patchBody["custom_internal_name"] != "signaltracker-api" || patchBody["is_consistent_container_name_enabled"] != true {
		t.Fatalf("patch body = %+v", patchBody)
	}
	var result coolifySetContainerNamingResult
	if err := json.Unmarshal(out, &result); err != nil {
		t.Fatalf("result: %v", err)
	}
	if result.ContainerNaming.InternalName != "signaltracker-api" || !result.ContainerNaming.Consistent {
		t.Fatalf("result = %+v", result)
	}
	if gets != 2 {
		t.Fatalf("gets = %d, want 2", gets)
	}
}

func TestCoolifySetContainerNamingExecuteRefusesRevisionConflict(t *testing.T) {
	secret := coolifyStepFixture(t)
	client := &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v1/applications/app" {
			return jsonHTTP(200, appNamingReply("", "", false)), nil
		}
		t.Fatalf("no write expected, got %s %s", r.Method, r.URL.Path)
		return nil, nil
	})}
	rec := ExternalActionRec{Target: json.RawMessage(`{"applicationUuid":"app","baseRevision":"stale","internalName":"signaltracker-api"}`)}
	_, err := coolifySetContainerNamingProvider{}.Execute(context.Background(), client, secret, rec, nil)
	if !errors.Is(err, coolify.ErrRevisionConflict) {
		t.Fatalf("err = %v, want revision conflict", err)
	}
}

func strptr(s string) *string { return &s }

package coolify

import (
	"context"
	"net/http"
	"strings"
	"testing"
)

func TestListTeamEnvsAcceptsBareAndWrapped(t *testing.T) {
	for _, body := range []string{
		`[{"id":7,"key":"SERVER_2_IP","value":"10.0.0.2","is_shown_once":false}]`,
		`{"data":[{"id":7,"key":"SERVER_2_IP","value":"10.0.0.2"}]}`,
	} {
		client := transport(func(r *http.Request) (*http.Response, error) {
			if r.Method != http.MethodGet || r.URL.Path != "/api/v1/team/envs" {
				t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
			}
			return jsonResponse(200, body), nil
		})
		envs, err := ListTeamEnvs(context.Background(), client, testConfig(t), "tok")
		if err != nil {
			t.Fatalf("%s: %v", body, err)
		}
		if len(envs) != 1 || envs[0].Key != "SERVER_2_IP" || envs[0].ID != 7 {
			t.Fatalf("%s: unexpected envs %+v", body, envs)
		}
	}
}

func TestUpsertTeamEnvCreatesWhenAbsent(t *testing.T) {
	var created bool
	client := transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/team/envs":
			return jsonResponse(200, `[]`), nil
		case r.Method == http.MethodPost && r.URL.Path == "/api/v1/team/envs":
			created = true
			return jsonResponse(201, `{"id":11,"key":"SERVER_2_IP","value":"10.0.0.2"}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})
	env, updated, err := UpsertTeamEnv(context.Background(), client, testConfig(t), "tok", "SERVER_2_IP", TeamEnv{Value: "10.0.0.2"})
	if err != nil {
		t.Fatal(err)
	}
	if !created || updated {
		t.Fatalf("expected a create, created=%v updated=%v", created, updated)
	}
	if env.ID != 11 || env.Key != "SERVER_2_IP" {
		t.Fatalf("unexpected env %+v", env)
	}
}

func TestUpsertTeamEnvUpdatesByID(t *testing.T) {
	var patched string
	client := transport(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/api/v1/team/envs":
			return jsonResponse(200, `[{"id":11,"key":"SERVER_2_IP","value":"10.0.0.2"}]`), nil
		case r.Method == http.MethodPatch && r.URL.Path == "/api/v1/team/envs/11":
			patched = r.URL.Path
			return jsonResponse(200, `{}`), nil
		}
		t.Fatalf("unexpected request %s %s", r.Method, r.URL.Path)
		return nil, nil
	})
	env, updated, err := UpsertTeamEnv(context.Background(), client, testConfig(t), "tok", "SERVER_2_IP", TeamEnv{Value: "10.0.0.9"})
	if err != nil {
		t.Fatal(err)
	}
	if !updated || patched == "" {
		t.Fatalf("expected an update, updated=%v patched=%q", updated, patched)
	}
	if env.ID != 11 || env.Value != "10.0.0.9" {
		t.Fatalf("unexpected env %+v", env)
	}
}

func TestDeleteTeamEnvRejectsBadID(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		t.Fatalf("no request expected, got %s %s", r.Method, r.URL.Path)
		return nil, nil
	})
	if err := DeleteTeamEnv(context.Background(), client, testConfig(t), "tok", 0); err == nil {
		t.Fatal("accepted id 0")
	}
}

func TestTeamEnvErrorIsSanitized(t *testing.T) {
	client := transport(func(r *http.Request) (*http.Response, error) {
		return jsonResponse(403, `{"message":"token cannot manage team variables","token":"piso_secret"}`), nil
	})
	_, err := ListTeamEnvs(context.Background(), client, testConfig(t), "tok")
	if err == nil {
		t.Fatal("expected an error")
	}
	if strings.Contains(err.Error(), "piso_secret") {
		t.Fatalf("error leaked a token: %v", err)
	}
}

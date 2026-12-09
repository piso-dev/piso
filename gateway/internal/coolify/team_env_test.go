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

package gitaccess

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

type creationTransport func(*http.Request) (*http.Response, error)

func (f creationTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func creationResponse(code int, body string) *http.Response {
	return &http.Response{StatusCode: code, Header: http.Header{}, Body: io.NopCloser(strings.NewReader(body))}
}
func TestCreateProvidersAndOwners(t *testing.T) {
	for _, provider := range []string{"github", "gitea"} {
		for _, ownerType := range []string{"user", "organization"} {
			t.Run(provider+"/"+ownerType, func(t *testing.T) {
				c := Config{Provider: provider, BaseURL: "https://git.test/prefix"}
				if provider == "github" {
					c.BaseURL = "https://github.com"
				}
				calls := []string{}
				client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
					calls = append(calls, r.Method+" "+r.URL.Path)
					if r.Header.Get("Authorization") != "Bearer secret" {
						t.Fatal("missing gateway credential")
					}
					prefix := "/api/v1"
					if provider == "github" {
						prefix = ""
					} else {
						prefix = "/prefix" + prefix
					}
					switch r.Method + " " + r.URL.Path {
					case "GET " + prefix + "/user":
						return creationResponse(200, `{"login":"acme"}`), nil
					case "GET " + prefix + "/repos/acme/new":
						return creationResponse(404, `{}`), nil
					case "POST " + prefix + "/user/repos", "POST " + prefix + "/orgs/acme/repos":
						var payload map[string]any
						if json.NewDecoder(r.Body).Decode(&payload) != nil || payload["private"] != true {
							t.Fatal("unsafe payload")
						}
						if provider == "gitea" {
							if payload["auto_init"] != true || payload["default_branch"] != "master" || payload["readme"] != "Default" {
								t.Fatal("gitea repository must be initialized with a README on master")
							}
						} else if payload["auto_init"] != false {
							t.Fatal("unsafe payload: github initialization is unsupported")
						}
						return creationResponse(201, `{"full_name":"acme/new","private":true,"clone_url":"https://secret@evil.test/repo"}`), nil
					default:
						t.Fatalf("unexpected call %s", calls[len(calls)-1])
						return nil, nil
					}
				})}
				out, err := Create(context.Background(), client, c, "secret", "conn", Creation{Owner: "acme", OwnerType: ownerType, Name: "new", Visibility: "private"})
				if err != nil || out.CloneURL != c.BaseURL+"/acme/new.git" {
					t.Fatalf("%+v %v", out, err)
				}
				want := 2
				if ownerType == "user" {
					want = 3
				}
				if len(calls) != want {
					t.Fatal(calls)
				}
			})
		}
	}
}
func TestCreateFailureClassification(t *testing.T) {
	for _, tc := range []struct {
		name             string
		code             int
		body             string
		network          bool
		ambiguous, retry bool
	}{
		{"permission", 403, "secret", false, false, true}, {"unauthorized", 401, "secret", false, false, true}, {"collision", 422, "secret", false, false, true},
		{"server", 500, "secret", false, true, false}, {"lost response", 0, "", true, true, false}, {"wrong visibility", 201, `{"full_name":"acme/new","private":false}`, false, true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			posts := 0
			client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
				if r.Method == "GET" {
					return creationResponse(404, `{}`), nil
				}
				posts++
				if tc.network {
					return nil, errors.New("secret network error")
				}
				return creationResponse(tc.code, tc.body), nil
			})}
			_, err := Create(context.Background(), client, Config{Provider: "github"}, "secret", "conn", Creation{Owner: "acme", OwnerType: "organization", Name: "new", Visibility: "private"})
			var e *CreationError
			if !errors.As(err, &e) || e.Ambiguous != tc.ambiguous || e.Retryable != tc.retry || strings.Contains(e.Message, "secret") || posts != 1 {
				t.Fatalf("%v posts %d", err, posts)
			}
		})
	}
}
func TestCreateRefusesExistingRepoWrongUserAndRedirect(t *testing.T) {
	for _, body := range []string{`{"login":"other"}`, `{"login":"acme"}`} {
		posts := 0
		client := &http.Client{Transport: creationTransport(func(r *http.Request) (*http.Response, error) {
			if r.Method == "POST" {
				posts++
			}
			return creationResponse(200, body), nil
		})}
		_, err := Create(context.Background(), client, Config{Provider: "github"}, "secret", "conn", Creation{Owner: "acme", OwnerType: "user", Name: "new", Visibility: "private"})
		if err == nil || posts != 0 {
			t.Fatalf("err %v posts %d", err, posts)
		}
	}
	targetCalls := 0
	target := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { targetCalls++; w.WriteHeader(201) }))
	defer target.Close()
	origin := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, target.URL, 307) }))
	defer origin.Close()
	_, err := Create(context.Background(), origin.Client(), Config{Provider: "gitea", BaseURL: origin.URL}, "secret", "conn", Creation{Owner: "acme", OwnerType: "organization", Name: "new", Visibility: "private"})
	if err == nil || targetCalls != 0 {
		t.Fatal("redirect followed")
	}
}
func TestCreationEndpoints(t *testing.T) {
	c := Config{Provider: "gitea", BaseURL: "https://git.test/prefix"}
	for _, tc := range []struct {
		path  string
		block bool
	}{
		{"/prefix/api/v1/user/repos", true}, {"/prefix/api/v1/orgs/acme/repos/", true}, {"/prefix/api/v1/admin/users/acme/repos", true}, {"/prefix/api/v1/repos/migrate", true}, {"/prefix/api/v1/repos/a/b/generate", true},
		{"/prefix/api/v1/user/repos/../repos", true}, {"/prefix/api/v1/orgs/acme/repos%2f", true}, {"/prefix/api/v1/repos/a/b/pulls", false}, {"/prefix/api/v1/repos/a/b/forks", false},
	} {
		u, _ := url.Parse("https://git.test" + tc.path)
		if got := IsCreationEndpoint("POST", u, c); got != tc.block {
			t.Fatalf("%s: %v", tc.path, got)
		}
		if IsCreationEndpoint("GET", u, c) {
			t.Fatal("read blocked")
		}
	}
}

package observability

import (
	"context"
	"encoding/base64"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// probeServer records what the probe asked for and answers per the handler.
func probeServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request)) (*httptest.Server, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		seen = append(seen, r.Method+" "+r.URL.Path)
		handler(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv, &seen
}

func TestProbeHealthUsesEachProvidersPublicPath(t *testing.T) {
	for _, tc := range []struct {
		provider Provider
		path     string
	}{
		{ProviderVictoriaMetrics, "/health"},
		{ProviderLoki, "/ready"},
		{ProviderGlitchTip, "/api/0/"},
		{ProviderGrafana, "/api/health"},
		{ProviderCoolify, "/api/v1/health"},
	} {
		srv, seen := probeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "" {
				t.Errorf("%s: the health probe sent a credential", tc.provider)
			}
			w.WriteHeader(200)
		})
		health, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: tc.provider, BaseURL: srv.URL})
		if err != nil {
			t.Fatalf("%s: %v", tc.provider, err)
		}
		if health.State != "ok" || health.Host == "" {
			t.Fatalf("%s: health = %+v", tc.provider, health)
		}
		if len(*seen) != 1 || (*seen)[0] != "GET "+tc.path {
			t.Fatalf("%s: probe hit %v, want GET %s", tc.provider, *seen, tc.path)
		}
	}
}

func TestProbeHealthKeepsTheClusterPrefix(t *testing.T) {
	srv, seen := probeServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	if _, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: ProviderVictoriaMetrics, BaseURL: srv.URL, ClusterPrefix: "/select/0/prometheus"}); err != nil {
		t.Fatal(err)
	}
	if want := "GET /select/0/prometheus/health"; (*seen)[0] != want {
		t.Fatalf("probe hit %q, want %q", (*seen)[0], want)
	}
}

func TestProbeHealthReadsACredentialPromptAsReachable(t *testing.T) {
	// An API root that answers 401 is the backend, not a wrong URL.
	srv, _ := probeServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(401) })
	health, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: ProviderGlitchTip, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if health.State != "ok" {
		t.Fatalf("401 was not treated as reachable: %+v", health)
	}
}

func TestProbeHealthCallsAnUnrelatedAnswerUnexpected(t *testing.T) {
	srv, _ := probeServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(404) })
	health, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: ProviderGrafana, BaseURL: srv.URL})
	if err != nil {
		t.Fatal(err)
	}
	if health.State != "unexpected" || health.Message == "" {
		t.Fatalf("404 was not reported: %+v", health)
	}
}

func TestProbeHealthRejectsAnInvalidConfigBeforeDialing(t *testing.T) {
	srv, seen := probeServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(200) })
	if _, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: "prometheus", BaseURL: srv.URL}); err == nil {
		t.Fatal("an unknown provider was accepted")
	}
	if _, err := ProbeHealth(context.Background(), srv.Client(), Config{Provider: ProviderLoki, BaseURL: "not a url"}); err == nil {
		t.Fatal("a malformed base url was accepted")
	}
	if len(*seen) != 0 {
		t.Fatalf("a rejected config still made %d requests", len(*seen))
	}
}

func TestProbeReadReadsThroughTheProviderAPI(t *testing.T) {
	for _, tc := range []struct {
		provider Provider
		path     string
		proof    string
	}{
		{ProviderVictoriaMetrics, "/api/v1/labels", "label names"},
		{ProviderLoki, "/loki/api/v1/labels", "label names"},
		{ProviderGlitchTip, "/api/0/organizations/", "the organization list"},
		{ProviderGrafana, "/api/search", "the dashboard search index"},
		{ProviderCoolify, "/api/v1/version", "the instance version"},
	} {
		srv, seen := probeServer(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("Authorization") != "Bearer tok" {
				t.Errorf("%s: read probe sent %q", tc.provider, r.Header.Get("Authorization"))
			}
			w.Write([]byte(`{"status":"success"}`))
		})
		proof, err := ProbeRead(context.Background(), srv.Client(), Config{Provider: tc.provider, BaseURL: srv.URL}, "tok")
		if err != nil {
			t.Fatalf("%s: %v", tc.provider, err)
		}
		if proof != tc.proof {
			t.Fatalf("%s: proof = %q, want %q", tc.provider, proof, tc.proof)
		}
		if len(*seen) != 1 || !strings.HasPrefix((*seen)[0], "GET "+tc.path) {
			t.Fatalf("%s: read probe hit %v, want GET %s", tc.provider, *seen, tc.path)
		}
	}
}

func TestProbeReadSendsBasicAuthWhenConfigured(t *testing.T) {
	srv, _ := probeServer(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Basic "+base64.StdEncoding.EncodeToString([]byte("user:pass")) {
			t.Errorf("basic auth header = %q", r.Header.Get("Authorization"))
		}
		w.WriteHeader(200)
	})
	if _, err := ProbeRead(context.Background(), srv.Client(), Config{Provider: ProviderLoki, BaseURL: srv.URL, Auth: AuthBasic}, "user:pass"); err != nil {
		t.Fatal(err)
	}
}

func TestProbeReadRejectsAnEmptyCredentialAndAnErrorReply(t *testing.T) {
	srv, seen := probeServer(t, func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(403) })
	if _, err := ProbeRead(context.Background(), srv.Client(), Config{Provider: ProviderGrafana, BaseURL: srv.URL}, ""); err == nil {
		t.Fatal("an empty credential was accepted")
	}
	if len(*seen) != 0 {
		t.Fatalf("a missing credential still made %d requests", len(*seen))
	}
	_, err := ProbeRead(context.Background(), srv.Client(), Config{Provider: ProviderGrafana, BaseURL: srv.URL}, "tok")
	if err == nil || !strings.Contains(err.Error(), "403") {
		t.Fatalf("a rejected read was not reported: %v", err)
	}
}

func TestProbeReadNeverLeaksTheCredential(t *testing.T) {
	srv, _ := probeServer(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401)
		w.Write([]byte(`{"message":"token ` + r.Header.Get("Authorization") + ` is invalid"}`))
	})
	_, err := ProbeRead(context.Background(), srv.Client(), Config{Provider: ProviderGrafana, BaseURL: srv.URL}, "super-secret")
	if err == nil {
		t.Fatal("expected an error")
	}
	// upstreamMessage only reads known JSON fields; the echoed header is not one
	// of them, so the credential cannot come back through the error.
	if strings.Contains(err.Error(), "super-secret") {
		t.Fatalf("the credential leaked into the error: %v", err)
	}
}

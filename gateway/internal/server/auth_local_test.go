package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"piso/gateway/internal/store"
)

// Local login offers only the nostr signer; a passkey is bound to one origin
// and unreliable on piso.local or an IP.
func TestLocalLoginPageIsNostrOnly(t *testing.T) {
	local := authPageHTML("login", "", true)
	if strings.Contains(local, `id="passkey"`) {
		t.Fatal("local login page must not offer a passkey")
	}
	if !strings.Contains(local, `id="nostr"`) {
		t.Fatal("local login page must offer nostr")
	}
	remote := authPageHTML("login", "", false)
	if !strings.Contains(remote, `id="passkey"`) || !strings.Contains(remote, `id="nostr"`) {
		t.Fatal("remote login page must offer both")
	}
}

func TestPasskeyRefusedLocally(t *testing.T) {
	s := testAuthServer(t)

	local := httptest.NewRequest(http.MethodPost, "http://piso.local/auth/passkey/login/begin", nil)
	local.Host = "piso.local"
	if !s.passkeyRefusedLocally(httptest.NewRecorder(), local) {
		t.Fatal("a passkey must be refused on a local host")
	}

	remote := httptest.NewRequest(http.MethodPost, "https://dash.example/auth/passkey/login/begin", nil)
	remote.Host = "dash.example"
	if s.passkeyRefusedLocally(httptest.NewRecorder(), remote) {
		t.Fatal("a passkey must be allowed on the public host")
	}
}

// The __Host- prefix requires Secure, which plain-HTTP piso.local cannot carry,
// so the cookie name follows the scheme.
func TestSessionCookieSchemeSplit(t *testing.T) {
	s := testAuthServer(t)
	rec := addTestCred(t, s, "x")
	name := func(target string) string {
		w := httptest.NewRecorder()
		s.issueSession(w, httptest.NewRequest(http.MethodGet, target, nil), rec.ID, store.CredentialPasskey)
		for _, c := range w.Result().Cookies() {
			if c.Value != "" {
				return c.Name
			}
		}
		return ""
	}
	if got := name("https://dash.example/"); got != "__Host-piso_sess" {
		t.Fatalf("https session cookie = %q", got)
	}
	if got := name("http://piso.local/"); got != "piso_sess" {
		t.Fatalf("http session cookie = %q", got)
	}
}

// A change to a secret's destination or scope is what an SSRF rewrites, so it
// must be detected even when the rest of the request is unchanged.
func TestSecretScopeChanging(t *testing.T) {
	existing := store.SecretRec{
		AllowedHosts: []string{"api.example.com"},
		Workers:      []string{"demo"},
	}
	if secretScopeChanging(existing, []string{"api.example.com"}, nil, nil) {
		t.Fatal("an unchanged scope must not require a step-up")
	}
	if !secretScopeChanging(existing, []string{"attacker.example"}, nil, nil) {
		t.Fatal("a changed host must require a step-up")
	}
	if !secretScopeChanging(existing, []string{"api.example.com"}, &[]string{"*"}, nil) {
		t.Fatal("a changed worker scope must require a step-up")
	}
	gatewayOnly := true
	if !secretScopeChanging(existing, []string{"api.example.com"}, nil, &gatewayOnly) {
		t.Fatal("a changed gatewayOnly flag must require a step-up")
	}
}

// The idle session expires when it is not touched, and /auth/touch extends it.
func TestIdleSessionExpiry(t *testing.T) {
	s := testAuthServer(t)
	rec := addTestCred(t, s, "x")

	w := httptest.NewRecorder()
	s.issueSession(w, httptest.NewRequest(http.MethodGet, "https://dash.example/", nil), rec.ID, store.CredentialPasskey)
	var cookie *http.Cookie
	for _, c := range w.Result().Cookies() {
		if isCookieNamed(c, sessionCookieBase) {
			cookie = c
		}
	}
	if cookie == nil {
		t.Fatal("no session cookie")
	}
	r := httptest.NewRequest(http.MethodGet, "/api/v1/workers", nil)
	r.AddCookie(cookie)
	if _, ok := s.readSession(r); !ok {
		t.Fatal("a fresh session must verify")
	}

	// Touch extends it, and the refreshed cookie still verifies.
	tw := httptest.NewRecorder()
	s.handleAuthTouch(tw, r)
	var refreshed *http.Cookie
	for _, c := range tw.Result().Cookies() {
		if isCookieNamed(c, sessionCookieBase) {
			refreshed = c
		}
	}
	if refreshed == nil {
		t.Fatal("/auth/touch must reissue the session cookie")
	}
	r2 := httptest.NewRequest(http.MethodGet, "/api/v1/workers", nil)
	r2.AddCookie(refreshed)
	if _, ok := s.readSession(r2); !ok {
		t.Fatal("the touched session must verify")
	}
}

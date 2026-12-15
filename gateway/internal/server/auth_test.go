package server

import (
	"bytes"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/btcec/v2/schnorr"
	"piso/gateway/internal/store"
	"piso/internal/authlink"
	"piso/internal/hostauth"
	"piso/internal/technocore"
)

// testAuthServer is testServer plus a persisted identity, which the session key
// and every signature check is derived from.
func testAuthServer(t *testing.T) *Server {
	t.Helper()
	s := testServer(t)
	dir := t.TempDir()
	id, err := technocore.LoadOrCreate(technocore.Path(dir), "https://server.invalid", "test-gateway")
	if err != nil {
		t.Fatal(err)
	}
	if err := technocore.Save(technocore.Path(dir), id); err != nil {
		t.Fatal(err)
	}
	s.DataDir = dir
	return s
}

func (s *Server) testIdentity(t *testing.T) technocore.Identity {
	t.Helper()
	id, err := technocore.Load(technocore.Path(s.DataDir))
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func TestAuthExemptPathIsAllowlist(t *testing.T) {
	exempt := []string{"/auth/link", "/auth", "/auth/nostr/challenge", "/health", "/healthz", "/ca.crt", "/favicon.ico"}
	for _, p := range exempt {
		if !authExemptPath(p) {
			t.Fatalf("%s must be reachable before login", p)
		}
	}
	// Every control-plane route, and anything added later, must be gated.
	for _, p := range []string{
		"/", "/api/v1/workers", "/api/v1/activities", "/api/v1/model-overrides",
		"/api/v1/connections", "/api/v1/auth/state", "/some/new/route", "/authentication",
		// Worker-facing too, but the worker mux token-gates /api/v1/worker/*;
		// the profile is provider configuration, not public.
		"/api/v1/worker/pi-profile",
		"/api/v1/worker/placeholders",
	} {
		if authExemptPath(p) {
			t.Fatalf("%s must require a session", p)
		}
	}
}

func TestSameOriginBlocksCrossSiteWrites(t *testing.T) {
	cases := []struct {
		name    string
		method  string
		origin  string
		fetchSf string
		want    bool
	}{
		{"safe method ignores origin", http.MethodGet, "https://evil.example", "", true},
		{"same origin write", http.MethodPost, "https://dash.example", "", true},
		{"cross origin write", http.MethodPost, "https://evil.example", "", false},
		{"cross site fetch metadata", http.MethodPost, "", "cross-site", false},
		{"same-origin fetch metadata", http.MethodPost, "", "same-origin", true},
		{"user-typed navigation", http.MethodPost, "", "none", true},
		{"no headers, non-browser client", http.MethodDelete, "", "", true},
		{"garbage origin", http.MethodPost, "::::", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := httptest.NewRequest(c.method, "https://dash.example/api/v1/workers", nil)
			if c.origin != "" {
				r.Header.Set("Origin", c.origin)
			}
			if c.fetchSf != "" {
				r.Header.Set("Sec-Fetch-Site", c.fetchSf)
			}
			if got := sameOrigin(r); got != c.want {
				t.Fatalf("sameOrigin = %v, want %v", got, c.want)
			}
		})
	}
}

func TestSessionCookieLifecycle(t *testing.T) {
	s := testAuthServer(t)
	rec := addTestCred(t, s, "test")

	issue := func() *http.Cookie {
		w := httptest.NewRecorder()
		s.issueSession(w, httptest.NewRequest(http.MethodGet, "https://dash.example/", nil), rec.ID, store.CredentialPasskey)
		for _, c := range w.Result().Cookies() {
			if isCookieNamed(c, sessionCookieBase) {
				return c
			}
		}
		t.Fatal("no session cookie issued")
		return nil
	}

	t.Run("valid", func(t *testing.T) {
		c := issue()
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode {
			t.Fatalf("cookie flags: httponly=%v secure=%v samesite=%v", c.HttpOnly, c.Secure, c.SameSite)
		}
		r := httptest.NewRequest(http.MethodGet, "/api/v1/workers", nil)
		r.AddCookie(c)
		sess, ok := s.readSession(r)
		if !ok || sess.Cred != rec.ID {
			t.Fatalf("valid cookie rejected: ok=%v sess=%+v", ok, sess)
		}
	})

	t.Run("absent", func(t *testing.T) {
		if _, ok := s.readSession(httptest.NewRequest(http.MethodGet, "/", nil)); ok {
			t.Fatal("no cookie must not authenticate")
		}
	})

	t.Run("forged payload keeps a valid mac", func(t *testing.T) {
		c := issue()
		// Swap the payload for another credential id; the MAC no longer matches.
		body, sig, _ := strings.Cut(c.Value, ".")
		other, _ := json.Marshal(dashSession{Cred: "someone-else", Kind: store.CredentialPasskey, Exp: time.Now().Add(time.Hour).Unix()})
		forged := base64.RawURLEncoding.EncodeToString(other) + "." + sig
		_ = body
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieBase, Value: forged})
		if _, ok := s.readSession(r); ok {
			t.Fatal("tampered payload must not authenticate")
		}
	})

	t.Run("signature tampered", func(t *testing.T) {
		c := issue()
		body, sig, _ := strings.Cut(c.Value, ".")
		bad := sig
		if len(bad) > 2 {
			bad = sig[:len(sig)-2] + "AA"
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieBase, Value: body + "." + bad})
		if _, ok := s.readSession(r); ok {
			t.Fatal("tampered signature must not authenticate")
		}
	})

	t.Run("expired", func(t *testing.T) {
		value, err := s.seal("session", dashSession{
			Cred: rec.ID, Kind: store.CredentialPasskey,
			Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(-time.Minute).Unix(),
		})
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(&http.Cookie{Name: sessionCookieBase, Value: value})
		if _, ok := s.readSession(r); ok {
			t.Fatal("expired session must not authenticate")
		}
	})

	t.Run("epoch revoked", func(t *testing.T) {
		c := issue()
		if _, err := s.Store.BumpSessionEpoch(); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(c)
		if _, ok := s.readSession(r); ok {
			t.Fatal("logout-all must invalidate existing sessions")
		}
	})

	t.Run("credential removed", func(t *testing.T) {
		rec2 := addTestCred(t, s, "second")
		w := httptest.NewRecorder()
		s.issueSession(w, httptest.NewRequest(http.MethodGet, "https://dash.example/", nil), rec2.ID, store.CredentialPasskey)
		var c *http.Cookie
		for _, got := range w.Result().Cookies() {
			if isCookieNamed(got, sessionCookieBase) {
				c = got
			}
		}
		if c == nil {
			t.Fatal("no cookie")
		}
		if err := s.Store.DeleteCredential(rec2.ID); err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(c)
		if _, ok := s.readSession(r); ok {
			t.Fatal("a deleted credential's session must stop working")
		}
	})
}

// A session signed by a *different* gateway must not be accepted: the key is
// derived from the identity, not from a constant.
func TestSessionKeyIsPerGateway(t *testing.T) {
	a := testAuthServer(t)
	b := testAuthServer(t)
	if string(mustKey(t, a)) == string(mustKey(t, b)) {
		t.Fatal("two gateways must not share a session key")
	}
	value, err := a.seal("session", dashSession{Kind: store.CredentialPasskey, Exp: time.Now().Add(time.Hour).Unix()})
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	r.AddCookie(&http.Cookie{Name: sessionCookieBase, Value: value})
	if _, ok := b.readSession(r); ok {
		t.Fatal("another gateway's session must not be accepted")
	}
}

func mustKey(t *testing.T, s *Server) []byte {
	t.Helper()
	k, err := s.sessionKey()
	if err != nil {
		t.Fatal(err)
	}
	return k
}

// hostBridgeForTest returns the remote address a host-originated request to a
// published port arrives from, plus a CIDR containing it: the interface's
// network and its gateway (network+1). Skips when the machine has no
// non-loopback IPv4 interface.
func hostBridgeForTest(t *testing.T) (remote, cidr string) {
	t.Helper()
	for _, n := range hostInterfaceNets() {
		if n.gw == nil || n.net == nil {
			continue
		}
		ones, _ := n.net.Mask.Size()
		return n.gw.String() + ":41000", fmt.Sprintf("%s/%d", n.net.IP.String(), ones)
	}
	t.Skip("no non-loopback IPv4 interface to derive a bridge address from")
	return "", ""
}

// hostPeerForTest returns an off-host address on the same subnet as the bridge
// above: still inside the trusted CIDR, but not the host.
func hostPeerForTest(t *testing.T) string {
	t.Helper()
	for _, n := range hostInterfaceNets() {
		if n.gw == nil || n.net == nil {
			continue
		}
		for offset := 2; offset < 12; offset++ {
			peer := append([]byte{}, n.gw.To4()...)
			peer[3] += byte(offset)
			ip := net.IP(peer)
			if n.net.Contains(ip) && (n.self == nil || !ip.Equal(n.self)) {
				return ip.String() + ":41000"
			}
		}
	}
	t.Skip("no non-loopback IPv4 interface to derive a peer address from")
	return ""
}

// The gate must leave a local gateway alone, and must stop an off-host request
// that carries no credential.
func TestDashboardAuthGate(t *testing.T) {
	const proxyPeer = "172.30.99.5:41000"

	render := func(s *Server, path, host, remote string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "http://"+host+path, nil)
		r.RemoteAddr = remote
		s.WebHandler().ServeHTTP(w, r)
		return w
	}

	t.Run("local gateway is gated", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_DASHBOARD_AUTH", "")
		t.Setenv("PISO_DASHBOARD_HOST", "")
		w := render(s, "/api/v1/workers", "127.0.0.1:8080", "127.0.0.1:5555")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("loopback request must need a login, got %d: %s", w.Code, w.Body)
		}
	})

	t.Run("off-host through the proxy is gated", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_TRUSTED_PEER_CIDRS", "172.30.99.0/24")
		t.Setenv("PISO_DASHBOARD_AUTH", "")
		t.Setenv("PISO_DASHBOARD_HOST", "")
		w := render(s, "/api/v1/workers", "dash.example", proxyPeer)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("proxied request must need a session, got %d: %s", w.Code, w.Body)
		}
		if got := w.Header().Get("X-Piso-Auth"); got == "" {
			t.Fatal("the 401 must say which rule fired")
		}
		var body map[string]string
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("401 body must be JSON: %v (%s)", err, w.Body)
		}
		if body["error"] == "" {
			t.Fatal("401 body must explain itself")
		}
	})

	t.Run("host-side publish is gated too", func(t *testing.T) {
		// The host reaches its own published port through the bridge. The
		// dashboard is gated everywhere now, so the host signs in like anyone
		// else; the CLI keeps working through hostauth, not through this gate.
		bridge, cidr := hostBridgeForTest(t)
		s := testAuthServer(t)
		t.Setenv("PISO_TRUSTED_PEER_CIDRS", cidr)
		t.Setenv("PISO_DASHBOARD_AUTH", "")
		t.Setenv("PISO_DASHBOARD_HOST", "")
		w := render(s, "/api/v1/workers", "piso.local", bridge)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("host publish from %s must need a login, got %d (%s): %s",
				bridge, w.Code, w.Header().Get("X-Piso-Auth"), w.Body)
		}
	})

	t.Run("off-host on the trusted subnet is still gated", func(t *testing.T) {
		// The exemption is for the host's two addresses only, not the subnet.
		_, cidr := hostBridgeForTest(t)
		peer := hostPeerForTest(t)
		s := testAuthServer(t)
		t.Setenv("PISO_TRUSTED_PEER_CIDRS", cidr)
		t.Setenv("PISO_DASHBOARD_AUTH", "")
		t.Setenv("PISO_DASHBOARD_HOST", "")
		w := render(s, "/api/v1/workers", "piso.local", peer)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("another host on %s must still need a session, got %d: %s", cidr, w.Code, w.Body)
		}
	})

	t.Run("public dashboard host is gated", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_TRUSTED_PEER_CIDRS", "")
		t.Setenv("PISO_DASHBOARD_AUTH", "")
		t.Setenv("PISO_DASHBOARD_HOST", "dash.example")
		// Not a trusted peer: the rule that fires is the hostname, not the peer.
		w := render(s, "/api/v1/workers", "dash.example", "203.0.113.9:1234")
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("dashboard host must need a session, got %d", w.Code)
		}
	})

	t.Run("browser navigation gets a page, not JSON", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_DASHBOARD_AUTH", "on")
		w := render(s, "/", "dash.example", proxyPeer)
		if w.Code != http.StatusOK {
			t.Fatalf("login page status = %d", w.Code)
		}
		if ct := w.Header().Get("Content-Type"); !strings.HasPrefix(ct, "text/html") {
			t.Fatalf("want the login page, got %s", ct)
		}
		if !strings.Contains(w.Body.String(), "passkey") {
			t.Fatal("login page must offer a passkey")
		}
	})

	// The machine planes must never enter the gate: a worker's request to a
	// routed hostname is proxied, not challenged, even from off-host.
	t.Run("worker route is not gated", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_DASHBOARD_AUTH", "on")
		t.Setenv("PISO_DASHBOARD_HOST", "dash.example")
		w := render(s, "/", "demo.piso.local", "203.0.113.9:1234")
		if w.Code == http.StatusUnauthorized {
			t.Fatalf("worker-plane traffic must not hit the dashboard gate: %s", w.Body)
		}
	})

	t.Run("health and ca.crt stay public", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_DASHBOARD_AUTH", "on")
		if w := render(s, "/api/v1/health", "dash.example", proxyPeer); w.Code != http.StatusOK {
			t.Fatalf("/api/v1/health must stay public, got %d", w.Code)
		}
		// Whether /health is routed is a UI concern; it must never be a 401.
		if w := render(s, "/health", "dash.example", proxyPeer); w.Code == http.StatusUnauthorized {
			t.Fatal("/health must not be gated")
		}
		// The gateway CA is public by design, and a worker bootstrapping on a
		// fresh machine must be able to fetch it before it has any credential.
		for _, p := range []string{"/ca.crt", "/api/v1/ca.pem"} {
			if w := render(s, p, "dash.example", proxyPeer); w.Code == http.StatusUnauthorized {
				t.Fatalf("%s must not be gated (a fresh worker cannot pair otherwise)", p)
			}
		}
	})

	t.Run("env can force it off", func(t *testing.T) {
		s := testAuthServer(t)
		t.Setenv("PISO_DASHBOARD_HOST", "dash.example")
		t.Setenv("PISO_DASHBOARD_AUTH", "off")
		if w := render(s, "/api/v1/workers", "dash.example", proxyPeer); w.Code != http.StatusOK {
			t.Fatalf("PISO_DASHBOARD_AUTH=off must win, got %d", w.Code)
		}
	})
}

func TestEnrollLinkIsSingleUseAndBound(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)
	nonce, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(authlink.TTL).Unix()
	sig, err := authlink.Sign(id.SigningPrivateKey, nonce, exp)
	if err != nil {
		t.Fatal(err)
	}
	link := enrollLink{Nonce: nonce, Exp: exp, Sig: sig}

	if err := s.verifyEnrollLink(link); err != nil {
		t.Fatalf("fresh link rejected: %v", err)
	}
	if err := s.verifyEnrollLink(link); err == nil {
		t.Fatal("a link must work exactly once")
	}

	// A link signed by another host's key must never verify.
	other := testAuthServer(t)
	oid := other.testIdentity(t)
	nonce2, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	sig2, err := authlink.Sign(oid.SigningPrivateKey, nonce2, exp)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.verifyEnrollLink(enrollLink{Nonce: nonce2, Exp: exp, Sig: sig2}); err == nil {
		t.Fatal("a foreign signature must not enroll")
	}

	// Expired.
	nonce3, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	past := time.Now().Add(-time.Minute).Unix()
	sig3, err := authlink.Sign(id.SigningPrivateKey, nonce3, past)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.verifyEnrollLink(enrollLink{Nonce: nonce3, Exp: past, Sig: sig3}); err == nil {
		t.Fatal("an expired link must not enroll")
	}
}

func TestEnrollPageRequiresLink(t *testing.T) {
	s := testAuthServer(t)
	t.Setenv("PISO_DASHBOARD_AUTH", "on")

	get := func(query string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "https://dash.example/auth/link"+query, nil)
		s.WebHandler().ServeHTTP(w, r)
		return w
	}

	if w := get(""); !strings.Contains(w.Body.String(), "Link not valid") {
		t.Fatalf("a bare /auth/link must not offer registration: %s", w.Body)
	}
	if w := get("?n=abc&e=9999999999&s=deadbeef"); !strings.Contains(w.Body.String(), "Link not valid") {
		t.Fatalf("a forged link must not offer registration: %s", w.Body)
	}

	id := s.testIdentity(t)
	nonce, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(authlink.TTL).Unix()
	sig, err := authlink.Sign(id.SigningPrivateKey, nonce, exp)
	if err != nil {
		t.Fatal(err)
	}
	w := get(authlink.Query(nonce, sig, exp))
	if !strings.Contains(w.Body.String(), "Register a passkey") {
		t.Fatalf("a valid link must offer registration: %s", w.Body)
	}
}

// --- host authentication ----------------------------------------------------

func TestHostAuthRequiredForAdminEndpoints(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)

	call := func(signed bool, path, method string) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
		r.RemoteAddr = "127.0.0.1:5555"
		if signed {
			if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		s.WebHandler().ServeHTTP(w, r)
		return w
	}

	if w := call(false, "/api/v1/auth/state", http.MethodGet); w.Code != http.StatusUnauthorized {
		t.Fatalf("unsigned admin call must be refused, got %d: %s", w.Code, w.Body)
	}
	w := call(true, "/api/v1/auth/state", http.MethodGet)
	if w.Code != http.StatusOK {
		t.Fatalf("signed admin call must work, got %d: %s", w.Code, w.Body)
	}
	var st map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if _, ok := st["credentials"]; !ok {
		t.Fatalf("state must list credentials: %s", w.Body)
	}

	// Replay of the same signature must fail: nonces are consumed.
	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/auth/state", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
		t.Fatal(err)
	}
	first := httptest.NewRecorder()
	s.WebHandler().ServeHTTP(first, r)
	second := httptest.NewRecorder()
	s.WebHandler().ServeHTTP(second, r)
	if first.Code != http.StatusOK || second.Code != http.StatusUnauthorized {
		t.Fatalf("host signatures must be single use: first=%d second=%d", first.Code, second.Code)
	}
}

// A host-signed request stands in for a session, so forcing the gate on does
// not lock the CLI out of its own administrative endpoints.
func TestHostSignaturePassesGate(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)
	t.Setenv("PISO_DASHBOARD_AUTH", "on")

	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/auth/state", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
		t.Fatal(err)
	}
	w := httptest.NewRecorder()
	s.WebHandler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("signed request must pass the forced gate, got %d: %s", w.Code, w.Body)
	}
}

// --- nostr ------------------------------------------------------------------

// signNostr builds a NIP-01 event signed with the given key.
func signNostr(t *testing.T, priv *btcec.PrivateKey, createdAt int64, kind int, tags [][]string, content string) nostrEvent {
	t.Helper()
	pub := hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))
	id, err := nostrEventID(pub, createdAt, kind, tags, content)
	if err != nil {
		t.Fatal(err)
	}
	rawID, err := hex.DecodeString(id)
	if err != nil {
		t.Fatal(err)
	}
	sig, err := schnorr.Sign(priv, rawID)
	if err != nil {
		t.Fatal(err)
	}
	return nostrEvent{
		ID: id, PubKey: pub, CreatedAt: createdAt, Kind: kind,
		Tags: tags, Content: content, Sig: hex.EncodeToString(sig.Serialize()),
	}
}

func TestNostrEventVerification(t *testing.T) {
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	ch := nostrChallenge{Host: "dash.example", Purpose: "login", Exp: now.Add(5 * time.Minute).Unix()}
	good := signNostr(t, priv, now.Unix(), nostrKindAuth, [][]string{
		{"challenge", "abc"}, {"domain", "dash.example"},
	}, "")

	if err := verifyNostrEvent(good, ch, now); err != nil {
		t.Fatalf("valid event rejected: %v", err)
	}

	t.Run("tampered content", func(t *testing.T) {
		bad := good
		bad.Content = "x"
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("an event whose id does not match its content must fail")
		}
	})
	t.Run("wrong kind", func(t *testing.T) {
		bad := signNostr(t, priv, now.Unix(), 1, [][]string{{"challenge", "abc"}, {"domain", "dash.example"}}, "")
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("only the auth kind may sign in")
		}
	})
	t.Run("stale", func(t *testing.T) {
		bad := signNostr(t, priv, now.Add(-time.Hour).Unix(), nostrKindAuth, [][]string{{"challenge", "abc"}, {"domain", "dash.example"}}, "")
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("a stale event must not sign in")
		}
	})
	t.Run("wrong domain", func(t *testing.T) {
		bad := signNostr(t, priv, now.Unix(), nostrKindAuth, [][]string{{"challenge", "abc"}, {"domain", "other.example"}}, "")
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("the domain tag must match the challenge's host")
		}
	})
	t.Run("missing domain", func(t *testing.T) {
		bad := signNostr(t, priv, now.Unix(), nostrKindAuth, [][]string{{"challenge", "abc"}}, "")
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("the domain tag is required")
		}
	})
	t.Run("foreign signer", func(t *testing.T) {
		other, err := btcec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		bad := good
		bad.PubKey = hex.EncodeToString(schnorr.SerializePubKey(other.PubKey()))
		if err := verifyNostrEvent(bad, ch, now); err == nil {
			t.Fatal("a swapped pubkey must fail")
		}
	})
}

func TestNostrEnrollThenLogin(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now().Unix()

	newChallenge := func(purpose string) string {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodGet, "https://dash.example/auth/nostr/challenge?purpose="+purpose, nil)
		r.Host = "dash.example"
		s.handleNostrChallenge(w, r)
		var out struct {
			Challenge string `json:"challenge"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatalf("challenge: %v (%s)", err, w.Body)
		}
		return out.Challenge
	}
	post := func(path string, body any) *httptest.ResponseRecorder {
		w := httptest.NewRecorder()
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "https://dash.example"+path, strings.NewReader(string(raw)))
		r.Host = "dash.example"
		r.Header.Set("Content-Type", "application/json")
		s.authPublicRoutesForTest().ServeHTTP(w, r)
		return w
	}

	nonce, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	exp := time.Now().Add(authlink.TTL).Unix()
	sig, err := authlink.Sign(id.SigningPrivateKey, nonce, exp)
	if err != nil {
		t.Fatal(err)
	}

	enrollChallenge := newChallenge("enroll")
	ev := signNostr(t, priv, now, nostrKindAuth, [][]string{
		{"challenge", enrollChallenge}, {"domain", "dash.example"},
	}, "")
	w := post("/auth/nostr/enroll", map[string]any{"event": ev, "n": nonce, "e": exp, "s": sig, "label": "laptop"})
	if w.Code != http.StatusOK {
		t.Fatalf("enroll failed: %d %s", w.Code, w.Body)
	}
	if len(s.Store.CredentialRecs()) != 1 {
		t.Fatalf("want one credential, got %d", len(s.Store.CredentialRecs()))
	}

	// The same challenge must not be reusable.
	if w := post("/auth/nostr/enroll", map[string]any{"event": ev, "n": nonce, "e": exp, "s": sig}); w.Code == http.StatusOK {
		t.Fatal("a challenge must be single use")
	}

	// Login with a fresh challenge now succeeds and issues a session.
	loginChallenge := newChallenge("login")
	ev = signNostr(t, priv, now, nostrKindAuth, [][]string{
		{"challenge", loginChallenge}, {"domain", "dash.example"},
	}, "")
	w = post("/auth/nostr/verify", map[string]any{"event": ev})
	if w.Code != http.StatusOK {
		t.Fatalf("login failed: %d %s", w.Code, w.Body)
	}
	var gotSession bool
	for _, c := range w.Result().Cookies() {
		if isCookieNamed(c, sessionCookieBase) && c.Value != "" {
			gotSession = true
		}
	}
	if !gotSession {
		t.Fatal("a successful sign-in must issue a session cookie")
	}

	// An unregistered key is refused, and never creates a credential.
	other, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	loginChallenge = newChallenge("login")
	ev = signNostr(t, other, now, nostrKindAuth, [][]string{
		{"challenge", loginChallenge}, {"domain", "dash.example"},
	}, "")
	if w := post("/auth/nostr/verify", map[string]any{"event": ev}); w.Code != http.StatusUnauthorized {
		t.Fatalf("an unknown key must be refused, got %d: %s", w.Code, w.Body)
	}
}

// authPublicRoutesForTest is the public auth mux alone, so a device test does
// not have to go through the whole web dispatcher.
func (s *Server) authPublicRoutesForTest() http.Handler {
	mux := http.NewServeMux()
	s.authPublicRoutes(mux)
	return mux
}

func TestPasskeyNeedsDNSName(t *testing.T) {
	s := testAuthServer(t)
	r := httptest.NewRequest(http.MethodPost, "https://203.0.113.10/auth/passkey/login/begin", nil)
	r.Host = "203.0.113.10"
	if _, err := s.passkeyRelyingParty(r); err == nil {
		t.Fatal("passkeys must refuse an IP address as the relying party")
	}
}

func TestEnrollLinkURLRoundTrip(t *testing.T) {
	nonce, err := authlink.NewNonce()
	if err != nil {
		t.Fatal(err)
	}
	link := authlink.URL("https://dash.example", nonce, "sig==", 1700000000)
	if !strings.HasPrefix(link, "https://dash.example/auth/link?") {
		t.Fatalf("link shape: %s", link)
	}
	q := strings.SplitN(link, "?", 2)[1]
	values := parseQuery(t, q)
	got := decodeEnrollLink(values)
	if got.Nonce != nonce || got.Sig != "sig==" || got.Exp != 1700000000 {
		t.Fatalf("round trip lost data: %+v", got)
	}
}

func parseQuery(t *testing.T, raw string) map[string][]string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "/auth/link?"+raw, nil)
	return r.URL.Query()
}

// The dashboard's own CLI-facing endpoints must stay behind the session gate,
// while the machine planes are reachable without one.
func TestGateCoversControlAPI(t *testing.T) {
	s := testAuthServer(t)
	t.Setenv("PISO_DASHBOARD_AUTH", "on")
	for _, path := range []string{
		"/api/v1/workers", "/api/v1/activities", "/api/v1/model-overrides",
		"/api/v1/connections", "/api/v1/secrets", "/api/v1/directives",
	} {
		w := httptest.NewRecorder()
		r := httptest.NewRequest(http.MethodPost, "https://dash.example"+path, nil)
		r.Header.Set("Content-Type", "application/json")
		s.WebHandler().ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("%s must be gated, got %d", path, w.Code)
		}
	}
}

func TestSessionSigningKeyNeedsIdentity(t *testing.T) {
	s := testServer(t) // no DataDir: a gateway without identity must not mint sessions
	if _, err := s.sessionKey(); err == nil {
		t.Fatal("a gateway with no identity must not produce a session key")
	}
	w := httptest.NewRecorder()
	s.issueSession(w, httptest.NewRequest(http.MethodGet, "https://dash.example/", nil), "nobody", store.CredentialPasskey)
	for _, c := range w.Result().Cookies() {
		if isCookieNamed(c, sessionCookieBase) && c.Value != "" {
			t.Fatal("no cookie may be issued without a key")
		}
	}
}

var _ = ed25519.PublicKeySize
var _ = rand.Reader
var _ = os.Getenv
var _ = filepath.Join

// addTestPasskey registers a passkey row. Registration needs a real
// authenticator, so tests build the stored record directly.
func addTestPasskey(t *testing.T, s *Server, label string, credID []byte) store.CredentialRec {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"id":              credID,
		"publicKey":       []byte{0x30, 0x59, 0x30},
		"attestationType": "none",
	})
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.Store.AddCredential(store.CredentialRec{
		Kind: store.CredentialPasskey, Label: label, Passkey: raw,
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// A passkey and a nostr key are two independent credentials on one session
// plane: either signs you in, and removing one leaves the other working.
func TestPasskeyAndNostrCoexist(t *testing.T) {
	s := testAuthServer(t)
	pass := addTestPasskey(t, s, "laptop", []byte{0x01, 0x02, 0x03, 0x04})
	nostr := addTestCred(t, s, "phone")

	recs := s.Store.CredentialRecs()
	if len(recs) != 2 {
		t.Fatalf("want both credentials kept, got %d", len(recs))
	}
	if pass.ID == nostr.ID {
		t.Fatal("credentials must be distinct rows")
	}

	// The passkey user carries only passkeys; the nostr row never leaks into a
	// WebAuthn ceremony.
	user, err := s.webauthnUser()
	if err != nil {
		t.Fatal(err)
	}
	if len(user.creds) != 1 {
		t.Fatalf("webauthn user must hold only the passkey, got %d", len(user.creds))
	}

	// Either credential opens a session of its own kind.
	for _, c := range []struct{ rec store.CredentialRec }{{pass}, {nostr}} {
		w := httptest.NewRecorder()
		s.issueSession(w, httptest.NewRequest(http.MethodGet, "https://dash.example/", nil), c.rec.ID, c.rec.Kind)
		var cookie *http.Cookie
		for _, got := range w.Result().Cookies() {
			if isCookieNamed(got, sessionCookieBase) {
				cookie = got
			}
		}
		if cookie == nil {
			t.Fatalf("%s: no session cookie", c.rec.Kind)
		}
		r := httptest.NewRequest(http.MethodGet, "/", nil)
		r.AddCookie(cookie)
		sess, ok := s.readSession(r)
		if !ok || sess.Kind != c.rec.Kind || sess.Cred != c.rec.ID {
			t.Fatalf("%s: session not bound to its credential: ok=%v sess=%+v", c.rec.Kind, ok, sess)
		}
	}

	// Re-registering the same authenticator replaces its row instead of
	// duplicating it, and keeps the row id sessions point at.
	again := addTestPasskey(t, s, "laptop (again)", []byte{0x01, 0x02, 0x03, 0x04})
	if again.ID != pass.ID {
		t.Fatalf("same authenticator must replace its row: %s != %s", again.ID, pass.ID)
	}
	if again.Label != "laptop (again)" {
		t.Fatalf("re-registration must update the label, got %q", again.Label)
	}
	if got := len(s.Store.CredentialRecs()); got != 2 {
		t.Fatalf("want 2 credentials after re-registering, got %d", got)
	}

	// Removing one must not disturb the other.
	if err := s.Store.DeleteCredential(pass.ID); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Store.CredentialByID(nostr.ID); !ok {
		t.Fatal("deleting the passkey must not remove the nostr key")
	}
	if got := len(s.Store.CredentialRecs()); got != 1 {
		t.Fatalf("want 1 credential left, got %d", got)
	}
}

// addTestCred registers a nostr credential (the store rejects an empty passkey
// row, and the session plane does not care which kind issued it).
func addTestCred(t *testing.T, s *Server, label string) store.CredentialRec {
	t.Helper()
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	rec, err := s.Store.AddCredential(store.CredentialRec{
		Kind:   store.CredentialNostr,
		Label:  label,
		Pubkey: hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey())),
	})
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

// A nostr key is 32 public bytes with no counter and no origin binding, so the
// same key can be an operator on several gateways. Sharing the *key* must not
// share an *authentication event*, though: each gateway mints its own
// single-use challenge and requires the event's domain tag to name it.
func TestNostrKeyAcrossGateways(t *testing.T) {
	t.Setenv("PISO_DASHBOARD_HOST", "") // per-request Host decides the binding

	a := testAuthServer(t)
	b := testAuthServer(t)
	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pub := hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))

	// The same key is enrolled on both gateways, each with its own host-signed
	// link: the key is shareable, the authorisation is not.
	enrollOn := func(s *Server, host string) {
		t.Helper()
		id, err := technocore.Load(technocore.Path(s.DataDir))
		if err != nil {
			t.Fatal(err)
		}
		nonce, err := authlink.NewNonce()
		if err != nil {
			t.Fatal(err)
		}
		exp := time.Now().Add(authlink.TTL).Unix()
		sig, err := authlink.Sign(id.SigningPrivateKey, nonce, exp)
		if err != nil {
			t.Fatal(err)
		}
		ch := challengeFor(t, s, host, "enroll")
		ev := signNostr(t, priv, time.Now().Unix(), nostrKindAuth, [][]string{
			{"challenge", ch}, {"domain", host},
		}, "")
		w := postAuth(t, s, host, "/auth/nostr/enroll", map[string]any{
			"event": ev, "n": nonce, "e": exp, "s": sig, "label": "fleet",
		})
		if w.Code != http.StatusOK {
			t.Fatalf("%s: enroll: %d %s", host, w.Code, w.Body)
		}
	}
	enrollOn(a, "a.example")
	enrollOn(b, "b.example")

	if _, ok := a.Store.CredentialByPubkey(pub); !ok {
		t.Fatal("gateway A must know the key")
	}
	if _, ok := b.Store.CredentialByPubkey(pub); !ok {
		t.Fatal("gateway B must know the same key")
	}

	// It signs in on either one, without any sync between them.
	for _, s := range []*Server{a, b} {
		host := "a.example"
		if s == b {
			host = "b.example"
		}
		ch := challengeFor(t, s, host, "login")
		ev := signNostr(t, priv, time.Now().Unix(), nostrKindAuth, [][]string{
			{"challenge", ch}, {"domain", host},
		}, "")
		w := postAuth(t, s, host, "/auth/nostr/verify", map[string]any{"event": ev})
		if w.Code != http.StatusOK {
			t.Fatalf("%s: login: %d %s", host, w.Code, w.Body)
		}
	}

	t.Run("an event signed for one gateway is not valid at another", func(t *testing.T) {
		// A mints a challenge; the user signs it for A's host.
		ch := challengeFor(t, a, "a.example", "login")
		ev := signNostr(t, priv, time.Now().Unix(), nostrKindAuth, [][]string{
			{"challenge", ch}, {"domain", "a.example"},
		}, "")
		// Replayed at B: B never minted that challenge.
		if w := postAuth(t, b, "b.example", "/auth/nostr/verify", map[string]any{"event": ev}); w.Code != http.StatusBadRequest {
			t.Fatalf("cross-gateway replay must fail, got %d: %s", w.Code, w.Body)
		}
		// And even if both gateways share a hostname, the challenge is not one B
		// minted, so the event still cannot be reused.
		if w := postAuth(t, b, "a.example", "/auth/nostr/verify", map[string]any{"event": ev}); w.Code != http.StatusBadRequest {
			t.Fatalf("replay under a shared hostname must fail, got %d: %s", w.Code, w.Body)
		}
		// The genuine gateway still accepts it (it was never consumed by B).
		if w := postAuth(t, a, "a.example", "/auth/nostr/verify", map[string]any{"event": ev}); w.Code != http.StatusOK {
			t.Fatalf("the minting gateway must accept its own event: %d %s", w.Code, w.Body)
		}
	})

	t.Run("a different key is still refused", func(t *testing.T) {
		other, err := btcec.NewPrivateKey()
		if err != nil {
			t.Fatal(err)
		}
		ch := challengeFor(t, b, "b.example", "login")
		ev := signNostr(t, other, time.Now().Unix(), nostrKindAuth, [][]string{
			{"challenge", ch}, {"domain", "b.example"},
		}, "")
		if w := postAuth(t, b, "b.example", "/auth/nostr/verify", map[string]any{"event": ev}); w.Code != http.StatusUnauthorized {
			t.Fatalf("an unknown key must be refused, got %d", w.Code)
		}
	})
}

// challengeFor mints a challenge for one gateway and host pair.
func challengeFor(t *testing.T, s *Server, host, purpose string) string {
	t.Helper()
	r := httptest.NewRequest(http.MethodGet, "https://"+host+"/auth/nostr/challenge?purpose="+purpose, nil)
	r.Host = host
	w := httptest.NewRecorder()
	s.handleNostrChallenge(w, r)
	var out struct {
		Challenge string `json:"challenge"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatalf("challenge: %v (%s)", err, w.Body)
	}
	return out.Challenge
}

// postAuth posts to one gateway's public auth surface as a given host.
func postAuth(t *testing.T, s *Server, host, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	raw, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	r := httptest.NewRequest(http.MethodPost, "https://"+host+path, bytes.NewReader(raw))
	r.Host = host
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.authPublicRoutesForTest().ServeHTTP(w, r)
	return w
}

// Adding a nostr key from the host is the fleet path: no browser, no ceremony,
// because root on the gateway already implies the ability to do worse.
func TestAddNostrKeyFromHost(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)

	priv, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	pubHex := hex.EncodeToString(schnorr.SerializePubKey(priv.PubKey()))

	post := func(signed bool, body any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/nostr-keys", bytes.NewReader(raw))
		r.RemoteAddr = "127.0.0.1:5555"
		r.Header.Set("Content-Type", "application/json")
		if signed {
			if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		w := httptest.NewRecorder()
		s.WebHandler().ServeHTTP(w, r)
		return w
	}

	t.Run("unsigned is refused", func(t *testing.T) {
		if w := post(false, map[string]string{"pubkey": pubHex}); w.Code != http.StatusUnauthorized {
			t.Fatalf("want 401, got %d: %s", w.Code, w.Body)
		}
	})

	t.Run("a typo is refused, not stored", func(t *testing.T) {
		for _, bad := range []string{"", "7e7e", strings.Repeat("f", 64), "not-a-key"} {
			if w := post(true, map[string]string{"pubkey": bad}); w.Code != http.StatusBadRequest {
				t.Fatalf("%q: want 400, got %d: %s", bad, w.Code, w.Body)
			}
		}
		if len(s.Store.CredentialRecs()) != 0 {
			t.Fatal("a rejected key must not be stored")
		}
	})

	t.Run("an npub works and is normalised", func(t *testing.T) {
		npub, err := npubFor(pubHex)
		if err != nil {
			t.Fatal(err)
		}
		w := post(true, map[string]string{"pubkey": npub, "label": "fleet"})
		if w.Code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", w.Code, w.Body)
		}
		var out struct {
			Pubkey string `json:"pubkey"`
			ID     string `json:"id"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
			t.Fatal(err)
		}
		if out.Pubkey != pubHex {
			t.Fatalf("stored %q, want the hex form %q", out.Pubkey, pubHex)
		}
		rec, ok := s.Store.CredentialByPubkey(pubHex)
		if !ok {
			t.Fatal("the key must be in the store")
		}
		if rec.Label != "fleet" {
			t.Fatalf("label lost: %q", rec.Label)
		}
	})

	t.Run("the added key can sign in", func(t *testing.T) {
		ch := challengeFor(t, s, "gw.example", "login")
		ev := signNostr(t, priv, time.Now().Unix(), nostrKindAuth, [][]string{
			{"challenge", ch}, {"domain", "gw.example"},
		}, "")
		w := postAuth(t, s, "gw.example", "/auth/nostr/verify", map[string]any{"event": ev})
		if w.Code != http.StatusOK {
			t.Fatalf("added key must authenticate: %d %s", w.Code, w.Body)
		}
	})

	t.Run("re-adding the same key replaces the row", func(t *testing.T) {
		before, ok := s.Store.CredentialByPubkey(pubHex)
		if !ok {
			t.Fatal("missing key")
		}
		w := post(true, map[string]string{"pubkey": pubHex, "label": "renamed"})
		if w.Code != http.StatusOK {
			t.Fatalf("want 200, got %d: %s", w.Code, w.Body)
		}
		after, ok := s.Store.CredentialByPubkey(pubHex)
		if !ok {
			t.Fatal("missing key after re-add")
		}
		if after.ID != before.ID {
			t.Fatalf("re-adding must keep the row id (%s became %s), or the operator is silently signed out", before.ID, after.ID)
		}
		if after.Label != "renamed" {
			t.Fatalf("label not updated: %q", after.Label)
		}
		if n := len(s.Store.CredentialRecs()); n != 1 {
			t.Fatalf("want 1 credential, got %d", n)
		}
	})
}

// A signed request must not be reusable with a different body: the whole point
// of adding a key from the host is that the key that lands is the key that was
// signed for.
func TestHostSignatureCoversTheBody(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)

	mine, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	theirs, err := btcec.NewPrivateKey()
	if err != nil {
		t.Fatal(err)
	}
	mineHex := hex.EncodeToString(schnorr.SerializePubKey(mine.PubKey()))
	theirsHex := hex.EncodeToString(schnorr.SerializePubKey(theirs.PubKey()))

	// Sign a request that names my key …
	signedBody, _ := json.Marshal(map[string]string{"pubkey": mineHex})
	r := httptest.NewRequest(http.MethodPost, "http://127.0.0.1:8080/api/v1/auth/nostr-keys", bytes.NewReader(signedBody))
	r.RemoteAddr = "127.0.0.1:5555"
	if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
		t.Fatal(err)
	}
	// … then swap the payload for someone else's, keeping the signature.
	swapped, _ := json.Marshal(map[string]string{"pubkey": theirsHex})
	r.Body = io.NopCloser(bytes.NewReader(swapped))
	r.ContentLength = int64(len(swapped))

	w := httptest.NewRecorder()
	s.WebHandler().ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("a swapped body must break the signature, got %d: %s", w.Code, w.Body)
	}
	if _, ok := s.Store.CredentialByPubkey(theirsHex); ok {
		t.Fatal("the substitute key must not have been added")
	}
}

// npubFor encodes a hex pubkey as npub, using the same charset as nostrkey's
// decoder. Kept in the test so the production package has no encoder.
func npubFor(pubHex string) (string, error) {
	raw, err := hex.DecodeString(pubHex)
	if err != nil {
		return "", err
	}
	const charset = "qpzry9x8gf2tvdw0s3jn54khce6mua7l"
	var five []byte
	acc, bits := 0, 0
	for _, b := range raw {
		acc = acc<<8 | int(b)
		bits += 8
		for bits >= 5 {
			bits -= 5
			five = append(five, byte(acc>>bits&31))
		}
	}
	if bits > 0 {
		five = append(five, byte(acc<<(5-bits)&31))
	}
	expand := func(hrp string) []byte {
		out := make([]byte, 0, len(hrp)*2+1)
		for i := 0; i < len(hrp); i++ {
			out = append(out, hrp[i]>>5)
		}
		out = append(out, 0)
		for i := 0; i < len(hrp); i++ {
			out = append(out, hrp[i]&31)
		}
		return out
	}
	gen := [5]uint32{0x3b6a57b2, 0x26508e6d, 0x1ea119fa, 0x3d4233dd, 0x2a1462b3}
	polymod := func(v []byte) uint32 {
		var chk uint32 = 1
		for _, x := range v {
			top := chk >> 25
			chk = (chk&0x1ffffff)<<5 ^ uint32(x)
			for i := 0; i < 5; i++ {
				if (top>>uint(i))&1 == 1 {
					chk ^= gen[i]
				}
			}
		}
		return chk
	}
	const hrp = "npub"
	pm := polymod(append(expand(hrp), append(five, 0, 0, 0, 0, 0, 0)...)) ^ 1
	var out []byte
	out = append(out, hrp...)
	out = append(out, '1')
	for _, x := range five {
		out = append(out, charset[x])
	}
	for i := 0; i < 6; i++ {
		out = append(out, charset[pm>>uint(5*(5-i))&31])
	}
	return string(out), nil
}

// --- dashboard credential management (session + step-up) --------------------

func cookieFrom(t *testing.T, w *httptest.ResponseRecorder, name string) *http.Cookie {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if isCookieNamed(c, name) {
			return c
		}
	}
	t.Fatalf("no %s cookie in the response", name)
	return nil
}

// isCookieNamed matches a cookie by its base name, with or without the __Host-
// prefix the HTTPS path adds.
func isCookieNamed(c *http.Cookie, base string) bool {
	return c.Name == base || c.Name == "__Host-"+base
}

// A credential change is authorised by a session *and* a fresh step-up. The
// session cookie alone must not be enough, the proof is bound to the session
// that minted it, and it cannot be replayed.
func TestStepUpGate(t *testing.T) {
	s := testAuthServer(t)
	pass := addTestPasskey(t, s, "laptop", []byte{0x01, 0x02, 0x03, 0x04})
	other := addTestCred(t, s, "phone")

	sess := dashSession{Cred: pass.ID, Kind: store.CredentialPasskey, Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(time.Hour).Unix()}
	otherSess := dashSession{Cred: other.ID, Kind: store.CredentialNostr, Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(time.Hour).Unix()}

	request := func() *http.Request {
		return httptest.NewRequest(http.MethodPost, "https://dash.example/api/v1/auth/passkey/add/begin", nil)
	}
	mint := func(cred string) *http.Cookie {
		w := httptest.NewRecorder()
		if err := s.setStepUp(w, httptest.NewRequest(http.MethodPost, "https://dash.example/", nil), cred); err != nil {
			t.Fatal(err)
		}
		return cookieFrom(t, w, stepUpCookieBase)
	}

	if _, ok := s.takeStepUp(httptest.NewRecorder(), request(), sess); ok {
		t.Fatal("a session alone must not satisfy a step-up")
	}

	// A fresh proof verifies exactly once.
	r := request()
	r.AddCookie(mint(pass.ID))
	if _, ok := s.takeStepUp(httptest.NewRecorder(), r, sess); !ok {
		t.Fatal("a fresh step-up for this session must verify")
	}
	if _, ok := s.takeStepUp(httptest.NewRecorder(), r, sess); ok {
		t.Fatal("a step-up must not be replayable")
	}

	// Bound to the session that minted it.
	r = request()
	r.AddCookie(mint(pass.ID))
	if _, ok := s.takeStepUp(httptest.NewRecorder(), r, otherSess); ok {
		t.Fatal("a step-up must not be usable from another session")
	}

	// logout-all invalidates a pending proof through the epoch.
	r = request()
	r.AddCookie(mint(pass.ID))
	if _, err := s.Store.BumpSessionEpoch(); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.takeStepUp(httptest.NewRecorder(), r, sess); ok {
		t.Fatal("logout-all must invalidate a pending step-up")
	}
}

// The dashboard add endpoint refuses a signed-in session that has not stepped
// up, and proceeds once it has.
func TestPasskeyAddRequiresStepUp(t *testing.T) {
	s := testAuthServer(t)
	pass := addTestPasskey(t, s, "laptop", []byte{0x0a, 0x0b, 0x0c, 0x0d})
	sess := dashSession{Cred: pass.ID, Kind: store.CredentialPasskey, Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(time.Hour).Unix()}

	call := func(stepUp *http.Cookie) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodPost, "https://dash.example/api/v1/auth/passkey/add/begin", nil)
		r.Host = "dash.example"
		r = r.WithContext(withSession(r.Context(), sess))
		if stepUp != nil {
			r.AddCookie(stepUp)
		}
		w := httptest.NewRecorder()
		s.handlePasskeyAddBegin(w, r)
		return w
	}

	if w := call(nil); w.Code != http.StatusForbidden {
		t.Fatalf("adding a passkey without a step-up must be refused, got %d: %s", w.Code, w.Body)
	}
	w := httptest.NewRecorder()
	if err := s.setStepUp(w, httptest.NewRequest(http.MethodPost, "https://dash.example/", nil), pass.ID); err != nil {
		t.Fatal(err)
	}
	if got := call(cookieFrom(t, w, stepUpCookieBase)); got.Code != http.StatusOK {
		t.Fatalf("a fresh step-up must allow the ceremony, got %d: %s", got.Code, got.Body)
	}
}

// The dashboard reads credentials with a session; an anonymous request is
// refused.
func TestAuthCredentialsNeedsSessionOrHost(t *testing.T) {
	s := testAuthServer(t)
	// The refusal is a gated-gateway rule. The ungated local view is covered by
	// TestAuthCredentialsUngatedLocalIsPolicyState.
	t.Setenv("PISO_DASHBOARD_HOST", "dash.example")
	t.Setenv("PISO_DASHBOARD_AUTH", "")
	rec := addTestCred(t, s, "phone")

	read := func(withSess bool) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "https://dash.example/api/v1/auth/credentials", nil)
		r.Host = "dash.example"
		if withSess {
			sess := dashSession{Cred: rec.ID, Kind: store.CredentialNostr, Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(time.Hour).Unix()}
			r = r.WithContext(withSession(r.Context(), sess))
		}
		w := httptest.NewRecorder()
		s.handleAuthCredentials(w, r)
		return w
	}

	if w := read(false); w.Code != http.StatusUnauthorized {
		t.Fatalf("an anonymous credentials read must be refused, got %d: %s", w.Code, w.Body)
	}
	if w := read(true); w.Code != http.StatusOK {
		t.Fatalf("a session must be able to read credentials, got %d: %s", w.Code, w.Body)
	}
}

// An ungated gateway never issues a session, so a loopback dashboard can never
// present one. The read must answer with the policy state and no rows rather
// than a 401 the dashboard cannot clear. A gated gateway still refuses it (see
// TestAuthCredentialsNeedsSessionOrHost, which speaks as the public host).
func TestAuthCredentialsUngatedLocalIsPolicyState(t *testing.T) {
	s := testAuthServer(t)
	// The operator escape hatch: PISO_DASHBOARD_AUTH=off restores the old
	// ungated local dashboard. The default is gated (see TestDashboardAuthGate).
	t.Setenv("PISO_DASHBOARD_AUTH", "off")
	t.Setenv("PISO_DASHBOARD_HOST", "")
	t.Setenv("GATEWAY_DOMAIN", "")
	t.Setenv("PISO_TRUSTED_PEER_CIDRS", "")
	// A credential exists so the test would notice if the ungated read leaked
	// one instead of answering with an empty list.
	addTestCred(t, s, "phone")

	r := httptest.NewRequest(http.MethodGet, "http://127.0.0.1:8080/api/v1/auth/credentials", nil)
	r.RemoteAddr = "127.0.0.1:5555"
	w := httptest.NewRecorder()
	s.WebHandler().ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("an ungated local credentials read must not be refused, got %d: %s", w.Code, w.Body)
	}
	var body map[string]any
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body must be JSON: %v (%s)", err, w.Body)
	}
	if req, _ := body["required"].(bool); req {
		t.Fatalf("required must be false on an ungated gateway, got %v", body["required"])
	}
	creds, ok := body["credentials"].([]any)
	if !ok || len(creds) != 0 {
		t.Fatalf("an ungated read must return no credentials, got %v", body["credentials"])
	}
}

// A __Host- cookie is only stored when Path=/ ; a narrower path would be
// dropped by the browser and the ceremony would never complete.
func TestCeremonyCookieIsHostScoped(t *testing.T) {
	s := testAuthServer(t)
	w := httptest.NewRecorder()
	if err := s.setCeremony(w, httptest.NewRequest(http.MethodPost, "https://dash.example/", nil), ceremony{Purpose: "x"}); err != nil {
		t.Fatal(err)
	}
	c := cookieFrom(t, w, ceremonyCookieBase)
	if c.Path != "/" {
		t.Fatalf("a __Host- cookie must use Path=/, got %q", c.Path)
	}
	if !c.Secure || !c.HttpOnly {
		t.Fatal("the ceremony cookie must stay Secure and HttpOnly")
	}
}

// The CLI path stays open: a host-signed request changes dashboard access with
// no step-up, and an unsigned one is refused.
func TestHostSignedCredentialMutations(t *testing.T) {
	s := testAuthServer(t)
	// Force the gate on: the CLI must still work through hostauth, and an
	// unsigned mutation must be refused.
	t.Setenv("PISO_DASHBOARD_AUTH", "on")
	t.Setenv("PISO_DASHBOARD_HOST", "")
	id := s.testIdentity(t)
	rec := addTestCred(t, s, "phone")

	call := func(signed bool, method, path string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(method, "http://127.0.0.1:8080"+path, nil)
		r.RemoteAddr = "127.0.0.1:5555"
		if signed {
			if err := hostauth.Apply(r, id.SigningPrivateKey, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		w := httptest.NewRecorder()
		s.WebHandler().ServeHTTP(w, r)
		return w
	}

	if w := call(false, http.MethodDelete, "/api/v1/auth/credentials/"+rec.ID); w.Code != http.StatusUnauthorized {
		t.Fatalf("an unsigned credential delete must be refused, got %d: %s", w.Code, w.Body)
	}
	if w := call(true, http.MethodDelete, "/api/v1/auth/credentials/"+rec.ID); w.Code != http.StatusOK {
		t.Fatalf("a host-signed delete must succeed, got %d: %s", w.Code, w.Body)
	}
	if w := call(true, http.MethodPost, "/api/v1/auth/logout-all"); w.Code != http.StatusOK {
		t.Fatalf("a host-signed logout-all must succeed, got %d: %s", w.Code, w.Body)
	}
}

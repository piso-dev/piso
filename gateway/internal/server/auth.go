package server

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"piso/internal/authlink"
	"piso/internal/hostauth"
	tc "piso/internal/technocore"
)

// Dashboard authentication.
//
// The dashboard's control API used to be gated by the peer address alone: a
// request from anywhere but the worker VPC was answered like a loopback client.
// That is fine while the control plane is only reachable from the host, and it
// stops being fine the moment a front proxy publishes the dashboard on a public
// hostname — Caddy is deliberately a *trusted* peer, so every request that
// arrived through it looked local. This file adds the missing half: a real
// credential, checked per request, with the peer check kept as the outer ring.
//
// Three planes are kept structurally apart, and the ordering in WebHandler is
// what keeps them apart:
//
//	humans    the dashboard HTML and /api/v1/*      -> gated here
//	machines  the worker TLS mux (:8443, own CA)    -> a different handler
//	callbacks GitHub / MCP / AI-boost OAuth returns -> exempt, they carry their
//	                                                  own state + binding cookie
//
// A local gateway is unaffected: nothing is ever gated unless the request
// actually arrived from off-host (through the front proxy, or addressed to the
// configured public dashboard name).
const (
	envDashboardAuth = "PISO_DASHBOARD_AUTH"
	envDashboardHost = "PISO_DASHBOARD_HOST"

	// Cookie base names. A __Host- prefix is added only on HTTPS, because the
	// prefix requires Secure and a browser drops a Secure cookie on plain HTTP.
	// The dashboard is served over https://piso.local, so browser sessions get
	// the stronger prefix; the bare name remains for plain-HTTP loopback
	// requests (the CLI and health checks on the control port).
	sessionCookieBase  = "piso_sess"
	ceremonyCookieBase = "piso_ceremony"
	stepUpCookieBase   = "piso_stepup"

	// sessionTTL is the idle window. Background polling does not refresh it;
	// only POST /auth/touch does, so an idle browser is logged out after this.
	sessionTTL  = time.Hour
	ceremonyTTL = 5 * time.Minute
	stepUpTTL   = 5 * time.Minute
)

// secureRequest reports whether the browser connection is HTTPS, directly or
// through a trusted TLS terminator. The __Host- prefix requires it.
func secureRequest(r *http.Request) bool {
	if r.TLS != nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), "https")
}

// cookieNames returns the preferred name first, then the fallback, so a reader
// accepts a cookie set under either scheme.
func cookieNames(base string, secure bool) []string {
	if secure {
		return []string{"__Host-" + base, base}
	}
	return []string{base, "__Host-" + base}
}

func readCookie(r *http.Request, base string) (*http.Cookie, error) {
	for _, name := range cookieNames(base, secureRequest(r)) {
		if c, err := r.Cookie(name); err == nil {
			return c, nil
		}
	}
	return nil, http.ErrNoCookie
}

func setCookie(w http.ResponseWriter, r *http.Request, base, value string, maxAge int) {
	secure := secureRequest(r)
	name := base
	if secure {
		name = "__Host-" + base
	}
	http.SetCookie(w, &http.Cookie{
		Name: name, Value: value, Path: "/",
		HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: maxAge,
	})
}

// clearCookie clears both names, so a scheme change cannot strand a cookie.
func clearCookie(w http.ResponseWriter, base string) {
	for _, name := range []string{base, "__Host-" + base} {
		http.SetCookie(w, &http.Cookie{
			Name: name, Value: "", Path: "/",
			HttpOnly: true, Secure: true, SameSite: http.SameSiteLaxMode, MaxAge: -1,
		})
	}
}

// ctxSessionKey carries the authenticated dashboard session to handlers.
type ctxSessionKey struct{}

// withSession attaches a verified session to the request context.
func withSession(ctx context.Context, sess dashSession) context.Context {
	return context.WithValue(ctx, ctxSessionKey{}, sess)
}

// ctxHostAuthKey marks a request the gate accepted on a host signature.
type ctxHostAuthKey struct{}

// withHostAuth records that the gate verified a host signature, so the handler
// does not consume the nonce a second time.
func withHostAuth(ctx context.Context) context.Context {
	return context.WithValue(ctx, ctxHostAuthKey{}, true)
}

func hostAuthedFromContext(ctx context.Context) bool {
	ok, _ := ctx.Value(ctxHostAuthKey{}).(bool)
	return ok
}

// sessionFrom returns the session the gate verified for this request.
func sessionFrom(ctx context.Context) (dashSession, bool) {
	sess, ok := ctx.Value(ctxSessionKey{}).(dashSession)
	return sess, ok
}

// dashSession is the cookie payload. It is signed, not encrypted: everything in
// it is already visible to the holder.
type dashSession struct {
	Cred  string `json:"c,omitempty"`
	Kind  string `json:"k"`
	Epoch int    `json:"e"`
	Iat   int64  `json:"i"`
	Exp   int64  `json:"x"`
}

func (d dashSession) expired(now time.Time) bool { return now.Unix() >= d.Exp }

// authRequiredFor reports whether this request must authenticate, and why. The
// reason is user-visible (a 401 header and `piso gateway auth status`) so it
// says which rule fired.
//
// The dashboard is gated everywhere, loopback included: the egress proxy dials
// from the gateway's own namespace and could otherwise reach the control plane.
// PISO_DASHBOARD_AUTH is the operator's explicit escape hatch in both
// directions. The CLI is not exempt by address; it signs with hostauth.
func (s *Server) authRequiredFor(r *http.Request) (bool, string) {
	if on, set := dashboardAuthOverride(); set {
		if on {
			return true, envDashboardAuth + "=on"
		}
		return false, envDashboardAuth + "=off"
	}
	// The dashboard is gated everywhere, including loopback. A local browser
	// signs in with nostr; the CLI proves host possession with hostauth. This
	// is what keeps the egress proxy from reaching the control plane.
	return true, "dashboard login required"
}

// dashboardAuthOverride reads PISO_DASHBOARD_AUTH. When the operator sets it,
// it wins in both directions — loopback included — so the gate and `piso
// gateway auth status` can never disagree.
func dashboardAuthOverride() (on, set bool) {
	switch v := strings.ToLower(strings.TrimSpace(os.Getenv(envDashboardAuth))); v {
	case "1", "on", "true", "yes":
		return true, true
	case "0", "off", "false", "no":
		return false, true
	}
	return false, false
}

// dashboardPolicy reports whether this gateway needs a dashboard login at all,
// independent of who is asking. It exists so `piso gateway auth status` can
// answer the question without a request context.
func (s *Server) dashboardPolicy() (bool, string) {
	if on, set := dashboardAuthOverride(); set {
		if on {
			return true, envDashboardAuth + "=on"
		}
		return false, envDashboardAuth + "=off"
	}
	return true, "dashboard login required"
}

// dashboardHost is the public name browsers use, when one is configured.
func (s *Server) dashboardHost() string {
	for _, env := range []string{envDashboardHost, "GATEWAY_DOMAIN"} {
		if v := hostOnly(os.Getenv(env)); v != "" && v != "gateway.invalid" {
			return v
		}
	}
	return ""
}

// dashboardBaseURL is the absolute base a human opens the dashboard at. It
// prefers the configured public name and falls back to the local piso.local
// address, so a plan link is useful in both a local and a proxied deployment.
func (s *Server) dashboardBaseURL() string {
	if h := s.dashboardHost(); h != "" {
		return "https://" + h
	}
	return dashboardHomepage()
}

// hostOnly strips any port and lower-cases a Host header value.
func hostOnly(host string) string {
	host = strings.TrimSpace(host)
	if h, _, found := strings.Cut(host, ":"); found {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// authExemptPath lists what an unauthenticated request may still reach. It is
// an allowlist by construction: a route added later is protected by default.
func authExemptPath(path string) bool {
	switch {
	case path == "/auth" || strings.HasPrefix(path, "/auth/"):
		return true
	case path == "/health" || path == "/healthz" || path == "/api/v1/health":
		// Health is how the host, the front proxy and the CLI decide the
		// gateway is up; it exposes no configuration and must not need a login.
		return true
	case path == "/ca.crt" || path == "/api/v1/ca.pem":
		// The gateway's CA is public by design: every client needs it to
		// verify this server, so a worker enrolling on a fresh machine must be
		// able to fetch it before it has any credential. The worker mux serves
		// /ca.crt and the dashboard mux serves /api/v1/ca.pem; both must work
		// unauthenticated or the bootstrap deadlocks.
		return true
	case path == "/favicon.ico":
		return true
	}
	return false
}

// sameOrigin refuses cross-site unsafe requests. Cookies make CSRF real, and
// nothing in the gateway checked Origin before this.
//
// SameSite=Lax already keeps the cookie off cross-site POSTs; this closes the
// older-browser gap and the "cookie still sent because the request is
// same-site-but-cross-origin" case. Non-browser clients (the CLI, curl) send
// neither header and are allowed through — they must present a session first.
func sameOrigin(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return true
	}
	if site := r.Header.Get("Sec-Fetch-Site"); site != "" {
		if site != "same-origin" && site != "none" {
			return false
		}
	}
	if origin := r.Header.Get("Origin"); origin != "" {
		u, err := url.Parse(origin)
		if err != nil || u.Host == "" {
			return false
		}
		return strings.EqualFold(u.Host, r.Host)
	}
	return true
}

// wantsJSON decides between a 401 JSON body and the login page.
func wantsJSON(r *http.Request) bool {
	if strings.HasPrefix(r.URL.Path, "/api/") {
		return true
	}
	if strings.Contains(r.Header.Get("Accept"), "application/json") {
		return true
	}
	return r.Header.Get("X-Requested-With") != ""
}

// dashboardAuth wraps the dashboard mux (HTML + /api/v1) with the session gate.
func (s *Server) dashboardAuth(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		required, reason := s.authRequiredFor(r)
		if !required || authExemptPath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		if !sameOrigin(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
			return
		}
		// A request signed by the host identity key *is* root on this host, so
		// it stands in for a session. That keeps the CLI's administrative calls
		// working even when the gate is forced on.
		if !s.hostAuthed(r) {
			sess, ok := s.readSession(r)
			if !ok {
				w.Header().Set("X-Piso-Auth", reason)
				w.Header().Set("Cache-Control", "no-store")
				if wantsJSON(r) {
					writeJSON(w, http.StatusUnauthorized, map[string]string{
						"error": "authentication required",
						"login": "/auth/link",
					})
					return
				}
				s.serveLoginPage(w, r)
				return
			}
			next.ServeHTTP(w, r.WithContext(withSession(r.Context(), sess)))
			return
		}
		next.ServeHTTP(w, r.WithContext(withHostAuth(r.Context())))
	})
}

// --- sessions ---------------------------------------------------------------

// identity loads the gateway's identity (the signing key is the session key's
// root, so a session survives rebuilds and `piso update`).
func (s *Server) identity() (tc.Identity, error) {
	if strings.TrimSpace(s.DataDir) == "" {
		return tc.Identity{}, fmt.Errorf("no data dir")
	}
	return tc.Load(tc.Path(s.DataDir))
}

// sessionKey derives the cookie MAC key from the identity signing seed. This is
// a single-purpose derivation (one purpose, one label), which is all that is
// needed here — the seed never leaves the host and has no other exposed use.
func (s *Server) sessionKey() ([]byte, error) {
	id, err := s.identity()
	if err != nil {
		return nil, err
	}
	seed, err := hex.DecodeString(strings.TrimSpace(id.SigningPrivateKey))
	if err != nil || len(seed) == 0 {
		return nil, fmt.Errorf("identity signing key: unusable")
	}
	mac := hmac.New(sha256.New, seed)
	mac.Write([]byte("piso-dashboard-session-v1"))
	return mac.Sum(nil), nil
}

// seal signs an arbitrary payload for a cookie.
func (s *Server) seal(kind string, payload any) (string, error) {
	key, err := s.sessionKey()
	if err != nil {
		return "", err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write(body)
	return base64.RawURLEncoding.EncodeToString(body) + "." + base64.RawURLEncoding.EncodeToString(mac.Sum(nil)), nil
}

// open verifies and decodes a sealed cookie value into dst.
func (s *Server) open(kind, value string, dst any) error {
	key, err := s.sessionKey()
	if err != nil {
		return err
	}
	bodyB64, sigB64, ok := strings.Cut(value, ".")
	if !ok {
		return fmt.Errorf("malformed cookie")
	}
	body, err := base64.RawURLEncoding.DecodeString(bodyB64)
	if err != nil {
		return fmt.Errorf("malformed cookie")
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return fmt.Errorf("malformed cookie")
	}
	mac := hmac.New(sha256.New, key)
	mac.Write([]byte(kind))
	mac.Write([]byte{0})
	mac.Write(body)
	if !hmac.Equal(sig, mac.Sum(nil)) {
		return fmt.Errorf("cookie signature mismatch")
	}
	return json.Unmarshal(body, dst)
}

// readSession returns the request's session when it verifies, has not expired,
// and was issued before the last logout-all.
func (s *Server) readSession(r *http.Request) (dashSession, bool) {
	c, err := readCookie(r, sessionCookieBase)
	if err != nil || c.Value == "" {
		return dashSession{}, false
	}
	var sess dashSession
	if err := s.open("session", c.Value, &sess); err != nil {
		return dashSession{}, false
	}
	now := time.Now()
	if sess.expired(now) || sess.Epoch != s.Store.SessionEpoch() {
		return dashSession{}, false
	}
	// The credential may have been removed since the cookie was issued.
	if sess.Cred != "" {
		if _, ok := s.Store.CredentialByID(sess.Cred); !ok {
			return dashSession{}, false
		}
	}
	return sess, true
}

// issueSession sets the session cookie for a freshly authenticated request.
func (s *Server) issueSession(w http.ResponseWriter, r *http.Request, credID, kind string) {
	now := time.Now()
	sess := dashSession{
		Cred:  credID,
		Kind:  kind,
		Epoch: s.Store.SessionEpoch(),
		Iat:   now.Unix(),
		Exp:   now.Add(sessionTTL).Unix(),
	}
	value, err := s.seal("session", sess)
	if err != nil {
		return
	}
	setCookie(w, r, sessionCookieBase, value, int(sessionTTL.Seconds()))
}

// clearSession drops the session cookie.
func (s *Server) clearSession(w http.ResponseWriter) {
	clearCookie(w, sessionCookieBase)
}

// sessionFromRequest returns the session the gate attached, or a valid session
// cookie the caller presented directly. The second path matters on a gateway
// that is not gated (no public host, no proxy): the gate attaches nothing, but
// a browser that already holds a session can still manage its credentials.
func (s *Server) sessionFromRequest(r *http.Request) (dashSession, bool) {
	if sess, ok := sessionFrom(r.Context()); ok {
		return sess, true
	}
	return s.readSession(r)
}

// requireSession guards the dashboard credential endpoints. Host-signed CLI
// callers use the /api/v1/auth/* host plane instead.
func (s *Server) requireSession(w http.ResponseWriter, r *http.Request) (dashSession, bool) {
	sess, ok := s.sessionFromRequest(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "a dashboard session is required"})
		return dashSession{}, false
	}
	return sess, true
}

// --- step-up ----------------------------------------------------------------

// stepUp is the short-lived proof that the holder re-authenticated with an
// existing credential during the current session. It authorizes adding or
// revoking a credential; a session cookie alone deliberately does not, so a
// stolen cookie cannot mint durable access.
type stepUp struct {
	Cred  string `json:"c"`
	Jti   string `json:"j"`
	Epoch int    `json:"e"`
	Exp   int64  `json:"x"`
}

// setStepUp seals a fresh proof bound to the session's credential.
func (s *Server) setStepUp(w http.ResponseWriter, r *http.Request, cred string) error {
	jti, err := randomURLToken(16)
	if err != nil {
		return err
	}
	proof := stepUp{Cred: cred, Jti: jti, Epoch: s.Store.SessionEpoch(), Exp: time.Now().Add(stepUpTTL).Unix()}
	value, err := s.seal("stepup", proof)
	if err != nil {
		return err
	}
	setCookie(w, r, stepUpCookieBase, value, int(stepUpTTL.Seconds()))
	return nil
}

func (s *Server) clearStepUp(w http.ResponseWriter) {
	clearCookie(w, stepUpCookieBase)
}

// takeStepUp verifies and consumes a proof. It is single-use: the cookie is
// cleared before the caller acts, so one re-authentication authorizes exactly
// one change. A proof is bound to the session that minted it, and the epoch
// check means a logout-all invalidates any pending proof too.
func (s *Server) takeStepUp(w http.ResponseWriter, r *http.Request, sess dashSession) (stepUp, bool) {
	c, err := readCookie(r, stepUpCookieBase)
	if err != nil || c.Value == "" {
		return stepUp{}, false
	}
	var proof stepUp
	if err := s.open("stepup", c.Value, &proof); err != nil {
		return stepUp{}, false
	}
	s.clearStepUp(w)
	if time.Now().Unix() >= proof.Exp || proof.Epoch != s.Store.SessionEpoch() {
		return stepUp{}, false
	}
	if proof.Cred == "" || proof.Cred != sess.Cred {
		return stepUp{}, false
	}
	// Single use against replay too, not just against a browser that drops the
	// cookie: the id is consumed here, so the same sealed value cannot be
	// presented twice within its lifetime.
	if proof.Jti == "" || !s.consumeNonce("stepup:"+proof.Jti, time.Unix(proof.Exp, 0)) {
		return stepUp{}, false
	}
	return proof, true
}

// requireHostOrStepUp authorizes a credential change by either a host signature
// (the CLI) or a signed-in session that re-authenticated with an existing
// credential. The session alone is not enough.
func (s *Server) requireHostOrStepUp(w http.ResponseWriter, r *http.Request) bool {
	if hostAuthedFromContext(r.Context()) || s.hostAuthed(r) {
		return true
	}
	// If the operator explicitly disabled the dashboard login there is no
	// session to step up from, and the whole surface is already open by their
	// choice. The step-up gate only makes sense with the login gate on.
	if on, set := dashboardAuthOverride(); set && !on {
		return true
	}
	sess, ok := s.requireSession(w, r)
	if !ok {
		return false
	}
	if _, ok := s.takeStepUp(w, r, sess); !ok {
		writeJSON(w, http.StatusForbidden, map[string]string{
			"error":  "re-authenticate with an existing credential to change dashboard access",
			"stepup": "required",
		})
		return false
	}
	return true
}

// --- ceremony state ---------------------------------------------------------

// ceremony is the short-lived state between the two halves of a WebAuthn
// ceremony. It is sealed into a cookie so the server keeps nothing per browser.
type ceremony struct {
	Purpose string          `json:"p"`
	Link    enrollLink      `json:"l,omitempty"`
	StepUp  bool            `json:"u,omitempty"`
	Data    json.RawMessage `json:"d,omitempty"`
	Exp     int64           `json:"x"`
}

type enrollLink struct {
	Nonce string `json:"n"`
	Exp   int64  `json:"e"`
	Sig   string `json:"s"`
}

func (l enrollLink) empty() bool { return l.Nonce == "" && l.Sig == "" }

func (s *Server) setCeremony(w http.ResponseWriter, r *http.Request, c ceremony) error {
	c.Exp = time.Now().Add(ceremonyTTL).Unix()
	value, err := s.seal("ceremony", c)
	if err != nil {
		return err
	}
	// Path is / because the same ceremony serves both the public /auth/ flow
	// and the session-gated /api/v1/auth/ flow. Path=/ is also required for a
	// __Host- cookie to be stored at all.
	setCookie(w, r, ceremonyCookieBase, value, int(ceremonyTTL.Seconds()))
	return nil
}

func (s *Server) takeCeremony(w http.ResponseWriter, r *http.Request, purpose string) (ceremony, bool) {
	c, err := readCookie(r, ceremonyCookieBase)
	if err != nil || c.Value == "" {
		return ceremony{}, false
	}
	var ce ceremony
	if err := s.open("ceremony", c.Value, &ce); err != nil {
		return ceremony{}, false
	}
	// Single use: clear before the caller acts on it.
	clearCookie(w, ceremonyCookieBase)
	if ce.Purpose != purpose || time.Now().Unix() >= ce.Exp {
		return ceremony{}, false
	}
	return ce, true
}

// --- enrollment links -------------------------------------------------------

// verifyEnrollLink checks a link against this gateway's own identity key and
// consumes its nonce, so a link works exactly once.
func (s *Server) verifyEnrollLink(link enrollLink) error {
	id, err := s.identity()
	if err != nil {
		return fmt.Errorf("identity unavailable: %w", err)
	}
	if err := authlink.Verify(id.SigningPublicKey, link.Nonce, link.Sig, link.Exp, time.Now()); err != nil {
		return err
	}
	if !s.consumeNonce("enroll:"+link.Nonce, time.Unix(link.Exp, 0)) {
		return fmt.Errorf("this enrollment link was already used")
	}
	return nil
}

// nonceCache is a small TTL map for single-use values (enrollment links and
// host-auth request nonces). It is in memory on purpose: both are short-lived,
// and a gateway restart re-arming a link for the remainder of its ten minutes is
// not a meaningful window.
type nonceCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func (c *nonceCache) add(key string, until time.Time) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seen == nil {
		c.seen = map[string]time.Time{}
	}
	now := time.Now()
	for k, exp := range c.seen {
		if now.After(exp) {
			delete(c.seen, k)
		}
	}
	if exp, ok := c.seen[key]; ok && now.Before(exp) {
		return false
	}
	c.seen[key] = until.Add(2 * time.Minute)
	return true
}

func (s *Server) consumeNonce(key string, until time.Time) bool {
	return s.authNonces.add(key, until)
}

// --- host authentication ----------------------------------------------------

// hostAuthed reports whether the request carries a valid signature from the
// host's identity key. Used only by the administrative endpoints below.
func (s *Server) hostAuthed(r *http.Request) bool {
	id, err := s.identity()
	if err != nil {
		return false
	}
	if err := hostauth.Verify(id.SigningPublicKey, r, r.URL.RequestURI(), time.Now()); err != nil {
		return false
	}
	until := time.Now().Add(hostauth.MaxSkew)
	return s.consumeNonce(hostauth.NonceKey(r.Header.Get(hostauth.HeaderNonce)), until)
}

// requireHost guards the administrative auth endpoints.
func (s *Server) requireHost(w http.ResponseWriter, r *http.Request) bool {
	if hostAuthedFromContext(r.Context()) || s.hostAuthed(r) {
		return true
	}
	writeJSON(w, http.StatusUnauthorized, map[string]string{
		"error": "this endpoint requires a request signed by the gateway host identity key",
	})
	return false
}

// --- HTTP surface -----------------------------------------------------------

// authRoutes registers the dashboard-auth API on the control mux.
func (s *Server) authRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /api/v1/auth/state", s.handleAuthState)
	mux.HandleFunc("POST /api/v1/auth/logout-all", s.handleAuthLogoutAll)
	// A fleet path: add a nostr key from the host, no browser. A passkey cannot
	// be added this way — its key material is generated inside the authenticator
	// and never leaves it.
	mux.HandleFunc("POST /api/v1/auth/nostr-keys", s.handleAddNostrKey)
	mux.HandleFunc("DELETE /api/v1/auth/credentials/{id}", s.handleAuthDeleteCredential)

	// The dashboard's read side. Session-or-host, never key material.
	mux.HandleFunc("GET /api/v1/auth/credentials", s.handleAuthCredentials)

	// Step-up: re-authenticate with an existing credential. Only then may the
	// dashboard add or revoke one (requireHostOrStepUp).
	mux.HandleFunc("POST /api/v1/auth/stepup/passkey/begin", s.handleStepUpPasskeyBegin)
	mux.HandleFunc("POST /api/v1/auth/stepup/passkey/finish", s.handleStepUpPasskeyFinish)
	mux.HandleFunc("POST /api/v1/auth/stepup/nostr/begin", s.handleStepUpNostrBegin)
	mux.HandleFunc("POST /api/v1/auth/stepup/nostr/finish", s.handleStepUpNostrFinish)

	// Add a credential from a signed-in dashboard. The step-up above, carried in
	// the sealed ceremony, replaces the host-minted enrollment link.
	mux.HandleFunc("POST /api/v1/auth/passkey/add/begin", s.handlePasskeyAddBegin)
	mux.HandleFunc("POST /api/v1/auth/passkey/add/finish", s.handlePasskeyAddFinish)
	mux.HandleFunc("POST /api/v1/auth/nostr/add", s.handleNostrAdd)
}

func (s *Server) handleAuthState(w http.ResponseWriter, r *http.Request) {
	if !s.requireHost(w, r) {
		return
	}
	required, reason := s.dashboardPolicy()
	creds := s.Store.CredentialRecs()
	out := make([]map[string]any, 0, len(creds))
	for _, c := range creds {
		out = append(out, map[string]any{
			"id":        c.ID,
			"kind":      c.Kind,
			"label":     c.Label,
			"pubkey":    c.Pubkey, // nostr only; a passkey's key material lives in its authenticator
			"createdAt": c.CreatedAt,
			"lastUsed":  c.LastUsed,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"required":    required,
		"reason":      reason,
		"host":        s.dashboardHost(),
		"epoch":       s.Store.SessionEpoch(),
		"credentials": out,
	})
}

// handleAuthCredentials is the dashboard's read side: it lists the registered
// credentials for the signed-in operator, or for the host CLI. It never returns
// key material — a nostr pubkey is public, a passkey's key lives in its
// authenticator.
func (s *Server) handleAuthCredentials(w http.ResponseWriter, r *http.Request) {
	sess, sessionOK := s.sessionFromRequest(r)
	required, reason := s.dashboardPolicy()
	if !sessionOK && !(hostAuthedFromContext(r.Context()) || s.hostAuthed(r)) {
		// A gateway that gates nothing never issues a session, so a local
		// dashboard can never present one. Answer with the policy state and no
		// rows so it can say that no login is required, instead of a refresh
		// failure it has no way to clear. A gateway that does gate keeps
		// refusing the anonymous read.
		if !required {
			writeJSON(w, http.StatusOK, map[string]any{
				"required":    false,
				"reason":      reason,
				"host":        s.dashboardHost(),
				"credentials": []map[string]any{},
			})
			return
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "a dashboard session is required"})
		return
	}
	creds := s.Store.CredentialRecs()
	out := make([]map[string]any, 0, len(creds))
	for _, c := range creds {
		out = append(out, map[string]any{
			"id":        c.ID,
			"kind":      c.Kind,
			"label":     c.Label,
			"pubkey":    c.Pubkey,
			"createdAt": c.CreatedAt,
			"lastUsed":  c.LastUsed,
		})
	}
	resp := map[string]any{
		"required":    required,
		"reason":      reason,
		"host":        s.dashboardHost(),
		"local":       localRequest(r),
		"credentials": out,
	}
	if sessionOK {
		resp["session"] = map[string]any{"kind": sess.Kind, "cred": sess.Cred}
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleAuthLogoutAll(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
		return
	}
	if !s.requireHostOrStepUp(w, r) {
		return
	}
	epoch, err := s.Store.BumpSessionEpoch()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"epoch": epoch, "sessions": "all revoked"})
}

func (s *Server) handleAuthDeleteCredential(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
		return
	}
	if !s.requireHostOrStepUp(w, r) {
		return
	}
	id := r.PathValue("id")
	if err := s.Store.DeleteCredential(id); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"deleted": id})
}

// authPublicRoutes registers the endpoints a browser reaches without a session.
func (s *Server) authPublicRoutes(mux *http.ServeMux) {
	mux.HandleFunc("GET /auth/link", s.handleEnrollPage)
	mux.HandleFunc("GET /auth/session", s.handleAuthSessionInfo)
	mux.HandleFunc("POST /auth/logout", s.handleLogout)
	mux.HandleFunc("POST /auth/touch", s.handleAuthTouch)

	mux.HandleFunc("POST /auth/passkey/login/begin", s.handlePasskeyLoginBegin)
	mux.HandleFunc("POST /auth/passkey/login/finish", s.handlePasskeyLoginFinish)
	mux.HandleFunc("POST /auth/passkey/register/begin", s.handlePasskeyRegisterBegin)
	mux.HandleFunc("POST /auth/passkey/register/finish", s.handlePasskeyRegisterFinish)

	mux.HandleFunc("GET /auth/nostr/challenge", s.handleNostrChallenge)
	mux.HandleFunc("POST /auth/nostr/verify", s.handleNostrVerify)
	mux.HandleFunc("POST /auth/nostr/enroll", s.handleNostrEnroll)
}

func (s *Server) handleAuthSessionInfo(w http.ResponseWriter, r *http.Request) {
	required, reason := s.dashboardPolicy()
	sess, ok := s.readSession(r)
	out := map[string]any{
		"required": required, "reason": reason, "authenticated": ok,
		"local": localRequest(r), "idleSeconds": int(sessionTTL.Seconds()),
	}
	if ok {
		out["kind"] = sess.Kind
		out["expires"] = sess.Exp
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
		return
	}
	s.clearSession(w)
	writeJSON(w, http.StatusOK, map[string]string{"status": "signed out"})
}

// handleAuthTouch extends an idle session. Background polling must not call
// it: only real user activity keeps a session alive, so an idle browser is
// logged out after sessionTTL.
func (s *Server) handleAuthTouch(w http.ResponseWriter, r *http.Request) {
	if !sameOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "cross-origin request refused"})
		return
	}
	sess, ok := s.readSession(r)
	if !ok {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "session expired"})
		return
	}
	s.issueSession(w, r, sess.Cred, sess.Kind)
	writeJSON(w, http.StatusOK, map[string]any{"expires": time.Now().Add(sessionTTL).Unix()})
}

// localRequest reports a dashboard request made over a local name or from the
// loopback peer. Local login is nostr-only: a passkey is bound to one origin
// and is unreliable on piso.local or an IP.
func localRequest(r *http.Request) bool {
	raw := strings.ToLower(strings.TrimSpace(r.Host))
	if strings.HasPrefix(raw, "[::1]") {
		return true
	}
	host := hostOnly(r.Host)
	if host != "" && (isLoopbackHost(host) || host == "piso.local" || strings.HasSuffix(host, ".piso.local")) {
		return true
	}
	if ip := parseRemoteIP(r.RemoteAddr); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

// decodeEnrollLink pulls the link out of a query string or a JSON body.
func decodeEnrollLink(q url.Values) enrollLink {
	link := enrollLink{
		Nonce: q.Get("n"),
		Sig:   q.Get("s"),
	}
	if e := q.Get("e"); e != "" {
		var exp int64
		if _, err := fmt.Sscanf(e, "%d", &exp); err == nil {
			link.Exp = exp
		}
	}
	return link
}

// verifyLinkAt checks a link's signature and expiry with an injected clock.
func verifyLinkAt(pubHex string, link enrollLink, now time.Time) error {
	return authlink.Verify(pubHex, link.Nonce, link.Sig, link.Exp, now)
}

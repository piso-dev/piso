package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"piso/cli/internal/pisoconfig"
	"piso/internal/hostauth"
	"piso/internal/technocore"
)

// The CLI signs the application provisioning request with the host identity;
// this fake gateway verifies the signature exactly like the real one and
// records the payload, so the token never crosses the wire in plaintext.
func TestPrepareApplicationProvisionsThroughSignedGateway(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PISO_DATA", dir)
	path, err := identityPath()
	if err != nil {
		t.Fatal(err)
	}
	id, err := technocore.LoadOrCreate(path, "https://gateway.example.com", "gw")
	if err != nil {
		t.Fatal(err)
	}
	var calls int
	var gotSlug, gotDir, gotHash string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		if r.URL.Path != "/api/v1/applications" || r.Method != http.MethodPost {
			t.Errorf("unexpected call %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		if err := hostauth.Verify(id.SigningPublicKey, r, r.URL.RequestURI(), time.Now()); err != nil {
			t.Errorf("signature: %v", err)
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var body struct{ Slug, Dir, TokenHash string }
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("body: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		gotSlug, gotDir, gotHash = body.Slug, body.Dir, body.TokenHash
		io.WriteString(w, `{"slug":"demo-app"}`)
	}))
	defer srv.Close()
	t.Setenv("PISO_GATEWAY", srv.URL)

	slug, err := prepareApplication(pisoconfig.Project{Slug: "demo", Dir: "/projects/demo"})
	if err != nil {
		t.Fatal(err)
	}
	if slug != "demo-app" || calls != 1 || gotSlug != slug || gotDir != "/projects/demo" {
		t.Fatalf("slug=%s calls=%d body=%s/%s", slug, calls, gotSlug, gotDir)
	}
	tokenPath := filepath.Join(dir, "applications", slug, "token")
	raw, err := os.ReadFile(tokenPath)
	if err != nil {
		t.Fatal(err)
	}
	token := strings.TrimSpace(string(raw))
	if b, err := hex.DecodeString(token); err != nil || len(b) != 32 {
		t.Fatalf("token file: %q (%v)", token, err)
	}
	sum := sha256.Sum256([]byte(token))
	if gotHash != hex.EncodeToString(sum[:]) {
		t.Fatal("gateway did not receive the SHA-256 of the token")
	}
	if st, err := os.Stat(tokenPath); err != nil || st.Mode().Perm() != 0o600 {
		t.Fatalf("token permissions: %v %v", st, err)
	}
	// Idempotent re-setup re-sends the same hash and must be accepted.
	if _, err := prepareApplication(pisoconfig.Project{Slug: "demo", Dir: "/projects/demo"}); err != nil {
		t.Fatal("repeat provisioning failed")
	}
	if calls != 2 || gotHash != hex.EncodeToString(sum[:]) {
		t.Fatalf("repeat provisioning: calls=%d hash=%s", calls, gotHash)
	}
	// The compose-facing paths exist; the placeholder file carries the exporter
	// header only, and neither it nor the printed output contains the token.
	if err := printAppEnv(io.Discard, slug); err != nil {
		t.Fatal(err)
	}
	body, err := os.ReadFile(filepath.Join(dir, "workers", slug, "placeholders.env"))
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte(token)) {
		t.Fatal("token leaked into placeholder env")
	}
	if bytes.Contains([]byte(printAppEnvString(t, slug)), []byte(token)) {
		t.Fatal("token leaked into printed output")
	}
}

func printAppEnvString(t *testing.T, slug string) string {
	t.Helper()
	var buf bytes.Buffer
	if err := printAppEnv(&buf, slug); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

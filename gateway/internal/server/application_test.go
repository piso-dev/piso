package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"piso/internal/egress"
	"piso/internal/hostauth"
)

func TestApplicationProvisionToSidecarCheckin(t *testing.T) {
	s := testAuthServer(t)
	id := s.testIdentity(t)
	token := "test-application-token"
	hash := sha256.Sum256([]byte(token))
	body, _ := json.Marshal(map[string]string{"slug": "demo-app", "dir": "/projects/demo", "tokenHash": hex.EncodeToString(hash[:])})
	provision := func(signed bool) int {
		req := httptest.NewRequest("POST", "/api/v1/applications", bytes.NewReader(body))
		req.RemoteAddr = "127.0.0.1:12345"
		if signed {
			if err := hostauth.Apply(req, id.SigningPrivateKey, time.Now()); err != nil {
				t.Fatal(err)
			}
		}
		w := httptest.NewRecorder()
		s.ControlHandler().ServeHTTP(w, req)
		return w.Code
	}
	if code := provision(false); code != 401 {
		t.Fatalf("unsigned provisioning: %d", code)
	}
	if code := provision(true); code != 200 {
		t.Fatalf("provisioning: %d", code)
	}
	if code := provision(true); code != 200 {
		t.Fatalf("repeat provisioning: %d", code)
	}
	// Run the real sidecar HTTP client against the worker API. Its local worker
	// endpoint is deliberately fixed at 8083, independent of the proxy port.
	listener, err := net.Listen("tcp4", "127.0.0.1:8083")
	if err != nil {
		t.Fatalf("local worker test listener: %v", err)
	}
	server := httptest.NewUnstartedServer(s.WorkerHandler())
	server.Listener.Close()
	server.Listener = listener
	server.Start()
	defer server.Close()
	if err := egress.Checkin(context.Background(), "127.0.0.1:8080", token); err != nil {
		t.Fatal(err)
	}
	if err := egress.Checkin(context.Background(), "127.0.0.1:8080", "wrong-token"); err == nil {
		t.Fatal("unprovisioned token accepted")
	}
	rec, _ := s.Store.WorkerBySlug("demo-app")
	if !rec.Application || len(rec.IPs) != 0 {
		t.Fatal("application must be token-only")
	}
	spoof := doJSON(t, s.WorkerHandler(), http.MethodPost, "/api/v1/worker/checkin", map[string]string{"worker": rec.Name, "slug": rec.Slug})
	if spoof.Code == 200 {
		t.Fatal("unauthenticated checkin claimed application")
	}
	hash = sha256.Sum256([]byte("replacement"))
	body, _ = json.Marshal(map[string]string{"slug": "demo-app", "dir": "/projects/demo", "tokenHash": hex.EncodeToString(hash[:])})
	if code := provision(true); code != 409 {
		t.Fatalf("identity overwrite: %d", code)
	}
	server.Close()
	if err := egress.Checkin(context.Background(), "127.0.0.1:8080", token); err == nil {
		t.Fatal("offline gateway accepted")
	}
}

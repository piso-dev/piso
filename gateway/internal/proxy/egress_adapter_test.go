package proxy

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/store"
	"piso/internal/egress"
)

// Uses the actual gateway CONNECT/MITM/policy/substitution handler. Only origin
// forwarding is stubbed; the gateway's normal hostname validation uses DNS.
func TestAdapterThroughPisoGateway(t *testing.T) {
	if _, e := net.LookupHost("example.com"); e != nil {
		t.Skip("gateway hostname validation requires DNS")
	}
	h, st := testHandler(t)
	dir := t.TempDir()
	var e error
	h.CA, e = LoadCA(filepath.Join(dir, "ca.pem"), filepath.Join(dir, "key.pem"))
	if e != nil {
		t.Fatal(e)
	}
	if e = st.AddSecret(store.SecretRec{ID: "adapter-test", Placeholder: "piso_adapter_test", Value: "synthetic-vault-value", AllowedHosts: []string{"example.com"}, Workers: []string{"dev-app"}}); e != nil {
		t.Fatal(e)
	}
	h.Worker = func(r *http.Request) string {
		if r.Header.Get("Proxy-Authorization") == "Bearer adapter-test-token" {
			return "dev-app"
		}
		return ""
	}
	seen := make(chan *http.Request, 1)
	h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		seen <- r.Clone(r.Context())
		return &http.Response{StatusCode: 200, Header: make(http.Header), Body: io.NopCloser(strings.NewReader("ok")), ContentLength: 2}, nil
	})}
	gateway := httptest.NewServer(h)
	defer gateway.Close()
	app, captured := net.Pipe()
	done := make(chan error, 1)
	go func() {
		done <- (egress.Adapter{Gateway: strings.TrimPrefix(gateway.URL, "http://"), Token: "adapter-test-token"}).Handle(captured, &net.TCPAddr{IP: net.ParseIP("93.184.216.34"), Port: 443})
	}()
	roots := x509.NewCertPool()
	roots.AddCert(h.CA.cert)
	client := tls.Client(app, &tls.Config{RootCAs: roots, ServerName: "example.com"})
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(10 * time.Second))
	if e = client.Handshake(); e != nil {
		t.Fatal(e)
	}
	_, _ = io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer piso_adapter_test\r\nConnection: close\r\n\r\n")
	resp, e := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: "GET"})
	if e != nil {
		t.Fatal(e)
	}
	body, e := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if e != nil || resp.StatusCode != 200 || string(body) != "ok" {
		t.Fatalf("gateway response: %d %q %v", resp.StatusCode, body, e)
	}
	select {
	case r := <-seen:
		if r.Header.Get("Authorization") != "Bearer synthetic-vault-value" {
			t.Fatal("placeholder was not substituted")
		}
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("X-Piso-Worker-Token") != "" {
			t.Fatal("adapter identity leaked to origin")
		}
	default:
		t.Fatal("origin not reached")
	}
	_ = client.Close()
	if e = <-done; e != nil {
		t.Fatal(e)
	}
}

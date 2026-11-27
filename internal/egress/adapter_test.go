package egress

import (
	"bufio"
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// Exercise real TLS through CONNECT with an ordinary client: no proxy settings,
// no application changes, and TLS still terminates at the upstream gateway.
func TestAdapterDirectTLSBecomesCONNECT(t *testing.T) {
	fixture := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer fixture.Close()
	cert := fixture.TLS.Certificates[0]
	roots := x509.NewCertPool()
	roots.AddCert(fixture.Certificate())
	gateway, e := net.Listen("tcp", "127.0.0.1:0")
	if e != nil {
		t.Fatal(e)
	}
	defer gateway.Close()
	result := make(chan error, 1)
	go func() {
		c, e := gateway.Accept()
		if e != nil {
			result <- e
			return
		}
		defer c.Close()
		_ = c.SetDeadline(time.Now().Add(5 * time.Second))
		r, e := http.ReadRequest(bufio.NewReader(c))
		if e != nil {
			result <- e
			return
		}
		if r.Method != "CONNECT" || r.Host != "example.com:443" || r.Header.Get("Proxy-Authorization") != "Bearer scoped-test" {
			result <- fmt.Errorf("unexpected CONNECT: %s %s", r.Method, r.Host)
			return
		}
		_, _ = io.WriteString(c, "HTTP/1.1 200 Connection Established\r\n\r\n")
		tunnel := tls.Server(c, &tls.Config{Certificates: []tls.Certificate{cert}})
		if e = tunnel.Handshake(); e != nil {
			result <- e
			return
		}
		r, e = http.ReadRequest(bufio.NewReader(tunnel))
		if e != nil {
			result <- e
			return
		}
		if r.Header.Get("Authorization") != "Bearer piso_example" || r.Header.Get("Proxy-Authorization") != "" {
			result <- fmt.Errorf("origin headers corrupted")
			return
		}
		_, e = io.WriteString(tunnel, "HTTP/1.1 200 OK\r\nContent-Length: 2\r\nConnection: close\r\n\r\nok")
		result <- e
	}()
	app, intercepted := net.Pipe()
	adapterResult := make(chan error, 1)
	go func() {
		adapterResult <- (Adapter{Gateway: gateway.Addr().String(), Token: "scoped-test"}).Handle(intercepted, &net.TCPAddr{IP: net.ParseIP("93.184.216.34"), Port: 443})
	}()
	client := tls.Client(app, &tls.Config{RootCAs: roots, ServerName: "example.com"})
	defer client.Close()
	_ = client.SetDeadline(time.Now().Add(5 * time.Second))
	if e = client.Handshake(); e != nil {
		t.Fatal(e)
	}
	_, _ = io.WriteString(client, "GET / HTTP/1.1\r\nHost: example.com\r\nAuthorization: Bearer piso_example\r\n\r\n")
	resp, e := http.ReadResponse(bufio.NewReader(client), &http.Request{Method: "GET"})
	if e != nil {
		t.Fatal(e)
	}
	body, e := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if e != nil || string(body) != "ok" {
		t.Fatalf("response %q: %v", body, e)
	}
	_ = client.Close()
	if e = <-result; e != nil {
		t.Fatal(e)
	}
	if e = <-adapterResult; e != nil {
		t.Fatal(e)
	}
}

func TestUnsupportedDestinationRefused(t *testing.T) {
	for _, dst := range []*net.TCPAddr{nil, {IP: net.ParseIP("93.184.216.34"), Port: 80}, {IP: net.ParseIP("127.0.0.1"), Port: 443}} {
		a, b := net.Pipe()
		e := (Adapter{}).Handle(b, dst)
		_ = a.Close()
		if e == nil {
			t.Fatal("unsupported destination accepted")
		}
	}
}
func TestNoSNIRefused(t *testing.T) {
	a, b := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- (Adapter{}).Handle(b, &net.TCPAddr{IP: net.ParseIP("93.184.216.34"), Port: 443}) }()
	c := tls.Client(a, &tls.Config{InsecureSkipVerify: true})
	_ = c.SetDeadline(time.Now().Add(time.Second))
	_ = c.Handshake()
	_ = c.Close()
	if e := <-done; e == nil || !strings.Contains(e.Error(), "SNI") {
		t.Fatalf("missing SNI: %v", e)
	}
}

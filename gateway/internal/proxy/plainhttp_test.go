package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// A plain-HTTP proxied response must arrive with its body.
//
// handlePlainHTTP writes the body through net/http's buffered writer and then
// closes the connection. Hijacking takes the connection away from that writer,
// so the response is only complete if the buffer is flushed first; without it
// the tail — in practice every body smaller than the 4KB buffer — is discarded
// together with the connection. The CONNECT path does not have this hazard
// because writeTunnelResponse writes straight onto the socket.
func TestPlainHTTPProxyDeliversBody(t *testing.T) {
	h, _ := testHandler(t)
	// Stub the origin: this test is about response framing, not routing. A
	// real origin would have to sit on a loopback address, which the egress
	// policy now refuses.
	h.client = &http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode:    200,
			Status:        "200 OK",
			Header:        http.Header{"Content-Type": {"text/plain"}},
			Body:          io.NopCloser(strings.NewReader("small-body")),
			ContentLength: int64(len("small-body")),
			Close:         true,
			Request:       r,
		}, nil
	})}
	front := httptest.NewServer(h)
	defer front.Close()
	proxyURL, err := url.Parse(front.URL)
	if err != nil {
		t.Fatal(err)
	}

	client := &http.Client{Transport: &http.Transport{Proxy: http.ProxyURL(proxyURL)}}
	resp, err := client.Get("http://provider.example.test/")
	if err != nil {
		t.Fatalf("plain-http proxied response: %v", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		t.Fatalf("read body: %v", err)
	}
	if got := string(body); got != "small-body" {
		t.Fatalf("body = %q, want %q", got, "small-body")
	}
}

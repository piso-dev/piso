// Package egress adapts intercepted development HTTPS connections to an
// explicit HTTP CONNECT proxy. It never terminates TLS or reads vault values.
package egress

import (
	"bufio"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"time"
)

// Adapter supports HTTPS on port 443 only. Gateway must be a trusted host:port.
// Token is an optional scoped gateway credential, never an origin credential.
type Adapter struct{ Gateway, Token string }

// helloConn records a bounded ClientHello. The TLS parser is used only to
// extract SNI; its alert writes are suppressed and no handshake is completed.
type helloConn struct {
	net.Conn
	captured []byte
}

func (c *helloConn) Read(p []byte) (int, error) {
	if len(c.captured) >= 65536 {
		return 0, errors.New("ClientHello too large")
	}
	if len(p) > 65536-len(c.captured) {
		p = p[:65536-len(c.captured)]
	}
	n, e := c.Conn.Read(p)
	c.captured = append(c.captured, p[:n]...)
	return n, e
}
func (c *helloConn) Write(p []byte) (int, error) { return len(p), nil }

func (a Adapter) Handle(client net.Conn, destination *net.TCPAddr) error {
	defer client.Close()
	if destination == nil || destination.Port != 443 {
		return errors.New("only HTTPS port 443 is supported")
	}
	if destination.IP.IsPrivate() || destination.IP.IsLoopback() || destination.IP.IsLinkLocalUnicast() || destination.IP.IsUnspecified() {
		return errors.New("internal destination denied")
	}
	_ = client.SetDeadline(time.Now().Add(15 * time.Second))
	recorded := &helloConn{Conn: client}
	name := ""
	stop := errors.New("ClientHello captured")
	parser := tls.Server(recorded, &tls.Config{GetConfigForClient: func(h *tls.ClientHelloInfo) (*tls.Config, error) { name = h.ServerName; return nil, stop }})
	_ = parser.Handshake()
	if name == "" || strings.ContainsAny(name, "\r\n/: \t") || net.ParseIP(name) != nil {
		return errors.New("valid hostname SNI required")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	upstream, e := (&net.Dialer{}).DialContext(ctx, "tcp", a.Gateway)
	if e != nil {
		return fmt.Errorf("gateway unavailable (%s): %w", a.Gateway, e)
	}
	defer upstream.Close()
	_ = upstream.SetDeadline(time.Now().Add(15 * time.Second))
	target := net.JoinHostPort(name, "443")
	req := &http.Request{Method: http.MethodConnect, Host: target, Header: make(http.Header)}
	if a.Token != "" {
		req.Header.Set("Proxy-Authorization", "Bearer "+a.Token)
		req.Header.Set("X-Piso-Worker-Token", a.Token)
	}
	// Write CONNECT manually: no application-supplied proxy headers survive.
	if _, e = fmt.Fprintf(upstream, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n", target, target); e != nil {
		return e
	}
	if e = req.Header.Write(upstream); e != nil {
		return e
	}
	if _, e = io.WriteString(upstream, "\r\n"); e != nil {
		return e
	}
	reader := bufio.NewReaderSize(upstream, 4096)
	// Bound headers before parsing rather than accepting unbounded upstream data.
	var headers strings.Builder
	for headers.Len() < 16384 {
		line, err := reader.ReadString('\n')
		if err != nil {
			return errors.New("invalid gateway response")
		}
		headers.WriteString(line)
		if line == "\r\n" {
			break
		}
	}
	if headers.Len() >= 16384 {
		return errors.New("gateway headers too large")
	}
	resp, e := http.ReadResponse(bufio.NewReader(strings.NewReader(headers.String())), req)
	if e != nil {
		return fmt.Errorf("invalid gateway response: %w", e)
	}
	if resp.StatusCode != 200 {
		return fmt.Errorf("gateway refused CONNECT: %d", resp.StatusCode)
	}
	if _, e = upstream.Write(recorded.captured); e != nil {
		return e
	}
	_ = client.SetDeadline(time.Time{})
	_ = upstream.SetDeadline(time.Time{})
	done := make(chan struct{})
	go func() { _, _ = io.Copy(upstream, client); _ = upstream.Close(); close(done) }()
	_, _ = io.Copy(client, reader)
	_ = client.Close()
	_ = upstream.Close()
	<-done
	return nil
}

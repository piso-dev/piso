// Package dnsserver answers application DNS lookups for egress namespaces.
//
// The egress sidecar's namespace denies all output except the pinned
// gateway, so the only workable upstream for Docker's embedded resolver is
// the gateway itself (Compose `dns:` on the egress service points here).
// An allowed external name maps to a placeholder address that never leaves
// the namespace: the sidecar's nat table redirects external port-443
// connections to its adapter, which CONNECTs by SNI, so the real
// destination is resolved here, at the policy point. Names the proxy would
// hard-block fail fast at lookup instead of at connect.
//
// DNS carries no worker token, so lookup answers are fail-fast UX, not
// enforcement: the CONNECT path still decides every request.
package dnsserver

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"net"
	"strings"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

// Placeholder is the address answered for every allowed name. It is outside
// the private, loopback and link-local ranges the adapter's
// original-destination check refuses, and nothing routes it anywhere: the
// sidecar redirects external port-443 connections before it could leave.
var Placeholder = [4]byte{198, 18, 0, 1}

// answerTTL keeps a placeholder answer short-lived enough that a policy
// change is visible to freshly started processes without chatty re-querying.
const answerTTL = 60

// Server answers UDP and TCP DNS queries. The zero value refuses nothing.
type Server struct {
	// Blocked reports, per query, whether the lookup of the given host
	// (lowercase, no trailing dot) must fail. It is called on every query
	// so dashboard changes apply without restarts; keep it cheap.
	Blocked func(host string) bool
}

// Serve binds addr on UDP and TCP and answers queries until a listener
// fails. Both transports must use the same port; an empty addr is a caller
// bug caught by the listener.
func (s *Server) Serve(addr string) error {
	udp, err := net.ListenPacket("udp", addr)
	if err != nil {
		return fmt.Errorf("listen udp: %w", err)
	}
	defer udp.Close()
	tcp, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("listen tcp: %w", err)
	}
	defer tcp.Close()
	log.Printf("dns listening on %s (udp+tcp)", addr)
	errc := make(chan error, 2)
	go func() { errc <- s.serveUDP(udp) }()
	go func() { errc <- s.serveTCP(tcp) }()
	return <-errc
}

func (s *Server) serveUDP(pc net.PacketConn) error {
	buf := make([]byte, 65535)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return err
		}
		// Queries are answered inline: a slow answer degrades to a drop,
		// which stub resolvers retry, never to corruption.
		if reply := s.respond(buf[:n]); reply != nil {
			_, _ = pc.WriteTo(reply, from)
		}
	}
}

func (s *Server) serveTCP(ln net.Listener) error {
	for {
		conn, err := ln.Accept()
		if err != nil {
			return err
		}
		go s.serveTCPConn(conn)
	}
}

// serveTCPConn answers length-prefixed queries on one connection. A
// forwarder may send several queries per connection and expects a reply for
// each; unanswerable input closes the connection so the client reconnects.
func (s *Server) serveTCPConn(conn net.Conn) {
	defer conn.Close()
	for {
		_ = conn.SetDeadline(time.Now().Add(30 * time.Second))
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			return
		}
		query := make([]byte, int(size[0])<<8|int(size[1]))
		if len(query) == 0 {
			return
		}
		if _, err := io.ReadFull(conn, query); err != nil {
			return
		}
		reply := s.respond(query)
		if reply == nil {
			return // malformed: drop the connection, the client retries
		}
		out := make([]byte, 2+len(reply))
		binary.BigEndian.PutUint16(out, uint16(len(reply)))
		copy(out[2:], reply)
		if _, err := conn.Write(out); err != nil {
			return
		}
	}
}

// respond turns one wire-format query into its reply, or returns nil when
// the input is not a query this server can answer.
func (s *Server) respond(query []byte) []byte {
	var msg dnsmessage.Message
	if err := msg.Unpack(query); err != nil {
		return nil
	}
	if msg.Response || len(msg.Questions) == 0 {
		return nil
	}
	q := msg.Questions[0]
	host := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
	// Refusals use NXDOMAIN: it fails fast and caches negatively, where
	// REFUSED makes stub resolvers retry first and surface a slow SERVFAIL.
	rcode := dnsmessage.RCodeSuccess
	if s.blocked(host) {
		rcode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{
		ID: msg.ID, Response: true, Authoritative: true, RCode: rcode,
	})
	// RFC 1035 requires the question echoed in the reply.
	if err := b.StartQuestions(); err != nil {
		return nil
	}
	if err := b.Question(q); err != nil {
		return nil
	}
	// The placeholder is returned for A questions only; AAAA (the sidecar
	// namespace has no IPv6 route) and anything else gets an empty
	// NoError so resolvers fall back instead of erroring.
	if rcode == dnsmessage.RCodeSuccess && q.Type == dnsmessage.TypeA && q.Class == dnsmessage.ClassINET {
		if err := b.StartAnswers(); err != nil {
			return nil
		}
		if err := b.AResource(dnsmessage.ResourceHeader{
			Name: q.Name, Class: dnsmessage.ClassINET, TTL: answerTTL,
		}, dnsmessage.AResource{A: Placeholder}); err != nil {
			return nil
		}
	}
	reply, err := b.Finish()
	if err != nil {
		return nil
	}
	return reply
}

func (s *Server) blocked(host string) bool {
	return s.Blocked != nil && s.Blocked(host)
}

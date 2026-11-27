package dnsserver

import (
	"encoding/binary"
	"io"
	"net"
	"testing"
	"time"

	"golang.org/x/net/dns/dnsmessage"
)

func query(t *testing.T, name string, qtype dnsmessage.Type) []byte {
	t.Helper()
	nm, err := dnsmessage.NewName(name)
	if err != nil {
		t.Fatal(err)
	}
	b := dnsmessage.NewBuilder(nil, dnsmessage.Header{ID: 7, RecursionDesired: true})
	if err := b.StartQuestions(); err != nil {
		t.Fatal(err)
	}
	if err := b.Question(dnsmessage.Question{Name: nm, Type: qtype, Class: dnsmessage.ClassINET}); err != nil {
		t.Fatal(err)
	}
	wire, err := b.Finish()
	if err != nil {
		t.Fatal(err)
	}
	return wire
}

func unpack(t *testing.T, wire []byte) dnsmessage.Message {
	t.Helper()
	var m dnsmessage.Message
	if err := m.Unpack(wire); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestAllowedAAnswersPlaceholder(t *testing.T) {
	s := &Server{}
	m := unpack(t, s.respond(query(t, "Example.COM.", dnsmessage.TypeA)))
	if !m.Header.Response || m.Header.ID != 7 {
		t.Fatal("response header not echoed")
	}
	if m.Header.RCode != dnsmessage.RCodeSuccess {
		t.Fatalf("rcode %v, want success", m.Header.RCode)
	}
	if len(m.Questions) != 1 || m.Questions[0].Type != dnsmessage.TypeA {
		t.Fatal("question not echoed")
	}
	if len(m.Answers) != 1 {
		t.Fatalf("got %d answers, want 1", len(m.Answers))
	}
	a, ok := m.Answers[0].Body.(*dnsmessage.AResource)
	if !ok {
		t.Fatalf("answer body %T, want AResource", m.Answers[0].Body)
	}
	if a.A != Placeholder {
		t.Fatalf("answer %v, want placeholder", a.A)
	}
	if m.Answers[0].Header.TTL != answerTTL {
		t.Fatalf("ttl %d, want %d", m.Answers[0].Header.TTL, answerTTL)
	}
}

func TestBlockedAFailsLookup(t *testing.T) {
	s := &Server{Blocked: func(host string) bool { return host == "denied.example" }}
	m := unpack(t, s.respond(query(t, "denied.example.", dnsmessage.TypeA)))
	if m.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("rcode %v, want NXDOMAIN", m.Header.RCode)
	}
	if len(m.Answers) != 0 {
		t.Fatal("blocked name must not be answered")
	}
}

func TestAAAAAndOtherTypesAnswerEmpty(t *testing.T) {
	s := &Server{}
	for _, qtype := range []dnsmessage.Type{dnsmessage.TypeAAAA, dnsmessage.TypeHTTPS, dnsmessage.TypeTXT} {
		m := unpack(t, s.respond(query(t, "allowed.example.", qtype)))
		if m.Header.RCode != dnsmessage.RCodeSuccess {
			t.Fatalf("type %v rcode %v, want success", qtype, m.Header.RCode)
		}
		if len(m.Answers) != 0 {
			t.Fatalf("type %v answered with %d records", qtype, len(m.Answers))
		}
	}
	// A blocked name is refused whatever the type.
	b := &Server{Blocked: func(string) bool { return true }}
	m := unpack(t, b.respond(query(t, "allowed.example.", dnsmessage.TypeAAAA)))
	if m.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("blocked AAAA rcode %v, want NXDOMAIN", m.Header.RCode)
	}
}

func TestRespondRejectsNonQueries(t *testing.T) {
	s := &Server{}
	if s.respond([]byte("not a dns message")) != nil {
		t.Fatal("garbage must be dropped")
	}
	// A response message (QR set) is not a query; answering it would be a
	// reflection loop.
	reply := s.respond(query(t, "x.example.", dnsmessage.TypeA))
	if s.respond(reply) != nil {
		t.Fatal("response messages must be dropped")
	}
}

// freePort reserves a TCP port and releases it so Serve can bind both
// transports on the same number.
func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := ln.Addr().String()
	ln.Close()
	return addr
}

func TestServeAnswersUDPAndTCP(t *testing.T) {
	addr := freePort(t)
	denied := map[string]bool{"denied.example": true}
	s := &Server{Blocked: func(host string) bool { return denied[host] }}
	errc := make(chan error, 1)
	go func() { errc <- s.Serve(addr) }()
	defer func() {
		select {
		case err := <-errc:
			t.Fatal(err)
		default:
		}
	}()

	// askOnce dials fresh and returns the parsed reply. It reports any
	// error so the retry loop can distinguish "server not up yet" from a
	// real failure.
	askOnce := func(network string) (dnsmessage.Message, error) {
		q := query(t, "Mixed.Case.Example.", dnsmessage.TypeA)
		conn, err := net.Dial(network, addr)
		if err != nil {
			return dnsmessage.Message{}, err
		}
		defer conn.Close()
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if network == "udp" {
			if _, err := conn.Write(q); err != nil {
				return dnsmessage.Message{}, err
			}
		} else {
			out := make([]byte, 2+len(q))
			binary.BigEndian.PutUint16(out, uint16(len(q)))
			copy(out[2:], q)
			if _, err := conn.Write(out); err != nil {
				return dnsmessage.Message{}, err
			}
		}
		buf := make([]byte, 65535)
		n, err := conn.Read(buf)
		if err != nil {
			return dnsmessage.Message{}, err
		}
		if network == "tcp" {
			size := int(buf[0])<<8 | int(buf[1])
			if size > n-2 {
				return dnsmessage.Message{}, io.ErrUnexpectedEOF
			}
			buf = buf[2 : 2+size]
		} else {
			buf = buf[:n]
		}
		return unpack(t, buf), nil
	}
	// The Serve goroutine may not have bound yet; retry instead of racing.
	ask := func(network string) dnsmessage.Message {
		t.Helper()
		var lastErr error
		for i := 0; i < 100; i++ {
			m, err := askOnce(network)
			if err == nil {
				return m
			}
			lastErr = err
			select {
			case err := <-errc:
				t.Fatalf("server exited: %v", err)
			default:
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatalf("no reply over %s: %v", network, lastErr)
		return dnsmessage.Message{}
	}

	m := ask("udp")
	if a, ok := m.Answers[0].Body.(*dnsmessage.AResource); !ok || a.A != Placeholder {
		t.Fatalf("udp answer %v", m.Answers)
	}
	// The blocked callback must see the canonicalized host, not the wire's
	// mixed case with trailing dot.
	denied["mixed.case.example"] = true
	m = ask("tcp")
	if m.Header.RCode != dnsmessage.RCodeNameError {
		t.Fatalf("denied host rcode %v, want NXDOMAIN", m.Header.RCode)
	}

	// TCP serves more than one query per connection.
	conn, err := net.Dial("tcp", addr)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
	for _, name := range []string{"one.example.", "two.example."} {
		q := query(t, name, dnsmessage.TypeA)
		out := make([]byte, 2+len(q))
		binary.BigEndian.PutUint16(out, uint16(len(q)))
		copy(out[2:], q)
		if _, err := conn.Write(out); err != nil {
			t.Fatal(err)
		}
		var size [2]byte
		if _, err := io.ReadFull(conn, size[:]); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, int(size[0])<<8|int(size[1]))
		if _, err := io.ReadFull(conn, reply); err != nil {
			t.Fatal(err)
		}
		m := unpack(t, reply)
		if m.Header.RCode != dnsmessage.RCodeSuccess || len(m.Answers) != 1 {
			t.Fatalf("pipelined query for %s got rcode %v, %d answers", name, m.Header.RCode, len(m.Answers))
		}
	}
}

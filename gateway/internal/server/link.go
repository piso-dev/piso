package server

import (
	"bufio"
	"context"
	"errors"
	"log"
	"net"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/diagnostics"
	"piso/gateway/internal/link"
	"piso/gateway/internal/telegram"
)

// initLink builds the link server once. It is called from New and lazily from
// the route, so a Server built directly in a test still serves the link.
func (s *Server) initLink() {
	s.linkOnce.Do(func() {
		s.Link = link.NewServer(link.Config{
			Authenticate: s.linkAuthenticate,
			CanDeliver:   s.liveSupervisor,
			Take:         s.linkTake,
			Ack:          s.linkAck,
			Subscribe:    s.Store.SubMailbox,
			ReadFile:     s.Store.ReadMailFile,
			Result:       s.linkResult,
			File:         s.linkFile,
			Logf: func(format string, args ...any) {
				s.Diagnostics.Info(diagnostics.SubsystemLink, "", format, args...)
				log.Printf(format, args...)
			},
		})
	})
}

// handleWorkerLink upgrades one worker HTTP request to the multiplexed link.
// It runs under WorkerHandler, so the remote-worker allowlist has already
// admitted the upgrade request. The link authenticates again in HELLO, which
// also covers the local hull, where identity is the source IP.
func (s *Server) handleWorkerLink(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "piso-link") {
		writeJSON(w, 400, map[string]string{"error": "upgrade required"})
		return
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		writeJSON(w, 500, map[string]string{"error": "no hijack"})
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	_, _ = bufrw.WriteString("HTTP/1.1 101 Switching Protocols\r\nUpgrade: piso-link\r\nConnection: Upgrade\r\n\r\n")
	if err := bufrw.Flush(); err != nil {
		conn.Close()
		return
	}
	s.initLink()
	s.Diagnostics.Info(diagnostics.SubsystemLink, "", "link upgrade from %s", r.RemoteAddr)
	s.Link.Serve(r.Context(), &bufferedConn{Conn: conn, r: bufrw.Reader})
}

// bufferedConn returns the bytes the HTTP server already buffered before the
// link frames start.
type bufferedConn struct {
	net.Conn
	r *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) {
	if c.r != nil && c.r.Buffered() > 0 {
		return c.r.Read(p)
	}
	return c.Conn.Read(p)
}

// linkAuthenticate validates HELLO. A token wins; otherwise the source IP must
// be a registered local worker, which is the local-hull case.
func (s *Server) linkAuthenticate(hello link.Hello, peer string) (string, error) {
	if tok := strings.TrimSpace(hello.Token); tok != "" {
		if rec, ok := s.Store.WorkerByTokenHash(hashWorkerToken(tok)); ok {
			return rec.Name, nil
		}
		return "", errors.New("bad worker token")
	}
	if rec, ok := s.Store.WorkerByIP(peer); ok && !rec.Remote {
		return rec.Name, nil
	}
	return "", errors.New("no token and unknown peer")
}

// containsChannel reports whether a link declared a channel in its HELLO.
func containsChannel(channels []string, want string) bool {
	for _, c := range channels {
		if c == want {
			return true
		}
	}
	return false
}

// linkTake hands out chat messages and this worker's nudges as one stream. Only
// a link that declared the telegram channel may drain the Telegram mailbox; a
// session-addressed link (for example whitenoise) must not steal chat messages.
func (s *Server) linkTake(worker string, channels []string, limit int) []link.Item {
	now := time.Now()
	// The link is the supervisor's poll. Record the same mailbox-readiness the
	// HTTP long-poll records, so the coordinator's lease health carries a
	// lastPoll and the panel reports connected instead of starting forever.
	// MarkSupervisorMailboxPoll is a no-op unless worker is the live supervisor.
	s.Store.MarkSupervisorMailboxPoll(worker, now)
	var out []link.Item
	if containsChannel(channels, "telegram") {
		for _, m := range s.Store.TakeMail(now, limit) {
			item := link.Item{ID: m.ID, Kind: "message", ChatID: m.ChatID, Text: m.Text}
			for _, f := range m.Files {
				item.Files = append(item.Files, link.FileRef{ID: f.ID, Name: f.Name, Kind: f.Kind, Size: f.Size})
			}
			out = append(out, item)
		}
	}
	if len(out) >= limit {
		return out
	}
	for _, n := range s.Store.TakeNudges(worker, channels, now, limit-len(out)) {
		out = append(out, link.Item{
			ID: n.ID, Kind: "nudge", Session: n.Session, Channel: n.Channel,
			Command: n.Kind, Text: n.Text,
		})
	}
	return out
}

// linkAck removes delivered items. Mail and nudge ids are distinct spaces and
// each store ignores unknown ids, so one call clears both.
func (s *Server) linkAck(ids []string) error {
	if len(ids) > 0 {
		s.Diagnostics.Info(diagnostics.SubsystemMailbox, "", "worker acked %d item(s): %s", len(ids), diagnosticIDs(ids))
	}
	if err := s.Store.AckMail(ids); err != nil {
		return err
	}
	return s.Store.AckNudges(ids)
}

// linkResult handles a control request the worker sends over the link. A
// request with an id gets an answer on the same stream.
func (s *Server) linkResult(worker string, r link.Result, reply func(any) error) error {
	if !s.liveSupervisor(worker) {
		return errors.New("not the supervisor")
	}
	if _, ok := s.Store.TelegramAllowed(r.ChatID); !ok {
		return errors.New("chat is not in the allow-list")
	}
	if s.Telegram == nil {
		return errors.New("no telegram bot is connected")
	}
	ctx, cancel := context.WithTimeout(context.Background(), telegramUploadTimeout)
	defer cancel()
	switch r.Kind {
	case "reply":
		if err := s.Telegram.SendText(ctx, r.ChatID, r.Text, r.ParseMode); err != nil {
			return err
		}
		s.Diagnostics.Info(diagnostics.SubsystemMailbox, worker, "reply sent to chat %d (%d bytes)", r.ChatID, len(r.Text))
		return nil
	case "status":
		id, err := s.Telegram.SendStatus(ctx, r.ChatID, r.Text, r.MessageID, r.ParseMode)
		if err != nil {
			return err
		}
		s.Diagnostics.Info(diagnostics.SubsystemMailbox, worker, "status line sent to chat %d (message %d)", r.ChatID, id)
		return reply(map[string]any{
			"id": r.ID, "kind": r.Kind,
			"data": map[string]any{"messageId": id},
		})
	}
	return nil
}

// linkFile sends one file the worker uploaded over the link.
func (s *Server) linkFile(worker string, ref link.FileRef, content []byte) error {
	if !s.liveSupervisor(worker) {
		return errors.New("not the supervisor")
	}
	if _, ok := s.Store.TelegramAllowed(ref.ChatID); !ok {
		return errors.New("chat is not in the allow-list")
	}
	if s.Telegram == nil {
		return errors.New("no telegram bot is connected")
	}
	name := ref.Name
	if name == "" {
		name = "file"
	}
	kind := telegramFileKind(ref.Kind, name)
	ctx, cancel := context.WithTimeout(context.Background(), telegramUploadTimeout)
	defer cancel()
	var err error
	switch kind {
	case "photo":
		err = s.Telegram.SendPhoto(ctx, ref.ChatID, name, content, "", "HTML")
	case "video":
		err = s.Telegram.SendVideo(ctx, ref.ChatID, name, content, "", "HTML")
	default:
		err = s.Telegram.SendDocument(ctx, ref.ChatID, name, content, "", "HTML")
	}
	if err != nil {
		s.Diagnostics.Error(diagnostics.SubsystemFile, worker, "link upload %s to chat %d failed: %s", name, ref.ChatID, telegram.ClientMessage(err))
		return err
	}
	s.Diagnostics.Info(diagnostics.SubsystemFile, worker, "link upload %s to chat %d sent (%d bytes, %s)", name, ref.ChatID, len(content), kind)
	return nil
}

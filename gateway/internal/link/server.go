package link

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"sync"
	"time"
)

const (
	// handshakeTimeout bounds HELLO and WELCOME, so a silent peer cannot pin a
	// connection.
	handshakeTimeout = 10 * time.Second
	// writeTimeout bounds one frame write.
	writeTimeout = 30 * time.Second
	// dispatchInterval is how often the dispatcher checks the queue even with
	// no wake signal, a backstop for a missed signal.
	dispatchInterval = 5 * time.Second
	// maxFileSize bounds one upload from the worker, matching the mailbox cap.
	maxFileSize = 20 << 20
	// takeLimit bounds one hand-out, so one push cannot flood the link.
	takeLimit = 20
	// keepaliveInterval is how often the gateway pings an idle link.
	keepaliveInterval = 30 * time.Second
	// readIdleTimeout drops a link that has answered nothing for this long,
	// so a dead peer cannot keep work marked delivered.
	readIdleTimeout = 3 * keepaliveInterval
	// sendQueueDepth bounds the per-connection outbound queue. A slow Telegram
	// call must never block the frame reader, so replies, status edits and file
	// uploads run on a worker goroutine behind this queue.
	sendQueueDepth = 64
)

// Hello is the first frame a worker sends. The token is validated by
// Authenticate, never trusted here.
type Hello struct {
	Worker   string   `json:"worker"`
	Slug     string   `json:"slug"`
	Token    string   `json:"token"`
	Version  int      `json:"version,omitempty"`
	Channels []string `json:"channels,omitempty"`
}

// FileRef names one attachment. The bytes travel on a stream. ChatID is set on
// an upload from the worker, so the gateway knows where to send it.
type FileRef struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Kind   string `json:"kind"`
	Size   int64  `json:"size,omitempty"`
	ChatID int64  `json:"chatId,omitempty"`
}

// Item is one unit of work pushed to the worker: a chat message, or a
// session-addressed nudge. Kind is "message" or "nudge".
type Item struct {
	ID     string    `json:"id"`
	Kind   string    `json:"kind"`
	ChatID int64     `json:"chatId,omitempty"`
	Text   string    `json:"text,omitempty"`
	Files  []FileRef `json:"files,omitempty"`
	// Nudge fields.
	Session string `json:"session,omitempty"`
	Channel string `json:"channel,omitempty"`
	Command string `json:"command,omitempty"`
}

// Result is a control request from the worker. ID correlates a request that
// expects an answer; the gateway echoes it in its reply.
type Result struct {
	Kind      string          `json:"kind"`
	ID        string          `json:"id,omitempty"`
	ChatID    int64           `json:"chatId,omitempty"`
	MessageID int64           `json:"messageId,omitempty"`
	Text      string          `json:"text,omitempty"`
	ParseMode string          `json:"parseMode,omitempty"`
	Data      json.RawMessage `json:"data,omitempty"`
}

// Config wires the link server to the gateway.
type Config struct {
	// Authenticate validates HELLO and returns the worker name. peer is the
	// connection's remote host, for the local-hull source-IP identity.
	Authenticate func(hello Hello, peer string) (string, error)
	// CanDeliver reports whether this worker may drain the queue now (the live
	// supervisor). Nil means always.
	CanDeliver func(worker string) bool
	// Take hands out up to limit pending items for worker.
	Take func(worker string, channels []string, limit int) []Item
	// Ack removes delivered items by id. Unknown ids are ignored.
	Ack func(ids []string) error
	// Subscribe fires when new work arrives.
	Subscribe func() <-chan struct{}
	// ReadFile returns the bytes of a mailbox attachment, so the dispatcher can
	// stream it before the work item.
	ReadFile func(id string) ([]byte, error)
	// Result handles a control request from the worker. reply writes an answer
	// back on the same stream for a request that expects one.
	Result func(worker string, r Result, reply func(v any) error) error
	// File receives a complete upload from the worker.
	File func(worker string, ref FileRef, content []byte) error
	// Logf, when set, receives lifecycle lines.
	Logf func(format string, args ...any)
}

// Server accepts links and routes work and files over them.
type Server struct {
	cfg Config
	mu  sync.Mutex
	// links maps a worker name to its live connection. A new link replaces an
	// old one: the queues are durable, so the replacement drains what the old
	// one left unacked.
	links map[string]*conn
}

// NewServer returns a link server over cfg.
func NewServer(cfg Config) *Server {
	return &Server{cfg: cfg, links: map[string]*conn{}}
}

func (s *Server) logf(format string, args ...any) {
	if s.cfg.Logf != nil {
		s.cfg.Logf(format, args...)
		return
	}
	log.Printf(format, args...)
}

// Serve runs one accepted link until it closes or ctx ends.
func (s *Server) Serve(ctx context.Context, raw net.Conn) {
	c := &conn{srv: s, raw: raw, inflight: map[string]Item{}, done: make(chan struct{}), jobs: make(chan func(), sendQueueDepth)}
	defer c.close()

	_ = raw.SetReadDeadline(time.Now().Add(handshakeTimeout))
	helloFrame, err := ReadFrame(raw)
	if err != nil {
		s.logf("link: read hello: %v", err)
		return
	}
	if helloFrame.Type != TypeHello {
		s.logf("link: first frame was %s, want HELLO", helloFrame.Type)
		c.sendError(0, "expected HELLO")
		return
	}
	var hello Hello
	if err := helloFrame.Decode(&hello); err != nil {
		s.logf("link: bad hello: %v", err)
		c.sendError(0, "bad HELLO")
		return
	}
	worker, err := s.cfg.Authenticate(hello, peerHost(raw.RemoteAddr()))
	if err != nil || worker == "" {
		s.logf("link: rejected worker %q: %v", hello.Worker, err)
		c.sendError(0, "unauthorized")
		return
	}
	c.worker = worker
	c.channels = hello.Channels
	welcome, _ := JSONFrame(TypeWelcome, 0, 0, map[string]any{"worker": worker, "version": Version})
	if err := c.writeFrame(welcome); err != nil {
		s.logf("link: write welcome: %v", err)
		return
	}
	_ = raw.SetReadDeadline(time.Time{})

	s.register(c)
	defer s.unregister(c)
	s.logf("link: worker %s connected", worker)

	dispatchCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	go c.dispatch(dispatchCtx)
	go c.keepalive(dispatchCtx)
	go c.workerLoop(dispatchCtx)
	c.readLoop()
	s.logf("link: worker %s disconnected", worker)
}

func peerHost(addr net.Addr) string {
	if addr == nil {
		return ""
	}
	host, _, err := net.SplitHostPort(addr.String())
	if err != nil {
		return addr.String()
	}
	return host
}

func (s *Server) register(c *conn) {
	s.mu.Lock()
	old := s.links[c.worker]
	s.links[c.worker] = c
	s.mu.Unlock()
	if old != nil && old != c {
		old.close()
	}
}

func (s *Server) unregister(c *conn) {
	s.mu.Lock()
	if s.links[c.worker] == c {
		delete(s.links, c.worker)
	}
	s.mu.Unlock()
}

// SendFile streams one file to a connected worker. It returns false when the
// worker has no live link.
func (s *Server) SendFile(worker string, ref FileRef, content []byte) bool {
	s.mu.Lock()
	c := s.links[worker]
	s.mu.Unlock()
	if c == nil {
		return false
	}
	return c.sendFile(ref, content)
}

// Connected reports whether a worker has a live link.
func (s *Server) Connected(worker string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.links[worker] != nil
}

// conn is one live worker link.
type conn struct {
	srv      *Server
	raw      net.Conn
	worker   string
	channels []string

	writeMu  sync.Mutex
	mu       sync.Mutex
	inflight map[string]Item
	streams  map[uint32]*incoming
	nextID   uint32

	closeOnce sync.Once
	done      chan struct{}

	// jobs holds outbound work (a reply, a status edit, a file upload) so the
	// read loop only decodes frames. One worker goroutine drains it in order.
	jobs chan func()
}

type incoming struct {
	ref  FileRef
	buf  bytes.Buffer
	over bool
}

func (c *conn) close() {
	c.closeOnce.Do(func() {
		close(c.done)
		_ = c.raw.Close()
	})
}

// enqueue hands one outbound job to the connection worker so Telegram calls
// never run on the read loop. The queue is bounded: a full queue drops the job
// and logs, because the reader must keep answering ACKs and pings.
func (c *conn) enqueue(job func()) {
	select {
	case c.jobs <- job:
	default:
		c.srv.logf("link: outbound queue full for %s; dropping one job", c.worker)
	}
}

// workerLoop runs outbound jobs in order. It is the only place a Telegram reply,
// status edit, or file upload for this connection runs, so `Result` and `File`
// must not be called from the read loop.
func (c *conn) workerLoop(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case job := <-c.jobs:
			job()
		}
	}
}

func (c *conn) writeFrame(f Frame) error {
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_ = c.raw.SetWriteDeadline(time.Now().Add(writeTimeout))
	err := WriteFrame(c.raw, f)
	_ = c.raw.SetWriteDeadline(time.Time{})
	return err
}

func (c *conn) sendJSON(t Type, flags uint8, stream uint32, v any) error {
	f, err := JSONFrame(t, flags, stream, v)
	if err != nil {
		return err
	}
	return c.writeFrame(f)
}

func (c *conn) sendError(stream uint32, msg string) {
	_ = c.sendJSON(TypeError, 0, stream, map[string]string{"error": msg})
}

func (c *conn) dispatch(ctx context.Context) {
	ticker := time.NewTicker(dispatchInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
		case <-c.subscribe():
		}
		c.pushPending()
	}
}

func (c *conn) subscribe() <-chan struct{} {
	if c.srv.cfg.Subscribe == nil {
		return nil
	}
	return c.srv.cfg.Subscribe()
}

func (c *conn) pushPending() {
	if c.srv.cfg.Take == nil {
		return
	}
	if c.srv.cfg.CanDeliver != nil && !c.srv.cfg.CanDeliver(c.worker) {
		return
	}
	items := c.srv.cfg.Take(c.worker, c.channels, takeLimit)
	for _, item := range items {
		if item.ID == "" {
			continue
		}
		c.mu.Lock()
		_, already := c.inflight[item.ID]
		if !already {
			c.inflight[item.ID] = item
		}
		c.mu.Unlock()
		if already {
			continue
		}
		c.srv.logf("link: work %s (%s) to %s", item.ID, item.Kind, c.worker)
		if !c.streamFiles(item) {
			c.close()
			return
		}
		if err := c.sendJSON(TypeWork, 0, 0, item); err != nil {
			c.close()
			return
		}
	}
}

// streamFiles sends each attachment before its work item, so the worker has the
// bytes staged when the item arrives.
func (c *conn) streamFiles(item Item) bool {
	if c.srv.cfg.ReadFile == nil {
		return true
	}
	for _, ref := range item.Files {
		content, err := c.srv.cfg.ReadFile(ref.ID)
		if err != nil {
			c.srv.logf("link: read file %s: %v", ref.ID, err)
			continue
		}
		if !c.sendFile(ref, content) {
			return false
		}
	}
	return true
}

func (c *conn) keepalive(ctx context.Context) {
	ticker := time.NewTicker(keepaliveInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-c.done:
			return
		case <-ticker.C:
			if err := c.writeFrame(Frame{Type: TypePing}); err != nil {
				c.close()
				return
			}
		}
	}
}

func (c *conn) readLoop() {
	for {
		_ = c.raw.SetReadDeadline(time.Now().Add(readIdleTimeout))
		f, err := ReadFrame(c.raw)
		if err != nil {
			return
		}
		_ = c.raw.SetReadDeadline(time.Time{})
		switch f.Type {
		case TypeAck:
			var in struct {
				IDs []string `json:"ids"`
			}
			if err := f.Decode(&in); err == nil {
				c.ack(in.IDs)
			}
		case TypeResult:
			var r Result
			if err := f.Decode(&r); err == nil && c.srv.cfg.Result != nil {
				stream := f.Stream
				c.enqueue(func() {
					reply := func(v any) error { return c.sendJSON(TypeResult, FlagFinal, stream, v) }
					if err := c.srv.cfg.Result(c.worker, r, reply); err != nil {
						c.srv.logf("link: result from %s: %v", c.worker, err)
						if r.ID != "" {
							_ = reply(map[string]any{"id": r.ID, "kind": r.Kind, "error": err.Error()})
						}
					}
				})
			}
		case TypeStreamBegin:
			c.streamBegin(f)
		case TypeStreamData:
			c.streamData(f)
		case TypeStreamEnd:
			c.streamEnd(f)
		case TypeStreamReset:
			c.mu.Lock()
			delete(c.streams, f.Stream)
			c.mu.Unlock()
		case TypePing:
			_ = c.writeFrame(Frame{Type: TypePong, Stream: f.Stream})
		case TypeGoAway:
			return
		}
	}
}

func (c *conn) ack(ids []string) {
	if len(ids) == 0 {
		return
	}
	c.mu.Lock()
	for _, id := range ids {
		delete(c.inflight, id)
	}
	c.mu.Unlock()
	if c.srv.cfg.Ack != nil {
		if err := c.srv.cfg.Ack(ids); err != nil {
			c.srv.logf("link: ack from %s: %v", c.worker, err)
		}
	}
}

func (c *conn) streamBegin(f Frame) {
	var ref FileRef
	_ = f.Decode(&ref)
	c.mu.Lock()
	if c.streams == nil {
		c.streams = map[uint32]*incoming{}
	}
	c.streams[f.Stream] = &incoming{ref: ref}
	c.mu.Unlock()
}

func (c *conn) streamData(f Frame) {
	c.mu.Lock()
	in := c.streams[f.Stream]
	if in == nil {
		c.mu.Unlock()
		return
	}
	if in.over || in.buf.Len()+len(f.Payload) > maxFileSize {
		in.over = true
		c.mu.Unlock()
		return
	}
	in.buf.Write(f.Payload)
	c.mu.Unlock()
}

func (c *conn) streamEnd(f Frame) {
	c.mu.Lock()
	in := c.streams[f.Stream]
	delete(c.streams, f.Stream)
	c.mu.Unlock()
	if in == nil {
		return
	}
	if in.over {
		c.srv.logf("link: file from %s over %d bytes, dropped", c.worker, maxFileSize)
		return
	}
	if c.srv.cfg.File != nil {
		// The upload calls Telegram, so it runs on the worker, not the read loop.
		// Copy the bytes: the incoming buffer is dropped once this returns.
		ref, content := in.ref, append([]byte(nil), in.buf.Bytes()...)
		c.enqueue(func() {
			if err := c.srv.cfg.File(c.worker, ref, content); err != nil {
				c.srv.logf("link: file from %s: %v", c.worker, err)
			}
		})
	}
}

func (c *conn) sendFile(ref FileRef, content []byte) bool {
	c.mu.Lock()
	c.nextID++
	stream := c.nextID
	c.mu.Unlock()
	if err := c.sendJSON(TypeStreamBegin, FlagFromGateway, stream, ref); err != nil {
		c.close()
		return false
	}
	for off := 0; off < len(content); off += StreamChunk {
		end := off + StreamChunk
		if end > len(content) {
			end = len(content)
		}
		if err := c.writeFrame(Frame{Type: TypeStreamData, Flags: FlagFromGateway, Stream: stream, Payload: content[off:end]}); err != nil {
			c.close()
			return false
		}
	}
	if err := c.writeFrame(Frame{Type: TypeStreamEnd, Flags: FlagFromGateway | FlagFinal, Stream: stream}); err != nil {
		c.close()
		return false
	}
	return true
}

var errNotConnected = errors.New("link: worker not connected")

// ReadFile reads one file stream from a raw link connection. It is a helper
// for tests; the gateway side uses the callbacks in Config.
func ReadFile(r io.Reader) (FileRef, []byte, error) {
	var ref FileRef
	var buf bytes.Buffer
	for {
		f, err := ReadFrame(r)
		if err != nil {
			return FileRef{}, nil, err
		}
		switch f.Type {
		case TypeStreamBegin:
			if err := f.Decode(&ref); err != nil {
				return FileRef{}, nil, err
			}
		case TypeStreamData:
			buf.Write(f.Payload)
		case TypeStreamEnd:
			return ref, buf.Bytes(), nil
		case TypeStreamReset:
			return FileRef{}, nil, errors.New("link: stream reset")
		}
	}
}

// Dial connects to a link address and sends HELLO. It is used by tests and by
// a gateway that dials another gateway; workers use piso_link.py.
func Dial(ctx context.Context, addr string, hello Hello) (net.Conn, error) {
	d := net.Dialer{}
	raw, err := d.DialContext(ctx, "tcp", addr)
	if err != nil {
		return nil, err
	}
	f, err := JSONFrame(TypeHello, 0, 0, hello)
	if err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetWriteDeadline(time.Now().Add(handshakeTimeout))
	if err := WriteFrame(raw, f); err != nil {
		raw.Close()
		return nil, err
	}
	_ = raw.SetWriteDeadline(time.Time{})
	_ = raw.SetReadDeadline(time.Now().Add(handshakeTimeout))
	resp, err := ReadFrame(raw)
	_ = raw.SetReadDeadline(time.Time{})
	if err != nil {
		raw.Close()
		return nil, err
	}
	if resp.Type != TypeWelcome {
		raw.Close()
		return nil, fmt.Errorf("link: expected WELCOME, got %s", resp.Type)
	}
	return raw, nil
}

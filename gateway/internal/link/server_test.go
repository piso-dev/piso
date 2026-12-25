package link

import (
	"context"
	"net"
	"sync"
	"testing"
	"time"
)

type fakeQueue struct {
	mu    sync.Mutex
	items []Item
	acked []string
	wake  chan struct{}
}

func newFakeQueue(items ...Item) *fakeQueue {
	return &fakeQueue{items: items, wake: make(chan struct{}, 1)}
}

func (q *fakeQueue) take(limit int) []Item {
	q.mu.Lock()
	defer q.mu.Unlock()
	out := q.items
	q.items = nil
	return out
}

func (q *fakeQueue) ack(ids []string) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.acked = append(q.acked, ids...)
	return nil
}

func (q *fakeQueue) subscribe() <-chan struct{} { return q.wake }

func (q *fakeQueue) signal() {
	select {
	case q.wake <- struct{}{}:
	default:
	}
}

func (q *fakeQueue) ackedIDs() []string {
	q.mu.Lock()
	defer q.mu.Unlock()
	return append([]string(nil), q.acked...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

func newTestServer(q *fakeQueue, files *sync.Map) *Server {
	return NewServer(Config{
		Authenticate: func(h Hello, _ string) (string, error) {
			if h.Token != "tok" {
				return "", context.Canceled
			}
			return h.Worker, nil
		},
		Take:      func(_ string, _ []string, limit int) []Item { return q.take(limit) },
		Ack:       q.ack,
		Subscribe: q.subscribe,
		File: func(worker string, ref FileRef, content []byte) error {
			if files != nil {
				files.Store(ref.ID, append([]byte(nil), content...))
			}
			return nil
		},
		Logf: func(string, ...any) {},
	})
}

func TestLinkPushesWorkAndAcceptsAck(t *testing.T) {
	q := newFakeQueue(Item{ID: "m1", Kind: "message", ChatID: 9, Text: "hi"})
	srv := newTestServer(q, nil)
	srvSide, clientSide := net.Pipe()
	defer clientSide.Close()
	go srv.Serve(context.Background(), srvSide)

	if err := WriteFrame(clientSide, mustJSON(t, TypeHello, Hello{Worker: "w", Token: "tok"})); err != nil {
		t.Fatal(err)
	}
	resp, err := ReadFrame(clientSide)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != TypeWelcome {
		t.Fatalf("got %s want WELCOME", resp.Type)
	}
	q.signal()

	work, err := ReadFrame(clientSide)
	if err != nil {
		t.Fatal(err)
	}
	if work.Type != TypeWork {
		t.Fatalf("got %s want WORK", work.Type)
	}
	var item Item
	if err := work.Decode(&item); err != nil {
		t.Fatal(err)
	}
	if item.ID != "m1" || item.Text != "hi" {
		t.Fatalf("got %+v", item)
	}
	if err := WriteFrame(clientSide, mustJSON(t, TypeAck, map[string]any{"ids": []string{"m1"}})); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "ack", func() bool { return len(q.ackedIDs()) == 1 })
}

func TestLinkRejectsBadToken(t *testing.T) {
	q := newFakeQueue()
	srv := newTestServer(q, nil)
	srvSide, clientSide := net.Pipe()
	defer clientSide.Close()
	go srv.Serve(context.Background(), srvSide)

	_ = WriteFrame(clientSide, mustJSON(t, TypeHello, Hello{Worker: "w", Token: "wrong"}))
	resp, err := ReadFrame(clientSide)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != TypeError {
		t.Fatalf("got %s want ERROR", resp.Type)
	}
}

func TestLinkReceivesFileStream(t *testing.T) {
	q := newFakeQueue()
	files := &sync.Map{}
	srv := newTestServer(q, files)
	srvSide, clientSide := net.Pipe()
	defer clientSide.Close()
	go srv.Serve(context.Background(), srvSide)

	_ = WriteFrame(clientSide, mustJSON(t, TypeHello, Hello{Worker: "w", Token: "tok"}))
	if resp, _ := ReadFrame(clientSide); resp.Type != TypeWelcome {
		t.Fatalf("got %s", resp.Type)
	}
	_ = WriteFrame(clientSide, mustJSON(t, TypeStreamBegin, FileRef{ID: "f1", Name: "a.bin"}))
	_ = WriteFrame(clientSide, Frame{Type: TypeStreamData, Payload: []byte("hello ")})
	_ = WriteFrame(clientSide, Frame{Type: TypeStreamData, Payload: []byte("file")})
	_ = WriteFrame(clientSide, Frame{Type: TypeStreamEnd})
	waitFor(t, "file", func() bool {
		v, ok := files.Load("f1")
		return ok && string(v.([]byte)) == "hello file"
	})
}

func TestLinkAnswersPing(t *testing.T) {
	q := newFakeQueue()
	srv := newTestServer(q, nil)
	srvSide, clientSide := net.Pipe()
	defer clientSide.Close()
	go srv.Serve(context.Background(), srvSide)

	_ = WriteFrame(clientSide, mustJSON(t, TypeHello, Hello{Worker: "w", Token: "tok"}))
	if resp, _ := ReadFrame(clientSide); resp.Type != TypeWelcome {
		t.Fatalf("got %s", resp.Type)
	}
	_ = WriteFrame(clientSide, Frame{Type: TypePing, Stream: 5})
	resp, err := ReadFrame(clientSide)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != TypePong || resp.Stream != 5 {
		t.Fatalf("got %s stream=%d want PONG stream=5", resp.Type, resp.Stream)
	}
}

// A slow outbound handler must not block the frame reader. Telegram sends run
// on the connection worker, so ACKs and pings keep flowing while a send is in
// flight. Without the worker, a 10-minute Telegram timeout would freeze ACKs.
func TestSlowResultDoesNotBlockReadLoop(t *testing.T) {
	q := newFakeQueue()
	srv := newTestServer(q, nil)
	started := make(chan struct{})
	release := make(chan struct{})
	srv.cfg.Result = func(_ string, _ Result, _ func(any) error) error {
		close(started)
		<-release
		return nil
	}
	srvSide, clientSide := net.Pipe()
	defer clientSide.Close()
	go srv.Serve(context.Background(), srvSide)

	_ = WriteFrame(clientSide, mustJSON(t, TypeHello, Hello{Worker: "w", Token: "tok"}))
	if resp, _ := ReadFrame(clientSide); resp.Type != TypeWelcome {
		t.Fatalf("got %s", resp.Type)
	}
	_ = WriteFrame(clientSide, mustJSON(t, TypeResult, Result{Kind: "reply", ChatID: 9, Text: "hi"}))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("result handler never ran")
	}

	_ = WriteFrame(clientSide, Frame{Type: TypePing, Stream: 7})
	_ = clientSide.SetReadDeadline(time.Now().Add(2 * time.Second))
	resp, err := ReadFrame(clientSide)
	if err != nil {
		t.Fatalf("read loop blocked on a slow result: %v", err)
	}
	if resp.Type != TypePong {
		t.Fatalf("got %s want PONG", resp.Type)
	}
	close(release)
}

func mustJSON(t *testing.T, typ Type, v any) Frame {
	t.Helper()
	f, err := JSONFrame(typ, 0, 0, v)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

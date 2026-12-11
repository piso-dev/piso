package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/store"
)

const nudgeWorker = "piso-worker-ship"

func registerNudgeWorker(t *testing.T, s *Server, name string) {
	t.Helper()
	if _, err := s.Store.UpsertWorker(store.WorkerRec{Name: name, Slug: "ship"}); err != nil {
		t.Fatal(err)
	}
}

// The gateway derives the channel from the session namespace: a caller names a
// session, never a queue.
func TestNudgeDerivesChannelFromSessionPrefix(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	cases := map[string]string{
		"tg-9":         "telegram",
		"wn-0123abcd":  "whitenoise",
		"ctl-operator": "ctl",
	}
	for session, want := range cases {
		id, err := s.Nudge(NudgeRequest{
			Worker: nudgeWorker, Session: session, Text: "continue", Key: "k-" + session,
		})
		if err != nil {
			t.Fatalf("%s: %v", session, err)
		}
		if id == "" {
			t.Fatalf("%s: empty delivery id", session)
		}
		found := false
		for _, n := range s.Store.Nudges(nudgeWorker) {
			if n.ID == id {
				found = true
				if n.Channel != want {
					t.Fatalf("%s: channel %q, want %q", session, n.Channel, want)
				}
				if n.Kind != "prompt" {
					t.Fatalf("%s: default kind %q", session, n.Kind)
				}
			}
		}
		if !found {
			t.Fatalf("%s: delivery %s not queued", session, id)
		}
	}
}

func TestNudgeRefusesUnaddressableRequests(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	for name, req := range map[string]NudgeRequest{
		"unknown worker": {Worker: "piso-worker-nobody", Session: "tg-9", Text: "x", Key: "k"},
		"no worker":      {Session: "tg-9", Text: "x", Key: "k"},
		"no session":     {Worker: nudgeWorker, Text: "x", Key: "k"},
		"unknown prefix": {Worker: nudgeWorker, Session: "chat-9", Text: "x", Key: "k"},
		"unsafe session": {Worker: nudgeWorker, Session: "tg-9/../x", Text: "x", Key: "k"},
		"no text":        {Worker: nudgeWorker, Session: "tg-9", Key: "k"},
		"unknown kind":   {Worker: nudgeWorker, Session: "tg-9", Text: "x", Kind: "shout", Key: "k"},
		"no key":         {Worker: nudgeWorker, Session: "tg-9", Text: "x"},
	} {
		if _, err := s.Nudge(req); err == nil {
			t.Fatalf("%s: expected a refusal", name)
		}
	}
	if got := s.Store.Nudges(nudgeWorker); len(got) != 0 {
		t.Fatalf("a refused nudge must not be queued: %+v", got)
	}
}

// The gateway function is the idempotent entry point: a caller may retry, and
// two calls with one key wake the session once.
func TestNudgeIsIdempotentByKey(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	first, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "one", Key: "plan:p1:complete"})
	if err != nil {
		t.Fatal(err)
	}
	second, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "two", Key: "plan:p1:complete"})
	if err != nil {
		t.Fatal(err)
	}
	if first != second {
		t.Fatalf("repeat returned a new delivery: %s then %s", first, second)
	}
	queued := s.Store.Nudges(nudgeWorker)
	if len(queued) != 1 || queued[0].Text != "one" {
		t.Fatalf("queue %+v", queued)
	}
}

// A nudge is not a chat: the drain route must work with no supervisor lease.
func TestNudgesAreNotGatedOnTheSupervisor(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	if _, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "continue", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/nudges?worker="+nudgeWorker+"&wait=1", nil)
	if w.Code != 200 {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}
	var out struct {
		Nudges []store.Nudge `json:"nudges"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Nudges) != 1 || out.Nudges[0].Text != "continue" {
		t.Fatalf("nudges %+v", out.Nudges)
	}
}

func TestNudgesLongPollWakesOnEnqueue(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	req := httptest.NewRequest("GET", "/api/v1/worker/nudges?worker="+nudgeWorker+"&wait=5", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.WorkerHandler().ServeHTTP(rec, req)
	}()
	time.Sleep(50 * time.Millisecond)
	if _, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "wake up", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("long poll did not wake on enqueue")
	}
	if !strings.Contains(rec.Body.String(), "wake up") {
		t.Fatalf("body %s", rec.Body.String())
	}
}

func TestNudgesLongPollFiltersChannels(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	if _, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "chat", Key: "k1"}); err != nil {
		t.Fatal(err)
	}
	// The White Noise process asks only for its own channel; the Telegram nudge
	// must stay pending rather than be handed to it.
	w := doJSON(t, s.WorkerHandler(), "GET",
		"/api/v1/worker/nudges?worker="+nudgeWorker+"&channel=whitenoise&wait=1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"nudges":[]`) {
		t.Fatalf("whitenoise poll %d %s", w.Code, w.Body.String())
	}
	if len(s.Store.Nudges(nudgeWorker)) != 1 {
		t.Fatal("the wrong channel must not remove or take the nudge")
	}
}

func TestNudgeAckRemovesDelivered(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	if _, err := s.Nudge(NudgeRequest{Worker: nudgeWorker, Session: "tg-9", Text: "continue", Key: "k"}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/nudges?worker="+nudgeWorker+"&wait=1", nil)
	var out struct {
		Nudges []store.Nudge `json:"nudges"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Nudges) != 1 {
		t.Fatalf("take %s", w.Body.String())
	}
	ack := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/nudges/ack",
		map[string]any{"worker": nudgeWorker, "ids": []string{out.Nudges[0].ID}})
	if ack.Code != 200 {
		t.Fatalf("ack %d %s", ack.Code, ack.Body.String())
	}
	if len(s.Store.Nudges(nudgeWorker)) != 0 {
		t.Fatalf("queue not empty: %+v", s.Store.Nudges(nudgeWorker))
	}
}

func TestNudgesRejectUnknownChannelAndWorker(t *testing.T) {
	s := testServer(t)
	registerNudgeWorker(t, s, nudgeWorker)
	bad := doJSON(t, s.WorkerHandler(), "GET",
		"/api/v1/worker/nudges?worker="+nudgeWorker+"&channel=email&wait=1", nil)
	if bad.Code != 400 {
		t.Fatalf("want 400, got %d %s", bad.Code, bad.Body.String())
	}
	noWorker := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/nudges?wait=1", nil)
	if noWorker.Code != 400 {
		t.Fatalf("want 400, got %d %s", noWorker.Code, noWorker.Body.String())
	}
}

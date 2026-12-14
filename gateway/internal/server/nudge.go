package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"time"

	"piso/gateway/internal/store"
)

// Session-addressed delivery. A nudge is a message for one pi session on one
// worker, not for a chat. The Telegram mailbox can only reach a chat because a
// chat is what a reply can be sent to; a plan completion or any other gateway
// event has no chat to answer into, so it needs to name the session that must
// continue instead.
//
// A caller uses Server.Nudge. The plan runner is one: a step that fails
// terminally nudges the plan's session, both from the background runner and
// from a manual step run.

const (
	// nudgeWaitMax bounds one long-poll. It matches the mailbox window: a worker
	// reconnects immediately after an empty poll, so the chat feels instant
	// without any intermediary holding a connection too long.
	nudgeWaitMax = 30
	// nudgeTakeMax bounds one hand-out, so a worker restart cannot be handed a
	// hundred sessions in one response.
	nudgeTakeMax = 20
)

// nudgeSessionRe is the shape of a pi session id. Pi itself accepts a wider
// set, but a gateway-addressable session must be safe in a URL, a log line and
// state.json, and it must carry a known channel prefix.
var nudgeSessionRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

// nudgeKinds is the pi RPC command vocabulary a nudge may ask for. "steer"
// means "join the running turn"; an idle session treats it as a prompt.
var nudgeKinds = map[string]bool{"prompt": true, "steer": true, "abort": true, "new": true}

// nudgeChannel maps a session namespace onto the worker process that owns it.
// A worker runs one poll loop per channel, and a name it does not recognise
// would be delivered to nobody, so an unknown prefix is refused here instead of
// sitting undelivered in the queue.
func nudgeChannel(session string) (string, error) {
	switch {
	case strings.HasPrefix(session, "tg-"):
		return "telegram", nil
	case strings.HasPrefix(session, "wn-"):
		return "whitenoise", nil
	case strings.HasPrefix(session, "ctl-"):
		return "ctl", nil
	}
	return "", fmt.Errorf("session %q has no known channel prefix (tg-, wn-, ctl-)", session)
}

// NudgeRequest is one message for one session. Key is the caller's idempotency
// key: the same key on the same worker returns the first delivery instead of
// queueing a second one, so a reconciling caller may call this on every pass.
type NudgeRequest struct {
	Worker  string
	Session string
	Kind    string
	Text    string
	Key     string
}

// Nudge queues one message for one pi session on one worker and returns the
// delivery id. It is the gateway's single generic entry point for waking an
// agent: the caller supplies the address and the text, and this decides the
// channel and enforces the queue rules.
func (s *Server) Nudge(req NudgeRequest) (string, error) {
	req.Worker = strings.TrimSpace(req.Worker)
	req.Session = strings.TrimSpace(req.Session)
	req.Kind = strings.TrimSpace(req.Kind)
	req.Text = strings.TrimSpace(req.Text)
	req.Key = strings.TrimSpace(req.Key)
	if !workerNameRe.MatchString(req.Worker) {
		return "", fmt.Errorf("worker name is required")
	}
	if _, ok := s.Store.WorkerByName(req.Worker); !ok {
		return "", fmt.Errorf("worker %s is not registered", req.Worker)
	}
	if !nudgeSessionRe.MatchString(req.Session) {
		return "", fmt.Errorf("session is required and must be a pi session id")
	}
	if req.Kind == "" {
		req.Kind = "prompt"
	}
	if !nudgeKinds[req.Kind] {
		return "", fmt.Errorf("kind must be prompt, steer, abort or new")
	}
	if req.Text == "" {
		return "", fmt.Errorf("text is required")
	}
	channel, err := nudgeChannel(req.Session)
	if err != nil {
		return "", err
	}
	rec, _, err := s.Store.EnqueueNudge(store.Nudge{
		Key: req.Key, Worker: req.Worker, Session: req.Session,
		Channel: channel, Kind: req.Kind, Text: req.Text,
	})
	if err != nil {
		return "", err
	}
	return rec.ID, nil
}

// handleWorkerGetNudges is the session-addressed long-poll. It is not gated on
// the supervisor lease: a nudge is not a chat, and a worker that serves no bot
// must still be able to continue its own session.
func (s *Server) handleWorkerGetNudges(w http.ResponseWriter, r *http.Request) {
	worker := strings.TrimSpace(r.URL.Query().Get("worker"))
	if !workerNameRe.MatchString(worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, worker) {
		return
	}
	channels := r.URL.Query()["channel"]
	for _, c := range channels {
		if c != "telegram" && c != "whitenoise" && c != "ctl" {
			writeJSON(w, 400, map[string]string{"error": "unknown channel"})
			return
		}
	}
	wait := atoiDefault(r.URL.Query().Get("wait"), 25)
	if wait > nudgeWaitMax {
		wait = nudgeWaitMax
	}
	if wait < 1 {
		wait = 1
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		if nudges := s.Store.TakeNudges(worker, channels, time.Now(), nudgeTakeMax); len(nudges) > 0 {
			writeJSON(w, 200, map[string]any{"nudges": nudges})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			writeJSON(w, 200, map[string]any{"nudges": []store.Nudge{}})
			return
		case <-s.Store.SubNudge():
		}
	}
}

// handleWorkerAckNudges removes nudges the worker has taken. Acking is allowed
// even after the session id has stopped being interesting: the ids are opaque
// and the message must not come back just because the session moved on.
func (s *Server) handleWorkerAckNudges(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Worker string   `json:"worker"`
		IDs    []string `json:"ids"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	in.Worker = strings.TrimSpace(in.Worker)
	if !workerNameRe.MatchString(in.Worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, in.Worker) {
		return
	}
	if err := s.Store.AckNudges(in.IDs); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"ok": true, "acked": len(in.IDs)})
}

package store

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// Nudge is one message for one pi session on one worker.
//
// The Telegram mailbox is chat-shaped: it exists because a chat is the only
// thing that can receive a Telegram reply. A nudge is session-shaped, because
// the thing that must continue is a pi session that has no chat of its own:
// a plan completion, a gateway event, an operator prompt. The handshake is the
// same as mail (hand-out, ack, visibility timeout, at-least-once), which is why
// this record reuses MailState.
type Nudge struct {
	ID string `json:"id"`
	// Key is the caller's idempotency key. It is unique per worker, and a
	// repeat returns the first delivery, so a reconciling caller can enqueue on
	// every pass without waking the agent twice.
	Key     string `json:"key"`
	Worker  string `json:"worker"`
	Session string `json:"session"`
	// Channel names the worker process that owns the session namespace. It is
	// derived from the session id, never chosen by the caller.
	Channel string `json:"channel"`
	// Kind is prompt, steer, abort or new. The worker maps it onto the pi RPC
	// command table; prompt steers by itself when the session is already busy.
	Kind     string    `json:"kind"`
	Text     string    `json:"text"`
	State    MailState `json:"state"`
	Received time.Time `json:"receivedAt"`
	// DeliveredAt bounds the at-least-once redelivery window.
	DeliveredAt time.Time `json:"deliveredAt,omitempty"`
	// Attempts counts redeliveries, so a nudge that keeps failing is visible.
	Attempts int `json:"attempts,omitempty"`
}

const (
	// NudgeTextMax bounds one message. A nudge carries a pointer to the detail
	// (for example a plan id to read), not the detail itself: this queue lives
	// in state.json and is written on every hand-out.
	NudgeTextMax = 4096
	// nudgeCap bounds one worker's queue. Unlike mail, overflow is refused
	// rather than dropped: a dropped nudge is a lost continuation, and the
	// caller is better off seeing the error.
	nudgeCap = 100
)

// ErrNudgeQueueFull is returned when the worker's queue is at its cap.
var ErrNudgeQueueFull = errors.New("nudge queue is full")

// EnqueueNudge appends one message and wakes any long-poll. The bool reports
// whether this call created a delivery; false means the key already existed
// and the returned record is the original one.
func (s *Store) EnqueueNudge(n Nudge) (Nudge, bool, error) {
	n.Key = strings.TrimSpace(n.Key)
	n.Worker = strings.TrimSpace(n.Worker)
	n.Session = strings.TrimSpace(n.Session)
	n.Kind = strings.TrimSpace(n.Kind)
	if n.Key == "" {
		return Nudge{}, false, fmt.Errorf("an idempotency key is required")
	}
	if len(n.Key) > 128 {
		return Nudge{}, false, fmt.Errorf("idempotency key is longer than 128 characters")
	}
	if n.Worker == "" || n.Session == "" {
		return Nudge{}, false, fmt.Errorf("worker and session are required")
	}
	if n.Text == "" {
		return Nudge{}, false, fmt.Errorf("text is required")
	}
	if len(n.Text) > NudgeTextMax {
		n.Text = n.Text[:NudgeTextMax]
	}
	if n.Kind == "" {
		n.Kind = "prompt"
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, rec := range s.state.Nudges {
		if rec.Worker == n.Worker && rec.Key == n.Key {
			return rec, false, nil
		}
	}
	if s.nudgeCountLocked(n.Worker) >= nudgeCap {
		return Nudge{}, false, fmt.Errorf("%w for %s", ErrNudgeQueueFull, n.Worker)
	}
	if n.ID == "" {
		n.ID = newMailID()
	}
	if n.Received.IsZero() {
		n.Received = time.Now().UTC()
	}
	n.State = MailPending
	n.DeliveredAt = time.Time{}
	s.state.Nudges = append(s.state.Nudges, n)
	if err := s.save(); err != nil {
		s.state.Nudges = s.state.Nudges[:len(s.state.Nudges)-1]
		return Nudge{}, false, err
	}
	s.signalNudgeLocked()
	return n, true, nil
}

// TakeNudges requeues nudges whose visibility window has passed, then hands out
// up to limit pending nudges for one worker. A hand-out is not a removal: only
// AckNudges removes, so a worker that dies mid-turn gets the message again.
//
// An empty channels list matches every channel, which is what a worker with a
// single poll loop wants. A worker with one process per channel passes the
// channels it owns so each stream is served once.
func (s *Store) TakeNudges(worker string, channels []string, now time.Time, limit int) []Nudge {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit < 1 {
		limit = 1
	}
	want := make(map[string]bool, len(channels))
	for _, c := range channels {
		if c = strings.TrimSpace(c); c != "" {
			want[c] = true
		}
	}
	for i := range s.state.Nudges {
		n := &s.state.Nudges[i]
		if n.State == MailDelivered && !n.DeliveredAt.IsZero() && now.Sub(n.DeliveredAt) >= MailVisibility {
			n.State = MailPending
			n.DeliveredAt = time.Time{}
			n.Attempts++
		}
	}
	out := make([]Nudge, 0, limit)
	for i := range s.state.Nudges {
		if len(out) >= limit {
			break
		}
		n := &s.state.Nudges[i]
		if n.Worker != worker || n.State != MailPending {
			continue
		}
		if len(want) > 0 && !want[n.Channel] {
			continue
		}
		n.State = MailDelivered
		n.DeliveredAt = now
		out = append(out, *n)
	}
	if len(out) > 0 {
		_ = s.save()
	}
	return out
}

// AckNudges removes nudges by id. Unknown ids are ignored, so a redelivered
// nudge acked twice is harmless.
func (s *Store) AckNudges(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	kept := make([]Nudge, 0, len(s.state.Nudges))
	for _, n := range s.state.Nudges {
		if want[n.ID] {
			continue
		}
		kept = append(kept, n)
	}
	s.state.Nudges = kept
	return s.save()
}

// Nudges returns a worker's queue, for the dashboard and for tests.
func (s *Store) Nudges(worker string) []Nudge {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := []Nudge{}
	for _, n := range s.state.Nudges {
		if n.Worker == worker {
			out = append(out, n)
		}
	}
	return out
}

// PendingNudges reports whether anything is waiting for this worker.
func (s *Store) PendingNudges(worker string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, n := range s.state.Nudges {
		if n.Worker == worker && n.State == MailPending {
			return true
		}
	}
	return false
}

// SubNudge returns the wake channel for new nudges. Callers must drain it.
// It is separate from SubMailbox so a Telegram long-poll is not woken by plan
// mail, and a nudge long-poll is not woken by a chat message.
func (s *Store) SubNudge() <-chan struct{} { return s.onNudge }

// signalNudgeLocked wakes long-polls. A pending signal is enough: several
// enqueues before a poller wakes still mean one queue read.
func (s *Store) signalNudgeLocked() {
	select {
	case s.onNudge <- struct{}{}:
	default:
	}
}

func (s *Store) nudgeCountLocked(worker string) int {
	n := 0
	for _, rec := range s.state.Nudges {
		if rec.Worker == worker {
			n++
		}
	}
	return n
}

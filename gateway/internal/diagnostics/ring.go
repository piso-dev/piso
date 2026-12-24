// Package diagnostics keeps a small, bounded, in-memory event log for the
// supervisor path: the Telegram poller, the mailbox, the worker link, and file
// transfer. It is per-gateway by design, so a dashboard shows the state of the
// gateway that actually manages the supervisor, with no coordinator change.
package diagnostics

import (
	"fmt"
	"sync"
	"time"
)

// Level is the severity of one event.
type Level string

const (
	LevelInfo  Level = "info"
	LevelWarn  Level = "warn"
	LevelError Level = "error"
)

// Subsystems name the producer, so the panel can filter.
const (
	SubsystemTelegram = "telegram"
	SubsystemMailbox  = "mailbox"
	SubsystemLink     = "link"
	SubsystemFile     = "file"
	SubsystemTunnel   = "tunnel"
)

// Entry is one diagnostic line.
type Entry struct {
	Time      time.Time `json:"time"`
	Level     Level     `json:"level"`
	Subsystem string    `json:"subsystem"`
	Worker    string    `json:"worker,omitempty"`
	Text      string    `json:"text"`
}

// Ring is a fixed-size circular buffer. Add is safe from any goroutine; the
// oldest entry is overwritten when the ring is full, so memory is bounded.
type Ring struct {
	mu   sync.Mutex
	buf  []Entry
	next int
	full bool
}

// New returns a ring of the given capacity. A capacity below 1 becomes 1.
func New(capacity int) *Ring {
	if capacity < 1 {
		capacity = 1
	}
	return &Ring{buf: make([]Entry, capacity)}
}

// Add records one event. Time defaults to now when zero.
func (r *Ring) Add(e Entry) {
	if r == nil {
		return
	}
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	if e.Level == "" {
		e.Level = LevelInfo
	}
	r.mu.Lock()
	r.buf[r.next] = e
	r.next = (r.next + 1) % len(r.buf)
	if r.next == 0 {
		r.full = true
	}
	r.mu.Unlock()
}

// Info, Warn and Error are convenience wrappers.
func (r *Ring) Info(subsystem, worker, format string, args ...any) {
	r.addf(LevelInfo, subsystem, worker, format, args...)
}

func (r *Ring) Warn(subsystem, worker, format string, args ...any) {
	r.addf(LevelWarn, subsystem, worker, format, args...)
}

func (r *Ring) Error(subsystem, worker, format string, args ...any) {
	r.addf(LevelError, subsystem, worker, format, args...)
}

func (r *Ring) addf(level Level, subsystem, worker, format string, args ...any) {
	if r == nil {
		return
	}
	r.Add(Entry{Level: level, Subsystem: subsystem, Worker: worker, Text: fmt.Sprintf(format, args...)})
}

// List returns a copy of the buffered entries, oldest first.
func (r *Ring) List() []Entry {
	if r == nil {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	n := r.next
	if r.full {
		n = len(r.buf)
	}
	out := make([]Entry, 0, n)
	if r.full {
		out = append(out, r.buf[r.next:]...)
	}
	out = append(out, r.buf[:r.next]...)
	return out
}

// Len returns the number of buffered entries.
func (r *Ring) Len() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.full {
		return len(r.buf)
	}
	return r.next
}

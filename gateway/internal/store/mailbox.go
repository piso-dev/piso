package store

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// MailState is where a queued Telegram message is in the delivery handshake.
type MailState string

const (
	// MailPending is accepted but not yet handed to the worker.
	MailPending MailState = "pending"
	// MailDelivered is handed out and awaiting an ack. If no ack arrives before
	// the visibility window it goes back to pending and is redelivered.
	MailDelivered MailState = "delivered"
)

// MailMessage is one authorized Telegram message waiting for the supervisor.
// It is the durable queue between the poller (which owns the Telegram cursor)
// and the worker (which may be absent, restarting, or busy).
type MailMessage struct {
	ID     string `json:"id"`
	ChatID int64  `json:"chatId"`
	UserID int64  `json:"userId,omitempty"`
	Text   string `json:"text"`
	// Files are attachments the user sent with the message. Content is the
	// base64-encoded bytes, because the mailbox lives in state.json.
	Files    []MailFile `json:"files,omitempty"`
	State    MailState  `json:"state"`
	Received time.Time  `json:"receivedAt"`
	// DeliveredAt bounds the at-least-once redelivery window.
	DeliveredAt time.Time `json:"deliveredAt,omitempty"`
	// Attempts counts redeliveries, so a message that keeps failing is visible.
	Attempts int `json:"attempts,omitempty"`
}

// MailFile is one attachment on an inbound message. The bytes live on disk
// (see SaveMailFile) and the mailbox keeps only this reference, so a state save
// never carries the file body.
type MailFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Kind string `json:"kind"`
	Size int64  `json:"size,omitempty"`
}

const (
	// mailboxCap bounds the queue. A dead worker must not grow state.json
	// without limit; the oldest pending message is dropped on overflow.
	mailboxCap = 100
	// MailVisibility is how long a handed-out message waits for an ack before
	// it is redelivered. Delivery is at-least-once, never silently dropped.
	MailVisibility = 120 * time.Second
)

func newMailID() string {
	var b [8]byte
	if _, err := rand.Read(b[:]); err != nil {
		return time.Now().UTC().Format("20060102150405.000000000")
	}
	return hex.EncodeToString(b[:])
}

// NewMailFileID returns an opaque id for an on-disk mailbox attachment.
func NewMailFileID() string { return newMailID() }

// mailFilesDir is where mailbox attachments live: next to the state file, so a
// backup of the config directory carries them, but outside state.json.
func (s *Store) mailFilesDir() string {
	return filepath.Join(filepath.Dir(s.path), "mailfiles")
}

// validMailID accepts only a 16-hex-digit id, so an id can never name a path
// outside the mailfiles directory or a temporary fallback name.
func validMailID(id string) bool {
	if len(id) != 16 {
		return false
	}
	for _, r := range id {
		if (r < '0' || r > '9') && (r < 'a' || r > 'f') {
			return false
		}
	}
	return true
}

// SaveMailFile writes one attachment to disk. An invalid id is refused, so the
// write can only land inside the mailfiles directory.
func (s *Store) SaveMailFile(id string, data []byte) error {
	if !validMailID(id) {
		return fmt.Errorf("mail file: bad id")
	}
	dir := s.mailFilesDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, id), data, 0o600)
}

// ReadMailFile returns an attachment's bytes.
func (s *Store) ReadMailFile(id string) ([]byte, error) {
	if !validMailID(id) {
		return nil, fmt.Errorf("mail file: bad id")
	}
	return os.ReadFile(filepath.Join(s.mailFilesDir(), id))
}

// DeleteMailFile removes an attachment. A missing file is not an error: the
// worker may already have fetched it, or a previous ack may have removed it.
func (s *Store) DeleteMailFile(id string) {
	if !validMailID(id) {
		return
	}
	_ = os.Remove(filepath.Join(s.mailFilesDir(), id))
}

// MailFileByID finds an attachment in the mailbox and the message that owns it,
// so the fetch route can check the owning chat against the allow-list.
func (s *Store) MailFileByID(id string) (MailFile, MailMessage, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Mailbox {
		for _, f := range m.Files {
			if f.ID == id {
				return f, m, true
			}
		}
	}
	return MailFile{}, MailMessage{}, false
}

// EnqueueMail appends an authorized message for the supervisor and wakes any
// long-poll. The queue is bounded; on overflow the oldest message is dropped.
func (s *Store) EnqueueMail(m MailMessage) (MailMessage, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if m.ID == "" {
		m.ID = newMailID()
	}
	if m.Received.IsZero() {
		m.Received = time.Now().UTC()
	}
	m.State = MailPending
	m.DeliveredAt = time.Time{}
	s.state.Mailbox = append(s.state.Mailbox, m)
	if len(s.state.Mailbox) > mailboxCap {
		s.state.Mailbox = s.state.Mailbox[len(s.state.Mailbox)-mailboxCap:]
	}
	if err := s.save(); err != nil {
		return MailMessage{}, err
	}
	s.signalMailboxLocked()
	return m, nil
}

// TakeMail requeues delivered messages whose visibility window has passed, then
// hands out up to limit pending messages and marks them delivered. A hand-out
// is not a removal: only AckMail removes, so a worker that dies mid-turn gets
// the message again.
func (s *Store) TakeMail(now time.Time, limit int) []MailMessage {
	s.mu.Lock()
	defer s.mu.Unlock()
	if limit < 1 {
		limit = 1
	}
	for i := range s.state.Mailbox {
		m := &s.state.Mailbox[i]
		if m.State == MailDelivered && !m.DeliveredAt.IsZero() && now.Sub(m.DeliveredAt) >= MailVisibility {
			m.State = MailPending
			m.DeliveredAt = time.Time{}
			m.Attempts++
		}
	}
	out := make([]MailMessage, 0, limit)
	for i := range s.state.Mailbox {
		if len(out) >= limit {
			break
		}
		m := &s.state.Mailbox[i]
		if m.State != MailPending {
			continue
		}
		m.State = MailDelivered
		m.DeliveredAt = now
		out = append(out, *m)
	}
	if len(out) > 0 {
		_ = s.save()
	}
	return out
}

// AckMail removes messages by id. Unknown ids are ignored, so a redelivered
// message acked twice is harmless. The worker fetches an attachment before it
// acks, so an ack also deletes the on-disk file.
func (s *Store) AckMail(ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	want := make(map[string]bool, len(ids))
	for _, id := range ids {
		want[id] = true
	}
	s.mu.Lock()
	kept := make([]MailMessage, 0, len(s.state.Mailbox))
	var files []string
	for _, m := range s.state.Mailbox {
		if want[m.ID] {
			for _, f := range m.Files {
				files = append(files, f.ID)
			}
			continue
		}
		kept = append(kept, m)
	}
	s.state.Mailbox = kept
	err := s.save()
	s.mu.Unlock()
	for _, id := range files {
		s.DeleteMailFile(id)
	}
	return err
}

// Mail returns a copy of the mailbox, for the dashboard.
func (s *Store) Mail() []MailMessage {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]MailMessage(nil), s.state.Mailbox...)
}

// PendingMail reports whether anything is waiting, so a poll loop can skip
// arming a wait when there is already work.
func (s *Store) PendingMail() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, m := range s.state.Mailbox {
		if m.State == MailPending {
			return true
		}
	}
	return false
}

// SubMailbox returns the wake channel for new mail. Callers must drain it.
func (s *Store) SubMailbox() <-chan struct{} { return s.onMailbox }

// signalMailboxLocked wakes long-polls. Like asks, a pending signal is enough:
// several enqueues before a poller wakes still mean one mailbox read.
func (s *Store) signalMailboxLocked() {
	select {
	case s.onMailbox <- struct{}{}:
	default:
	}
}

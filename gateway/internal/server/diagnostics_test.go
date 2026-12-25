package server

import (
	"encoding/json"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/diagnostics"
	"piso/gateway/internal/store"
)

func TestTelegramDiagnosticsReportsRingAndMailbox(t *testing.T) {
	s := testServer(t)
	s.Diagnostics = diagnostics.New(50)
	s.Diagnostics.Info(diagnostics.SubsystemLink, "w", "worker %s connected", "w")
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Text: "hi"}); err != nil {
		t.Fatal(err)
	}

	rec := httptest.NewRecorder()
	s.handleTelegramDiagnostics(rec, httptest.NewRequest("GET", "/api/v1/telegram/diagnostics", nil))
	if rec.Code != 200 {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	var out struct {
		Events  []diagnostics.Entry `json:"events"`
		Mailbox map[string]any      `json:"mailbox"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Events) != 1 || out.Events[0].Text != "worker w connected" {
		t.Fatalf("events %+v", out.Events)
	}
	if got := out.Mailbox["pending"]; got != float64(1) {
		t.Fatalf("pending %v want 1", got)
	}
}

// An ack must leave a diagnostic line, so the panel can show delivery close
// out instead of leaving a message at "awaiting ack" with no trace.
func TestAckEmitsDiagnosticsEvent(t *testing.T) {
	s := testServer(t)
	s.Diagnostics = diagnostics.New(50)
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	msgs := s.Store.TakeMail(time.Now(), 1)
	if len(msgs) != 1 {
		t.Fatalf("took %d messages", len(msgs))
	}
	if err := s.linkAck([]string{msgs[0].ID}); err != nil {
		t.Fatal(err)
	}
	found := false
	for _, e := range s.Diagnostics.List() {
		if strings.Contains(e.Text, "acked 1 item") {
			found = true
		}
	}
	if !found {
		t.Fatalf("no ack event: %+v", s.Diagnostics.List())
	}
}

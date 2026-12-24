package server

import (
	"encoding/json"
	"net/http/httptest"
	"testing"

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

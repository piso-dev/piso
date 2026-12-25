package server

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/link"
	"piso/gateway/internal/model"
	"piso/gateway/internal/store"
)

// upgradeLink opens the HTTP upgrade and completes the HELLO/WELCOME handshake.
func upgradeLink(t *testing.T, addr, worker, token string) (net.Conn, *bufio.Reader) {
	t.Helper()
	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { raw.Close() })
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(raw, "POST /api/v1/worker/link HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: piso-link\r\n\r\n", addr)
	br := bufio.NewReader(raw)
	status, err := br.ReadString('\n')
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(status, "101") {
		t.Fatalf("upgrade refused: %q", status)
	}
	for {
		line, err := br.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if line == "\r\n" {
			break
		}
	}
	hello, _ := link.JSONFrame(link.TypeHello, 0, 0, link.Hello{Worker: worker, Token: token, Channels: []string{"telegram"}})
	if err := link.WriteFrame(raw, hello); err != nil {
		t.Fatal(err)
	}
	resp, err := link.ReadFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != link.TypeWelcome {
		t.Fatalf("got %s want WELCOME", resp.Type)
	}
	return raw, br
}

func TestWorkerLinkDeliversMailAndAcks(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	sum := sha256.Sum256([]byte("tok"))
	if _, err := s.Store.UpsertWorker(store.WorkerRec{
		Name: mailWorker, Slug: "ship", TokenHash: hex.EncodeToString(sum[:]), Remote: true,
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Text: "hi"}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(s.WorkerHandler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	raw, br := upgradeLink(t, addr, mailWorker, "tok")

	work, err := link.ReadFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if work.Type != link.TypeWork {
		t.Fatalf("got %s want WORK", work.Type)
	}
	var item link.Item
	if err := work.Decode(&item); err != nil {
		t.Fatal(err)
	}
	if item.Kind != "message" || item.Text != "hi" || item.ID == "" {
		t.Fatalf("got %+v", item)
	}
	ack, _ := link.JSONFrame(link.TypeAck, 0, 0, map[string]any{"ids": []string{item.ID}})
	if err := link.WriteFrame(raw, ack); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if len(s.Store.Mail()) == 0 {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("message was not acked: %+v", s.Store.Mail())
}

// A link that did not declare the telegram channel must not drain the Telegram
// mailbox. The entrypoint runs a whitenoise supervisor beside the telegram one,
// and only the telegram process may take chat messages.
func TestLinkTakeNeedsTelegramChannelForMail(t *testing.T) {
	s := testServer(t)
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Text: "hi"}); err != nil {
		t.Fatal(err)
	}
	if got := s.linkTake("w", []string{"whitenoise"}, 20); len(got) != 0 {
		t.Fatalf("a whitenoise link took telegram mail: %+v", got)
	}
	got := s.linkTake("w", []string{"telegram"}, 20)
	if len(got) != 1 || got[0].Text != "hi" {
		t.Fatalf("telegram link did not take mail: %+v", got)
	}
}

// The link is the supervisor's poll: taking work must record the same mailbox
// readiness the HTTP long-poll records, or the panel stays on "Starting".
func TestLinkTakeMarksSupervisorReadiness(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	if _, live := s.Store.Supervisor(time.Now()); !live {
		t.Fatal("test supervisor is not live")
	}
	_ = s.linkTake(mailWorker, []string{"telegram"}, 20)
	link, _ := s.Store.Supervisor(time.Now())
	if link.LastMailboxPoll.IsZero() {
		t.Fatal("link take did not record a mailbox poll")
	}
}

func TestWorkerLinkStatusRoundTrip(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	if err := s.Store.AddSecret(store.SecretRec{
		ID: "sec_bot", Name: "Telegram bot", Kind: model.SecretKindTelegram,
		GatewayOnly: true, Value: botToken, CreatedAt: time.Now(),
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Store.UpsertTelegramUser(store.TelegramUser{UserID: 9, ChatID: 9, ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":77,"date":1,"chat":{"id":9,"type":"private"}}}`))
	})}}
	sum := sha256.Sum256([]byte("tok"))
	if _, err := s.Store.UpsertWorker(store.WorkerRec{
		Name: mailWorker, Slug: "ship", TokenHash: hex.EncodeToString(sum[:]), Remote: true,
	}); err != nil {
		t.Fatal(err)
	}

	srv := httptest.NewServer(s.WorkerHandler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")
	raw, br := upgradeLink(t, addr, mailWorker, "tok")

	req, _ := link.JSONFrame(link.TypeResult, 0, 0, link.Result{
		Kind: "status", ID: "r1", ChatID: 9, Text: "working", ParseMode: "HTML",
	})
	if err := link.WriteFrame(raw, req); err != nil {
		t.Fatal(err)
	}
	resp, err := link.ReadFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != link.TypeResult {
		t.Fatalf("got %s want RESULT", resp.Type)
	}
	var out struct {
		ID   string `json:"id"`
		Data struct {
			MessageID int64 `json:"messageId"`
		} `json:"data"`
	}
	if err := resp.Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.ID != "r1" || out.Data.MessageID != 77 {
		t.Fatalf("got %+v", out)
	}
}

func TestWorkerLinkRejectsBadToken(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	srv := httptest.NewServer(s.WorkerHandler())
	defer srv.Close()
	addr := strings.TrimPrefix(srv.URL, "http://")

	raw, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(5 * time.Second))
	fmt.Fprintf(raw, "POST /api/v1/worker/link HTTP/1.1\r\nHost: %s\r\nConnection: Upgrade\r\nUpgrade: piso-link\r\n\r\n", addr)
	br := bufio.NewReader(raw)
	if status, _ := br.ReadString('\n'); !strings.Contains(status, "101") {
		t.Fatalf("upgrade refused: %q", status)
	}
	for {
		line, _ := br.ReadString('\n')
		if line == "\r\n" {
			break
		}
	}
	hello, _ := link.JSONFrame(link.TypeHello, 0, 0, link.Hello{Worker: "nobody", Token: "wrong"})
	_ = link.WriteFrame(raw, hello)
	resp, err := link.ReadFrame(br)
	if err != nil {
		t.Fatal(err)
	}
	if resp.Type != link.TypeError {
		t.Fatalf("got %s want ERROR", resp.Type)
	}
}

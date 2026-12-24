package server

import (
	"context"
	"encoding/json"
	"errors"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/model"
	"piso/gateway/internal/store"
	"piso/gateway/internal/telegram"
)

const mailWorker = "piso-worker-ship"

func setLiveSupervisor(t *testing.T, s *Server, worker string) {
	t.Helper()
	if err := s.Store.SetSupervisorLink(store.SupervisorLink{
		Worker: worker, PrincipalID: "prin-" + worker,
		ExpiresAt: time.Now().Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
}

// Without a supervisor the poller must not accept-and-drop: Handle reports no
// recipient so the message gets the no-worker acknowledgement instead.
func TestMailboxRefusesWithNoSupervisor(t *testing.T) {
	s := testServer(t)
	s.attachTelegramMailbox()
	err := s.Telegram.Handle(context.Background(), telegram.Message{
		Chat: telegram.Chat{ID: 9}, From: &telegram.User{ID: 9}, Text: "hi",
	})
	if !errors.Is(err, telegram.ErrNoRecipient) {
		t.Fatalf("err %v", err)
	}
	if len(s.Store.Mail()) != 0 {
		t.Fatal("must not enqueue without a supervisor")
	}
}

func TestMailboxEnqueuesForTheSupervisor(t *testing.T) {
	s := testServer(t)
	s.attachTelegramMailbox()
	setLiveSupervisor(t, s, mailWorker)
	err := s.Telegram.Handle(context.Background(), telegram.Message{
		Chat: telegram.Chat{ID: 9}, From: &telegram.User{ID: 9}, Text: "  hello  ",
	})
	if err != nil {
		t.Fatal(err)
	}
	mail := s.Store.Mail()
	if len(mail) != 1 || mail[0].ChatID != 9 || mail[0].Text != "hello" || mail[0].State != store.MailPending {
		t.Fatalf("mailbox %+v", mail)
	}
}

func TestMessagesRequireTheSupervisor(t *testing.T) {
	s := testServer(t)
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/messages?worker="+mailWorker+"&wait=1", nil)
	if w.Code != 409 {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
}

// The long-poll must wake as soon as a message lands, not wait out its window.
func TestMessagesLongPollWakesOnEnqueue(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	req := httptest.NewRequest("GET", "/api/v1/worker/messages?worker="+mailWorker+"&wait=5", nil)
	rec := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.WorkerHandler().ServeHTTP(rec, req)
	}()
	time.Sleep(50 * time.Millisecond)
	s.attachTelegramMailbox()
	if err := s.Telegram.Handle(context.Background(), telegram.Message{
		Chat: telegram.Chat{ID: 9}, From: &telegram.User{ID: 9}, Text: "wake up",
	}); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("long poll did not wake on enqueue")
	}
	var out struct {
		Messages []store.MailMessage `json:"messages"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 1 || out.Messages[0].Text != "wake up" {
		t.Fatalf("messages %+v", out.Messages)
	}
}

func TestMessagesTimeoutReturnsEmpty(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/messages?worker="+mailWorker+"&wait=1", nil)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"messages":[]`) {
		t.Fatalf("timeout %d %s", w.Code, w.Body.String())
	}
}

func TestAckRemovesDeliveredMessages(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Text: "a"}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/messages?worker="+mailWorker+"&wait=1", nil)
	var out struct {
		Messages []store.MailMessage `json:"messages"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Messages) != 1 {
		t.Fatalf("take %s", w.Body.String())
	}
	ack := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/messages/ack",
		map[string]any{"worker": mailWorker, "ids": []string{out.Messages[0].ID}})
	if ack.Code != 200 {
		t.Fatalf("ack %d %s", ack.Code, ack.Body.String())
	}
	if len(s.Store.Mail()) != 0 {
		t.Fatalf("mailbox not empty: %+v", s.Store.Mail())
	}
}

func TestReplySendsOnlyToAllowedChats(t *testing.T) {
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
	var sentChat, sentMode string
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		sentChat = r.Form.Get("chat_id")
		sentMode = r.Form.Get("parse_mode")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":0,"chat":{"id":9,"type":"private"},"text":"x"}}`))
	})}}

	ok := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/reply",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "answer"})
	if ok.Code != 200 {
		t.Fatalf("reply %d %s", ok.Code, ok.Body.String())
	}
	if sentChat != "9" {
		t.Fatalf("sent to chat %q", sentChat)
	}
	if sentMode != "" {
		t.Fatalf("plain caller opted into %q", sentMode)
	}
	htmlReply := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/reply",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "<b>Answer</b>", "parseMode": "HTML"})
	if htmlReply.Code != 200 || sentMode != "HTML" {
		t.Fatalf("HTML reply %d mode %q", htmlReply.Code, sentMode)
	}
	for _, path := range []string{"/api/v1/worker/reply", "/api/v1/worker/status"} {
		for _, body := range []map[string]any{
			{"worker": mailWorker, "chatId": 9, "text": "<pre>" + strings.Repeat("x", 4096) + "</pre>", "parseMode": "HTML"},
			{"worker": mailWorker, "chatId": 9, "text": "text", "parseMode": "MarkdownV2"},
		} {
			response := doJSON(t, s.WorkerHandler(), "POST", path, body)
			if response.Code != 400 {
				t.Fatalf("want 400, got %d: %s", response.Code, response.Body.String())
			}
		}
	}
	// A chat that never claimed the bot is not a megaphone.
	blocked := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/reply",
		map[string]any{"worker": mailWorker, "chatId": 10, "text": "spam"})
	if blocked.Code != 403 {
		t.Fatalf("want 403, got %d %s", blocked.Code, blocked.Body.String())
	}
}

func TestReplyRequiresTheSupervisor(t *testing.T) {
	s := testServer(t)
	if err := s.Store.UpsertTelegramUser(store.TelegramUser{UserID: 9, ChatID: 9, ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/reply",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "answer"})
	if w.Code != 409 {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
}

// A status line is one message that follows the turn, so the second write must
// edit the first one rather than post another.
func TestStatusEditsTheSameMessage(t *testing.T) {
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
	type call struct{ method, text, messageID, parseMode string }
	var calls []call
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		method := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		calls = append(calls, call{method, r.Form.Get("text"), r.Form.Get("message_id"), r.Form.Get("parse_mode")})
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":55,"date":0,"chat":{"id":9,"type":"private"},"text":"x"}}`))
	})}}

	first := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/status",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "🔧 bash <code>go test</code>", "parseMode": "HTML"})
	if first.Code != 200 || !strings.Contains(first.Body.String(), `"messageId":55`) {
		t.Fatalf("status %d %s", first.Code, first.Body.String())
	}
	second := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/status",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "✅ done", "messageId": 55, "parseMode": "HTML"})
	if second.Code != 200 {
		t.Fatalf("status %d %s", second.Code, second.Body.String())
	}
	if len(calls) != 2 || calls[0].method != "sendMessage" || calls[1].method != "editMessageText" {
		t.Fatalf("calls %+v", calls)
	}
	if calls[0].parseMode != "HTML" || calls[1].parseMode != "HTML" {
		t.Fatalf("HTML modes lost: %+v", calls)
	}
	if calls[1].messageID != "55" || calls[1].text != "✅ done" {
		t.Fatalf("edit %+v", calls[1])
	}
	// Status lines are still the bot speaking: an unclaimed chat is refused.
	blocked := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/status",
		map[string]any{"worker": mailWorker, "chatId": 10, "text": "spam"})
	if blocked.Code != 403 {
		t.Fatalf("want 403, got %d %s", blocked.Code, blocked.Body.String())
	}
}

// A status line from a worker that is not the live supervisor is refused for
// the same reason a reply is: the bot belongs to the gateway, not the worker.
func TestStatusRequiresTheSupervisor(t *testing.T) {
	s := testServer(t)
	if err := s.Store.UpsertTelegramUser(store.TelegramUser{UserID: 9, ChatID: 9, ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "POST", "/api/v1/worker/status",
		map[string]any{"worker": mailWorker, "chatId": 9, "text": "working"})
	if w.Code != 409 {
		t.Fatalf("want 409, got %d %s", w.Code, w.Body.String())
	}
}

func TestFileUploadsToAllowedChat(t *testing.T) {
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
	var method, gotName, gotChat, gotCaption string
	var gotBody string
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		method = r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		if err := r.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("not multipart: %v", err)
			w.WriteHeader(500)
			return
		}
		gotChat = r.FormValue("chat_id")
		gotCaption = r.FormValue("caption")
		f, h, _ := r.FormFile("document")
		if f != nil {
			buf := make([]byte, 64)
			n, _ := f.Read(buf)
			gotBody = string(buf[:n])
			gotName = h.Filename
			f.Close()
		}
		w.Header().Set("Content-Type", "application/json")
		// sendDocument returns a Message, not a bool. A bool here would hide
		// a decoder that rejects a valid envelope (the real bug).
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":9,"type":"private"}}}`))
	})}}

	var buf strings.Builder
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("worker", mailWorker)
	_ = mw.WriteField("chatId", "9")
	_ = mw.WriteField("caption", "report")
	part, _ := mw.CreateFormFile("file", "report.txt")
	_, _ = part.Write([]byte("hello file"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/v1/worker/file", strings.NewReader(buf.String()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.WorkerHandler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("file %d %s", rec.Code, rec.Body.String())
	}
	if method != "sendDocument" || gotName != "report.txt" || gotChat != "9" || gotCaption != "report" || gotBody != "hello file" {
		t.Fatalf("method=%q name=%q chat=%q caption=%q body=%q", method, gotName, gotChat, gotCaption, gotBody)
	}
}

func TestFileKindPicksTheBotAPIMethod(t *testing.T) {
	for _, tc := range []struct{ kind, name, want string }{
		{"", "clip.mp4", "video"},
		{"", "photo.JPG", "photo"},
		{"", "report.pdf", "document"},
		{"video", "clip.bin", "video"},
		{"photo", "clip.bin", "photo"},
		{"document", "clip.mp4", "document"},
	} {
		if got := telegramFileKind(tc.kind, tc.name); got != tc.want {
			t.Fatalf("kind=%q name=%q: got %q want %q", tc.kind, tc.name, got, tc.want)
		}
	}
}

func TestFileUploadsVideoWithSendVideo(t *testing.T) {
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
	var gotMethod, gotField string
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
		_ = r.ParseMultipartForm(1 << 20)
		if _, _, err := r.FormFile("video"); err == nil {
			gotField = "video"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":2,"date":1,"chat":{"id":9,"type":"private"}}}`))
	})}}

	var buf strings.Builder
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("worker", mailWorker)
	_ = mw.WriteField("chatId", "9")
	part, _ := mw.CreateFormFile("file", "clip.mp4")
	_, _ = part.Write([]byte("fake mp4"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/v1/worker/file", strings.NewReader(buf.String()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.WorkerHandler().ServeHTTP(rec, req)
	if rec.Code != 200 {
		t.Fatalf("file %d %s", rec.Code, rec.Body.String())
	}
	if gotMethod != "sendVideo" || gotField != "video" {
		t.Fatalf("method=%q field=%q", gotMethod, gotField)
	}
}

func TestFileUploadTimesOutAStalledBotAPI(t *testing.T) {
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
	old := telegramUploadTimeout
	telegramUploadTimeout = 50 * time.Millisecond
	t.Cleanup(func() { telegramUploadTimeout = old })
	// The Bot API never answers. The handler must not wait forever.
	s.Telegram.HTTP = &http.Client{Transport: handlerTransport{handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-r.Context().Done()
	})}}

	var buf strings.Builder
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("worker", mailWorker)
	_ = mw.WriteField("chatId", "9")
	part, _ := mw.CreateFormFile("file", "report.txt")
	_, _ = part.Write([]byte("hello file"))
	_ = mw.Close()
	req := httptest.NewRequest("POST", "/api/v1/worker/file", strings.NewReader(buf.String()))
	req.Header.Set("Content-Type", mw.FormDataContentType())
	rec := httptest.NewRecorder()
	s.WorkerHandler().ServeHTTP(rec, req)
	if rec.Code != 502 {
		t.Fatalf("stalled upload: got %d %s, want 502", rec.Code, rec.Body.String())
	}
}

func TestInboundFileIsQueuedForTheWorker(t *testing.T) {
	s := testServer(t)
	s.attachTelegramMailbox()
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
		switch {
		case strings.HasSuffix(r.URL.Path, "/getFile"):
			_, _ = w.Write([]byte(`{"ok":true,"result":{"file_id":"f1","file_path":"documents/a.txt"}}`))
		case strings.Contains(r.URL.Path, "/file/bot"):
			_, _ = w.Write([]byte("hello from telegram"))
		default:
			w.WriteHeader(500)
		}
	})}}
	msg := telegram.Message{
		Chat: telegram.Chat{ID: 9, Type: "private"}, From: &telegram.User{ID: 9},
		Caption:  "look at this",
		Document: &telegram.File{FileID: "f1", FileName: "a.txt"},
	}
	// Deliver is the real entry point: the long poll calls it, and it is what
	// fetches a file. Handle alone only sees text, so a file sent here would
	// never be downloaded.
	done := make(chan error, 1)
	go func() {
		s.Telegram.Deliver(context.Background(), telegram.NewClient(s.Telegram.HTTP), botToken, telegram.Update{Message: &msg})
		done <- nil
	}()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Deliver did not return; it may be waiting on the bot API")
	}
	// Delivery only queues the download. The background worker writes the file
	// and enqueues the message; the update loop never waits on Telegram.
	waitFor(t, func() bool { return len(s.Store.Mail()) == 1 })
	mail := s.Store.Mail()
	if len(mail[0].Files) != 1 || mail[0].Files[0].Name != "a.txt" {
		t.Fatalf("files %+v", mail[0].Files)
	}
	if mail[0].Text != "look at this" {
		t.Fatalf("text %q", mail[0].Text)
	}
	// The bytes live on disk, not in state.json.
	body, err := s.Store.ReadMailFile(mail[0].Files[0].ID)
	if err != nil {
		t.Fatalf("read mail file: %v", err)
	}
	if string(body) != "hello from telegram" {
		t.Fatalf("body %q", body)
	}
	if mail[0].Files[0].Size != int64(len(body)) {
		t.Fatalf("size %d", mail[0].Files[0].Size)
	}
	// The worker fetches before it acks, so an ack deletes the file.
	if err := s.Store.AckMail([]string{mail[0].ID}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.ReadMailFile(mail[0].Files[0].ID); err == nil {
		t.Fatal("an acked file must be deleted")
	}
}

// The worker fetches an attachment's bytes before it acks, so an ack can delete
// the file without losing it on a redelivery.
func TestWorkerFetchesMailFileBytes(t *testing.T) {
	s := testServer(t)
	setLiveSupervisor(t, s, mailWorker)
	if err := s.Store.UpsertTelegramUser(store.TelegramUser{UserID: 9, ChatID: 9, ClaimedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	fileID := store.NewMailFileID()
	if err := s.Store.SaveMailFile(fileID, []byte("attachment body")); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Store.EnqueueMail(store.MailMessage{ChatID: 9, Files: []store.MailFile{{ID: fileID, Name: "a.txt", Kind: "document"}}}); err != nil {
		t.Fatal(err)
	}
	w := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/file?worker="+mailWorker+"&id="+fileID, nil)
	if w.Code != 200 || w.Body.String() != "attachment body" {
		t.Fatalf("fetch %d %q", w.Code, w.Body.String())
	}
	// An unknown id is a 404, not a leak.
	miss := doJSON(t, s.WorkerHandler(), "GET", "/api/v1/worker/file?worker="+mailWorker+"&id=deadbeefdeadbeef", nil)
	if miss.Code != 404 {
		t.Fatalf("missing id: %d", miss.Code)
	}
}

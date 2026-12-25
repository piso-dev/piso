package server

import (
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"path"
	"strconv"
	"strings"
	"time"

	"piso/gateway/internal/diagnostics"
	"piso/gateway/internal/store"
	"piso/gateway/internal/telegram"
)

// telegramMessageMax is Telegram's own cap on a single message body. A worker
// reply longer than this is truncated rather than rejected, so an over-long
// answer still reaches the chat.
const telegramMessageMax = 4096

// messageWaitMax bounds one long-poll. The worker reconnects immediately after
// an empty or timed-out poll, so a short window still feels instant while
// keeping any intermediary from holding a connection too long.
const messageWaitMax = 30

// attachTelegramMailbox routes an authorized Telegram message into the gateway
// mailbox for the live supervisor. With no supervisor the poller keeps its
// no-worker acknowledgement, so a message is never silently accepted and lost.
func (s *Server) attachTelegramMailbox() {
	if s.Telegram == nil {
		return
	}
	s.Telegram.Handle = func(_ context.Context, m telegram.Message) error {
		if !s.hasLiveSupervisor() {
			return telegram.ErrNoRecipient
		}
		// A file's message carries its text as a caption, so fall back to it the
		// same way the manager does; without this a captioned file looks empty.
		text := strings.TrimSpace(m.Text)
		if text == "" {
			text = strings.TrimSpace(m.Caption)
		}
		if text == "" {
			return nil
		}
		queued, err := s.Store.EnqueueMail(store.MailMessage{
			ChatID: m.Chat.ID,
			UserID: m.From.ID,
			Text:   text,
		})
		if err == nil {
			s.Diagnostics.Info(diagnostics.SubsystemMailbox, "", "message %s queued for chat %d: %s", queued.ID, m.Chat.ID, diagnosticPreview(text))
		}
		return err
	}
	// A file a user sends is downloaded with the bot token and written next to
	// the state file, so the worker gets the bytes over its own route and never
	// needs the token. The mailbox holds only the file reference.
	s.Telegram.InboundFile = func(_ context.Context, m telegram.Message, kind, name string, content []byte) error {
		if !s.hasLiveSupervisor() {
			return telegram.ErrNoRecipient
		}
		fileID := store.NewMailFileID()
		if err := s.Store.SaveMailFile(fileID, content); err != nil {
			return err
		}
		queued, err := s.Store.EnqueueMail(store.MailMessage{
			ChatID: m.Chat.ID,
			UserID: m.From.ID,
			Text:   strings.TrimSpace(m.Caption),
			Files: []store.MailFile{{
				ID:   fileID,
				Name: name,
				Kind: kind,
				Size: int64(len(content)),
			}},
		})
		if err != nil {
			s.Store.DeleteMailFile(fileID)
		} else {
			s.Diagnostics.Info(diagnostics.SubsystemFile, "", "file message %s queued for chat %d (%s %q, %d bytes)", queued.ID, m.Chat.ID, kind, name, len(content))
		}
		return err
	}
}

func (s *Server) hasLiveSupervisor() bool {
	_, live := s.Store.Supervisor(time.Now())
	return live
}

// liveSupervisor reports whether worker is the one the coordinator named. The
// mailbox belongs to the bot, not to a worker, so a handoff is automatic: the
// next supervisor drains whatever the previous one left behind.
func (s *Server) liveSupervisor(worker string) bool {
	sup, live := s.Store.Supervisor(time.Now())
	return live && sup.Worker == worker
}

// workerIdentityOK applies the same slug<->IP registry check as every other
// worker route: a worker may only act as itself. A 403 writes the response.
//
// The source-IP owner is authoritative only when the caller's own record does
// not claim that IP. Several workers can share one vpc address (for example
// piso-worker-monitor and piso-worker-budget-v1 both registering from
// 192.168.117.2); UpsertWorker makes IPs exclusive, so a shared address used
// to 403 whichever worker did not win the last registration. A caller whose
// own record lists its source IP is acting as itself and is accepted.
func (s *Server) workerIdentityOK(w http.ResponseWriter, r *http.Request, worker string) bool {
	ip := requestIP(r)
	if reg, ok := s.Store.WorkerByIP(ip); ok && reg.Name != worker {
		if self, ok := s.Store.WorkerByName(worker); ok && workerHasIP(self, ip) {
			return true
		}
		identityMismatch(w, r, reg, worker, "")
		return false
	}
	return true
}

// workerHasIP reports whether rec's registered vpc addresses include ip.
func workerHasIP(rec store.WorkerRec, ip string) bool {
	for _, wip := range rec.IPs {
		if wip == ip {
			return true
		}
	}
	return false
}

// diagnosticPreview renders a short, single-line, bounded form of a message
// body for the diagnostics ring. The ring is rendered on the board, so the
// preview must stay small and must not carry credentials.
func diagnosticPreview(text string) string {
	text = strings.Join(strings.Fields(text), " ")
	if text == "" {
		return "(no text)"
	}
	if len(text) > 80 {
		text = text[:80] + "\u2026"
	}
	return strconv.Quote(text)
}

// diagnosticIDs renders a bounded list of ids for the diagnostics ring.
func diagnosticIDs(ids []string) string {
	if len(ids) > 8 {
		ids = ids[:8]
	}
	return strings.Join(ids, ",")
}

// handleWorkerGetMessages is the supervisor's long-poll. It hands out pending
// Telegram messages, waiting up to `wait` seconds if the queue is empty. A
// hand-out is not a removal: the worker acks after it has them, so a crash
// mid-turn redelivers rather than drops.
func (s *Server) handleWorkerGetMessages(w http.ResponseWriter, r *http.Request) {
	worker := strings.TrimSpace(r.URL.Query().Get("worker"))
	if !workerNameRe.MatchString(worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, worker) {
		return
	}
	// Only the live supervisor may drain the mailbox. A worker that lost the
	// lease gets a 409 and stops polling, so a handoff cannot deliver to two.
	if !s.liveSupervisor(worker) {
		writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
		return
	}
	wait := atoiDefault(r.URL.Query().Get("wait"), 25)
	if wait > messageWaitMax {
		wait = messageWaitMax
	}
	if wait < 1 {
		wait = 1
	}
	deadline := time.NewTimer(time.Duration(wait) * time.Second)
	defer deadline.Stop()
	for {
		if !s.liveSupervisor(worker) {
			writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
			return
		}
		if msgs := s.Store.TakeMail(time.Now(), 20); len(msgs) > 0 {
			s.Store.MarkSupervisorMailboxPoll(worker, time.Now())
			writeJSON(w, 200, map[string]any{"messages": msgs})
			return
		}
		select {
		case <-r.Context().Done():
			return
		case <-deadline.C:
			if !s.Store.MarkSupervisorMailboxPoll(worker, time.Now()) {
				writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
				return
			}
			writeJSON(w, 200, map[string]any{"messages": []store.MailMessage{}})
			return
		case <-s.Store.SubMailbox():
		}
	}
}

// handleWorkerAckMessages removes messages the worker has taken. Acking is
// allowed even after the lease has moved: the ids are opaque and the message
// must not come back just because a handoff happened mid-turn.
func (s *Server) handleWorkerAckMessages(w http.ResponseWriter, r *http.Request) {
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
	if err := s.Store.AckMail(in.IDs); err != nil {
		writeJSON(w, 500, map[string]string{"error": err.Error()})
		return
	}
	if len(in.IDs) > 0 {
		s.Diagnostics.Info(diagnostics.SubsystemMailbox, in.Worker, "worker acked %d item(s): %s", len(in.IDs), diagnosticIDs(in.IDs))
	}
	writeJSON(w, 200, map[string]any{"ok": true, "acked": len(in.IDs)})
}

// handleWorkerGetFile serves one mailbox attachment to the live supervisor. The
// worker fetches the bytes before it acks, so an ack can delete the file without
// losing it on a redelivery. The owning chat is checked against the allow-list,
// the same gate as the text replies.
func (s *Server) handleWorkerGetFile(w http.ResponseWriter, r *http.Request) {
	worker := strings.TrimSpace(r.URL.Query().Get("worker"))
	if !workerNameRe.MatchString(worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, worker) {
		return
	}
	if !s.liveSupervisor(worker) {
		writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
		return
	}
	file, msg, ok := s.Store.MailFileByID(strings.TrimSpace(r.URL.Query().Get("id")))
	if !ok {
		writeJSON(w, 404, map[string]string{"error": "no such file"})
		return
	}
	if _, allowed := s.Store.TelegramAllowed(msg.ChatID); !allowed {
		writeJSON(w, 403, map[string]string{"error": "chat is not in the allow-list"})
		return
	}
	content, err := s.Store.ReadMailFile(file.ID)
	if err != nil {
		writeJSON(w, 404, map[string]string{"error": "no such file"})
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(content)))
	_, _ = w.Write(content)
}

// handleWorkerReply posts a supervisor's answer to the chat. The worker never
// holds the bot token, so it hands the text to the gateway; the gateway only
// sends to an account that is already in the allow-list, so a compromised or
// buggy worker cannot use the bot as a megaphone.
func (s *Server) handleWorkerReply(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Worker    string `json:"worker"`
		ChatID    int64  `json:"chatId"`
		Text      string `json:"text"`
		ParseMode string `json:"parseMode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	in.Worker = strings.TrimSpace(in.Worker)
	in.Text = strings.TrimSpace(in.Text)
	if !workerNameRe.MatchString(in.Worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if in.Text == "" {
		writeJSON(w, 400, map[string]string{"error": "text required"})
		return
	}
	if !s.workerIdentityOK(w, r, in.Worker) {
		return
	}
	if !s.liveSupervisor(in.Worker) {
		writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
		return
	}
	if _, ok := s.Store.TelegramAllowed(in.ChatID); !ok {
		writeJSON(w, 403, map[string]string{"error": "chat is not in the allow-list"})
		return
	}
	if s.Telegram == nil {
		writeJSON(w, 409, map[string]string{"error": "no telegram bot is connected"})
		return
	}
	if in.ParseMode != "" && in.ParseMode != "HTML" {
		writeJSON(w, 400, map[string]string{"error": "parseMode must be HTML or empty"})
		return
	}
	if len(in.Text) > telegramMessageMax {
		if in.ParseMode == "HTML" {
			writeJSON(w, 400, map[string]string{"error": "formatted message too long; split before sending"})
			return
		}
		in.Text = in.Text[:telegramMessageMax]
	}
	if err := s.Telegram.SendText(r.Context(), in.ChatID, in.Text, in.ParseMode); err != nil {
		writeJSON(w, 502, map[string]string{"error": "telegram is unreachable right now"})
		return
	}
	s.Diagnostics.Info(diagnostics.SubsystemMailbox, in.Worker, "reply sent to chat %d (%d bytes)", in.ChatID, len(in.Text))
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// telegramFileMax caps a file the worker uploads through the reply route. The
// body is held in memory before it goes to Telegram, so the cap keeps one
// request bounded; the Bot API's own sendDocument and sendVideo limit is 50 MB.
const telegramFileMax = 50 << 20

// telegramPhotoMax is the Bot API's sendPhoto limit.
const telegramPhotoMax = 10 << 20

// telegramUploadTimeout bounds one upload to the Bot API. Telegram can take a
// while with a large video, but a stalled call must not hold the worker's relay
// slot or this goroutine forever. A var, not a const, so a test can shorten it.
var telegramUploadTimeout = 10 * time.Minute

// telegramFileKind picks the Bot API method for an upload: "photo" uses
// sendPhoto, "video" uses sendVideo, and anything else uses sendDocument. An
// explicit kind wins; otherwise the file extension decides, so a .mp4 arrives
// as a playable video and a .jpg as an inline photo.
func telegramFileKind(kind, filename string) string {
	switch strings.ToLower(strings.TrimSpace(kind)) {
	case "photo", "video", "document":
		return strings.ToLower(strings.TrimSpace(kind))
	}
	switch strings.ToLower(path.Ext(filename)) {
	case ".jpg", ".jpeg", ".png", ".webp":
		return "photo"
	case ".mp4", ".mov", ".m4v", ".webm", ".mkv":
		return "video"
	}
	return "document"
}

// handleWorkerFile uploads a file from the worker to an allowed chat. The
// worker never holds the bot token, so it posts the file to the gateway and
// the gateway calls sendDocument, sendVideo or sendPhoto depending on the file.
// The gates are the reply route's: live supervisor, allowed chat, real token.
func (s *Server) handleWorkerFile(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseMultipartForm(telegramFileMax); err != nil {
		writeJSON(w, 400, map[string]string{"error": "multipart form required"})
		return
	}
	worker := strings.TrimSpace(r.FormValue("worker"))
	chatID, err := strconv.ParseInt(strings.TrimSpace(r.FormValue("chatId")), 10, 64)
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "chatId required"})
		return
	}
	caption := strings.TrimSpace(r.FormValue("caption"))
	parseMode := r.FormValue("parseMode")
	if !workerNameRe.MatchString(worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if !s.workerIdentityOK(w, r, worker) {
		return
	}
	if !s.liveSupervisor(worker) {
		writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
		return
	}
	if _, ok := s.Store.TelegramAllowed(chatID); !ok {
		writeJSON(w, 403, map[string]string{"error": "chat is not in the allow-list"})
		return
	}
	if s.Telegram == nil {
		writeJSON(w, 409, map[string]string{"error": "no telegram bot is connected"})
		return
	}
	if parseMode != "" && parseMode != "HTML" {
		writeJSON(w, 400, map[string]string{"error": "parseMode must be HTML or empty"})
		return
	}
	if len(caption) > 1024 {
		writeJSON(w, 400, map[string]string{"error": "caption too long"})
		return
	}
	file, header, err := r.FormFile("file")
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "file required"})
		return
	}
	defer file.Close()
	content, err := io.ReadAll(io.LimitReader(file, telegramFileMax+1))
	if err != nil {
		writeJSON(w, 400, map[string]string{"error": "file could not be read"})
		return
	}
	if len(content) == 0 {
		writeJSON(w, 400, map[string]string{"error": "file is empty"})
		return
	}
	if len(content) > telegramFileMax {
		writeJSON(w, 413, map[string]string{"error": "file too large"})
		return
	}
	name := header.Filename
	if name == "" {
		name = "file"
	}
	kind := telegramFileKind(r.FormValue("kind"), name)
	if kind == "photo" && len(content) > telegramPhotoMax {
		writeJSON(w, 413, map[string]string{"error": "photo too large; Telegram caps sendPhoto at 10 MB"})
		return
	}
	s.Diagnostics.Info(diagnostics.SubsystemFile, worker, "upload %s (%d bytes, %s)", name, len(content), kind)
	ctx, cancel := context.WithTimeout(r.Context(), telegramUploadTimeout)
	defer cancel()
	var sendErr error
	switch kind {
	case "photo":
		sendErr = s.Telegram.SendPhoto(ctx, chatID, name, content, caption, parseMode)
	case "video":
		sendErr = s.Telegram.SendVideo(ctx, chatID, name, content, caption, parseMode)
	default:
		sendErr = s.Telegram.SendDocument(ctx, chatID, name, content, caption, parseMode)
	}
	if sendErr != nil {
		// ClientMessage adds the cause (transport, read, decode, or the HTTP
		// status) without ever carrying the token.
		log.Printf("telegram: upload %s: %v", name, sendErr)
		s.Diagnostics.Error(diagnostics.SubsystemFile, worker, "upload %s failed: %s", name, telegram.ClientMessage(sendErr))
		writeJSON(w, 502, map[string]string{"error": telegram.ClientMessage(sendErr)})
		return
	}
	s.Diagnostics.Info(diagnostics.SubsystemFile, worker, "upload %s sent (%d bytes, %s)", name, len(content), kind)
	writeJSON(w, 200, map[string]bool{"ok": true})
}

// handleWorkerStatus writes the supervisor's live activity line into a chat: a
// short "what pi is doing right now" message that is edited in place, so a
// turn with twenty tool calls still reads like one line of progress rather
// than twenty notifications. The gates are the reply route's, because a status
// line is still the bot speaking: live supervisor, allowed chat, real token.
func (s *Server) handleWorkerStatus(w http.ResponseWriter, r *http.Request) {
	var in struct {
		Worker    string `json:"worker"`
		ChatID    int64  `json:"chatId"`
		Text      string `json:"text"`
		MessageID int64  `json:"messageId"`
		ParseMode string `json:"parseMode"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		writeJSON(w, 400, map[string]string{"error": "bad json"})
		return
	}
	in.Worker = strings.TrimSpace(in.Worker)
	in.Text = strings.TrimSpace(in.Text)
	if !workerNameRe.MatchString(in.Worker) {
		writeJSON(w, 400, map[string]string{"error": "worker required"})
		return
	}
	if in.Text == "" {
		writeJSON(w, 400, map[string]string{"error": "text required"})
		return
	}
	if !s.workerIdentityOK(w, r, in.Worker) {
		return
	}
	if !s.liveSupervisor(in.Worker) {
		writeJSON(w, 409, map[string]string{"error": "not the supervisor"})
		return
	}
	if _, ok := s.Store.TelegramAllowed(in.ChatID); !ok {
		writeJSON(w, 403, map[string]string{"error": "chat is not in the allow-list"})
		return
	}
	if s.Telegram == nil {
		writeJSON(w, 409, map[string]string{"error": "no telegram bot is connected"})
		return
	}
	if in.ParseMode != "" && in.ParseMode != "HTML" {
		writeJSON(w, 400, map[string]string{"error": "parseMode must be HTML or empty"})
		return
	}
	if len(in.Text) > telegramMessageMax {
		if in.ParseMode == "HTML" {
			writeJSON(w, 400, map[string]string{"error": "formatted message too long; split before sending"})
			return
		}
		in.Text = in.Text[:telegramMessageMax]
	}
	id, err := s.Telegram.SendStatus(r.Context(), in.ChatID, in.Text, in.MessageID, in.ParseMode)
	if err != nil {
		writeJSON(w, 502, map[string]string{"error": "telegram is unreachable right now"})
		return
	}
	s.Diagnostics.Info(diagnostics.SubsystemMailbox, in.Worker, "status line sent to chat %d (message %d)", in.ChatID, id)
	writeJSON(w, 200, map[string]any{"ok": true, "messageId": id})
}

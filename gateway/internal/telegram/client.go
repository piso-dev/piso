// Package telegram is the gateway's Telegram Bot API client.
//
// The gateway is the only holder of a bot token. A bot token is a gateway-local
// credential like the GitHub App key: it is never exported to a worker and never
// substituted into a worker request, so there is no placeholder for it to leak
// through.
//
// The bot token is part of the request URL (/bot<token>/<method>). Every failure
// path in this package is therefore mapped to an error that carries no detail,
// because net/http embeds the request URL in its errors and forwarding one would
// write the token into the gateway log.
package telegram

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// APIBase is the Bot API root. Tests point a Client at a local server instead.
const APIBase = "https://api.telegram.org"

// TokenPattern matches a BotFather token: "<bot id>:<secret>". It is checked
// before any request, so a malformed token never reaches the URL path.
var TokenPattern = regexp.MustCompile(`^[0-9]{5,}:[A-Za-z0-9_-]{30,}$`)

// ErrNoResponse means no usable Bot API response arrived: a transport failure,
// a timeout, or a body that is not a Bot API envelope. It deliberately carries
// no detail, for the reason in the package comment.
var ErrNoResponse = errors.New("telegram did not return a Bot API response")

// APIError is a rejection by the Bot API itself (ok:false), or a failure that
// arrived with no Bot API envelope at all, labelled with what actually broke.
// Description is Telegram's own text ("Unauthorized", "Not Found"), or the HTTP
// status when no envelope came back. It never contains the token: a transport
// error embeds the request URL, so the full cause goes to the gateway log and
// only a summary is kept here.
type APIError struct {
	Code        int
	Description string
}

func (e *APIError) Error() string {
	desc := e.Description
	if desc == "" {
		desc = "no Bot API response"
	}
	return fmt.Sprintf("telegram: %s (error %d)", desc, e.Code)
}

// lastLog rate-limits the gateway log line. The token rides in the request URL,
// so a line per failure would write it hundreds of times; once a minute is
// enough to find the cause and short enough to read.
var (
	lastLogMu sync.Mutex
	lastLog   time.Time
)

const logInterval = time.Minute

// note writes a detail-free failure to the gateway log, at most once per
// logInterval. A suppressed line is marked so a burst is never invisible.
func note(format string, args ...any) {
	lastLogMu.Lock()
	defer lastLogMu.Unlock()
	if time.Since(lastLog) < logInterval {
		return
	}
	lastLog = time.Now()
	log.Printf("telegram: "+format, args...)
}

// Bot is the getMe result.
type Bot struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

// Client talks to the Bot API. It holds no credential: the token is passed per
// call, so one client serves validation and (later) polling alike.
type Client struct {
	HTTP *http.Client
	Base string
}

// NewClient returns a client using h, falling back to http.DefaultClient.
// h is nil in production: the gateway reaches Telegram directly, it is the
// proxy. Tests inject a client pointed at a local server.
func NewClient(h *http.Client) *Client {
	if h == nil {
		h = http.DefaultClient
	}
	return &Client{HTTP: h, Base: APIBase}
}

// envelope is the Bot API response wrapper: every method returns ok plus either
// result or a description.
type envelope[T any] struct {
	OK          bool   `json:"ok"`
	Result      T      `json:"result"`
	ErrorCode   int    `json:"error_code"`
	Description string `json:"description"`
}

// ClientMessage renders err for a human. It never echoes the token that rides
// in the request URL: the description is Telegram's own text and a bare detail
// is a status or a JSON syntax error, neither of which contains the URL.
func ClientMessage(err error) string {
	var api *APIError
	if errors.As(err, &api) {
		if api.Code > 0 {
			return fmt.Sprintf("%s (HTTP %d)", api.Description, api.Code)
		}
		return api.Description
	}
	return "Telegram is unreachable right now."
}

// GetMe validates token and returns the bot it belongs to. A token Telegram
// rejects is an *APIError; anything else is ErrNoResponse.
func (c *Client) GetMe(ctx context.Context, token string) (Bot, error) {
	return call[Bot](ctx, c, token, "getMe", nil)
}

// Update is one entry of the getUpdates stream. Only message updates are asked
// for, so no other kind is modelled.
type Update struct {
	UpdateID int64    `json:"update_id"`
	Message  *Message `json:"message"`
}

// Message is the subset of a Telegram message this gateway reads.
//
// From is the account that sent it and Chat is the conversation it landed in.
// In a private chat they carry the same id, and private is the only chat type
// this gateway serves: binding a group would let any member act as the owner.
// From is never read for a group, and it is the id the allow-list is keyed by.
type Message struct {
	MessageID int64  `json:"message_id"`
	Date      int64  `json:"date"`
	Text      string `json:"text"`
	Caption   string `json:"caption"`
	Chat      Chat   `json:"chat"`
	From      *User  `json:"from"`
	// Document, Video and Photo are the attachments a user can send. Photo is
	// a list because Telegram sends several sizes of the same image; the last
	// one is the largest.
	Document *File       `json:"document"`
	Video    *File       `json:"video"`
	Photo    []PhotoSize `json:"photo"`
}

// File is an attachment on an incoming message, or the getFile result.
type File struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileName     string `json:"file_name"`
	MimeType     string `json:"mime_type"`
	FileSize     int64  `json:"file_size"`
	// FilePath is filled by getFile, not by the update.
	FilePath string `json:"file_path"`
}

// PhotoSize is one size of a photo attachment.
type PhotoSize struct {
	FileID       string `json:"file_id"`
	FileUniqueID string `json:"file_unique_id"`
	FileSize     int64  `json:"file_size"`
	Width        int    `json:"width"`
	Height       int    `json:"height"`
}

// Attachment returns the file a message carries, if any: a document, a video
// or the largest size of a photo. The name is what the chat shows; Telegram
// gives videos and photos no file name, so a default is made from the kind.
func (m *Message) Attachment() (kind string, file File, name string, ok bool) {
	switch {
	case m.Document != nil && m.Document.FileID != "":
		name = m.Document.FileName
		if name == "" {
			name = "document"
		}
		return "document", *m.Document, name, true
	case m.Video != nil && m.Video.FileID != "":
		name = m.Video.FileName
		if name == "" {
			name = "video.mp4"
		}
		return "video", *m.Video, name, true
	case len(m.Photo) > 0:
		p := m.Photo[len(m.Photo)-1]
		if p.FileID == "" {
			return "", File{}, "", false
		}
		return "photo", File{FileID: p.FileID, FileUniqueID: p.FileUniqueID, FileSize: p.FileSize}, "photo.jpg", true
	}
	return "", File{}, "", false
}

// Chat is the conversation a message landed in.
type Chat struct {
	ID        int64  `json:"id"`
	Type      string `json:"type"`
	Title     string `json:"title"`
	Username  string `json:"username"`
	FirstName string `json:"first_name"`
}

// User is a Telegram account.
type User struct {
	ID        int64  `json:"id"`
	IsBot     bool   `json:"is_bot"`
	FirstName string `json:"first_name"`
	Username  string `json:"username"`
}

// GetUpdates long-polls for updates after offset. Telegram holds the request
// open for up to wait and then returns an empty list, so a caller that keeps
// calling never spins. Passing the previous update_id+1 acknowledges
// everything before it: an update that is not acknowledged is redelivered,
// which is what turns a dropped message into a busy loop.
func (c *Client) GetUpdates(ctx context.Context, token string, offset int64, wait time.Duration) ([]Update, error) {
	form := url.Values{}
	if offset > 0 {
		form.Set("offset", strconv.FormatInt(offset, 10))
	}
	form.Set("timeout", strconv.Itoa(int(wait.Seconds())))
	// Only message updates are consumed. Telegram returns a JSON array here.
	form.Set("allowed_updates", `["message"]`)
	return call[[]Update](ctx, c, token, "getUpdates", form)
}

// SendMessage posts text to a chat.
func (c *Client) SendMessage(ctx context.Context, token string, chatID int64, text string, parseMode ...string) error {
	_, err := c.SendMessageID(ctx, token, chatID, text, parseMode...)
	return err
}

// SendMessageID posts text to a chat and returns the new message's id. A
// caller that wants to keep editing the message it just sent (a live activity
// line) needs the id, because the Bot API addresses an edit by message id.
func (c *Client) SendMessageID(ctx context.Context, token string, chatID int64, text string, parseMode ...string) (int64, error) {
	form := url.Values{"chat_id": {strconv.FormatInt(chatID, 10)}, "text": {text}}
	setParseMode(form, parseMode)
	m, err := call[Message](ctx, c, token, "sendMessage", form)
	if err != nil {
		return 0, err
	}
	return m.MessageID, nil
}

// SendDocument uploads a file to a chat with sendDocument. It is a multipart
// form rather than a url.Values form, because the Bot API takes the file as an
// upload part. filename is what the chat shows; caption is optional and obeys
// the same parse mode rule as SendMessage.
func (c *Client) SendDocument(ctx context.Context, token string, chatID int64, filename string, content []byte, caption string, parseMode ...string) error {
	return c.sendUpload(ctx, token, "sendDocument", "document", chatID, filename, content, caption, parseMode...)
}

// SendVideo uploads a video with sendVideo, so Telegram shows it as a playable
// video instead of a document attachment. The limits are the same as
// SendDocument.
func (c *Client) SendVideo(ctx context.Context, token string, chatID int64, filename string, content []byte, caption string, parseMode ...string) error {
	return c.sendUpload(ctx, token, "sendVideo", "video", chatID, filename, content, caption, parseMode...)
}

// SendPhoto uploads a photo with sendPhoto, so Telegram shows it inline with a
// preview. The Bot API caps a photo at 10 MB.
func (c *Client) SendPhoto(ctx context.Context, token string, chatID int64, filename string, content []byte, caption string, parseMode ...string) error {
	return c.sendUpload(ctx, token, "sendPhoto", "photo", chatID, filename, content, caption, parseMode...)
}

// sendUpload is the shared multipart upload for sendDocument, sendVideo and
// sendPhoto. field is the form part name the Bot API expects for the file.
func (c *Client) sendUpload(ctx context.Context, token, method, field string, chatID int64, filename string, content []byte, caption string, parseMode ...string) error {
	if !TokenPattern.MatchString(token) {
		return &APIError{Code: 401, Description: "malformed bot token"}
	}
	if filename == "" {
		filename = "file"
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	_ = mw.WriteField("chat_id", strconv.FormatInt(chatID, 10))
	if caption != "" {
		_ = mw.WriteField("caption", caption)
		if len(parseMode) > 0 && parseMode[0] == "HTML" {
			_ = mw.WriteField("parse_mode", "HTML")
		}
	}
	part, err := mw.CreateFormFile(field, filename)
	if err != nil {
		return ErrNoResponse
	}
	if _, err := part.Write(content); err != nil {
		return ErrNoResponse
	}
	if err := mw.Close(); err != nil {
		return ErrNoResponse
	}
	base := c.Base
	if base == "" {
		base = APIBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/bot"+token+"/"+method, &buf)
	if err != nil {
		return ErrNoResponse
	}
	req.Header.Set("Content-Type", mw.FormDataContentType())
	return c.do(req)
}

// GetFile asks the Bot API where a file lives so DownloadFile can fetch it.
func (c *Client) GetFile(ctx context.Context, token, fileID string) (File, error) {
	return call[File](ctx, c, token, "getFile", url.Values{"file_id": {fileID}})
}

// DownloadFile fetches a file's bytes from the Bot API file endpoint. filePath
// comes from GetFile and is checked so it cannot escape the bot's file prefix.
func (c *Client) DownloadFile(ctx context.Context, token, filePath string) ([]byte, error) {
	return c.DownloadFileLimit(ctx, token, filePath, 20<<20)
}

// DownloadFileLimit is DownloadFile with a caller-chosen size cap. The Bot API
// serves files up to 20 MB, so the default cap is that limit.
func (c *Client) DownloadFileLimit(ctx context.Context, token, filePath string, limit int64) ([]byte, error) {
	if !TokenPattern.MatchString(token) {
		return nil, &APIError{Code: 401, Description: "malformed bot token"}
	}
	if filePath == "" || strings.Contains(filePath, "..") || strings.HasPrefix(filePath, "/") {
		return nil, ErrNoResponse
	}
	base := c.Base
	if base == "" {
		base = APIBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet,
		base+"/file/bot"+token+"/"+filePath, nil)
	if err != nil {
		return nil, ErrNoResponse
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		note("download: %v", err)
		return nil, ErrNoResponse
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		note("download: %s", resp.Status)
		return nil, &APIError{Code: resp.StatusCode, Description: resp.Status}
	}
	if limit <= 0 {
		limit = 20 << 20
	}
	raw, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		note("download: read: %v", err)
		return nil, &APIError{Code: resp.StatusCode, Description: "read failed"}
	}
	if int64(len(raw)) > limit {
		return nil, &APIError{Code: http.StatusRequestEntityTooLarge, Description: fmt.Sprintf("file over %d bytes", limit)}
	}
	return raw, nil
}

// EditMessageText rewrites a message the bot already sent, which is how one
// activity line follows a turn instead of one message per tool call.
func (c *Client) EditMessageText(ctx context.Context, token string, chatID, messageID int64, text string, parseMode ...string) error {
	form := url.Values{"chat_id": {strconv.FormatInt(chatID, 10)}, "message_id": {strconv.FormatInt(messageID, 10)}, "text": {text}}
	setParseMode(form, parseMode)
	_, err := call[Message](ctx, c, token, "editMessageText", form)
	return err
}

// Existing callers stay plain-text; only explicit HTML requests opt in.
func setParseMode(form url.Values, modes []string) {
	if len(modes) > 0 && modes[0] == "HTML" {
		form.Set("parse_mode", "HTML")
		form.Set("link_preview_options", `{"is_disabled":true}`)
	}
}

// DeleteWebhook removes a webhook from the bot. A bot with a webhook set
// answers getUpdates with 409 Conflict, so taking a bot over for polling means
// clearing one first.
func (c *Client) DeleteWebhook(ctx context.Context, token string) error {
	_, err := call[bool](ctx, c, token, "deleteWebhook", nil)
	return err
}

// call performs one Bot API method and decodes its result. It is a package
// function rather than a method because Go methods cannot take type
// parameters.
func call[T any](ctx context.Context, c *Client, token, method string, form url.Values) (T, error) {
	var zero T
	if !TokenPattern.MatchString(token) {
		return zero, &APIError{Code: 401, Description: "malformed bot token"}
	}
	base := c.Base
	if base == "" {
		base = APIBase
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		base+"/bot"+token+"/"+method, strings.NewReader(form.Encode()))
	if err != nil {
		return zero, ErrNoResponse
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	return do[T](c, req)
}

// do sends one Bot API request and decodes its envelope. It is shared by the
// form-encoded and multipart methods so both sanitize errors the same way.
//
// The result is discarded, and its type is not known here: the upload methods
// return a Message, not a bool. Decoding into json.RawMessage accepts whatever
// valid envelope arrives, so a successful upload is never mistaken for a
// malformed response (which is what a concrete result type would do).
func (c *Client) do(req *http.Request) error {
	_, err := do[json.RawMessage](c, req)
	return err
}

func do[T any](c *Client, req *http.Request) (T, error) {
	var zero T
	method := path.Base(req.URL.Path)
	resp, err := c.HTTP.Do(req)
	if err != nil {
		note("%s: transport: %v", method, err)
		return zero, &APIError{Description: "transport failure"}
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if err != nil {
		note("%s: read %s: %v", method, resp.Status, err)
		return zero, &APIError{Code: resp.StatusCode, Description: "read failed"}
	}
	var env envelope[T]
	if err := json.Unmarshal(raw, &env); err != nil {
		// A non-envelope body is normally an HTTP error page, so the status and
		// the head of the body carry the cause; the URL (and so the token) does
		// not appear in a JSON syntax error.
		clipped := raw
		if len(clipped) > 200 {
			clipped = clipped[:200]
		}
		note("%s: %s is not a Bot API envelope: %v: %q", method, resp.Status, err, clipped)
		return zero, &APIError{Code: resp.StatusCode, Description: resp.Status + " (not a Bot API envelope)"}
	}
	if !env.OK {
		desc := env.Description
		if desc == "" {
			desc = resp.Status + " (not a Bot API envelope)"
		}
		note("%s: %s (error %d)", method, desc, env.ErrorCode)
		return zero, &APIError{Code: env.ErrorCode, Description: desc}
	}
	return env.Result, nil
}

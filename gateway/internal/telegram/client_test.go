package telegram

import (
	"bytes"
	"context"
	"errors"
	"io"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

const goodToken = "123456789:AAHdqTcvCH1vGWJxfSeofSAs0K5PALDsaw"

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestGetMeParsesBotAndUsesThePathForm(t *testing.T) {
	var path, body string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		raw, _ := io.ReadAll(r.Body)
		body = string(raw)
		io.WriteString(w, `{"ok":true,"result":{"id":42,"is_bot":true,"first_name":"Piso","username":"piso_bot"}}`)
	}))
	defer ts.Close()
	c := NewClient(ts.Client())
	c.Base = ts.URL

	bot, err := c.GetMe(context.Background(), goodToken)
	if err != nil {
		t.Fatal(err)
	}
	if bot.ID != 42 || !bot.IsBot || bot.Username != "piso_bot" {
		t.Fatalf("bot %+v", bot)
	}
	// The token belongs in the path; getMe has no form fields.
	if path != "/bot"+goodToken+"/getMe" {
		t.Fatalf("path %q", path)
	}
	if body != "" {
		t.Fatalf("getMe should send no form fields, got %q", body)
	}
}

func TestMalformedTokenNeverReachesTheNetwork(t *testing.T) {
	c := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		t.Fatal("a malformed token must not produce a request")
		return nil, nil
	})})
	_, err := c.GetMe(context.Background(), "not-a-bot-token")
	var api *APIError
	if !errors.As(err, &api) || api.Code != 401 {
		t.Fatalf("want a 401 APIError, got %v", err)
	}
}

func TestTelegramRejectionKeepsItsDescription(t *testing.T) {
	c := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusUnauthorized,
			Status:     "401 Unauthorized",
			Body:       io.NopCloser(strings.NewReader(`{"ok":false,"error_code":401,"description":"Unauthorized"}`)),
			Header:     http.Header{},
		}, nil
	})})
	_, err := c.GetMe(context.Background(), goodToken)
	var api *APIError
	if !errors.As(err, &api) || api.Code != 401 || api.Description != "Unauthorized" {
		t.Fatalf("want Telegram's own description, got %v", err)
	}
	if strings.Contains(err.Error(), goodToken) {
		t.Fatalf("token leaked: %v", err)
	}
}

// The token is in the request URL, and net/http embeds the URL in its errors.
// This is the test that keeps it out of the error the human sees.
func TestTransportFailureNeverLeaksTheToken(t *testing.T) {
	logBuf := captureLog(t)
	c := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return nil, errors.New(`Post "https://api.telegram.org/bot` + goodToken + `/getMe": dial tcp: connection refused`)
	})})
	_, err := c.GetMe(context.Background(), goodToken)
	if err == nil {
		t.Fatal("want an error")
	}
	if strings.Contains(err.Error(), goodToken) {
		t.Fatalf("token leaked into the error: %v", err)
	}
	// The transport error is the only account of a refused dial, so it must
	// reach the log, token and all.
	if !strings.Contains(logBuf.String(), "connection refused") || !strings.Contains(logBuf.String(), goodToken) {
		t.Fatalf("log lacks the transport cause: %q", logBuf.String())
	}
}

// captureLog redirects the package log to a buffer for one test and restores
// it after. The rate limiter is reset too, so a previous test that logged
// cannot swallow this one's line.
func captureLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var buf bytes.Buffer
	flags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	lastLogMu.Lock()
	lastLog = time.Time{}
	lastLogMu.Unlock()
	t.Cleanup(func() {
		log.SetOutput(os.Stderr)
		log.SetFlags(flags)
	})
	return &buf
}

// A 502 HTML page from the egress path used to read as "unreachable right
// now", the same text as a refused dial. The status must survive.
func TestNonEnvelopeBodyKeepsTheStatus(t *testing.T) {
	logBuf := captureLog(t)
	c := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusBadGateway,
			Status:     "502 Bad Gateway",
			Body:       io.NopCloser(strings.NewReader("<html>proxy error</html>")),
			Header:     http.Header{},
		}, nil
	})})
	_, err := c.GetMe(context.Background(), goodToken)
	if err == nil {
		t.Fatal("want an error")
	}
	var api *APIError
	if !errors.As(err, &api) || api.Code != http.StatusBadGateway {
		t.Fatalf("want a 502 APIError, got %v", err)
	}
	if !strings.Contains(ClientMessage(err), "502") {
		t.Fatalf("status lost from the message: %q", ClientMessage(err))
	}
	if !strings.Contains(logBuf.String(), "502") || !strings.Contains(logBuf.String(), "proxy error") {
		t.Fatalf("log lacks status and body: %q", logBuf.String())
	}
	if strings.Contains(err.Error(), goodToken) {
		t.Fatalf("token leaked: %v", err)
	}
}

// An upload that fails the same way must be distinguishable in the 502 body.
func TestUploadFailureKeepsTheCause(t *testing.T) {
	captureLog(t)
	c := NewClient(&http.Client{Transport: roundTripFunc(func(*http.Request) (*http.Response, error) {
		return &http.Response{
			StatusCode: http.StatusProxyAuthRequired,
			Status:     "407 Proxy Authentication Required",
			Body:       io.NopCloser(strings.NewReader("denied")),
			Header:     http.Header{},
		}, nil
	})})
	err := c.SendDocument(context.Background(), goodToken, 7, "a.txt", []byte("x"), "")
	if err == nil {
		t.Fatal("want an error")
	}
	if msg := ClientMessage(err); !strings.Contains(msg, "407") {
		t.Fatalf("upload mask hides the status: %q", msg)
	}
}

func TestUploadMethodsUseTheirBotAPIFields(t *testing.T) {
	for _, tc := range []struct {
		method, field string
		send          func(*Client, context.Context, string, int64, string, []byte, string, ...string) error
	}{
		{"sendDocument", "document", (*Client).SendDocument},
		{"sendVideo", "video", (*Client).SendVideo},
		{"sendPhoto", "photo", (*Client).SendPhoto},
	} {
		var gotPath, gotField, gotName, gotCaption string
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			gotPath = r.URL.Path
			_ = r.ParseMultipartForm(1 << 20)
			gotCaption = r.FormValue("caption")
			f, h, err := r.FormFile(tc.field)
			if err != nil {
				t.Errorf("%s: form file %q: %v", tc.method, tc.field, err)
			} else {
				gotName = h.Filename
				gotField = tc.field
				f.Close()
			}
			// The upload methods answer with a Message object. Mocking a bool
			// here is what let the decoder bug through: a correct envelope was
			// rejected because result did not fit a bool.
			io.WriteString(w, `{"ok":true,"result":{"message_id":1,"date":1,"chat":{"id":7,"type":"private"}}}`)
		}))
		c := NewClient(ts.Client())
		c.Base = ts.URL
		if err := tc.send(c, context.Background(), goodToken, 7, "clip.bin", []byte("data"), "cap"); err != nil {
			t.Fatalf("%s: %v", tc.method, err)
		}
		ts.Close()
		if gotPath != "/bot"+goodToken+"/"+tc.method || gotField != tc.field || gotName != "clip.bin" || gotCaption != "cap" {
			t.Fatalf("%s: path=%q field=%q name=%q caption=%q", tc.method, gotPath, gotField, gotName, gotCaption)
		}
	}
}

func TestAttachmentPicksTheLargestPhotoAndNamesTheFile(t *testing.T) {
	msg := Message{Photo: []PhotoSize{{FileID: "small"}, {FileID: "large"}}}
	kind, file, name, ok := msg.Attachment()
	if !ok || kind != "photo" || file.FileID != "large" || name != "photo.jpg" {
		t.Fatalf("kind=%q file=%+v name=%q ok=%v", kind, file, name, ok)
	}
	doc := Message{Document: &File{FileID: "d", FileName: "report.pdf"}}
	if kind, _, name, ok := doc.Attachment(); !ok || kind != "document" || name != "report.pdf" {
		t.Fatalf("document: kind=%q name=%q ok=%v", kind, name, ok)
	}
	vid := Message{Video: &File{FileID: "v"}}
	if kind, _, name, ok := vid.Attachment(); !ok || kind != "video" || name != "video.mp4" {
		t.Fatalf("video: kind=%q name=%q ok=%v", kind, name, ok)
	}
	if _, _, _, ok := (&Message{Text: "hi"}).Attachment(); ok {
		t.Fatal("a text message has no attachment")
	}
}

func TestDownloadFileFetchesFromTheFileEndpoint(t *testing.T) {
	var path string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path = r.URL.Path
		w.Write([]byte("file bytes"))
	}))
	defer ts.Close()
	c := NewClient(ts.Client())
	c.Base = ts.URL
	raw, err := c.DownloadFile(context.Background(), goodToken, "documents/file_1.pdf")
	if err != nil || string(raw) != "file bytes" {
		t.Fatalf("raw=%q err=%v", raw, err)
	}
	if path != "/file/bot"+goodToken+"/documents/file_1.pdf" {
		t.Fatalf("path %q", path)
	}
	if _, err := c.DownloadFile(context.Background(), goodToken, "../etc/passwd"); err == nil {
		t.Fatal("a path escape must be refused")
	}
}

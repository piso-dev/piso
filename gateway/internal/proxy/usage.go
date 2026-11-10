package proxy

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"math"
	"net/http"
	"strings"
	"sync"

	"piso/gateway/internal/store"
)

// generationProvider identifies only supported model endpoints, not arbitrary
// JSON traffic. The endpoint URL is the provider key (not the mutable pin).
func generationProvider(req *http.Request) string {
	if req.Method != http.MethodPost {
		return ""
	}
	for _, suffix := range []string{"/chat/completions", "/responses", "/messages", "/completions"} {
		if strings.HasSuffix(req.URL.Path, suffix) {
			return req.URL.Scheme + "://" + req.URL.Host + strings.TrimSuffix(req.URL.Path, suffix)
		}
	}
	return ""
}

func (h *Handler) observeUsage(resp *http.Response, req *http.Request, body []byte, rec *store.Record) {
	provider := generationProvider(req)
	if provider == "" {
		return
	}
	// Avoid retaining request payload: extract only the model id.
	var payload struct {
		Model string `json:"model"`
	}
	_ = json.Unmarshal(body, &payload)
	// Snapshot the worker's git context before building the usage row, so the
	// durable ledger can answer "which project/branch did this spend come from"
	// even after the worker's checkout moves on.
	h.Store.SnapshotLabels(rec)
	u := store.RequestUsage{RequestID: rec.RequestID, Worker: rec.Worker, Project: rec.Project, Branch: rec.Branch, Commit: rec.Commit, Provider: provider, Model: boundedModel(payload.Model), StartedAt: rec.Ts.UnixMilli(), Status: "pending"}
	u.Price = h.Store.UsagePrice(provider, u.Model)
	rec.Usage = &u
	if err := h.Store.SaveUsage(u); err != nil {
		log.Printf("usage: persist pending request: %v", err)
	}
	o := &usageObserver{ReadCloser: resp.Body, u: u, sse: strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")}
	o.finish = func(u store.RequestUsage) {
		if err := h.Store.SaveUsage(u); err != nil {
			log.Printf("usage: persist completed request: %v", err)
		}
	}
	resp.Body = o
}

func boundedModel(model string) string {
	if len(model) > 256 {
		return ""
	}
	// The model label is displayed and persisted; do not accept control bytes.
	if strings.IndexFunc(model, func(r rune) bool { return r < 32 || r == 127 }) >= 0 {
		return ""
	}
	return model
}

// usageObserver tees bytes as they are consumed; it never buffers a response
// before forwarding and never changes wire bytes. At most 1MiB is held for a
// JSON response/SSE line. Oversized or malformed payloads become unknown.
type usageObserver struct {
	io.ReadCloser
	u        store.RequestUsage
	sse      bool
	buf      []byte
	overflow bool
	seen     bool
	once     sync.Once
	finish   func(store.RequestUsage)
}

const usageBufferLimit = 1 << 20

func (o *usageObserver) Read(p []byte) (int, error) {
	n, err := o.ReadCloser.Read(p)
	if n > 0 {
		o.feed(p[:n])
	}
	if err != nil {
		o.complete(err == io.EOF)
	}
	return n, err
}
func (o *usageObserver) Close() error { o.complete(false); return o.ReadCloser.Close() }
func (o *usageObserver) feed(p []byte) {
	if !o.sse {
		if !o.overflow {
			if len(o.buf)+len(p) > usageBufferLimit {
				o.buf = nil
				o.overflow = true
			} else {
				o.buf = append(o.buf, p...)
			}
		}
		return
	}
	for len(p) > 0 {
		i := bytes.IndexByte(p, '\n')
		part := p
		if i >= 0 {
			part = p[:i]
		}
		if !o.overflow {
			if len(o.buf)+len(part) > usageBufferLimit {
				o.buf = nil
				o.overflow = true
			} else {
				o.buf = append(o.buf, part...)
			}
		}
		if i < 0 {
			return
		}
		if !o.overflow {
			o.line(o.buf)
		}
		o.buf = nil
		o.overflow = false
		p = p[i+1:]
	}
}
func (o *usageObserver) line(line []byte) {
	line = bytes.TrimSpace(line)
	if bytes.HasPrefix(line, []byte("data:")) {
		o.parse(bytes.TrimSpace(line[5:]))
	}
}
func (o *usageObserver) complete(eof bool) {
	o.once.Do(func() {
		if eof && !o.overflow {
			if o.sse {
				o.line(o.buf)
			} else {
				o.parse(o.buf)
			}
		}
		// Interrupted streams cannot be called fully accounted, even if an early
		// message_start contained input usage. Preserve counts but not partial cost.
		if !eof || !o.seen {
			o.u.Status = "unknown"
			o.u.CostUSD = nil
		} else if o.u.CostUSD != nil {
			o.u.Status = "reported"
		} else {
			o.u.Status = "unknown"
			o.u.Estimate()
		}
		o.buf = nil
		o.finish(o.u)
	})
}
func (o *usageObserver) parse(b []byte) {
	var v map[string]json.RawMessage
	if json.Unmarshal(b, &v) != nil {
		return
	}
	// Responses API wraps the final response; Anthropic wraps message_start.
	for _, key := range []string{"response", "message"} {
		if nested := v[key]; len(nested) > 0 {
			o.parse(nested)
		}
	}
	if raw := v["model"]; len(raw) > 0 {
		var m string
		if json.Unmarshal(raw, &m) == nil && boundedModel(m) != "" {
			o.u.Model = m
			// A request-time price belongs only to the model it was captured for.
			if o.u.Price != nil && o.u.Price.Model != m {
				o.u.Price = nil
			}
		}
	}
	var usage map[string]json.RawMessage
	if json.Unmarshal(v["usage"], &usage) != nil {
		return
	}
	// Anthropic input_tokens excludes caches; OpenAI prompt/input tokens include
	// cache reads. Counts are cumulative snapshots, not deltas to be added.
	input, hasInput := usageNumber(usage, "prompt_tokens")
	openAI := hasInput
	if !hasInput {
		input, hasInput = usageNumber(usage, "input_tokens")
		_, openAI = usage["input_tokens_details"]
	}
	output, hasOutput := usageNumber(usage, "completion_tokens")
	if !hasOutput {
		output, hasOutput = usageNumber(usage, "output_tokens")
	}
	read, hasRead := usageNumber(usage, "cache_read_input_tokens")
	write, hasWrite := usageNumber(usage, "cache_creation_input_tokens")
	for _, key := range []string{"prompt_tokens_details", "input_tokens_details"} {
		var d map[string]json.RawMessage
		if json.Unmarshal(usage[key], &d) == nil {
			if n, ok := usageNumber(d, "cached_tokens"); ok {
				read, hasRead = n, true
				openAI = true
			}
		}
	}
	if hasRead {
		o.u.CacheRead = read
	}
	if hasWrite {
		o.u.CacheWrite = write
	}
	if hasInput {
		if openAI {
			input -= o.u.CacheRead
			if input < 0 {
				return
			}
		}
		o.u.Input = input
	}
	if hasOutput {
		o.u.Output = output
	}
	if hasInput || hasOutput {
		o.seen = true
	}
	if raw, ok := usage["cost"]; ok {
		var cost float64
		if json.Unmarshal(raw, &cost) == nil && cost >= 0 && !math.IsNaN(cost) && !math.IsInf(cost, 0) {
			o.u.CostUSD = &cost
		}
	}
}
func usageNumber(v map[string]json.RawMessage, key string) (int64, bool) {
	raw, ok := v[key]
	if !ok {
		return 0, false
	}
	var n int64
	if json.Unmarshal(raw, &n) != nil || n < 0 {
		return 0, false
	}
	return n, true
}

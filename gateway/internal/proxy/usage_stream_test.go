package proxy

import (
	"io"
	"strings"
	"testing"

	"piso/gateway/internal/store"
)

func TestUsageObserver(t *testing.T) {
	readPrice := 0.5
	writePrice := 3.0
	p := &store.UsagePrice{Model: "m", Input: 2, Output: 6, CacheRead: &readPrice, CacheWrite: &writePrice}
	cases := []struct {
		name, body                 string
		sse                        bool
		cost                       *float64
		input, output, read, write int64
		status                     string
	}{
		{"openai", `{"model":"m","usage":{"prompt_tokens":1000,"completion_tokens":500,"prompt_tokens_details":{"cached_tokens":200}}}`, false, ptr(.0047), 800, 500, 200, 0, "estimated"},
		{"openai streaming", "data: {\"model\":\"m\",\"choices\":[{\"delta\":{\"content\":\"hello\"}}]}\n\ndata: {\"usage\":{\"prompt_tokens\":1000,\"completion_tokens\":500}}\n\ndata: [DONE]\n\n", true, ptr(.005), 1000, 500, 0, 0, "estimated"},
		{"anthropic streaming", "event: message_start\ndata: {\"message\":{\"model\":\"m\",\"usage\":{\"input_tokens\":100,\"output_tokens\":1,\"cache_read_input_tokens\":200,\"cache_creation_input_tokens\":50}}}\n\nevent: message_delta\ndata: {\"usage\":{\"output_tokens\":20}}\n\n", true, ptr(.00057), 100, 20, 200, 50, "estimated"},
		{"responses streaming", "data: {\"type\":\"response.completed\",\"response\":{\"model\":\"m\",\"usage\":{\"input_tokens\":100,\"output_tokens\":20,\"input_tokens_details\":{\"cached_tokens\":50}}}}\n\n", true, ptr(.000245), 50, 20, 50, 0, "estimated"},
		{"reported zero", `{"usage":{"prompt_tokens":0,"completion_tokens":0,"cost":0}}`, false, ptr(0), 0, 0, 0, 0, "reported"},
		{"reported", `{"usage":{"prompt_tokens":1000,"completion_tokens":500,"cost":0.02}}`, false, ptr(.02), 1000, 500, 0, 0, "reported"},
		{"missing", `{"choices":[]}`, false, nil, 0, 0, 0, 0, "unknown"},
		{"malformed", `{"usage":`, false, nil, 0, 0, 0, 0, "unknown"},
		{"negative", `{"usage":{"prompt_tokens":-1,"completion_tokens":-5}}`, false, nil, 0, 0, 0, 0, "unknown"},
		{"overflow", strings.Repeat("x", usageBufferLimit+1), false, nil, 0, 0, 0, 0, "unknown"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var got store.RequestUsage
			calls := 0
			o := &usageObserver{ReadCloser: io.NopCloser(strings.NewReader(tc.body)), sse: tc.sse, u: store.RequestUsage{Model: "m", Price: p}, finish: func(u store.RequestUsage) { got = u; calls++ }}
			// Deliberately split every SSE/JSON field across reads.
			var wire strings.Builder
			buf := make([]byte, 7)
			for {
				n, err := o.Read(buf)
				wire.Write(buf[:n])
				if err != nil {
					if err != io.EOF {
						t.Fatal(err)
					}
					break
				}
			}
			o.Close()
			o.Close()
			if wire.String() != tc.body {
				t.Fatal("wire response changed")
			}
			if calls != 1 {
				t.Fatalf("completion calls %d", calls)
			}
			if got.Status != tc.status || got.Input != tc.input || got.Output != tc.output || got.CacheRead != tc.read || got.CacheWrite != tc.write {
				t.Fatalf("got %+v", got)
			}
			if tc.cost == nil {
				if got.CostUSD != nil {
					t.Fatalf("unexpected cost %v", *got.CostUSD)
				}
			} else if got.CostUSD == nil || abs(*got.CostUSD-*tc.cost) > 1e-12 {
				t.Fatalf("cost %+v want %v", got.CostUSD, *tc.cost)
			}
		})
	}
}
func ptr(f float64) *float64 { return &f }
func abs(f float64) float64 {
	if f < 0 {
		return -f
	}
	return f
}

func TestUsageInterruptedStream(t *testing.T) {
	var got store.RequestUsage
	o := &usageObserver{ReadCloser: io.NopCloser(strings.NewReader("")), sse: true, finish: func(u store.RequestUsage) { got = u }}
	o.feed([]byte("data: {\"usage\":{\"input_tokens\":100,\"output_tokens\":1,\"cost\":5}}\n\n"))
	o.Close()
	if got.Status != "unknown" || got.CostUSD != nil {
		t.Fatalf("partial usage claimed complete: %+v", got)
	}
}
func TestUnknownCachePriceAndActualModel(t *testing.T) {
	for _, body := range []string{`{"usage":{"prompt_tokens":100,"completion_tokens":10,"prompt_tokens_details":{"cached_tokens":50}}}`, `{"model":"other","usage":{"prompt_tokens":100,"completion_tokens":10}}`} {
		var got store.RequestUsage
		o := &usageObserver{ReadCloser: io.NopCloser(strings.NewReader(body)), u: store.RequestUsage{Model: "m", Price: &store.UsagePrice{Model: "m", Input: 2, Output: 6}}, finish: func(u store.RequestUsage) { got = u }}
		io.ReadAll(o)
		o.Close()
		if got.Status != "unknown" || got.CostUSD != nil {
			t.Fatalf("invented price: %+v", got)
		}
	}
}

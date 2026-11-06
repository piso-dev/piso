package proxy

import (
	"context"
	"io"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"piso/gateway/internal/store"
)

func TestUsageThroughHandler(t *testing.T) {
	dir := t.TempDir()
	st, err := store.New(filepath.Join(dir, "state.json"), filepath.Join(dir, "log.jsonl"), "", filepath.Join(dir, "activities.db"), 10)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	if err := st.SetUsagePrice(store.UsagePrice{Provider: "https://api.example.test/v1", Model: "model-a", Input: 2, Output: 6}); err != nil {
		t.Fatal(err)
	}
	// This is a generation request to a real handler path, not a direct parser call.
	h := New(nil, st, nil, nil)
	h.client = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"model":"model-a","usage":{"prompt_tokens":1000,"completion_tokens":500}}`)), Request: req}, nil
	})}
	req, _ := http.NewRequest(http.MethodPost, "https://api.example.test/v1/chat/completions", strings.NewReader(`{"model":"model-a"}`))
	req.Header.Set("Content-Type", "application/json")
	start := time.Now().UnixMilli()
	resp, _ := h.process(context.Background(), req, "https")
	if resp.StatusCode != 200 {
		t.Fatalf("status %d", resp.StatusCode)
	}
	if _, err := io.ReadAll(resp.Body); err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	records := st.Records(10)
	if len(records) != 1 || records[0].Usage == nil {
		t.Fatalf("log missing usage: %+v", records)
	}
	u := records[0].Usage
	if u.CostUSD == nil || *u.CostUSD != 0.005 || u.Status != "estimated" {
		t.Fatalf("usage: %+v", u)
	}
	// Both activity-block and worker-period views call this same half-open aggregation.
	for _, worker := range []string{"", records[0].Worker} {
		totals, err := st.UsageTotals(start, time.Now().UnixMilli()+1, worker, "", "")
		if err != nil {
			t.Fatal(err)
		}
		if len(totals) != 1 || totals[0].CostUSD != 0.005 || totals[0].Requests != 1 {
			t.Fatalf("totals: %+v", totals)
		}
	}
}

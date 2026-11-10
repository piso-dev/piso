package server

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"net/http"
	"strconv"
	"strings"
	"time"

	"piso/gateway/internal/store"
)

// Only documented, exact endpoints get a pricing adapter. A compatible model
// catalog is not evidence that prices have the same currency or units.
func automaticPricing(base string) bool {
	return store.NormalizeProviderKey(base) == "https://openrouter.ai/api/v1"
}

func catalogRate(raw json.RawMessage) *float64 {
	if len(raw) == 0 {
		return nil
	}
	var str string
	if json.Unmarshal(raw, &str) != nil {
		str = string(raw)
	}
	v, err := strconv.ParseFloat(str, 64)
	if err != nil || v < 0 || math.IsNaN(v) || math.IsInf(v, 0) || math.IsInf(v*1e6, 0) {
		return nil
	}
	v *= 1e6
	return &v
}

func openRouterPrice(base, model string, fields map[string]json.RawMessage) *store.UsagePrice {
	input, output := catalogRate(fields["prompt"]), catalogRate(fields["completion"])
	if input == nil || output == nil {
		return nil
	}
	p := &store.UsagePrice{Provider: store.NormalizeProviderKey(base), Model: model, Input: *input, Output: *output, CacheRead: catalogRate(fields["input_cache_read"]), CacheWrite: catalogRate(fields["input_cache_write"]), Source: "openrouter", FetchedAt: time.Now().UnixMilli()}
	// Non-token charges cannot be inferred from input/output usage. Missing,
	// malformed, or positive extra charges must not produce a falsely full cost.
	for key, raw := range fields {
		switch key {
		case "prompt", "completion", "input_cache_read", "input_cache_write":
			continue
		}
		if rate := catalogRate(raw); rate == nil || *rate != 0 {
			p.Incomplete = true
		}
	}
	return p
}

func (s *Server) saveProviderPricing(base string, prices []store.UsagePrice, fetchErr error) error {
	state := s.Store.UsageCatalog(base)
	state.CheckedAt = time.Now().UnixMilli()
	state.Error = ""
	if fetchErr != nil {
		state.Error = "Provider pricing catalog unavailable; last known rates retained."
	} else {
		state.FetchedAt = state.CheckedAt
	}
	return s.Store.SaveUsageCatalog(state, prices)
}

func (s *Server) refreshProviderPricing(ctx context.Context, p *store.PiProviderRec) error {
	if !automaticPricing(p.BaseURL) || piProviderIsLocal(p) {
		return nil
	}
	secret, ok := s.secretForPiProvider(p.SecretID)
	var prices []store.UsagePrice
	var fetchErr error
	if !ok || secret.Value == "" {
		fetchErr = errors.New("provider secret unavailable")
	} else {
		_, prices, fetchErr = s.providerCatalog(ctx, secret.Value, p.BaseURL)
	}
	if err := s.saveProviderPricing(p.BaseURL, prices, fetchErr); err != nil {
		return err
	}
	return fetchErr
}

// Inert until main starts it, like the other gateway background services.
// Hourly checks refresh daily, with a one-hour retry floor on failures.
func (s *Server) RunProviderPricing(ctx context.Context) {
	tick := time.NewTicker(time.Hour)
	defer tick.Stop()
	for {
		s.refreshDueProviderPrices(ctx)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
func (s *Server) refreshDueProviderPrices(ctx context.Context) {
	seen := map[string]bool{}
	for _, p := range s.Store.PiProviderStack() {
		if ctx.Err() != nil {
			return
		}
		key := store.NormalizeProviderKey(p.BaseURL)
		if seen[key] || !automaticPricing(key) || piProviderIsLocal(&p) {
			continue
		}
		seen[key] = true
		state := s.Store.UsageCatalog(key)
		now := time.Now().UnixMilli()
		if now-state.CheckedAt < time.Hour.Milliseconds() || state.Error == "" && now-state.FetchedAt < (24*time.Hour).Milliseconds() {
			continue
		}
		_ = s.refreshProviderPricing(ctx, &p)
	}
}

func (s *Server) handleProviderPricing(w http.ResponseWriter, r *http.Request) {
	p := s.Store.PiProviderByID(r.URL.Query().Get("id"))
	if p == nil {
		writeJSON(w, 404, map[string]string{"error": "provider not found"})
		return
	}
	if r.Method == http.MethodPost {
		if !automaticPricing(p.BaseURL) || piProviderIsLocal(p) {
			writeJSON(w, 409, map[string]string{"error": "Automatic pricing unavailable for this provider. Use manual rates."})
			return
		}
		// Errors are returned through persisted state; keep the cached rows visible.
		if err := s.refreshProviderPricing(r.Context(), p); err != nil && s.Store.UsageCatalog(p.BaseURL).Error == "" {
			writeJSON(w, 503, map[string]string{"error": "pricing storage unavailable"})
			return
		}
	}
	if r.Method == http.MethodPut || r.Method == http.MethodDelete {
		var input struct {
			Model      string   `json:"model"`
			Provider   string   `json:"provider,omitempty"` // ignored: binding comes from the saved provider
			Input      *float64 `json:"input"`
			Output     *float64 `json:"output"`
			CacheRead  *float64 `json:"cacheRead"`
			CacheWrite *float64 `json:"cacheWrite"`
		}
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&input); err != nil || strings.TrimSpace(input.Model) == "" || r.Method == http.MethodPut && (input.Input == nil || input.Output == nil) {
			writeJSON(w, 400, map[string]string{"error": "model and valid pricing required"})
			return
		}
		price := store.UsagePrice{Provider: p.BaseURL, Model: strings.TrimSpace(input.Model), CacheRead: input.CacheRead, CacheWrite: input.CacheWrite}
		if input.Input != nil {
			price.Input = *input.Input
		}
		if input.Output != nil {
			price.Output = *input.Output
		}
		var err error
		if r.Method == http.MethodDelete {
			err = s.Store.ResetUsagePrice(p.BaseURL, price.Model)
		} else {
			err = s.Store.SetUsagePrice(price)
		}
		if err != nil {
			writeJSON(w, 400, map[string]string{"error": err.Error()})
			return
		}
	}
	prices, err := s.Store.ProviderUsagePrices(p.BaseURL)
	if err != nil {
		writeJSON(w, 503, map[string]string{"error": "pricing storage unavailable"})
		return
	}
	writeJSON(w, 200, map[string]any{"automatic": automaticPricing(p.BaseURL) && !piProviderIsLocal(p), "state": s.Store.UsageCatalog(p.BaseURL), "prices": prices})
}

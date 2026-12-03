package observability

import (
	"context"
	"encoding/base64"
	"io"
	"net/http"
	"strings"
	"time"
)

// Timeout bounds one check. It matches the session client's timeout so a probe
// can never outlive the request that asked for it.
const Timeout = 30 * time.Second

// Health is what an unauthenticated reachability check learned about an origin.
// It is advisory: the dashboard shows it so an operator can tell a typo from a
// backend that is simply down. It is not an authorization check.
type Health struct {
	Host    string `json:"host"`
	State   string `json:"state"` // "ok" or "unexpected"
	Message string `json:"message,omitempty"`
}

// healthPath is the public endpoint each backend answers without a credential.
func healthPath(cfg Config) string {
	base := strings.TrimSuffix(cfg.BaseURL, "/")
	switch cfg.Provider {
	case ProviderVictoriaMetrics:
		return base + cfg.ClusterPrefix + "/health"
	case ProviderLoki:
		return base + "/ready"
	case ProviderGlitchTip:
		return base + "/api/0/"
	case ProviderGrafana:
		return base + "/api/health"
	case ProviderCoolify:
		return base + "/api/v1/health"
	}
	return base + "/"
}

// readPath is the cheapest call that proves a credential can read this backend.
// It is deliberately one of the same endpoints the tools use, so a green check
// means the connection works, not that some unrelated path does.
func readPath(cfg Config) string {
	switch cfg.Provider {
	case ProviderVictoriaMetrics, ProviderLoki:
		return cfg.Endpoint() + "/labels"
	case ProviderGlitchTip:
		return cfg.Endpoint() + "/organizations/"
	case ProviderGrafana:
		return cfg.Endpoint() + "/search?limit=1"
	case ProviderCoolify:
		return cfg.Endpoint() + "/version"
	}
	return cfg.Endpoint()
}

// readProof names what the authenticated call read, for the dashboard to show.
func readProof(p Provider) string {
	switch p {
	case ProviderVictoriaMetrics, ProviderLoki:
		return "label names"
	case ProviderGlitchTip:
		return "the organization list"
	case ProviderGrafana:
		return "the dashboard search index"
	case ProviderCoolify:
		return "the instance version"
	}
	return "the API root"
}

// ProbeHealth checks that an origin answers as the configured backend, with no
// credential attached. A typo, a wrong path prefix or an unrelated service on
// the port shows up here before any token is sent anywhere.
func ProbeHealth(ctx context.Context, client *http.Client, cfg Config) (Health, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Health{}, err
	}
	host := norm.AllowedHost()
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, healthPath(norm), nil)
	if err != nil {
		return Health{Host: host, State: "unexpected", Message: "could not build the health request"}, nil
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("User-Agent", "piso-observability")
	resp, err := pinned.Do(req)
	if err != nil {
		return Health{Host: host, State: "unexpected", Message: "the host did not answer; check the URL and the network path"}, nil
	}
	defer resp.Body.Close()
	// Drain a bounded amount so a chatty health endpoint cannot stall the check.
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	switch {
	case resp.StatusCode >= 200 && resp.StatusCode < 400:
		return Health{Host: host, State: "ok"}, nil
	case resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden:
		// Reachable, and it wants a credential. That is the expected shape for
		// an API root on some deployments.
		return Health{Host: host, State: "ok", Message: "the endpoint answered and requires a credential"}, nil
	default:
		return Health{Host: host, State: "unexpected", Message: "HTTP " + resp.Status}, nil
	}
}

// ProbeRead proves a credential can read through the provider's own API. The
// token is only ever sent to the origin the operator confirmed, because the
// caller builds this from the same config it is about to save.
func ProbeRead(ctx context.Context, client *http.Client, cfg Config, token string) (string, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return "", err
	}
	if norm.Auth != AuthNone && token == "" {
		return "", &APIError{Provider: norm.Provider, Method: http.MethodGet, Message: "credential is missing"}
	}
	if client == nil {
		client = http.DefaultClient
	}
	target := readPath(norm)
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return "", &APIError{Provider: norm.Provider, Method: http.MethodGet, Message: "could not build the request"}
	}
	switch norm.Auth {
	case AuthNone:
	case AuthBasic:
		req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token)))
	default:
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-observability")
	resp, err := pinned.Do(req)
	if err != nil {
		return "", &APIError{Provider: norm.Provider, Method: http.MethodGet, Message: "request failed; check connectivity or retry"}
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return "", &APIError{Provider: norm.Provider, Method: http.MethodGet, Path: strings.TrimPrefix(target, strings.TrimSuffix(norm.BaseURL, "/")), Status: resp.StatusCode, Message: redact(upstreamMessage(raw, resp.StatusCode), token)}
	}
	return readProof(norm.Provider), nil
}

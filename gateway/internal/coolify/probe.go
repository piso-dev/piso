package coolify

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"strings"
)

// probeMaxBody bounds a health or version reply. Both are a single short
// string, so anything larger is a proxy or an error page.
const probeMaxBody = 64 << 10

// Health is the unauthenticated identity probe result. It answers "is this
// origin a Coolify API at the path Piso uses?" without sending a credential.
type Health struct {
	Host string `json:"host"`
	// State is "ok" when the Coolify health endpoint answers, "migrating"
	// while its database migrations run, "other" when the host answers
	// something else at the API path, and "unreachable" when no HTTP
	// response arrived.
	State string `json:"state"`
	// Message explains a non-ok state in one short sentence.
	Message string `json:"message,omitempty"`
}

// ProbeHealth reads the documented unauthenticated health endpoint. A
// malformed URL is an error; every network outcome is a Health value, so the
// caller can render a specific reason instead of a generic failure.
func ProbeHealth(ctx context.Context, client *http.Client, cfg Config) (Health, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return Health{}, err
	}
	h := Health{Host: norm.AllowedHost()}
	status, body, err := rawGet(ctx, client, norm, "", "/health")
	if err != nil {
		h.State, h.Message = "unreachable", TransportMessage(err)
		return h, nil
	}
	switch {
	case status == http.StatusOK && strings.EqualFold(strings.TrimSpace(body), "OK"):
		h.State = "ok"
	case status == http.StatusServiceUnavailable:
		h.State = "migrating"
		h.Message = "Coolify answered, but its database migrations are not finished."
	case status == http.StatusUnauthorized || status == http.StatusForbidden:
		h.State = "other"
		h.Message = fmt.Sprintf("the URL answered HTTP %d at the Coolify API path without a token; an authenticating proxy may sit in front", status)
	case status == http.StatusNotFound:
		h.State = "other"
		h.Message = "no Coolify health endpoint at that URL; check the instance address"
	default:
		h.State = "other"
		h.Message = fmt.Sprintf("the URL answered HTTP %d for the Coolify health endpoint", status)
	}
	return h, nil
}

// ProbeVersion reads the authenticated version endpoint. It is the first call
// that carries the token, so a caller must confirm the destination first.
func ProbeVersion(ctx context.Context, client *http.Client, cfg Config, token string) (string, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return "", err
	}
	if strings.TrimSpace(token) == "" {
		return "", fmt.Errorf("coolify API token is missing")
	}
	status, body, err := rawGet(ctx, client, norm, token, "/version")
	if err != nil {
		return "", err
	}
	if status != http.StatusOK {
		return "", &APIError{Method: http.MethodGet, Path: "/version", Status: status, Message: upstreamMessage([]byte(body))}
	}
	return cleanVersion(body), nil
}

// rawGet performs one unauthenticated-or-token GET and returns the status and
// a bounded body. The health and version endpoints answer with text, not JSON,
// so this does not decode.
func rawGet(ctx context.Context, client *http.Client, cfg Config, token, path string) (int, string, error) {
	if client == nil {
		client = http.DefaultClient
	}
	norm, err := cfg.Normalize()
	if err != nil {
		return 0, "", err
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, norm.Endpoint()+path, nil)
	if err != nil {
		return 0, "", fmt.Errorf("could not build the Coolify request")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Accept", "text/html, application/json")
	req.Header.Set("User-Agent", "piso-coolify")
	resp, err := pinned.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, probeMaxBody+1))
	if readErr != nil || len(raw) > probeMaxBody {
		return resp.StatusCode, "", fmt.Errorf("coolify response could not be read")
	}
	return resp.StatusCode, string(raw), nil
}

// cleanVersion unwraps a version reply that may be a bare string or a JSON
// string, and bounds it so a wrong host cannot inject a paragraph.
func cleanVersion(body string) string {
	v := strings.TrimSpace(body)
	var quoted string
	if json.Unmarshal([]byte(v), &quoted) == nil {
		v = quoted
	}
	v = strings.TrimSpace(strings.Trim(v, `"`))
	if len(v) > 64 {
		v = v[:64]
	}
	return v
}

// TransportMessage turns a Go transport error into one short sentence, so a
// wrong host, a bad certificate, and a refused connection read differently
// from one another and from an HTTP rejection.
func TransportMessage(err error) string {
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var unknown x509.UnknownAuthorityError
	var hostErr x509.HostnameError
	var invalid x509.CertificateInvalidError
	var opErr *net.OpError
	switch {
	case errors.As(err, &dnsErr):
		return "host not found"
	case errors.As(err, &certErr), errors.As(err, &unknown), errors.As(err, &hostErr), errors.As(err, &invalid):
		return "the HTTPS certificate was not accepted"
	case errors.Is(err, context.DeadlineExceeded), os.IsTimeout(err):
		return "the instance did not respond in time"
	case errors.As(err, &opErr):
		return "the connection was refused or dropped"
	default:
		return "the instance could not be reached"
	}
}

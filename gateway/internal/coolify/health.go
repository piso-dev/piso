package coolify

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// maxHealthBody bounds a health reply. The contract is a tiny JSON object, so a
// larger body is an error page or a proxy reply, not the app.
const maxHealthBody = 64 << 10

// AppHealth is one reply from an application's health endpoint. It is the
// app-side release contract: the immutable tag the process runs, when the
// process started, and how long it has been up.
type AppHealth struct {
	Tag           string `json:"tag"`
	StartedAt     string `json:"startedAt"`
	UptimeSeconds int    `json:"uptimeSeconds"`
}

// ProbeApplicationHealth GETs a health URL and decodes the release contract. It
// refuses redirects, bounds the body, and requires a 2xx JSON reply. It is a
// read, so it carries no credential and never follows a server-supplied location.
func ProbeApplicationHealth(ctx context.Context, client *http.Client, healthURL string) (AppHealth, error) {
	u, err := url.Parse(strings.TrimSpace(healthURL))
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil {
		return AppHealth{}, fmt.Errorf("invalid health URL")
	}
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return AppHealth{}, fmt.Errorf("could not build the health request")
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-coolify")
	resp, err := pinned.Do(req)
	if err != nil {
		if ctxErr := ctx.Err(); ctxErr != nil {
			return AppHealth{}, ctxErr
		}
		return AppHealth{}, fmt.Errorf("health request failed: %s", TransportMessage(err))
	}
	defer resp.Body.Close()
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, maxHealthBody+1))
	if readErr != nil || len(raw) > maxHealthBody {
		return AppHealth{}, fmt.Errorf("health response could not be read")
	}
	if resp.StatusCode < 200 || resp.StatusCode > 299 {
		return AppHealth{}, fmt.Errorf("health returned HTTP %d", resp.StatusCode)
	}
	var out AppHealth
	if err := json.Unmarshal(raw, &out); err != nil {
		return AppHealth{}, fmt.Errorf("health response was not JSON")
	}
	return out, nil
}

// ApplicationHealthURL builds the probe URL for one application. An explicit
// override wins. Otherwise the application's routed FQDN (the first of a
// comma-separated list) is joined with the health path. An empty result means
// the application has no routable URL, so the release can only be gated on
// Coolify's deployment status.
func ApplicationHealthURL(ctx context.Context, client *http.Client, cfg Config, token, applicationUUID, override, healthPath string) (string, string) {
	if u := strings.TrimSpace(override); u != "" {
		return u, ""
	}
	path := strings.TrimSpace(healthPath)
	if path == "" {
		return "", "no healthPath"
	}
	app, err := GetApplication(ctx, client, cfg, token, applicationUUID)
	if err != nil {
		return "", "could not read the application"
	}
	fqdn := firstFQDN(app.FQDN)
	if fqdn == "" {
		return "", "no routed FQDN"
	}
	return joinHealthURL(fqdn, path), ""
}

// firstFQDN returns the first domain of a Coolify fqdn value, which may be a
// comma-separated list. It guarantees a scheme.
func firstFQDN(fqdn string) string {
	for _, part := range strings.Split(fqdn, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		if !strings.Contains(part, "://") {
			part = "https://" + part
		}
		u, err := url.Parse(part)
		if err != nil || u.Host == "" {
			continue
		}
		return u.String()
	}
	return ""
}

// joinHealthURL appends a health path to an origin.
func joinHealthURL(origin, path string) string {
	return strings.TrimRight(origin, "/") + "/" + strings.TrimLeft(path, "/")
}

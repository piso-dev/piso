package egress

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"time"
)

// Checkin verifies a provisioned application token directly on the local
// gateway's worker listener. It never uses ambient proxy settings or redirects.
func Checkin(ctx context.Context, gateway, token string) error {
	host, _, err := net.SplitHostPort(gateway)
	if err != nil || token == "" {
		return errors.New("gateway and application token required")
	}
	req, err := http.NewRequestWithContext(ctx, "POST", "http://"+net.JoinHostPort(host, "8083")+"/api/v1/worker/application/checkin", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	tr := &http.Transport{Proxy: nil}
	defer tr.CloseIdleConnections()
	client := &http.Client{Transport: tr, Timeout: 5 * time.Second, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	resp, err := client.Do(req)
	if err != nil {
		return errors.New("application gateway unavailable")
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return errors.New("application registration refused")
	}
	var out struct {
		Slug string `json:"slug"`
	}
	if json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&out) != nil || out.Slug == "" {
		return errors.New("invalid application registration response")
	}
	return nil
}

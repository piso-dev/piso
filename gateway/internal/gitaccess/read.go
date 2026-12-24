package gitaccess

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// ErrFileNotFound means the file does not exist at the requested ref. It is a
// normal "not there yet" for a caller that requires a file, not a transport
// failure.
var ErrFileNotFound = errors.New("file not found")

// ReadFile reads one repository file at a ref. The repository is "owner/name"
// and path is repository-relative with no leading slash. It reads through the
// contents API, which Gitea and GitHub both serve at the same path and encode
// as base64. The API base and token come from the pinned connection, so a
// server-supplied URL is never followed and the token never leaves the host.
func ReadFile(ctx context.Context, client *http.Client, c Config, token, repository, ref, path string) ([]byte, error) {
	normalized, _, err := c.Normalize()
	if err != nil {
		return nil, fmt.Errorf("invalid Git connection configuration")
	}
	c = normalized
	owner, name, ok := splitRepository(repository)
	if !ok {
		return nil, fmt.Errorf("repository must be owner/name")
	}
	ref = strings.TrimSpace(ref)
	if ref == "" || strings.ContainsAny(ref, "/\\?# ") || strings.Contains(ref, "..") {
		return nil, fmt.Errorf("invalid ref")
	}
	path = strings.TrimPrefix(strings.TrimSpace(path), "/")
	if path == "" || strings.Contains(path, "..") {
		return nil, fmt.Errorf("invalid file path")
	}
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	endpoint := c.APIBase() + "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) +
		"/contents/" + escapeFilePath(path) + "?ref=" + url.QueryEscape(ref)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, fmt.Errorf("invalid file endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-git-read")
	resp, err := pinned.Do(req)
	if err != nil {
		return nil, fmt.Errorf("file read failed; check connectivity or retry")
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotFound {
		return nil, ErrFileNotFound
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("file read returned HTTP %d; check the token or retry", resp.StatusCode)
	}
	raw, readErr := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
	if readErr != nil || len(raw) > 1<<20 {
		return nil, fmt.Errorf("file response could not be read")
	}
	var wire struct {
		Content  string `json:"content"`
		Encoding string `json:"encoding"`
	}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, fmt.Errorf("invalid file response")
	}
	if !strings.EqualFold(strings.TrimSpace(wire.Encoding), "base64") {
		// A directory listing or an unencoded payload: callers treat this as
		// "not a file I can read", not as content.
		if wire.Content == "" {
			return nil, fmt.Errorf("file response carried no content")
		}
		return []byte(wire.Content), nil
	}
	decoded, decodeErr := base64.StdEncoding.DecodeString(strings.ReplaceAll(wire.Content, "\n", ""))
	if decodeErr != nil {
		return nil, fmt.Errorf("file content could not be decoded")
	}
	return decoded, nil
}

// escapeFilePath escapes each path segment but keeps the separators, so a
// repository-relative path is passed through as path components rather than
// one escaped string.
func escapeFilePath(path string) string {
	segments := strings.Split(path, "/")
	for i, segment := range segments {
		segments[i] = url.PathEscape(segment)
	}
	return strings.Join(segments, "/")
}

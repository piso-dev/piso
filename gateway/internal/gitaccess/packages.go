package gitaccess

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
)

// PackageVersionExists reports whether a package version has been published at
// the instance. It is the image-existence check for a release gate: the caller
// polls it with the same token used for the repository. A container image is
// the package type "container"; the name and version are the image's.
//
// A 404 means "not yet", not an error. A denied read returns an error that
// names the missing scope.
func PackageVersionExists(ctx context.Context, client *http.Client, c Config, token, owner, packageType, name, version string) (bool, error) {
	normalized, _, err := c.Normalize()
	if err != nil {
		return false, fmt.Errorf("invalid Git connection configuration")
	}
	c = normalized
	owner = strings.TrimSpace(owner)
	packageType = strings.TrimSpace(packageType)
	name = strings.TrimSpace(name)
	version = strings.TrimSpace(version)
	if !component.MatchString(owner) {
		return false, fmt.Errorf("invalid package owner")
	}
	if packageType == "" {
		packageType = "container"
	}
	if !component.MatchString(packageType) {
		return false, fmt.Errorf("invalid package type")
	}
	if name == "" || strings.ContainsAny(name, "/\\?#") || strings.Contains(name, "..") {
		return false, fmt.Errorf("invalid package name")
	}
	if version == "" || strings.ContainsAny(version, "/\\?#") || strings.Contains(version, "..") {
		return false, fmt.Errorf("invalid package version")
	}
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	path := "/packages/" + url.PathEscape(owner) + "/" + url.PathEscape(packageType) + "/" + url.PathEscape(name) + "/" + url.PathEscape(version)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.APIBase()+path, nil)
	if err != nil {
		return false, fmt.Errorf("invalid package endpoint")
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", "piso-git-image-gate")
	resp, err := pinned.Do(req)
	if err != nil {
		return false, fmt.Errorf("package read failed; check connectivity or retry")
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
		return true, nil
	case http.StatusNotFound:
		return false, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return false, fmt.Errorf("Git server denied the package read (HTTP %d); grant the token package read scope", resp.StatusCode)
	default:
		return false, fmt.Errorf("package read returned HTTP %d; check the token or retry", resp.StatusCode)
	}
}

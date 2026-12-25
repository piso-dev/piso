package gitaccess

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"

	"golang.org/x/crypto/nacl/box"
)

// SecretSpec is one repository Actions secret to write. Value is the plaintext
// at execute time. The caller resolves any $input:/$secret: reference before
// this call, so a value never enters a plan record or a log.
type SecretSpec struct {
	Name  string
	Value string
}

// SecretError never includes upstream response bodies or secret values. A
// write is an idempotent upsert, so a lost response is Retryable, not
// Ambiguous: repeating it with the same value is safe.
type SecretError struct {
	Message   string
	Ambiguous bool
	Retryable bool
}

func (e *SecretError) Error() string { return e.Message }

var secretName = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func validSecretName(name string) bool { return len(name) <= 100 && secretName.MatchString(name) }

// splitRepository accepts exactly one owner and one repository component.
func splitRepository(repository string) (string, string, bool) {
	parts := strings.Split(repository, "/")
	if len(parts) != 2 || !component.MatchString(parts[0]) || !component.MatchString(parts[1]) {
		return "", "", false
	}
	if parts[0] == "." || parts[0] == ".." || parts[1] == "." || parts[1] == ".." {
		return "", "", false
	}
	return parts[0], parts[1], true
}

// SetActionsSecrets writes one or more Actions secrets to a repository. The
// two providers differ: GitHub encrypts the value with the repository's
// libsodium public key (a sealed box) under encrypted_value/key_id, while Gitea
// takes the plaintext under data and encrypts it at rest, and has no public-key
// endpoint. The public key is fetched once for GitHub only.
func SetActionsSecrets(ctx context.Context, client *http.Client, c Config, token, id, repository string, secrets []SecretSpec) error {
	fail := func(message string, ambiguous, retryable bool) error {
		return &SecretError{message, ambiguous, retryable}
	}
	owner, name, ok := splitRepository(repository)
	if !ok {
		return fail("repository must be one owner and one name", false, false)
	}
	if len(secrets) == 0 {
		return fail("at least one secret is required", false, false)
	}
	seen := map[string]bool{}
	for _, s := range secrets {
		if !validSecretName(s.Name) {
			return fail(fmt.Sprintf("invalid secret name %q", s.Name), false, false)
		}
		if seen[s.Name] {
			return fail(fmt.Sprintf("%s is declared more than once", s.Name), false, false)
		}
		seen[s.Name] = true
	}
	normalized, _, err := c.Normalize()
	if err != nil {
		return fail("invalid Git connection configuration", false, false)
	}
	c = normalized
	if client == nil {
		client = http.DefaultClient
	}
	pinned := *client
	pinned.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	request := func(method, endpoint string, body []byte) (int, []byte, error) {
		req, err := http.NewRequestWithContext(ctx, method, c.APIBase()+endpoint, bytes.NewReader(body))
		if err != nil {
			return 0, nil, err
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", "piso-git-actions-secrets")
		if body != nil {
			req.Header.Set("Content-Type", "application/json")
		}
		resp, err := pinned.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer resp.Body.Close()
		raw, err := io.ReadAll(io.LimitReader(resp.Body, 1<<20+1))
		if len(raw) > 1<<20 {
			err = fmt.Errorf("response too large")
		}
		return resp.StatusCode, raw, err
	}
	base := "/repos/" + url.PathEscape(owner) + "/" + url.PathEscape(name) + "/actions/secrets"
	var keyID, publicKey string
	if c.Provider == "github" {
		code, raw, err := request("GET", base+"/public-key", nil)
		if code == 401 || code == 403 {
			return fail(deniedSecrets(code), false, true)
		}
		if err != nil || code != 200 {
			return fail("Could not read the repository's Actions public key; check connectivity and token permissions", false, true)
		}
		var key struct {
			KeyID string `json:"key_id"`
			Key   string `json:"key"`
		}
		if json.Unmarshal(raw, &key) != nil || key.KeyID == "" || key.Key == "" {
			return fail("Git server returned an unexpected Actions public key", false, true)
		}
		keyID, publicKey = key.KeyID, key.Key
	}
	for _, s := range secrets {
		var payload []byte
		if c.Provider == "github" {
			sealed, err := sealBox(s.Value, publicKey)
			if err != nil {
				return fail("Could not encrypt a secret for the Git server", false, false)
			}
			payload, _ = json.Marshal(map[string]string{"encrypted_value": sealed, "key_id": keyID})
		} else {
			payload, _ = json.Marshal(map[string]string{"data": s.Value})
		}
		code, _, err := request("PUT", base+"/"+url.PathEscape(s.Name), payload)
		switch {
		case code == 401 || code == 403:
			return fail(deniedSecrets(code), false, true)
		case code == 404:
			return fail("The repository was not found; confirm the plan created it first", false, false)
		case code == 422:
			return fail(fmt.Sprintf("Git server rejected secret %q (HTTP 422). Check the name and the token scopes.", s.Name), false, false)
		case err != nil || (code != 201 && code != 204):
			return fail(fmt.Sprintf("Writing secret %q did not complete; the write is idempotent, so retry is safe.", s.Name), false, true)
		}
	}
	return nil
}

func deniedSecrets(status int) string {
	return fmt.Sprintf("Git server denied the Actions secret write (HTTP %d). Check the token scopes and the account's permission to manage repository secrets.", status)
}

// sealBox encrypts plaintext with a base64 libsodium public key using a sealed
// box (crypto_box_seal), which is what GitHub Actions expects. Gitea takes the
// value in plaintext over TLS.
func sealBox(plaintext, publicKeyB64 string) (string, error) {
	pub, err := base64.StdEncoding.DecodeString(publicKeyB64)
	if err != nil || len(pub) != 32 {
		return "", fmt.Errorf("invalid public key")
	}
	var key [32]byte
	copy(key[:], pub)
	sealed, err := box.SealAnonymous(nil, []byte(plaintext), &key, rand.Reader)
	if err != nil {
		return "", err
	}
	return base64.StdEncoding.EncodeToString(sealed), nil
}

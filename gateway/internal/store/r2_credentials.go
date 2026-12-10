package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/cloudflare"
)

// r2CredentialsTarget names the account and bucket the credentials belong to.
// The key pair itself is not in the target: it is read from the Cloudflare
// connection's write-only R2 token field, so it never enters the plan record.
type r2CredentialsTarget struct {
	AccountID string `json:"accountId"`
	Bucket    string `json:"bucket"`
}

// r2CredentialsResult is the non-secret half of the credentials. The endpoint
// and bucket are returned; the access key id and secret access key are secret
// outputs and are never serialized here.
type r2CredentialsResult struct {
	Endpoint string `json:"endpoint"`
	Bucket   string `json:"bucket"`
}

// r2CredentialsProvider exposes the connection's R2 token to a later step as
// secret outputs. It makes no network call. The token is provisioned once by
// the user on the connection, because Cloudflare's API cannot mint an R2 API
// token.
type r2CredentialsProvider struct{}

func (r2CredentialsProvider) Kind() string               { return ProviderCloudflare }
func (r2CredentialsProvider) Action() string             { return ActionR2Credentials }
func (r2CredentialsProvider) ConnectionKind() string     { return cloudflare.Kind }
func (r2CredentialsProvider) Inline() bool               { return true }
func (r2CredentialsProvider) InProgressStatus() string   { return "reading" }
func (r2CredentialsProvider) SuccessStatus() string      { return "ready" }
func (r2CredentialsProvider) MaxDuration() time.Duration { return 0 }
func (r2CredentialsProvider) Automatic(SecretRec) bool   { return false }

func (r2CredentialsProvider) Validate(target json.RawMessage) error {
	t, err := decodeR2CredentialsTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.AccountID) == "" {
		return fmt.Errorf("accountId is required")
	}
	return cloudflare.ValidateBucketName(t.Bucket)
}

func (r2CredentialsProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return fmt.Errorf("Cloudflare connection is unavailable")
	}
	if _, _, ok := SplitR2Token(secret.R2Token); !ok {
		return fmt.Errorf("the Cloudflare connection has no valid R2 token; add one before running this step")
	}
	return nil
}

func (r2CredentialsProvider) Ready(secret SecretRec, rec ExternalActionRec, prior map[string]json.RawMessage) (bool, string) {
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return false, "Cloudflare connection is unavailable"
	}
	if _, _, ok := SplitR2Token(secret.R2Token); !ok {
		return false, "the connection has no R2 token; add one first"
	}
	return true, ""
}

func (r2CredentialsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeR2CredentialsTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r2CredentialsResult{
		Endpoint: "https://" + t.AccountID + ".r2.cloudflarestorage.com",
		Bucket:   t.Bucket,
	})
}

func init() { registerActionProvider(r2CredentialsProvider{}) }

// SplitR2Token parses the connection's R2 token field. The token is stored as
// "accessKeyId:secretAccessKey"; both parts are required.
func SplitR2Token(token string) (accessKeyID, secretAccessKey string, ok bool) {
	token = strings.TrimSpace(token)
	id, secret, found := strings.Cut(token, ":")
	if !found || strings.TrimSpace(id) == "" || strings.TrimSpace(secret) == "" {
		return "", "", false
	}
	return strings.TrimSpace(id), strings.TrimSpace(secret), true
}

func decodeR2CredentialsTarget(target json.RawMessage) (r2CredentialsTarget, error) {
	var t r2CredentialsTarget
	if len(target) == 0 {
		return t, fmt.Errorf("r2 credentials target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("r2 credentials target is unreadable")
	}
	return t, nil
}

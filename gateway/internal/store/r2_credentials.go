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

// r2CredentialsTarget names the account and bucket to mint credentials for.
type r2CredentialsTarget struct {
	AccountID    string `json:"accountId"`
	Bucket       string `json:"bucket"`
	Jurisdiction string `json:"jurisdiction,omitempty"`
	ReadOnly     bool   `json:"readOnly,omitempty"`
}

// r2CredentialsResult is the non-secret half plus the secret outputs. The
// secret outputs are removed from every read, so the key pair reaches a later
// step and never a browser.
type r2CredentialsResult struct {
	Endpoint      string            `json:"endpoint"`
	Bucket        string            `json:"bucket"`
	SecretOutputs map[string]string `json:"secretOutputs"`
}

// r2CredentialsProvider mints an R2 API token scoped to one bucket and returns
// its S3 credentials as secret outputs. The connection's own token must be
// granted tokenCreate and must hold Cloudflare's "Account API Tokens Write".
type r2CredentialsProvider struct{}

func (r2CredentialsProvider) Kind() string               { return ProviderCloudflare }
func (r2CredentialsProvider) Action() string             { return ActionR2Credentials }
func (r2CredentialsProvider) ConnectionKind() string     { return cloudflare.Kind }
func (r2CredentialsProvider) Inline() bool               { return true }
func (r2CredentialsProvider) InProgressStatus() string   { return "minting" }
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
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(cloudflare.OpTokenCreate) {
		return fmt.Errorf("this Cloudflare connection does not permit minting R2 credentials")
	}
	return nil
}

func (r2CredentialsProvider) Ready(secret SecretRec, rec ExternalActionRec, prior map[string]json.RawMessage) (bool, string) {
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return false, "Cloudflare connection is unavailable"
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return false, err.Error()
	}
	if !cfg.Permits(cloudflare.OpTokenCreate) {
		return false, "the connection does not permit minting R2 credentials; grant it in the Cloudflare connection"
	}
	return true, ""
}

func (r2CredentialsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeR2CredentialsTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return nil, err
	}
	creds, err := cloudflare.CreateR2Credentials(ctx, client, cfg, secret.Value,
		"piso-r2-"+t.Bucket, t.Bucket, t.Jurisdiction, !t.ReadOnly)
	if err != nil {
		return nil, err
	}
	return json.Marshal(r2CredentialsResult{
		Endpoint: creds.Endpoint,
		Bucket:   creds.Bucket,
		SecretOutputs: map[string]string{
			"accessKeyId":     creds.AccessKeyID,
			"secretAccessKey": creds.SecretAccessKey,
		},
	})
}

func init() { registerActionProvider(r2CredentialsProvider{}) }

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

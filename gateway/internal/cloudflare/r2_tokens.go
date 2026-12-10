package cloudflare

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// R2 S3 credentials derived from an R2 API token. Cloudflare defines the pair
// as: the access key id is the API token's id, and the secret access key is the
// SHA-256 hash of the API token's value.
type R2Credentials struct {
	AccessKeyID     string `json:"accessKeyId"`
	SecretAccessKey string `json:"secretAccessKey"`
	Endpoint        string `json:"endpoint"`
	Bucket          string `json:"bucket"`
	TokenID         string `json:"tokenId,omitempty"`
}

// The R2 permission groups an account API token can carry.
const (
	PermissionR2BucketWrite = "Workers R2 Storage Bucket Item Write"
	PermissionR2BucketRead  = "Workers R2 Storage Bucket Item Read"
)

// PermissionGroup is one API-token permission group.
type PermissionGroup struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ListPermissionGroups returns the account's API-token permission groups, so
// the R2 group is found by name rather than a hard-coded id.
func ListPermissionGroups(ctx context.Context, client *http.Client, cfg Config, token string) ([]PermissionGroup, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return nil, err
	}
	env, err := call(ctx, client, norm, token, http.MethodGet,
		"/accounts/"+norm.AccountID+"/tokens/permission_groups", url.Values{"per_page": {"50"}}, nil)
	if err != nil {
		return nil, err
	}
	var groups []PermissionGroup
	if err := json.Unmarshal(env.Result, &groups); err != nil {
		return nil, &APIError{Method: http.MethodGet, Path: "/accounts/{account_id}/tokens/permission_groups", Message: "response was not a list of permission groups"}
	}
	return groups, nil
}

// CreateR2Credentials creates an account API token scoped to one R2 bucket and
// returns its S3 credentials. The connection token must permit token creation;
// a token without that permission is refused by Cloudflare and the error is
// surfaced unchanged. The minted token is not stored by Piso and is not revoked
// when a plan is rejected.
func CreateR2Credentials(ctx context.Context, client *http.Client, cfg Config, token, name, bucket, jurisdiction string, write bool) (R2Credentials, error) {
	norm, err := cfg.Normalize()
	if err != nil {
		return R2Credentials{}, err
	}
	if err := ValidateBucketName(bucket); err != nil {
		return R2Credentials{}, err
	}
	jurisdiction = strings.TrimSpace(jurisdiction)
	if jurisdiction == "" {
		jurisdiction = "default"
	}
	if strings.ContainsAny(jurisdiction, "_/ \t") {
		return R2Credentials{}, fmt.Errorf("jurisdiction %q is not a plain token", jurisdiction)
	}
	groupName := PermissionR2BucketRead
	if write {
		groupName = PermissionR2BucketWrite
	}
	groups, err := ListPermissionGroups(ctx, client, norm, token)
	if err != nil {
		return R2Credentials{}, err
	}
	groupID := ""
	for _, g := range groups {
		if g.Name == groupName {
			groupID = g.ID
			break
		}
	}
	if groupID == "" {
		return R2Credentials{}, fmt.Errorf("the account has no permission group named %q", groupName)
	}
	resource := fmt.Sprintf("com.cloudflare.edge.r2.bucket.%s_%s_%s", norm.AccountID, jurisdiction, bucket)
	body := map[string]any{
		"name": name,
		"policies": []map[string]any{{
			"effect":            "allow",
			"resources":         map[string]any{resource: "*"},
			"permission_groups": []map[string]any{{"id": groupID, "name": groupName}},
		}},
	}
	env, err := call(ctx, client, norm, token, http.MethodPost, "/accounts/"+norm.AccountID+"/tokens", nil, body)
	if err != nil {
		return R2Credentials{}, err
	}
	var created struct {
		ID    string `json:"id"`
		Value string `json:"value"`
	}
	if err := json.Unmarshal(env.Result, &created); err != nil || created.ID == "" || created.Value == "" {
		return R2Credentials{}, &APIError{Method: http.MethodPost, Path: "/accounts/{account_id}/tokens", Message: "the token was created but its value was not returned"}
	}
	sum := sha256.Sum256([]byte(created.Value))
	return R2Credentials{
		AccessKeyID:     created.ID,
		SecretAccessKey: hex.EncodeToString(sum[:]),
		Endpoint:        "https://" + norm.AccountID + ".r2.cloudflarestorage.com",
		Bucket:          bucket,
		TokenID:         created.ID,
	}, nil
}

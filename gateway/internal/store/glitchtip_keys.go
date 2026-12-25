package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/glitchtip"
	"piso/gateway/internal/observability"
)

// glitchtip/rotate_key replaces a leaked DSN key: it ensures a key with a new
// name exists, then deletes the old keys named by id or label. Either half may
// be omitted, so the action also covers "add a key" and "delete a key".
//
// It is human-approved and never automatic, because it changes what the running
// application may send events with.

type glitchtipRotateKeyTarget struct {
	Org     string `json:"org,omitempty"`
	Project string `json:"project"`
	// Create defaults to true. When false, only the deletes run.
	Create *bool `json:"create,omitempty"`
	// Name is the new key's name. Required when Create is true.
	Name string `json:"name,omitempty"`
	// DeleteKeyIDs names old keys by id. DeleteNames names them by their
	// name or label, resolved with one read.
	DeleteKeyIDs []string `json:"deleteKeyIds,omitempty"`
	DeleteNames  []string `json:"deleteNames,omitempty"`
}

type glitchtipRotateKeyProvider struct{ glitchtipConnection }

func (glitchtipRotateKeyProvider) Kind() string               { return ProviderGlitchTip }
func (glitchtipRotateKeyProvider) Action() string             { return ActionRotateKey }
func (glitchtipRotateKeyProvider) ConnectionKind() string     { return observability.Kind }
func (glitchtipRotateKeyProvider) Inline() bool               { return true }
func (glitchtipRotateKeyProvider) InProgressStatus() string   { return "rotating_key" }
func (glitchtipRotateKeyProvider) SuccessStatus() string      { return "key_rotated" }
func (glitchtipRotateKeyProvider) MaxDuration() time.Duration { return 0 }
func (glitchtipRotateKeyProvider) Automatic(SecretRec) bool   { return false }

func (glitchtipRotateKeyProvider) creating(t glitchtipRotateKeyTarget) bool {
	return t.Create == nil || *t.Create
}

func (p glitchtipRotateKeyProvider) Validate(target json.RawMessage) error {
	var t glitchtipRotateKeyTarget
	if err := json.Unmarshal(target, &t); err != nil {
		return fmt.Errorf("invalid GlitchTip rotate target")
	}
	if strings.TrimSpace(t.Project) == "" {
		return fmt.Errorf("project is required")
	}
	if p.creating(t) && strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("name is required for the new key")
	}
	if !p.creating(t) && len(t.DeleteKeyIDs) == 0 && len(t.DeleteNames) == 0 {
		return fmt.Errorf("provide name to create a key, or deleteKeyIds/deleteNames to delete one")
	}
	return nil
}

func (glitchtipRotateKeyProvider) Ready(secret SecretRec, rec ExternalActionRec, _ map[string]json.RawMessage) (bool, string) {
	return glitchtipConnectionReady(secret)
}

func (glitchtipRotateKeyProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	if ok, reason := glitchtipConnectionReady(secret); !ok {
		return fmt.Errorf("%s", reason)
	}
	return nil
}

func (p glitchtipRotateKeyProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	var t glitchtipRotateKeyTarget
	if err := json.Unmarshal(rec.Target, &t); err != nil {
		return nil, fmt.Errorf("invalid GlitchTip rotate target")
	}
	g, org, err := glitchtipContext(client, secret, t.Org)
	if err != nil {
		return nil, err
	}
	keys, err := g.Keys(ctx, org, strings.TrimSpace(t.Project))
	if err != nil {
		return nil, glitchtipActionError(err)
	}

	result := map[string]any{"deleted": []string{}}

	// Ensure the new key. A retry after a lost response reuses the key it
	// already created instead of minting a second one.
	var newKey *glitchtip.Key
	if p.creating(t) {
		name := strings.TrimSpace(t.Name)
		for i := range keys {
			if strings.EqualFold(keyName(keys[i]), name) {
				newKey = &keys[i]
				break
			}
		}
		if newKey == nil {
			k, err := g.CreateKey(ctx, org, strings.TrimSpace(t.Project), name)
			if err != nil {
				return nil, glitchtipActionError(err)
			}
			newKey = &k
			result["created"] = true
		} else {
			result["created"] = false
		}
		result["keyId"] = newKey.ID
		result["name"] = keyName(*newKey)
		result["dsn"] = strings.TrimSpace(newKey.DSN["public"])
	}

	// Resolve the old keys by id and by name/label, then delete them. A key
	// that is already gone is the outcome this step wanted, so a 404 is a
	// success and the step is idempotent.
	wanted := map[string]bool{}
	for _, id := range t.DeleteKeyIDs {
		if s := strings.TrimSpace(id); s != "" {
			wanted[s] = true
		}
	}
	for _, name := range t.DeleteNames {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		for i := range keys {
			if strings.EqualFold(keyName(keys[i]), name) {
				wanted[keys[i].ID] = true
			}
		}
	}
	if newKey != nil {
		delete(wanted, newKey.ID)
	}
	deleted := []string{}
	for id := range wanted {
		if err := g.DeleteKey(ctx, org, strings.TrimSpace(t.Project), id); err != nil && glitchtipStatus(err) != http.StatusNotFound {
			return nil, glitchtipActionError(err)
		}
		deleted = append(deleted, keyLabelByID(keys, id))
	}
	sort.Strings(deleted)
	result["deleted"] = deleted
	return json.Marshal(result)
}

// keyName is the label a key is known by: its name, or GlitchTip's label.
func keyName(k glitchtip.Key) string {
	if strings.TrimSpace(k.Name) != "" {
		return strings.TrimSpace(k.Name)
	}
	return strings.TrimSpace(k.Label)
}

func keyLabelByID(keys []glitchtip.Key, id string) string {
	for i := range keys {
		if keys[i].ID == id {
			return keyName(keys[i])
		}
	}
	return id
}

func init() { registerActionProvider(glitchtipRotateKeyProvider{}) }

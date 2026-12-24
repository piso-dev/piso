package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/umami"
)

// Umami tracked links (short links with a public slug). The actions mirror the
// website ones: create reconciles before it writes, update is idempotent,
// delete is destructive and treats an already-gone link as success, and a share
// create is additive.
//
// Every action pins the connection host at authoring time and requires the
// linkWrite grant on the connection.

// umamiLinkCreateTarget is the pinned payload of a link create.
type umamiLinkCreateTarget struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	URL    string `json:"url"`
	Slug   string `json:"slug"`
	TeamID string `json:"teamId,omitempty"`
	Host   string `json:"host"`
}

type umamiLinkCreateResult struct {
	LinkID  string `json:"linkId"`
	Name    string `json:"name"`
	URL     string `json:"url"`
	Slug    string `json:"slug"`
	Created bool   `json:"created"`
	Reused  bool   `json:"reused"`
}

type umamiLinkCreateProvider struct{}

func (umamiLinkCreateProvider) Kind() string               { return ProviderUmami }
func (umamiLinkCreateProvider) Action() string             { return ActionLinkCreate }
func (umamiLinkCreateProvider) ConnectionKind() string     { return umami.Kind }
func (umamiLinkCreateProvider) Inline() bool               { return true }
func (umamiLinkCreateProvider) InProgressStatus() string   { return "creating_link" }
func (umamiLinkCreateProvider) SuccessStatus() string      { return "link_created" }
func (umamiLinkCreateProvider) MaxDuration() time.Duration { return 0 }
func (umamiLinkCreateProvider) Automatic(SecretRec) bool   { return false }

func (umamiLinkCreateProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiLinkCreateTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.ID); err != nil {
		return err
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a link name is required")
	}
	if strings.TrimSpace(t.URL) == "" {
		return fmt.Errorf("a destination url is required")
	}
	if slug := strings.TrimSpace(t.Slug); len(slug) < 8 || len(slug) > 100 {
		return fmt.Errorf("slug must be 8 to 100 characters")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiLinkCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiLinkCreateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a link requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpLinkWrite) {
		return fmt.Errorf("this Umami connection no longer permits link writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the link was not created")
	}
	return nil
}

func (umamiLinkCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiLinkCreateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	link, created, err := umamiEnsureLink(ctx, client, cfg, secret.Value, t)
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(umamiLinkCreateResult{
		LinkID: link.ID, Name: link.Name, URL: link.URL, Slug: link.Slug,
		Created: created, Reused: !created,
	})
}

func (umamiLinkCreateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiLinkCreateTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Umami == nil {
		return nil, fmt.Errorf("Umami connection is unavailable")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

// umamiLinkUpdateTarget is the pinned payload of a link update.
type umamiLinkUpdateTarget struct {
	LinkID string `json:"linkId"`
	Name   string `json:"name,omitempty"`
	URL    string `json:"url,omitempty"`
	Slug   string `json:"slug,omitempty"`
	Host   string `json:"host"`
}

type umamiLinkUpdateProvider struct{}

func (umamiLinkUpdateProvider) Kind() string               { return ProviderUmami }
func (umamiLinkUpdateProvider) Action() string             { return ActionLinkUpdate }
func (umamiLinkUpdateProvider) ConnectionKind() string     { return umami.Kind }
func (umamiLinkUpdateProvider) Inline() bool               { return true }
func (umamiLinkUpdateProvider) InProgressStatus() string   { return "updating_link" }
func (umamiLinkUpdateProvider) SuccessStatus() string      { return "link_updated" }
func (umamiLinkUpdateProvider) MaxDuration() time.Duration { return 0 }
func (umamiLinkUpdateProvider) Automatic(SecretRec) bool   { return false }

func (umamiLinkUpdateProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiLinkUpdateTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.LinkID); err != nil {
		return err
	}
	if strings.TrimSpace(t.Name) == "" && strings.TrimSpace(t.URL) == "" && strings.TrimSpace(t.Slug) == "" {
		return fmt.Errorf("at least one of name, url or slug is required")
	}
	if slug := strings.TrimSpace(t.Slug); slug != "" && (len(slug) < 8 || len(slug) > 100) {
		return fmt.Errorf("slug must be 8 to 100 characters")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiLinkUpdateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiLinkUpdateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("updating a link requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpLinkWrite) {
		return fmt.Errorf("this Umami connection no longer permits link writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the link was not updated")
	}
	return nil
}

func (umamiLinkUpdateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiLinkUpdateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	link, err := umami.UpdateLink(ctx, client, cfg, secret.Value, t.LinkID, umami.LinkUpdate{Name: t.Name, URL: t.URL, Slug: t.Slug})
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(link)
}

func (umamiLinkUpdateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiLinkUpdateTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Umami == nil {
		return nil, fmt.Errorf("Umami connection is unavailable")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

// umamiLinkDeleteTarget is the pinned payload of a link delete.
type umamiLinkDeleteTarget struct {
	LinkID string `json:"linkId"`
	Host   string `json:"host"`
}

type umamiLinkDeleteProvider struct{}

func (umamiLinkDeleteProvider) Kind() string               { return ProviderUmami }
func (umamiLinkDeleteProvider) Action() string             { return ActionLinkDelete }
func (umamiLinkDeleteProvider) ConnectionKind() string     { return umami.Kind }
func (umamiLinkDeleteProvider) Inline() bool               { return true }
func (umamiLinkDeleteProvider) InProgressStatus() string   { return "deleting_link" }
func (umamiLinkDeleteProvider) SuccessStatus() string      { return "link_deleted" }
func (umamiLinkDeleteProvider) MaxDuration() time.Duration { return 0 }
func (umamiLinkDeleteProvider) Automatic(SecretRec) bool   { return false }

func (umamiLinkDeleteProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiLinkDeleteTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.LinkID); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiLinkDeleteProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiLinkDeleteTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("deleting a link requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpLinkWrite) {
		return fmt.Errorf("this Umami connection no longer permits link writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the link was not deleted")
	}
	return nil
}

func (umamiLinkDeleteProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiLinkDeleteTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	if err := umami.DeleteLink(ctx, client, cfg, secret.Value, t.LinkID); err != nil {
		if umami.IsNotFound(err) {
			return json.Marshal(map[string]any{"linkId": t.LinkID, "deleted": true, "alreadyGone": true})
		}
		return nil, umamiActionError(err)
	}
	return json.Marshal(map[string]any{"linkId": t.LinkID, "deleted": true, "alreadyGone": false})
}

func (umamiLinkDeleteProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiLinkDeleteTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Umami == nil {
		return nil, fmt.Errorf("Umami connection is unavailable")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

// umamiLinkShareCreateTarget is the pinned payload of a link share create.
type umamiLinkShareCreateTarget struct {
	LinkID string `json:"linkId"`
	Name   string `json:"name"`
	Host   string `json:"host"`
}

type umamiLinkShareCreateProvider struct{}

func (umamiLinkShareCreateProvider) Kind() string               { return ProviderUmami }
func (umamiLinkShareCreateProvider) Action() string             { return ActionLinkShareCreate }
func (umamiLinkShareCreateProvider) ConnectionKind() string     { return umami.Kind }
func (umamiLinkShareCreateProvider) Inline() bool               { return true }
func (umamiLinkShareCreateProvider) InProgressStatus() string   { return "sharing_link" }
func (umamiLinkShareCreateProvider) SuccessStatus() string      { return "link_shared" }
func (umamiLinkShareCreateProvider) MaxDuration() time.Duration { return 0 }
func (umamiLinkShareCreateProvider) Automatic(SecretRec) bool   { return false }

func (umamiLinkShareCreateProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiLinkShareCreateTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.LinkID); err != nil {
		return err
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a share name is required")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiLinkShareCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiLinkShareCreateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a link share requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpLinkWrite) {
		return fmt.Errorf("this Umami connection no longer permits link writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the share was not created")
	}
	return nil
}

func (umamiLinkShareCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiLinkShareCreateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	share, err := umami.CreateLinkShare(ctx, client, cfg, secret.Value, t.LinkID, t.Name)
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(share)
}

func (umamiLinkShareCreateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiLinkShareCreateTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Umami == nil {
		return nil, fmt.Errorf("Umami connection is unavailable")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

// umamiEnsureLink is the find-or-create used by link_create. A pinned id that
// already exists is reconciled; a mismatch is drift and is refused rather than
// overwritten.
func umamiEnsureLink(ctx context.Context, client *http.Client, cfg umami.Config, key string, t umamiLinkCreateTarget) (umami.Link, bool, error) {
	existing, err := umami.GetLink(ctx, client, cfg, key, t.ID)
	if err == nil {
		return umamiReconcileLink(existing, t)
	}
	if !umami.IsNotFound(err) {
		return umami.Link{}, false, err
	}
	link, err := umami.CreateLink(ctx, client, cfg, key, umami.LinkInput{
		ID: t.ID, Name: t.Name, URL: t.URL, Slug: t.Slug, TeamID: t.TeamID,
	})
	if err == nil {
		return link, true, nil
	}
	if umami.IsIDInUse(err) {
		existing, gerr := umami.GetLink(ctx, client, cfg, key, t.ID)
		if gerr != nil {
			return umami.Link{}, false, gerr
		}
		return umamiReconcileLink(existing, t)
	}
	return umami.Link{}, false, err
}

func umamiReconcileLink(existing umami.Link, t umamiLinkCreateTarget) (umami.Link, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(existing.Slug), strings.TrimSpace(t.Slug)) ||
		!strings.EqualFold(strings.TrimSpace(existing.URL), strings.TrimSpace(t.URL)) {
		return umami.Link{}, false, fmt.Errorf("link %s already exists with slug %q and url %q; the target asks for slug %q and url %q",
			existing.ID, existing.Slug, existing.URL, t.Slug, t.URL)
	}
	return existing, false, nil
}

func decodeUmamiLinkCreateTarget(target json.RawMessage) (umamiLinkCreateTarget, error) {
	var t umamiLinkCreateTarget
	if len(target) == 0 || json.Unmarshal(target, &t) != nil {
		return t, fmt.Errorf("Umami link target is unreadable")
	}
	return t, nil
}

func decodeUmamiLinkUpdateTarget(target json.RawMessage) (umamiLinkUpdateTarget, error) {
	var t umamiLinkUpdateTarget
	if len(target) == 0 || json.Unmarshal(target, &t) != nil {
		return t, fmt.Errorf("Umami link target is unreadable")
	}
	return t, nil
}

func decodeUmamiLinkDeleteTarget(target json.RawMessage) (umamiLinkDeleteTarget, error) {
	var t umamiLinkDeleteTarget
	if len(target) == 0 || json.Unmarshal(target, &t) != nil {
		return t, fmt.Errorf("Umami link target is unreadable")
	}
	return t, nil
}

func decodeUmamiLinkShareCreateTarget(target json.RawMessage) (umamiLinkShareCreateTarget, error) {
	var t umamiLinkShareCreateTarget
	if len(target) == 0 || json.Unmarshal(target, &t) != nil {
		return t, fmt.Errorf("Umami link share target is unreadable")
	}
	return t, nil
}

func init() {
	registerActionProvider(umamiLinkCreateProvider{})
	registerActionProvider(umamiLinkUpdateProvider{})
	registerActionProvider(umamiLinkDeleteProvider{})
	registerActionProvider(umamiLinkShareCreateProvider{})
}

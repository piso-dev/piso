package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/umami"
)

// umamiWebsiteEnsureTarget is the pinned payload of a website ensure. The host
// is pinned at authoring time from the connection, so a connection repointed at
// another origin after review is refused rather than written to.
type umamiWebsiteEnsureTarget struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	Domain  string `json:"domain"`
	ShareID string `json:"shareId,omitempty"`
	TeamID  string `json:"teamId,omitempty"`
	Host    string `json:"host"`
}

type umamiWebsiteEnsureResult struct {
	WebsiteID string `json:"websiteId"`
	Name      string `json:"name"`
	Domain    string `json:"domain"`
	ShareID   string `json:"shareId,omitempty"`
	Created   bool   `json:"created"`
	Reused    bool   `json:"reused"`
}

// umamiWebsiteEnsureProvider finds or creates a website under a pinned id. It
// is inline: one call is fast, and a human approval is required because it
// creates a record in the operator's analytics account.
type umamiWebsiteEnsureProvider struct{}

func (umamiWebsiteEnsureProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteEnsureProvider) Action() string             { return ActionWebsiteEnsure }
func (umamiWebsiteEnsureProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteEnsureProvider) Inline() bool               { return true }
func (umamiWebsiteEnsureProvider) InProgressStatus() string   { return "ensuring" }
func (umamiWebsiteEnsureProvider) SuccessStatus() string      { return "ensured" }
func (umamiWebsiteEnsureProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteEnsureProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteEnsureProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteEnsureTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.ID); err != nil {
		return err
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a website name is required")
	}
	if _, err := umami.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiWebsiteEnsureProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteEnsureTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a website requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the website was not created")
	}
	return nil
}

// Execute finds or creates the website. Umami does not make a create idempotent
// on id (a duplicate answers 400 "ID already in use."), so the call reads the
// pinned id first, reuses a matching record, and creates only when the id is
// absent. A mismatch is drift and is refused rather than overwritten.
func (umamiWebsiteEnsureProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteEnsureTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	website, created, err := umamiEnsureWebsite(ctx, client, cfg, secret.Value, t)
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(umamiWebsiteEnsureResult{
		WebsiteID: website.ID,
		Name:      website.Name,
		Domain:    website.Domain,
		ShareID:   website.ShareID,
		Created:   created,
		Reused:    !created,
	})
}

// ExpandTarget pins the connection host into the target at authoring time.
func (umamiWebsiteEnsureProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteEnsureTarget(target)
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

func init() { registerActionProvider(umamiWebsiteEnsureProvider{}) }

// umamiWebsiteUpdateTarget is the pinned payload of a website update.
type umamiWebsiteUpdateTarget struct {
	WebsiteID string `json:"websiteId"`
	Name      string `json:"name,omitempty"`
	Domain    string `json:"domain,omitempty"`
	ShareID   string `json:"shareId,omitempty"`
	Host      string `json:"host"`
}

// umamiWebsiteUpdateProvider changes a website's name, domain or share id. It is
// naturally idempotent: the same update applied twice leaves the same record.
type umamiWebsiteUpdateProvider struct{}

func (umamiWebsiteUpdateProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteUpdateProvider) Action() string             { return ActionWebsiteUpdate }
func (umamiWebsiteUpdateProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteUpdateProvider) Inline() bool               { return true }
func (umamiWebsiteUpdateProvider) InProgressStatus() string   { return "updating" }
func (umamiWebsiteUpdateProvider) SuccessStatus() string      { return "updated" }
func (umamiWebsiteUpdateProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteUpdateProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteUpdateProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteUpdateTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.WebsiteID); err != nil {
		return err
	}
	if t.Name == "" && t.Domain == "" && t.ShareID == "" {
		return fmt.Errorf("at least one of name, domain or shareId is required")
	}
	if t.Domain != "" {
		if _, err := umami.NormalizeDomain(t.Domain); err != nil {
			return err
		}
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiWebsiteUpdateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteUpdateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("updating a website requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the website was not updated")
	}
	return nil
}

func (umamiWebsiteUpdateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteUpdateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	website, err := umami.UpdateWebsite(ctx, client, cfg, secret.Value, t.WebsiteID, umami.WebsiteUpdate{Name: t.Name, Domain: t.Domain, ShareID: t.ShareID})
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(website)
}

func (umamiWebsiteUpdateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteUpdateTarget(target)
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

func init() { registerActionProvider(umamiWebsiteUpdateProvider{}) }

// umamiWebsiteShareCreateTarget is the pinned payload of a share-link create.
type umamiWebsiteShareCreateTarget struct {
	WebsiteID string `json:"websiteId"`
	Name      string `json:"name"`
	ShareID   string `json:"shareId,omitempty"`
	Host      string `json:"host"`
}

// umamiWebsiteShareCreateProvider adds a share link to a website.
type umamiWebsiteShareCreateProvider struct{}

func (umamiWebsiteShareCreateProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteShareCreateProvider) Action() string             { return ActionWebsiteShareCreate }
func (umamiWebsiteShareCreateProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteShareCreateProvider) Inline() bool               { return true }
func (umamiWebsiteShareCreateProvider) InProgressStatus() string   { return "sharing" }
func (umamiWebsiteShareCreateProvider) SuccessStatus() string      { return "shared" }
func (umamiWebsiteShareCreateProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteShareCreateProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteShareCreateProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteShareCreateTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.WebsiteID); err != nil {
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

func (umamiWebsiteShareCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteShareCreateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a share link requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the share link was not created")
	}
	return nil
}

func (umamiWebsiteShareCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteShareCreateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	share, err := umami.CreateShare(ctx, client, cfg, secret.Value, t.WebsiteID, umami.ShareInput{Name: t.Name, ShareID: t.ShareID})
	if err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(share)
}

func (umamiWebsiteShareCreateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteShareCreateTarget(target)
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

func init() { registerActionProvider(umamiWebsiteShareCreateProvider{}) }

// umamiWebsiteIDTarget is the pinned payload of a website-scoped action that
// only needs the id.
type umamiWebsiteIDTarget struct {
	WebsiteID string `json:"websiteId"`
	Host      string `json:"host"`
}

// umamiWebsiteResetProvider clears a website's analytics data. It is
// destructive: the data cannot be recovered.
type umamiWebsiteResetProvider struct{}

func (umamiWebsiteResetProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteResetProvider) Action() string             { return ActionWebsiteReset }
func (umamiWebsiteResetProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteResetProvider) Inline() bool               { return true }
func (umamiWebsiteResetProvider) InProgressStatus() string   { return "resetting" }
func (umamiWebsiteResetProvider) SuccessStatus() string      { return "reset" }
func (umamiWebsiteResetProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteResetProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteResetProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteIDTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.WebsiteID); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiWebsiteResetProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteIDTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("resetting a website requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the website was not reset")
	}
	return nil
}

func (umamiWebsiteResetProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteIDTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	if err := umami.ResetWebsite(ctx, client, cfg, secret.Value, t.WebsiteID); err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(map[string]any{"websiteId": t.WebsiteID, "resetAt": time.Now().UTC()})
}

func (umamiWebsiteResetProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteIDTarget(target)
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

func init() { registerActionProvider(umamiWebsiteResetProvider{}) }

// umamiWebsiteDeleteProvider removes a website. It is destructive: the record
// and its analytics data cannot be recovered.
type umamiWebsiteDeleteProvider struct{}

func (umamiWebsiteDeleteProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteDeleteProvider) Action() string             { return ActionWebsiteDelete }
func (umamiWebsiteDeleteProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteDeleteProvider) Inline() bool               { return true }
func (umamiWebsiteDeleteProvider) InProgressStatus() string   { return "deleting" }
func (umamiWebsiteDeleteProvider) SuccessStatus() string      { return "deleted" }
func (umamiWebsiteDeleteProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteDeleteProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteDeleteProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteIDTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.WebsiteID); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiWebsiteDeleteProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteIDTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("deleting a website requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the website was not deleted")
	}
	return nil
}

func (umamiWebsiteDeleteProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteIDTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	if err := umami.DeleteWebsite(ctx, client, cfg, secret.Value, t.WebsiteID); err != nil {
		return nil, umamiActionError(err)
	}
	return json.Marshal(map[string]any{"websiteId": t.WebsiteID, "deleted": true})
}

func (umamiWebsiteDeleteProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteIDTarget(target)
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

func init() { registerActionProvider(umamiWebsiteDeleteProvider{}) }

// umamiWebsiteTransferTarget is the pinned payload of a website transfer.
type umamiWebsiteTransferTarget struct {
	WebsiteID string `json:"websiteId"`
	UserID    string `json:"userId,omitempty"`
	TeamID    string `json:"teamId,omitempty"`
	Host      string `json:"host"`
}

// umamiWebsiteTransferProvider moves a website to another user or team. It is
// destructive: the current owner loses access.
type umamiWebsiteTransferProvider struct{}

func (umamiWebsiteTransferProvider) Kind() string               { return ProviderUmami }
func (umamiWebsiteTransferProvider) Action() string             { return ActionWebsiteTransfer }
func (umamiWebsiteTransferProvider) ConnectionKind() string     { return umami.Kind }
func (umamiWebsiteTransferProvider) Inline() bool               { return true }
func (umamiWebsiteTransferProvider) InProgressStatus() string   { return "transferring" }
func (umamiWebsiteTransferProvider) SuccessStatus() string      { return "transferred" }
func (umamiWebsiteTransferProvider) MaxDuration() time.Duration { return 0 }
func (umamiWebsiteTransferProvider) Automatic(SecretRec) bool   { return false }

func (umamiWebsiteTransferProvider) Validate(target json.RawMessage) error {
	t, err := decodeUmamiWebsiteTransferTarget(target)
	if err != nil {
		return err
	}
	if _, err := umami.NormalizeID(t.WebsiteID); err != nil {
		return err
	}
	if (t.UserID == "") == (t.TeamID == "") {
		return fmt.Errorf("exactly one of userId or teamId is required")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (umamiWebsiteTransferProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeUmamiWebsiteTransferTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != umami.Kind || secret.Umami == nil {
		return fmt.Errorf("Umami connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("transferring a website requires a human approval")
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(umami.OpWebsiteWrite) {
		return fmt.Errorf("this Umami connection no longer permits website writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Umami connection destination changed; the website was not transferred")
	}
	return nil
}

func (umamiWebsiteTransferProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteTransferTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Umami.Normalize()
	if err != nil {
		return nil, err
	}
	if err := umami.TransferWebsite(ctx, client, cfg, secret.Value, t.WebsiteID, umami.TransferInput{UserID: t.UserID, TeamID: t.TeamID}); err != nil {
		return nil, umamiActionError(err)
	}
	owner := map[string]string{}
	if t.UserID != "" {
		owner["userId"] = t.UserID
	} else {
		owner["teamId"] = t.TeamID
	}
	return json.Marshal(map[string]any{"websiteId": t.WebsiteID, "owner": owner})
}

func (umamiWebsiteTransferProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeUmamiWebsiteTransferTarget(target)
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

func init() { registerActionProvider(umamiWebsiteTransferProvider{}) }

// umamiEnsureWebsite is the find-or-create used by the ensure action.
func umamiEnsureWebsite(ctx context.Context, client *http.Client, cfg umami.Config, key string, t umamiWebsiteEnsureTarget) (umami.Website, bool, error) {
	existing, err := umami.GetWebsite(ctx, client, cfg, key, t.ID)
	if err == nil {
		return umamiReconcile(existing, t)
	}
	if !umami.IsNotFound(err) {
		return umami.Website{}, false, err
	}
	website, err := umami.CreateWebsite(ctx, client, cfg, key, umami.WebsiteInput{
		ID:      t.ID,
		Name:    t.Name,
		Domain:  t.Domain,
		ShareID: t.ShareID,
		TeamID:  t.TeamID,
	})
	if err == nil {
		return website, true, nil
	}
	if umami.IsIDInUse(err) {
		// A concurrent create won the id. Re-read once and reconcile.
		existing, gerr := umami.GetWebsite(ctx, client, cfg, key, t.ID)
		if gerr != nil {
			return umami.Website{}, false, gerr
		}
		return umamiReconcile(existing, t)
	}
	return umami.Website{}, false, err
}

// umamiReconcile compares an existing website with the pinned target. A match
// is a reuse; a mismatch is drift and is refused, so a human re-reads and
// re-proposes instead of the call overwriting a record.
func umamiReconcile(existing umami.Website, t umamiWebsiteEnsureTarget) (umami.Website, bool, error) {
	if !strings.EqualFold(strings.TrimSpace(existing.Name), strings.TrimSpace(t.Name)) ||
		!strings.EqualFold(strings.TrimSpace(existing.Domain), strings.TrimSpace(t.Domain)) {
		return umami.Website{}, false, fmt.Errorf("website %s already exists with name %q and domain %q; the target asks for name %q and domain %q",
			existing.ID, existing.Name, existing.Domain, t.Name, t.Domain)
	}
	return existing, false, nil
}

func umamiActionError(err error) error {
	var apiErr *umami.APIError
	if errors.As(err, &apiErr) {
		return &ActionError{Retryable: false, Err: err}
	}
	return &ActionError{Retryable: false, Ambiguous: true, Err: err}
}

func decodeUmamiWebsiteEnsureTarget(target json.RawMessage) (umamiWebsiteEnsureTarget, error) {
	var t umamiWebsiteEnsureTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Umami website target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Umami website target is unreadable")
	}
	return t, nil
}

func decodeUmamiWebsiteUpdateTarget(target json.RawMessage) (umamiWebsiteUpdateTarget, error) {
	var t umamiWebsiteUpdateTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Umami website target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Umami website target is unreadable")
	}
	return t, nil
}

func decodeUmamiWebsiteShareCreateTarget(target json.RawMessage) (umamiWebsiteShareCreateTarget, error) {
	var t umamiWebsiteShareCreateTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Umami share target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Umami share target is unreadable")
	}
	return t, nil
}

func decodeUmamiWebsiteIDTarget(target json.RawMessage) (umamiWebsiteIDTarget, error) {
	var t umamiWebsiteIDTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Umami website target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Umami website target is unreadable")
	}
	return t, nil
}

func decodeUmamiWebsiteTransferTarget(target json.RawMessage) (umamiWebsiteTransferTarget, error) {
	var t umamiWebsiteTransferTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Umami transfer target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Umami transfer target is unreadable")
	}
	return t, nil
}

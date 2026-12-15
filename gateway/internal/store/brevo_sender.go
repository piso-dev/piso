package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/brevo"
)

// brevoSenderAddTarget is the pinned payload of a sender add. The host is
// pinned at authoring time from the connection, so a connection repointed at
// another origin after review is refused rather than written to.
type brevoSenderAddTarget struct {
	Email string `json:"email"`
	Name  string `json:"name"`
	Host  string `json:"host"`
}

type brevoSenderAddResult struct {
	Email   string `json:"email"`
	Name    string `json:"name"`
	ID      int64  `json:"id,omitempty"`
	Existed bool   `json:"existed,omitempty"`
}

// brevoSenderAddProvider authorizes an approved from-address. It is inline: one
// call is fast, and a human approval is required because it lets an application
// send mail as that address.
type brevoSenderAddProvider struct{}

func (brevoSenderAddProvider) Kind() string               { return ProviderBrevo }
func (brevoSenderAddProvider) Action() string             { return ActionSenderAdd }
func (brevoSenderAddProvider) ConnectionKind() string     { return brevo.Kind }
func (brevoSenderAddProvider) Inline() bool               { return true }
func (brevoSenderAddProvider) InProgressStatus() string   { return "adding" }
func (brevoSenderAddProvider) SuccessStatus() string      { return "added" }
func (brevoSenderAddProvider) MaxDuration() time.Duration { return 0 }
func (brevoSenderAddProvider) Automatic(SecretRec) bool   { return false }

func (brevoSenderAddProvider) Validate(target json.RawMessage) error {
	t, err := decodeBrevoSenderAddTarget(target)
	if err != nil {
		return err
	}
	if _, err := brevo.NormalizeEmail(t.Email); err != nil {
		return err
	}
	if strings.TrimSpace(t.Name) == "" {
		return fmt.Errorf("a sender name is required")
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (brevoSenderAddProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeBrevoSenderAddTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != brevo.Kind || secret.Brevo == nil {
		return fmt.Errorf("Brevo connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("adding a sender requires a human approval")
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(brevo.OpSenderWrite) {
		return fmt.Errorf("this Brevo connection no longer permits sender writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Brevo connection destination changed; the sender was not added")
	}
	return nil
}

func (brevoSenderAddProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeBrevoSenderAddTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return nil, err
	}
	s, existed, err := brevo.CreateSender(ctx, client, cfg, secret.Value, t.Email, t.Name)
	if err != nil {
		return nil, brevoActionError(err)
	}
	return json.Marshal(brevoSenderAddResult{Email: s.Email, Name: s.Name, ID: s.ID, Existed: existed})
}

// ExpandTarget pins the connection host into the target at authoring time.
func (brevoSenderAddProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeBrevoSenderAddTarget(target)
	if err != nil {
		return nil, err
	}
	if secret.Brevo == nil {
		return nil, fmt.Errorf("Brevo connection is unavailable")
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return nil, err
	}
	t.Host = cfg.AllowedHost()
	return json.Marshal(t)
}

func init() { registerActionProvider(brevoSenderAddProvider{}) }

func decodeBrevoSenderAddTarget(target json.RawMessage) (brevoSenderAddTarget, error) {
	var t brevoSenderAddTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Brevo sender target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Brevo sender target is unreadable")
	}
	return t, nil
}

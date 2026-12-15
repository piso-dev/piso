package store

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/zohomail"
)

// zohoMailboxCreateTarget is the pinned payload of a mailbox create. The
// password must be a $input: or $secret: reference, never a plaintext value, so
// it never enters the plan record, a read, an activity event, or a log.
type zohoMailboxCreateTarget struct {
	Domain              string `json:"domain"`
	Host                string `json:"host"`
	PrimaryEmailAddress string `json:"primaryEmailAddress"`
	Password            string `json:"password,omitempty"`
	FirstName           string `json:"firstName,omitempty"`
	LastName            string `json:"lastName,omitempty"`
	DisplayName         string `json:"displayName,omitempty"`
	Role                string `json:"role,omitempty"`
	OneTimePassword     bool   `json:"oneTimePassword,omitempty"`
}

type zohoMailboxCreateResult struct {
	Domain      string `json:"domain"`
	Address     string `json:"address"`
	DisplayName string `json:"displayName,omitempty"`
	Status      bool   `json:"status"`
	Existed     bool   `json:"existed,omitempty"`
}

// zohoMailboxCreateProvider creates one mailbox. It is inline: one call is fast
// enough to run inside the approval request, and a human approval is always
// required, because a mailbox is a billable account.
type zohoMailboxCreateProvider struct{}

func (zohoMailboxCreateProvider) Kind() string               { return ProviderZoho }
func (zohoMailboxCreateProvider) Action() string             { return ActionMailboxCreate }
func (zohoMailboxCreateProvider) ConnectionKind() string     { return zohomail.Kind }
func (zohoMailboxCreateProvider) Inline() bool               { return true }
func (zohoMailboxCreateProvider) InProgressStatus() string   { return "creating" }
func (zohoMailboxCreateProvider) SuccessStatus() string      { return "created" }
func (zohoMailboxCreateProvider) MaxDuration() time.Duration { return 0 }
func (zohoMailboxCreateProvider) Automatic(SecretRec) bool   { return false }

// ValidateRawTarget refuses a plaintext password at proposal time, before it
// can be persisted. The resolved target is checked by Validate.
func (zohoMailboxCreateProvider) ValidateRawTarget(target json.RawMessage) error {
	t, err := decodeZohoMailboxCreateTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.Password) == "" && !t.OneTimePassword {
		return fmt.Errorf("a password is required, or set oneTimePassword so the user chooses one at first login")
	}
	if p := strings.TrimSpace(t.Password); p != "" && !isSecretReference(p) {
		return fmt.Errorf("the password must be a $input: or $secret: reference, never a plaintext value")
	}
	return nil
}

func (zohoMailboxCreateProvider) Validate(target json.RawMessage) error {
	t, err := decodeZohoMailboxCreateTarget(target)
	if err != nil {
		return err
	}
	if _, err := zohomail.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if _, err := zohomail.NormalizeAddress(t.PrimaryEmailAddress, t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if strings.TrimSpace(t.Password) == "" && !t.OneTimePassword {
		return fmt.Errorf("a password is required, or set oneTimePassword so the user chooses one at first login")
	}
	if t.Role != "" && !validZohoRole(t.Role) {
		return fmt.Errorf("role must be one of member, admin, super_admin")
	}
	return nil
}

func (zohoMailboxCreateProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeZohoMailboxCreateTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != zohomail.Kind || secret.Zoho == nil {
		return fmt.Errorf("Zoho Mail connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a mailbox requires a human approval")
	}
	cfg, err := secret.Zoho.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(zohomail.OpMailboxCreate) {
		return fmt.Errorf("this Zoho Mail connection no longer permits mailbox creation")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Zoho Mail connection destination changed; the mailbox was not created")
	}
	return nil
}

func (zohoMailboxCreateProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeZohoMailboxCreateTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, cred, err := zohoSecret(secret)
	if err != nil {
		return nil, err
	}
	acct, err := zohomail.AddAccount(ctx, client, cfg, cred, zohomail.AddAccountRequest{
		PrimaryEmailAddress: t.PrimaryEmailAddress,
		Password:            t.Password,
		FirstName:           t.FirstName,
		LastName:            t.LastName,
		DisplayName:         t.DisplayName,
		Role:                t.Role,
		OneTimePassword:     t.OneTimePassword,
	})
	if err != nil {
		if zohomail.IsDuplicate(err) {
			return json.Marshal(zohoMailboxCreateResult{Domain: t.Domain, Address: t.PrimaryEmailAddress, DisplayName: t.DisplayName, Status: true, Existed: true})
		}
		return nil, zohoActionError(err)
	}
	return json.Marshal(zohoMailboxCreateResult{
		Domain: t.Domain, Address: acct.PrimaryEmailAddress,
		DisplayName: firstNonEmpty(acct.DisplayName, t.DisplayName), Status: acct.Status,
	})
}

// ExpandTarget pins the connection host and fills the domain from the address
// when the worker left it out.
func (zohoMailboxCreateProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeZohoMailboxCreateTarget(target)
	if err != nil {
		return nil, err
	}
	host, err := zohoHost(secret)
	if err != nil {
		return nil, err
	}
	t.Host = host
	if t.Domain == "" {
		if _, d, ok := strings.Cut(t.PrimaryEmailAddress, "@"); ok {
			if name, nerr := zohomail.NormalizeDomain(d); nerr == nil {
				t.Domain = name
			}
		}
	}
	return json.Marshal(t)
}

func init() { registerActionProvider(zohoMailboxCreateProvider{}) }

// isSecretReference reports whether a value is a plan secret reference rather
// than a literal.
func isSecretReference(v string) bool {
	v = strings.TrimSpace(v)
	return strings.HasPrefix(v, "$input:") || strings.HasPrefix(v, "$secret:")
}

func validZohoRole(r string) bool {
	switch strings.TrimSpace(r) {
	case "member", "admin", "super_admin":
		return true
	}
	return false
}

func decodeZohoMailboxCreateTarget(target json.RawMessage) (zohoMailboxCreateTarget, error) {
	var t zohoMailboxCreateTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Zoho mailbox target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Zoho mailbox target is unreadable")
	}
	return t, nil
}

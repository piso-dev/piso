package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"piso/gateway/internal/brevo"
)

// brevoDomainAddTarget is the pinned payload of a sender-domain add. The host
// is pinned at authoring time from the connection, so a connection repointed at
// another origin after review is refused rather than written to.
type brevoDomainAddTarget struct {
	Domain string `json:"domain"`
	Host   string `json:"host"`
}

// brevoDomainAddResult is what a successful add leaves behind. The record set
// is the exact set Brevo issued, so a later DNS plan step publishes it through
// a $step: reference instead of guessing.
type brevoDomainAddResult struct {
	Domain     string              `json:"domain"`
	Existed    bool                `json:"existed"`
	Records    []brevo.DNSRecord   `json:"records"`
	DNSRecords brevo.DomainRecords `json:"dnsRecords"`
}

// brevoDomainAuthTarget is the pinned payload of an authentication gate.
type brevoDomainAuthTarget struct {
	Domain         string `json:"domain"`
	Host           string `json:"host"`
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

type brevoDomainAuthHandle struct {
	Domain   string    `json:"domain"`
	Deadline time.Time `json:"deadline"`
}

// brevoDomainAddProvider adds an approved sender domain. It is inline: one call
// is fast enough to run inside the approval request, and a human approval is
// always required, because the domain's DNS is about to be claimed.
type brevoDomainAddProvider struct{}

func (brevoDomainAddProvider) Kind() string               { return ProviderBrevo }
func (brevoDomainAddProvider) Action() string             { return ActionDomainAdd }
func (brevoDomainAddProvider) ConnectionKind() string     { return brevo.Kind }
func (brevoDomainAddProvider) Inline() bool               { return true }
func (brevoDomainAddProvider) InProgressStatus() string   { return "adding" }
func (brevoDomainAddProvider) SuccessStatus() string      { return "added" }
func (brevoDomainAddProvider) MaxDuration() time.Duration { return 0 }
func (brevoDomainAddProvider) Automatic(SecretRec) bool   { return false }

func (brevoDomainAddProvider) Validate(target json.RawMessage) error {
	t, err := decodeBrevoDomainAddTarget(target)
	if err != nil {
		return err
	}
	if _, err := brevo.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (brevoDomainAddProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeBrevoDomainAddTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != brevo.Kind || secret.Brevo == nil {
		return fmt.Errorf("Brevo connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("adding a sender domain requires a human approval")
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(brevo.OpDomainWrite) {
		return fmt.Errorf("this Brevo connection no longer permits sender-domain writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Brevo connection destination changed; the domain was not added")
	}
	return nil
}

func (brevoDomainAddProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeBrevoDomainAddTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return nil, err
	}
	detail, existed, err := brevo.CreateDomain(ctx, client, cfg, secret.Value, t.Domain)
	if err != nil {
		return nil, brevoActionError(err)
	}
	return json.Marshal(brevoDomainAddResult{
		Domain:     detail.DomainName,
		Existed:    existed,
		Records:    detail.Records(),
		DNSRecords: detail.DNSRecords,
	})
}

// ExpandTarget pins the connection host into the target at authoring time, so
// the human approves the real destination and a later repoint is caught.
func (brevoDomainAddProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeBrevoDomainAddTarget(target)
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

func init() { registerActionProvider(brevoDomainAddProvider{}) }

// brevoDomainAuthProvider asks Brevo to verify a domain's DNS records and
// pauses the plan until it reports authenticated. It is a gate: it polls a
// read, and the one call it makes, authenticate, is the idempotent verification
// of the records already published. It never writes DNS.
type brevoDomainAuthProvider struct{}

func (brevoDomainAuthProvider) Kind() string               { return ProviderBrevo }
func (brevoDomainAuthProvider) Action() string             { return ActionDomainAuth }
func (brevoDomainAuthProvider) ConnectionKind() string     { return brevo.Kind }
func (brevoDomainAuthProvider) Inline() bool               { return false }
func (brevoDomainAuthProvider) InProgressStatus() string   { return "authenticating" }
func (brevoDomainAuthProvider) SuccessStatus() string      { return "authenticated" }
func (brevoDomainAuthProvider) MaxDuration() time.Duration { return 0 }
func (brevoDomainAuthProvider) Automatic(SecretRec) bool   { return false }
func (brevoDomainAuthProvider) Gate() bool                 { return true }

const defaultBrevoAuthDeadline = 2 * time.Hour

func (brevoDomainAuthProvider) Validate(target json.RawMessage) error {
	t, err := decodeBrevoDomainAuthTarget(target)
	if err != nil {
		return err
	}
	if _, err := brevo.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if t.TimeoutSeconds < 0 {
		return fmt.Errorf("timeoutSeconds must not be negative")
	}
	return nil
}

func (brevoDomainAuthProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeBrevoDomainAuthTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != brevo.Kind || secret.Brevo == nil {
		return fmt.Errorf("Brevo connection is unavailable")
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(brevo.OpDomainWrite) {
		return fmt.Errorf("this Brevo connection no longer permits sender-domain writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Brevo connection destination changed; authentication was not attempted")
	}
	return nil
}

func (p brevoDomainAuthProvider) Submit(_ context.Context, _ *http.Client, _ SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeBrevoDomainAuthTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(defaultBrevoAuthDeadline)
	if t.TimeoutSeconds > 0 {
		deadline = time.Now().Add(time.Duration(t.TimeoutSeconds) * time.Second)
	}
	return json.Marshal(brevoDomainAuthHandle{Domain: t.Domain, Deadline: deadline.UTC()})
}

func (p brevoDomainAuthProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h brevoDomainAuthHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the Brevo gate state could not be read"}, nil
	}
	cfg, err := secret.Brevo.Normalize()
	if err != nil {
		return PollState{Failed: true, Detail: err.Error()}, nil
	}
	detail, err := brevo.GetDomain(ctx, client, cfg, secret.Value, h.Domain)
	if err != nil {
		return PollState{}, err
	}
	if detail.Authenticated {
		return p.success(h.Domain)
	}
	// Not authenticated yet: ask Brevo to verify the records again. This call
	// is idempotent and only checks the DNS that is already published.
	aerr := brevo.AuthenticateDomain(ctx, client, cfg, secret.Value, h.Domain)
	switch {
	case aerr == nil:
		return p.success(h.Domain)
	case brevo.NotReady(aerr):
		if time.Now().After(h.Deadline) {
			return PollState{Failed: true, Detail: "Brevo did not authenticate the domain before the deadline"}, nil
		}
		return PollState{Running: true}, nil
	case errors.Is(aerr, brevo.ErrUnconfirmed):
		return PollState{}, aerr
	default:
		return PollState{Failed: true, Detail: aerr.Error()}, nil
	}
}

func (p brevoDomainAuthProvider) success(domain string) (PollState, error) {
	result, _ := json.Marshal(map[string]any{"domain": domain, "authenticated": true})
	return PollState{Detail: "domain authenticated", Result: result}, nil
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly; this path is for a direct caller only.
func (p brevoDomainAuthProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	handle, err := p.Submit(ctx, client, secret, rec)
	if err != nil {
		return nil, err
	}
	for {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(5 * time.Second):
		}
		state, err := p.Poll(ctx, client, secret, rec, handle)
		if err != nil {
			continue
		}
		if state.Running {
			continue
		}
		if state.Failed {
			return nil, fmt.Errorf("%s", state.Detail)
		}
		if len(state.Result) > 0 {
			return state.Result, nil
		}
		return handle, nil
	}
}

// ExpandTarget pins the connection host at authoring time, as the add step does.
func (brevoDomainAuthProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeBrevoDomainAuthTarget(target)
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

func init() { registerActionProvider(brevoDomainAuthProvider{}) }

// brevoActionError classifies a failed Brevo mutation. A structured API answer
// is definite; anything else is ambiguous, because the request may have reached
// Brevo.
func brevoActionError(err error) error {
	var apiErr *brevo.APIError
	if errors.As(err, &apiErr) {
		return &ActionError{Retryable: false, Err: err}
	}
	return &ActionError{Retryable: false, Ambiguous: true, Err: err}
}

func decodeBrevoDomainAddTarget(target json.RawMessage) (brevoDomainAddTarget, error) {
	var t brevoDomainAddTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Brevo domain target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Brevo domain target is unreadable")
	}
	return t, nil
}

func decodeBrevoDomainAuthTarget(target json.RawMessage) (brevoDomainAuthTarget, error) {
	var t brevoDomainAuthTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Brevo authentication target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Brevo authentication target is unreadable")
	}
	return t, nil
}

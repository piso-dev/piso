package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"piso/gateway/internal/zohomail"
)

// zohoDomainAddTarget is the pinned payload of a mail-domain add. The host is
// pinned at authoring time from the connection, so a connection repointed at
// another data center after review is refused rather than written to.
type zohoDomainAddTarget struct {
	Domain string `json:"domain"`
	Host   string `json:"host"`
}

// zohoDomainAddResult is what a successful add leaves behind. Records is the
// fixed MX and SPF set plus the domain's verification record, so a later DNS
// step publishes exact values instead of reconstructing them.
type zohoDomainAddResult struct {
	Domain  string            `json:"domain"`
	Existed bool              `json:"existed"`
	Records []zohomail.Record `json:"records"`
	Detail  zohomail.Domain   `json:"detail"`
}

// zohoDKIMAddTarget is the pinned payload of a DKIM add.
type zohoDKIMAddTarget struct {
	Domain    string `json:"domain"`
	Host      string `json:"host"`
	Selector  string `json:"selector,omitempty"`
	KeySize   int    `json:"keySize,omitempty"`
	IsDefault bool   `json:"isDefault,omitempty"`
}

type zohoDKIMAddResult struct {
	Domain    string          `json:"domain"`
	Selector  string          `json:"selector"`
	PublicKey string          `json:"publicKey"`
	DKIMID    string          `json:"dkimId"`
	Record    zohomail.Record `json:"record"`
}

// zohoVerifyTarget is the pinned payload of one verification gate.
type zohoVerifyTarget struct {
	Domain         string `json:"domain"`
	Host           string `json:"host"`
	Mode           string `json:"mode,omitempty"`   // domain_verify: verifyDomainByTXT | verifyDomainByCName
	DKIMID         string `json:"dkimId,omitempty"` // dkim_verify
	TimeoutSeconds int    `json:"timeoutSeconds,omitempty"`
}

type zohoVerifyHandle struct {
	Domain   string    `json:"domain"`
	Deadline time.Time `json:"deadline"`
}

// zohoDomainAddProvider adds an approved mail domain. It is inline: one call is
// fast enough to run inside the approval request, and a human approval is
// always required.
type zohoDomainAddProvider struct{}

func (zohoDomainAddProvider) Kind() string               { return ProviderZoho }
func (zohoDomainAddProvider) Action() string             { return ActionDomainAdd }
func (zohoDomainAddProvider) ConnectionKind() string     { return zohomail.Kind }
func (zohoDomainAddProvider) Inline() bool               { return true }
func (zohoDomainAddProvider) InProgressStatus() string   { return "adding" }
func (zohoDomainAddProvider) SuccessStatus() string      { return "added" }
func (zohoDomainAddProvider) MaxDuration() time.Duration { return 0 }
func (zohoDomainAddProvider) Automatic(SecretRec) bool   { return false }

func (zohoDomainAddProvider) Validate(target json.RawMessage) error {
	t, err := decodeZohoDomainAddTarget(target)
	if err != nil {
		return err
	}
	if _, err := zohomail.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	return nil
}

func (zohoDomainAddProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeZohoDomainAddTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != zohomail.Kind || secret.Zoho == nil {
		return fmt.Errorf("Zoho Mail connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("adding a mail domain requires a human approval")
	}
	cfg, err := secret.Zoho.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(zohomail.OpDomainWrite) {
		return fmt.Errorf("this Zoho Mail connection no longer permits domain writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Zoho Mail connection destination changed; the domain was not added")
	}
	return nil
}

func (zohoDomainAddProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeZohoDomainAddTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, cred, err := zohoSecret(secret)
	if err != nil {
		return nil, err
	}
	detail, existed, err := zohomail.AddDomain(ctx, client, cfg, cred, t.Domain)
	if err != nil {
		return nil, zohoActionError(err)
	}
	records := append(cfg.MailRecords(), cfg.VerificationRecords(detail)...)
	return json.Marshal(zohoDomainAddResult{Domain: detail.DomainName, Existed: existed, Records: records, Detail: detail})
}

func (zohoDomainAddProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeZohoDomainAddTarget(target)
	if err != nil {
		return nil, err
	}
	host, err := zohoHost(secret)
	if err != nil {
		return nil, err
	}
	t.Host = host
	return json.Marshal(t)
}

// zohoDKIMAddProvider creates a DKIM key for an approved domain. It is inline.
type zohoDKIMAddProvider struct{}

func (zohoDKIMAddProvider) Kind() string               { return ProviderZoho }
func (zohoDKIMAddProvider) Action() string             { return ActionDKIMAdd }
func (zohoDKIMAddProvider) ConnectionKind() string     { return zohomail.Kind }
func (zohoDKIMAddProvider) Inline() bool               { return true }
func (zohoDKIMAddProvider) InProgressStatus() string   { return "adding" }
func (zohoDKIMAddProvider) SuccessStatus() string      { return "added" }
func (zohoDKIMAddProvider) MaxDuration() time.Duration { return 0 }
func (zohoDKIMAddProvider) Automatic(SecretRec) bool   { return false }

func (zohoDKIMAddProvider) Validate(target json.RawMessage) error {
	t, err := decodeZohoDKIMAddTarget(target)
	if err != nil {
		return err
	}
	if _, err := zohomail.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if t.KeySize != 0 && t.KeySize != 1024 && t.KeySize != 2048 {
		return fmt.Errorf("keySize must be 1024 or 2048")
	}
	return nil
}

func (zohoDKIMAddProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeZohoDKIMAddTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != zohomail.Kind || secret.Zoho == nil {
		return fmt.Errorf("Zoho Mail connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("adding a DKIM key requires a human approval")
	}
	cfg, err := secret.Zoho.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(zohomail.OpDomainWrite) {
		return fmt.Errorf("this Zoho Mail connection no longer permits domain writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Zoho Mail connection destination changed; the key was not added")
	}
	return nil
}

func (zohoDKIMAddProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeZohoDKIMAddTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, cred, err := zohoSecret(secret)
	if err != nil {
		return nil, err
	}
	detail, err := zohomail.AddDKIM(ctx, client, cfg, cred, t.Domain, t.Selector, t.KeySize, t.IsDefault)
	if err != nil {
		return nil, zohoActionError(err)
	}
	return json.Marshal(zohoDKIMAddResult{
		Domain:    t.Domain,
		Selector:  detail.Selector,
		PublicKey: detail.PublicKey,
		DKIMID:    detail.DKIMID,
		Record:    zohomail.DKIMRecord(detail.Selector, detail.PublicKey),
	})
}

func (zohoDKIMAddProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeZohoDKIMAddTarget(target)
	if err != nil {
		return nil, err
	}
	host, err := zohoHost(secret)
	if err != nil {
		return nil, err
	}
	t.Host = host
	return json.Marshal(t)
}

// zohoVerifySpec is one verification gate's mode and status reader.
type zohoVerifySpec struct {
	action string
	verify func(ctx context.Context, client *http.Client, cfg zohomail.Config, cred zohomail.Credential, t zohoVerifyTarget) error
	check  func(zohomail.Domain) bool
}

var (
	zohoDomainVerifySpec = zohoVerifySpec{
		action: ActionDomainVerify,
		verify: func(ctx context.Context, client *http.Client, cfg zohomail.Config, cred zohomail.Credential, t zohoVerifyTarget) error {
			return zohomail.VerifyDomain(ctx, client, cfg, cred, t.Domain, t.Mode)
		},
		check: zohomail.Domain.Verified,
	}
	zohoMXVerifySpec = zohoVerifySpec{
		action: ActionMXVerify,
		verify: func(ctx context.Context, client *http.Client, cfg zohomail.Config, cred zohomail.Credential, t zohoVerifyTarget) error {
			return zohomail.VerifyMX(ctx, client, cfg, cred, t.Domain)
		},
		check: zohomail.Domain.MXActive,
	}
	zohoSPFVerifySpec = zohoVerifySpec{
		action: ActionSPFVerify,
		verify: func(ctx context.Context, client *http.Client, cfg zohomail.Config, cred zohomail.Credential, t zohoVerifyTarget) error {
			return zohomail.VerifySPF(ctx, client, cfg, cred, t.Domain)
		},
		check: func(d zohomail.Domain) bool { return d.SPFStatus },
	}
	zohoDKIMVerifySpec = zohoVerifySpec{
		action: ActionDKIMVerify,
		verify: func(ctx context.Context, client *http.Client, cfg zohomail.Config, cred zohomail.Credential, t zohoVerifyTarget) error {
			return zohomail.VerifyDKIM(ctx, client, cfg, cred, t.Domain, t.DKIMID)
		},
		check: func(d zohomail.Domain) bool { return d.DKIMStatus },
	}
)

// zohoVerifyProvider pauses a plan until a domain record or DKIM key verifies.
// It is a gate: it polls a read, and the one call it makes, verify, is the
// idempotent check of the record already published. It never writes DNS.
type zohoVerifyProvider struct{ spec zohoVerifySpec }

func (p zohoVerifyProvider) Kind() string               { return ProviderZoho }
func (p zohoVerifyProvider) Action() string             { return p.spec.action }
func (p zohoVerifyProvider) ConnectionKind() string     { return zohomail.Kind }
func (p zohoVerifyProvider) Inline() bool               { return false }
func (p zohoVerifyProvider) InProgressStatus() string   { return "verifying" }
func (p zohoVerifyProvider) SuccessStatus() string      { return "verified" }
func (p zohoVerifyProvider) MaxDuration() time.Duration { return 0 }
func (p zohoVerifyProvider) Automatic(SecretRec) bool   { return false }
func (p zohoVerifyProvider) Gate() bool                 { return true }

const defaultZohoVerifyDeadline = 2 * time.Hour

func (p zohoVerifyProvider) Validate(target json.RawMessage) error {
	t, err := decodeZohoVerifyTarget(target)
	if err != nil {
		return err
	}
	if _, err := zohomail.NormalizeDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if t.TimeoutSeconds < 0 {
		return fmt.Errorf("timeoutSeconds must not be negative")
	}
	if p.spec.action == ActionDKIMVerify && t.DKIMID == "" {
		return fmt.Errorf("dkimId is required to verify a DKIM key")
	}
	return nil
}

func (p zohoVerifyProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeZohoVerifyTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != zohomail.Kind || secret.Zoho == nil {
		return fmt.Errorf("Zoho Mail connection is unavailable")
	}
	cfg, err := secret.Zoho.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(zohomail.OpDomainWrite) {
		return fmt.Errorf("this Zoho Mail connection no longer permits domain writes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Zoho Mail connection destination changed; verification was not attempted")
	}
	return nil
}

func (p zohoVerifyProvider) Submit(_ context.Context, _ *http.Client, _ SecretRec, rec ExternalActionRec) (json.RawMessage, error) {
	t, err := decodeZohoVerifyTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	deadline := time.Now().Add(defaultZohoVerifyDeadline)
	if t.TimeoutSeconds > 0 {
		deadline = time.Now().Add(time.Duration(t.TimeoutSeconds) * time.Second)
	}
	return json.Marshal(zohoVerifyHandle{Domain: t.Domain, Deadline: deadline.UTC()})
}

func (p zohoVerifyProvider) Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error) {
	var h zohoVerifyHandle
	if err := json.Unmarshal(handle, &h); err != nil {
		return PollState{Failed: true, Detail: "the Zoho gate state could not be read"}, nil
	}
	t, err := decodeZohoVerifyTarget(rec.Target)
	if err != nil {
		return PollState{Failed: true, Detail: err.Error()}, nil
	}
	cfg, cred, err := zohoSecret(secret)
	if err != nil {
		return PollState{Failed: true, Detail: err.Error()}, nil
	}
	detail, err := zohomail.GetDomain(ctx, client, cfg, cred, h.Domain)
	if err != nil {
		return PollState{}, err
	}
	if p.spec.check(detail) {
		return zohoVerifySuccess(p.spec.action, h.Domain)
	}
	verr := p.spec.verify(ctx, client, cfg, cred, t)
	switch {
	case verr == nil:
		// The verify call is accepted; confirm on the next read.
		if time.Now().After(h.Deadline) {
			return PollState{Failed: true, Detail: "Zoho did not verify " + h.Domain + " before the deadline"}, nil
		}
		return PollState{Running: true}, nil
	case zohoNotReady(verr):
		if time.Now().After(h.Deadline) {
			return PollState{Failed: true, Detail: "Zoho did not verify " + h.Domain + " before the deadline"}, nil
		}
		return PollState{Running: true}, nil
	case errors.Is(verr, zohomail.ErrUnconfirmed):
		return PollState{}, verr
	default:
		return PollState{Failed: true, Detail: verr.Error()}, nil
	}
}

func zohoVerifySuccess(action, domain string) (PollState, error) {
	result, _ := json.Marshal(map[string]any{"domain": domain, "verified": true, "check": action})
	return PollState{Detail: "verified", Result: result}, nil
}

// Execute submits and polls in one call. The executor uses Submit and Poll
// directly; this path is for a direct caller only.
func (p zohoVerifyProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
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

func (p zohoVerifyProvider) ExpandTarget(_ context.Context, _ *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeZohoVerifyTarget(target)
	if err != nil {
		return nil, err
	}
	host, err := zohoHost(secret)
	if err != nil {
		return nil, err
	}
	t.Host = host
	return json.Marshal(t)
}

func init() {
	registerActionProvider(zohoDomainAddProvider{})
	registerActionProvider(zohoDKIMAddProvider{})
	registerActionProvider(zohoVerifyProvider{spec: zohoDomainVerifySpec})
	registerActionProvider(zohoVerifyProvider{spec: zohoMXVerifySpec})
	registerActionProvider(zohoVerifyProvider{spec: zohoSPFVerifySpec})
	registerActionProvider(zohoVerifyProvider{spec: zohoDKIMVerifySpec})
}

// zohoSecret normalizes a connection's config and decodes its credential.
func zohoSecret(secret SecretRec) (zohomail.Config, zohomail.Credential, error) {
	if secret.Kind != zohomail.Kind || secret.Zoho == nil {
		return zohomail.Config{}, zohomail.Credential{}, fmt.Errorf("Zoho Mail connection is unavailable")
	}
	cfg, err := secret.Zoho.Normalize()
	if err != nil {
		return zohomail.Config{}, zohomail.Credential{}, err
	}
	cred, err := zohomail.DecodeCredential(secret.Value)
	if err != nil {
		return zohomail.Config{}, zohomail.Credential{}, err
	}
	return cfg, cred, nil
}

func zohoHost(secret SecretRec) (string, error) {
	cfg, _, err := zohoSecret(secret)
	if err != nil {
		return "", err
	}
	return cfg.AllowedHost(), nil
}

// zohoNotReady reports whether a failed verify call means the record is not
// visible yet, which is a wait rather than a terminal error.
func zohoNotReady(err error) bool {
	var apiErr *zohomail.APIError
	return errors.As(err, &apiErr) && apiErr.Status == http.StatusBadRequest
}

// zohoActionError classifies a failed Zoho mutation.
func zohoActionError(err error) error {
	var apiErr *zohomail.APIError
	if errors.As(err, &apiErr) {
		return &ActionError{Retryable: false, Err: err}
	}
	return &ActionError{Retryable: false, Ambiguous: true, Err: err}
}

func decodeZohoDomainAddTarget(target json.RawMessage) (zohoDomainAddTarget, error) {
	var t zohoDomainAddTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Zoho domain target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Zoho domain target is unreadable")
	}
	return t, nil
}

func decodeZohoDKIMAddTarget(target json.RawMessage) (zohoDKIMAddTarget, error) {
	var t zohoDKIMAddTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Zoho DKIM target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Zoho DKIM target is unreadable")
	}
	return t, nil
}

func decodeZohoVerifyTarget(target json.RawMessage) (zohoVerifyTarget, error) {
	var t zohoVerifyTarget
	if len(target) == 0 {
		return t, fmt.Errorf("Zoho verification target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("Zoho verification target is unreadable")
	}
	return t, nil
}

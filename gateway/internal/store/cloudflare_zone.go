package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"piso/gateway/internal/cloudflare"
)

// cloudflareZoneTarget is the pinned payload of a zone proposal. Adding a zone
// is create-once, so there is no base revision: the guard is the account and
// the domain, and execution is idempotent because the client reads the zone
// before it creates one.
//
// The account is pinned at proposal time. If the connection is repointed at
// another account before a human approves, execution is refused rather than
// adding the zone somewhere nobody reviewed.
type cloudflareZoneTarget struct {
	AccountID string `json:"accountId"`
	Domain    string `json:"domain"`
	JumpStart bool   `json:"jumpStart,omitempty"`
}

// cloudflareZoneResult is what a successful create leaves behind. Existed says
// the account already had the zone, which is a success: the postcondition
// ("this account has a zone for this domain") holds either way.
type cloudflareZoneResult struct {
	Zone    cloudflare.Zone `json:"zone"`
	Existed bool            `json:"existed"`
}

// cloudflareZoneProvider adds an approved zone to the account. It is inline:
// one call is fast enough to run inside the approval request, and a human
// approval is always required, because a zone is the account's claim on a name.
type cloudflareZoneProvider struct{}

func (cloudflareZoneProvider) Kind() string               { return ProviderCloudflare }
func (cloudflareZoneProvider) Action() string             { return ActionZoneCreate }
func (cloudflareZoneProvider) ConnectionKind() string     { return cloudflare.Kind }
func (cloudflareZoneProvider) Inline() bool               { return true }
func (cloudflareZoneProvider) InProgressStatus() string   { return "applying" }
func (cloudflareZoneProvider) SuccessStatus() string      { return "applied" }
func (cloudflareZoneProvider) MaxDuration() time.Duration { return 0 }
func (cloudflareZoneProvider) Automatic(SecretRec) bool   { return false }

func (cloudflareZoneProvider) Validate(target json.RawMessage) error {
	t, err := decodeCloudflareZoneTarget(target)
	if err != nil {
		return err
	}
	if t.AccountID == "" {
		return fmt.Errorf("accountId is required")
	}
	_, err = cloudflare.NormalizeDomain(t.Domain)
	return err
}

func (cloudflareZoneProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeCloudflareZoneTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return fmt.Errorf("Cloudflare connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("adding a zone requires a human approval")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return err
	}
	if cfg.AccountID != t.AccountID {
		return fmt.Errorf("Cloudflare connection destination changed; the zone was not added")
	}
	if !cfg.Permits(cloudflare.OpZoneCreate) {
		return fmt.Errorf("this Cloudflare connection no longer permits adding zones")
	}
	return nil
}

func (cloudflareZoneProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCloudflareZoneTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return nil, err
	}
	zone, existed, err := cloudflare.CreateZone(ctx, client, cfg, secret.Value, t.Domain, t.JumpStart)
	if err != nil {
		return nil, zoneCreateActionError(err)
	}
	return json.Marshal(cloudflareZoneResult{Zone: zone, Existed: existed})
}

// zoneCreateActionError classifies a failed create. A domain already claimed by
// another Cloudflare account is definite: no retry can succeed, and the fix is
// a human decision. An unconfirmed answer is ambiguous rather than retryable,
// because the zone may have been added and re-adding it would be a second
// attempt at the same name.
func zoneCreateActionError(err error) error {
	switch {
	case errors.Is(err, cloudflare.ErrZoneNameTaken):
		return &ActionError{Retryable: false, Err: err}
	case errors.Is(err, cloudflare.ErrUnconfirmed):
		return &ActionError{Retryable: false, Ambiguous: true, Err: err}
	default:
		return &ActionError{Retryable: true, Err: err}
	}
}

func init() { registerActionProvider(cloudflareZoneProvider{}) }

func decodeCloudflareZoneTarget(target json.RawMessage) (cloudflareZoneTarget, error) {
	var t cloudflareZoneTarget
	if len(target) == 0 {
		return t, fmt.Errorf("zone target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("zone target is unreadable")
	}
	return t, nil
}

// CloudflareZoneRec is the dashboard and worker view of a zone proposal: the
// pinned target, its state, and the provider result. It is a projection of the
// shared ExternalActionRec, so there is one durable record per mutation.
type CloudflareZoneRec struct {
	ID           string           `json:"id"`
	RequestID    string           `json:"requestId"`
	Worker       string           `json:"worker"`
	Slug         string           `json:"slug"`
	ConnectionID string           `json:"connectionId"`
	AccountID    string           `json:"accountId"`
	Domain       string           `json:"domain"`
	JumpStart    bool             `json:"jumpStart,omitempty"`
	Rationale    string           `json:"rationale"`
	Revision     int              `json:"revision"`
	Status       string           `json:"status"` // proposed | applying | applied | failed | rejected | unknown
	Approved     bool             `json:"approved"`
	Existed      bool             `json:"existed,omitempty"`
	Retryable    bool             `json:"retryable,omitempty"`
	Error        string           `json:"error,omitempty"`
	Result       *cloudflare.Zone `json:"result,omitempty"`
	CreatedAt    time.Time        `json:"createdAt"`
	UpdatedAt    time.Time        `json:"updatedAt"`
}

func cloudflareZoneView(rec ExternalActionRec) (CloudflareZoneRec, bool) {
	t, err := decodeCloudflareZoneTarget(rec.Target)
	if err != nil {
		return CloudflareZoneRec{}, false
	}
	out := CloudflareZoneRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, AccountID: t.AccountID, Domain: t.Domain,
		JumpStart: t.JumpStart, Rationale: rec.Rationale, Revision: rec.Revision,
		Status: rec.Status, Approved: rec.Approved, Retryable: rec.Retryable,
		Error: rec.Error, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result cloudflareZoneResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Zone.ID != "" {
		out.Existed = result.Existed
		out.Result = &result.Zone
	}
	return out, true
}

// CloudflareZoneCreations lists every zone proposal, oldest first.
func (s *Store) CloudflareZoneCreations() []CloudflareZoneRec {
	actions := s.ExternalActionsByProvider(ProviderCloudflare)
	out := make([]CloudflareZoneRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionZoneCreate {
			continue
		}
		if view, ok := cloudflareZoneView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) CloudflareZoneCreation(id string) (CloudflareZoneRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderCloudflare || rec.Action != ActionZoneCreate {
		return CloudflareZoneRec{}, false
	}
	return cloudflareZoneView(rec)
}

// ProposeCloudflareZone records adding a zone for a human decision. It performs
// no I/O: the domain and the connection are checked here, and the durable
// record is the shared external-action row.
//
// The connection must grant the operation. That check is the enforcement point
// for a restricted connection: without the grant there is no proposal to
// approve, whatever the API token itself would allow.
func (s *Store) ProposeCloudflareZone(caller WorkerRec, requestID, connectionID, domain, rationale string, jumpStart bool) (CloudflareZoneRec, bool, error) {
	name, err := cloudflare.NormalizeDomain(domain)
	if err != nil {
		return CloudflareZoneRec{}, false, err
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != cloudflare.Kind || secret.Cloudflare == nil || secret.Revoked {
		return CloudflareZoneRec{}, false, fmt.Errorf("Cloudflare connection is unavailable to this worker")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return CloudflareZoneRec{}, false, err
	}
	if !cfg.Permits(cloudflare.OpZoneCreate) {
		return CloudflareZoneRec{}, false, fmt.Errorf("this Cloudflare connection does not permit adding zones")
	}
	target, err := json.Marshal(cloudflareZoneTarget{AccountID: cfg.AccountID, Domain: name, JumpStart: jumpStart})
	if err != nil {
		return CloudflareZoneRec{}, false, fmt.Errorf("could not encode the zone target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderCloudflare, ActionZoneCreate, requestID, connectionID, target, rationale)
	if err != nil {
		return CloudflareZoneRec{}, false, err
	}
	view, _ := cloudflareZoneView(rec)
	return view, created, nil
}

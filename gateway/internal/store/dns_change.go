package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/namecheap"
)

// dnsSetHostsTarget is the pinned payload of a DNS write. Namecheap's setHosts
// replaces the whole host list, so the write is not incremental: the exact
// record set a human approves is the set that gets written, and nothing else.
//
// The base revision is pinned when the proposal is made. If the zone changes
// before a human approves, execution is refused rather than applied on top of a
// set nobody reviewed.
//
// Changes is the diff the worker computed from its read, kept so the card can
// show what will be added and removed. It is display-only: execution writes
// Records, and a hand-edited record set is refused before it reaches the API.
type dnsSetHostsTarget struct {
	Domain       string             `json:"domain"`
	BaseRevision string             `json:"baseRevision"`
	Host         string             `json:"host"`
	Records      []namecheap.Record `json:"records"`
	Changes      []namecheap.Diff   `json:"changes,omitempty"`
	// Ops is the delta form: the caller names only the changes and the gateway
	// reads the zone and applies them. It is exclusive with Records.
	Ops []namecheap.Op `json:"ops,omitempty"`
}

// dnsSetHostsResult is what a successful write leaves behind.
type dnsSetHostsResult struct {
	Set namecheap.RecordSet `json:"set"`
}

// dnsSetHostsProvider runs an approved DNS write through the gateway. It is
// inline: one API call is fast enough to run inside the approval request, and a
// human approval is always required, because setHosts replaces a live zone.
type dnsSetHostsProvider struct{}

func (dnsSetHostsProvider) Kind() string               { return ProviderNamecheap }
func (dnsSetHostsProvider) Action() string             { return ActionSetHosts }
func (dnsSetHostsProvider) ConnectionKind() string     { return namecheap.Kind }
func (dnsSetHostsProvider) Inline() bool               { return true }
func (dnsSetHostsProvider) InProgressStatus() string   { return "applying" }
func (dnsSetHostsProvider) SuccessStatus() string      { return "applied" }
func (dnsSetHostsProvider) MaxDuration() time.Duration { return 0 }
func (dnsSetHostsProvider) Automatic(SecretRec) bool   { return false }

func (dnsSetHostsProvider) Validate(target json.RawMessage) error {
	t, err := decodeDNSTarget(target)
	if err != nil {
		return err
	}
	if _, _, err := namecheap.SplitDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	if len(t.Ops) > 0 {
		return namecheap.ValidateOps(t.Ops)
	}
	return namecheap.ValidateRecords(t.Records)
}

func (dnsSetHostsProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeDNSTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != namecheap.Kind || secret.Namecheap == nil {
		return fmt.Errorf("Namecheap connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("writing DNS requires a human approval")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return err
	}
	// The grant is re-checked at execution, not only at proposal: a connection
	// edited to drop dnsWrite after a human approved must not still write.
	if !cfg.Permits(namecheap.OpDNSWrite) {
		return fmt.Errorf("the Namecheap connection no longer permits DNS writes")
	}
	// The sandbox and production APIs are separate origins, so a connection
	// switched between them after review is a different destination.
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Namecheap connection destination changed; the change was not attempted")
	}
	return nil
}

func (dnsSetHostsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeDNSTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	base := t.BaseRevision
	records := t.Records
	if len(t.Ops) > 0 {
		live, gerr := namecheap.GetHosts(ctx, client, cfg, secret.Value, t.Domain)
		if gerr != nil {
			return nil, gerr
		}
		if namecheap.HasDDNS(live.Records) {
			return nil, &ActionError{Retryable: false, Class: ActionClassInvalid, Err: fmt.Errorf("the zone has a Dynamic DNS record; Namecheap cannot preserve it through a whole-set write")}
		}
		if base != "" && live.Revision != base {
			return nil, &ActionError{Retryable: false, Class: ActionClassConflict, Err: fmt.Errorf("the zone's records changed after the proposal was made; read it again and propose the change")}
		}
		desired, _, aerr := namecheap.ApplyOps(live.Records, t.Ops)
		if aerr != nil {
			return nil, &ActionError{Retryable: false, Class: ActionClassInvalid, Err: aerr}
		}
		records = desired
		base = live.Revision
	}
	set, applyErr := namecheap.ApplyHosts(ctx, client, cfg, secret.Value, t.Domain, base, records)
	// A delta that lost a race with another writer is a concurrent change, not a
	// refusal. Re-read the zone, re-apply the ops to the new live set, and try
	// once more. A second conflict, or a full record set, is terminal: replaying
	// it would overwrite the change it lost to.
	if applyErr != nil && errors.Is(applyErr, namecheap.ErrRevisionConflict) && len(t.Ops) > 0 {
		if live, gerr := namecheap.GetHosts(ctx, client, cfg, secret.Value, t.Domain); gerr == nil && !namecheap.HasDDNS(live.Records) {
			if desired, _, aerr := namecheap.ApplyOps(live.Records, t.Ops); aerr == nil {
				set, applyErr = namecheap.ApplyHosts(ctx, client, cfg, secret.Value, t.Domain, live.Revision, desired)
			}
		}
	}
	if applyErr != nil {
		switch {
		case errors.Is(applyErr, namecheap.ErrUnconfirmed):
			// The write may have landed; the readback did not compare. Do not
			// repeat it. A re-check can confirm the desired state.
			return nil, &ActionError{Retryable: false, Class: ActionClassMismatch, Err: applyErr}
		case errors.Is(applyErr, namecheap.ErrRevisionConflict):
			return nil, &ActionError{Retryable: false, Class: ActionClassConflict, Err: applyErr}
		case errors.Is(applyErr, namecheap.ErrTooManyRecords), errors.Is(applyErr, namecheap.ErrDynamicDNS):
			return nil, &ActionError{Retryable: false, Class: ActionClassInvalid, Err: applyErr}
		default:
			return nil, &ActionError{Retryable: true, Class: ActionClassTransient, Err: applyErr}
		}
	}
	return json.Marshal(dnsSetHostsResult{Set: set})
}

// ExpandTarget turns a delta into the full host set at authoring time, so the
// pinned target and its base revision come from one read.
func (dnsSetHostsProvider) ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeDNSTarget(target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	// The destination host is connection-derived, so the plan authoring path
	// pins it here. Validate refuses an unpinned host, and Revalidate re-checks
	// it against the connection so a connection switched between sandbox and
	// production after review cannot be written to. A full record set needs no
	// read, so pin the host and return.
	t.Host = cfg.AllowedHost()
	if len(t.Ops) == 0 {
		return json.Marshal(t)
	}
	live, err := namecheap.GetHosts(ctx, client, cfg, secret.Value, t.Domain)
	if err != nil {
		return nil, err
	}
	if namecheap.HasDDNS(live.Records) {
		return nil, fmt.Errorf("the zone has a Dynamic DNS record; Namecheap cannot preserve it through a whole-set write")
	}
	desired, changes, err := namecheap.ApplyOps(live.Records, t.Ops)
	if err != nil {
		return nil, err
	}
	t.Records = desired
	t.BaseRevision = live.Revision
	t.Changes = changes
	t.Ops = nil
	return json.Marshal(t)
}

func init() { registerActionProvider(dnsSetHostsProvider{}) }

// Verify confirms the pinned host set is live without writing. It is the
// readback a mismatch failure leaves open: the write may have applied, so a
// re-read can clear the step instead of repeating the mutation.
func (dnsSetHostsProvider) Verify(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (bool, error) {
	t, err := decodeDNSTarget(rec.Target)
	if err != nil {
		return false, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return false, err
	}
	live, err := namecheap.GetHosts(ctx, client, cfg, secret.Value, t.Domain)
	if err != nil {
		return false, err
	}
	return namecheap.Equivalent(live.Records, t.Records), nil
}

func decodeDNSTarget(target json.RawMessage) (dnsSetHostsTarget, error) {
	var t dnsSetHostsTarget
	if len(target) == 0 {
		return t, fmt.Errorf("DNS target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("DNS target is unreadable")
	}
	return t, nil
}

// DNSChangeRec is the dashboard and worker view of a DNS write: the pinned
// record set, its state, and the provider result. It is a projection of the
// shared ExternalActionRec, so there is one durable record per mutation.
type DNSChangeRec struct {
	ID           string               `json:"id"`
	RequestID    string               `json:"requestId"`
	Worker       string               `json:"worker"`
	Slug         string               `json:"slug"`
	ConnectionID string               `json:"connectionId"`
	Domain       string               `json:"domain"`
	BaseRevision string               `json:"baseRevision"`
	Records      []namecheap.Record   `json:"records"`
	Changes      []namecheap.Diff     `json:"changes"`
	Rationale    string               `json:"rationale"`
	Revision     int                  `json:"revision"`
	Status       string               `json:"status"` // proposed | applying | applied | failed | rejected | unknown
	Approved     bool                 `json:"approved"`
	Retryable    bool                 `json:"retryable,omitempty"`
	Error        string               `json:"error,omitempty"`
	Result       *namecheap.RecordSet `json:"result,omitempty"`
	CreatedAt    time.Time            `json:"createdAt"`
	UpdatedAt    time.Time            `json:"updatedAt"`
}

func dnsChangeView(rec ExternalActionRec) (DNSChangeRec, bool) {
	t, err := decodeDNSTarget(rec.Target)
	if err != nil {
		return DNSChangeRec{}, false
	}
	out := DNSChangeRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, Domain: t.Domain, BaseRevision: t.BaseRevision,
		Records:   append([]namecheap.Record{}, t.Records...),
		Changes:   append([]namecheap.Diff{}, t.Changes...),
		Rationale: rec.Rationale, Revision: rec.Revision, Status: rec.Status,
		Approved: rec.Approved, Retryable: rec.Retryable, Error: rec.Error,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result dnsSetHostsResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Set.Revision != "" {
		set := result.Set
		out.Result = &set
	}
	return out, true
}

// DNSChanges lists every DNS write proposal, oldest first.
func (s *Store) DNSChanges() []DNSChangeRec {
	actions := s.ExternalActionsByProvider(ProviderNamecheap)
	out := make([]DNSChangeRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionSetHosts {
			continue
		}
		if view, ok := dnsChangeView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) DNSChange(id string) (DNSChangeRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderNamecheap || rec.Action != ActionSetHosts {
		return DNSChangeRec{}, false
	}
	return dnsChangeView(rec)
}

// ProposeDNSChange records a reviewed record set for a human decision. It
// performs no I/O: the caller has already read the zone, computed the diff, and
// pinned the base revision. A repeated requestId with the same payload returns
// the stored proposal instead of creating a second one.
func (s *Store) ProposeDNSChange(caller WorkerRec, requestID, connectionID, domain, baseRevision string, records []namecheap.Record, changes []namecheap.Diff, rationale string) (DNSChangeRec, bool, error) {
	if _, _, err := namecheap.SplitDomain(domain); err != nil {
		return DNSChangeRec{}, false, err
	}
	if err := namecheap.ValidateRecords(records); err != nil {
		return DNSChangeRec{}, false, err
	}
	// The destination is pinned here, not read at execution: a connection
	// switched to the sandbox API after review must not be written to.
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != namecheap.Kind || secret.Namecheap == nil || secret.Revoked {
		return DNSChangeRec{}, false, fmt.Errorf("Namecheap connection is unavailable to this worker")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return DNSChangeRec{}, false, err
	}
	target, err := json.Marshal(dnsSetHostsTarget{
		Domain:       lowerDomain(domain),
		BaseRevision: baseRevision,
		Host:         cfg.AllowedHost(),
		Records:      append([]namecheap.Record{}, records...),
		Changes:      append([]namecheap.Diff{}, changes...),
	})
	if err != nil {
		return DNSChangeRec{}, false, fmt.Errorf("could not encode the DNS target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderNamecheap, ActionSetHosts, requestID, connectionID, target, rationale)
	if err != nil {
		return DNSChangeRec{}, false, err
	}
	view, _ := dnsChangeView(rec)
	return view, created, nil
}

// lowerDomain canonicalizes a domain the way the client splits it, so a
// proposal and its idempotent repeat compare equal.
func lowerDomain(domain string) string {
	return strings.ToLower(strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(domain), ".")))
}

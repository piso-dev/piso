package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/cloudflare"
)

// CFDNSRecordChange is one line of the diff a proposal shows a human. It is
// descriptive only: execution recomputes the diff from a fresh read, and the
// pinned records are what gets written.
type CFDNSRecordChange struct {
	Action string `json:"action"` // create | update | delete
	Type   string `json:"type"`
	Name   string `json:"name"`
	From   string `json:"from,omitempty"`
	To     string `json:"to,omitempty"`
}

// cfDNSRecordsTarget is the pinned payload of a DNS proposal. It pins the
// complete set of records the zone should have, the digest of the zone it was
// built against, and the diff a human is being asked to approve.
//
// It is a replacement, like the Namecheap host list: the set the caller names
// is the set the zone ends up with. The one exception is the zone's own NS and
// SOA records, which Cloudflare manages and which a proposal can neither name
// nor delete.
type cfDNSRecordsTarget struct {
	AccountID    string                 `json:"accountId"`
	ZoneID       string                 `json:"zoneId"`
	Zone         string                 `json:"zone"`
	BaseRevision string                 `json:"baseRevision"`
	Records      []cloudflare.DNSRecord `json:"records"`
	Changes      []CFDNSRecordChange    `json:"changes"`
	// Ops is the delta form: the caller names only the changes and the gateway
	// reads the zone and applies them. It is exclusive with Records.
	Ops []cloudflare.Op `json:"ops,omitempty"`
}

// cfDNSRecordsResult is what a successful apply leaves behind: the batch
// Cloudflare reported, and the mounted record set read back from the zone.
type cfDNSRecordsResult struct {
	Applied  cloudflare.DNSBatchResult `json:"applied"`
	Verified string                    `json:"verified"`
	Records  []cloudflare.DNSRecord    `json:"records"`
	Existed  bool                      `json:"existed,omitempty"`
}

// maxDNSRecords bounds a proposal. A zone with more records than this is not
// something a single approval should rewrite.
const maxDNSRecords = 200

// cfDNSRecordsProvider applies an approved record set. It is inline: the batch
// endpoint is one call, and the read-back it needs is one more. A human
// approval is always required, because a DNS change redirects live traffic.
type cfDNSRecordsProvider struct{}

func (cfDNSRecordsProvider) Kind() string               { return ProviderCloudflare }
func (cfDNSRecordsProvider) Action() string             { return ActionDNSRecords }
func (cfDNSRecordsProvider) ConnectionKind() string     { return cloudflare.Kind }
func (cfDNSRecordsProvider) Inline() bool               { return true }
func (cfDNSRecordsProvider) InProgressStatus() string   { return "applying" }
func (cfDNSRecordsProvider) SuccessStatus() string      { return "applied" }
func (cfDNSRecordsProvider) MaxDuration() time.Duration { return 0 }
func (cfDNSRecordsProvider) Automatic(SecretRec) bool   { return false }

func (cfDNSRecordsProvider) Validate(target json.RawMessage) error {
	t, err := decodeCFDNSRecordsTarget(target)
	if err != nil {
		return err
	}
	if t.AccountID == "" {
		return fmt.Errorf("accountId is required")
	}
	if err := cloudflare.ValidateZoneID(t.ZoneID); err != nil {
		return err
	}
	if t.BaseRevision == "" {
		return fmt.Errorf("baseRevision is required: a DNS proposal must pin the zone it was built against")
	}
	if len(t.Ops) > 0 {
		return cloudflare.ValidateOps(t.Ops)
	}
	if len(t.Records) == 0 {
		return fmt.Errorf("a DNS proposal must name at least one record")
	}
	if len(t.Records) > maxDNSRecords {
		return fmt.Errorf("a DNS proposal may name at most %d records", maxDNSRecords)
	}
	seen := map[string]bool{}
	for _, r := range t.Records {
		if err := cloudflare.ValidateRecord(r); err != nil {
			return err
		}
		key := cloudflare.RecordKey(r)
		if seen[key] {
			return fmt.Errorf("two records are proposed with the same type and name: %s %s", r.Type, r.Name)
		}
		seen[key] = true
	}
	return nil
}

func (cfDNSRecordsProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeCFDNSRecordsTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return fmt.Errorf("Cloudflare connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("changing DNS requires a human approval")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return err
	}
	if cfg.AccountID != t.AccountID {
		return fmt.Errorf("Cloudflare connection destination changed; DNS was not changed")
	}
	if !cfg.Permits(cloudflare.OpDNSWrite) {
		return fmt.Errorf("this Cloudflare connection no longer permits DNS changes")
	}
	return nil
}

func (cfDNSRecordsProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCFDNSRecordsTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return nil, err
	}

	// Read the zone again. The proposal pinned a digest of what the approver
	// saw; if the zone has moved on, applying it would undo work nobody was
	// shown, so this is a definite refusal rather than a retry.
	observed, truncated, err := cloudflare.ListDNSRecords(ctx, client, cfg, secret.Value, t.ZoneID)
	if err != nil {
		return nil, actionErrorFor(err)
	}
	if truncated {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the zone has more records than the gateway reads in one pass; not applying DNS changes")}
	}
	if got := cloudflare.RecordsRevision(observed); got != t.BaseRevision {
		return nil, &ActionError{Retryable: false, Err: fmt.Errorf("the zone's records changed after the proposal was made; propose the change again")}
	}

	desired := t.Records
	if len(t.Ops) > 0 {
		d, aerr := cloudflare.ApplyOps(managedRecords(observed), t.Ops)
		if aerr != nil {
			return nil, &ActionError{Retryable: false, Err: aerr}
		}
		desired = d
	}
	batch, err := cfDNSRecordsBatch(observed, desired)
	if err != nil {
		return nil, &ActionError{Retryable: false, Err: err}
	}
	result := cfDNSRecordsResult{}
	if len(batch.Deletes)+len(batch.Patches)+len(batch.Puts)+len(batch.Posts) == 0 {
		result.Existed = true
	} else {
		applied, err := cloudflare.ApplyDNSRecords(ctx, client, cfg, secret.Value, t.ZoneID, batch)
		if err != nil {
			// A rejected batch is definite: Cloudflare applies it in one
			// transaction, so nothing was written. An unconfirmed answer is
			// not, because part of it may have landed.
			return nil, actionErrorFor(err)
		}
		result.Applied = applied
	}

	// Read back and compare. Only a zone that matches the proposal counts as
	// applied; anything else is reported as unknown, because the gateway
	// cannot tell which records landed.
	after, truncated, err := cloudflare.ListDNSRecords(ctx, client, cfg, secret.Value, t.ZoneID)
	if err != nil {
		return nil, &ActionError{Retryable: false, Ambiguous: true, Err: fmt.Errorf("%w: DNS was applied but the zone could not be read back", cloudflare.ErrUnconfirmed)}
	}
	if truncated {
		return nil, &ActionError{Retryable: false, Ambiguous: true, Err: fmt.Errorf("%w: DNS was applied but the zone read back short", cloudflare.ErrUnconfirmed)}
	}
	if verified := cloudflare.RecordsRevision(managedRecords(after)); verified != cloudflare.RecordsRevision(desired) {
		return nil, &ActionError{Retryable: false, Ambiguous: true, Err: fmt.Errorf("%w: the zone does not match the approved records after applying them", cloudflare.ErrUnconfirmed)}
	} else {
		result.Verified = verified
	}
	result.Records = after
	return json.Marshal(result)
}

// managedRecords keeps only the records a proposal governs. A zone always
// carries its own NS and SOA records, which are carried over untouched, so
// comparing the whole zone against the proposal would report a change that
// applied correctly as unknown.
func managedRecords(records []cloudflare.DNSRecord) []cloudflare.DNSRecord {
	out := make([]cloudflare.DNSRecord, 0, len(records))
	for _, r := range records {
		if cloudflare.ManagedByCloudflare(r.Type) {
			continue
		}
		out = append(out, r)
	}
	return out
}

// actionErrorFor classifies a provider failure. An unconfirmed answer may have
// been applied, so it is never retryable; anything else may be transient.
func actionErrorFor(err error) error {
	if errors.Is(err, cloudflare.ErrUnconfirmed) {
		return &ActionError{Retryable: false, Ambiguous: true, Err: err}
	}
	return &ActionError{Retryable: true, Err: err}
}

// cfDNSRecordsBatch diffs the desired set against the zone and builds the batch
// that closes the gap. Records Cloudflare manages for the zone are carried over
// untouched.
func cfDNSRecordsBatch(observed, desired []cloudflare.DNSRecord) (cloudflare.DNSBatch, error) {
	var batch cloudflare.DNSBatch
	current := map[string]cloudflare.DNSRecord{}
	for _, r := range observed {
		current[cloudflare.RecordKey(r)] = r
	}
	wanted := map[string]bool{}
	for _, r := range desired {
		rec := cloudflare.NormalizeRecord(r)
		key := cloudflare.RecordKey(rec)
		wanted[key] = true
		existing, found := current[key]
		switch {
		case !found:
			rec.ID = ""
			batch.Posts = append(batch.Posts, rec)
		case !cloudflare.SameRecord(existing, rec):
			rec.ID = existing.ID
			batch.Puts = append(batch.Puts, rec)
		}
	}
	for _, r := range observed {
		if wanted[cloudflare.RecordKey(r)] {
			continue
		}
		if cloudflare.ManagedByCloudflare(r.Type) {
			// The zone resolves through these. A proposal never touches them.
			continue
		}
		batch.Deletes = append(batch.Deletes, cloudflare.DNSRecord{ID: r.ID, Type: r.Type, Name: r.Name, Content: r.Content})
	}
	if len(batch.Posts) > maxDNSRecords || len(batch.Puts) > maxDNSRecords || len(batch.Deletes) > maxDNSRecords {
		return cloudflare.DNSBatch{}, fmt.Errorf("the change is larger than one proposal may apply")
	}
	return batch, nil
}

// CFDNSRecordChanges describes a diff for a human. It is built from the same
// comparison execution uses, so the card and the apply cannot disagree about
// what changes.
func CFDNSRecordChanges(observed, desired []cloudflare.DNSRecord) []CFDNSRecordChange {
	current := map[string]cloudflare.DNSRecord{}
	for _, r := range observed {
		current[cloudflare.RecordKey(r)] = r
	}
	out := []CFDNSRecordChange{}
	wanted := map[string]bool{}
	for _, r := range desired {
		rec := cloudflare.NormalizeRecord(r)
		key := cloudflare.RecordKey(rec)
		wanted[key] = true
		existing, found := current[key]
		switch {
		case !found:
			out = append(out, CFDNSRecordChange{Action: "create", Type: rec.Type, Name: rec.Name, To: rec.Content})
		case !cloudflare.SameRecord(existing, rec):
			out = append(out, CFDNSRecordChange{Action: "update", Type: rec.Type, Name: rec.Name, From: existing.Content, To: rec.Content})
		}
	}
	for _, r := range observed {
		if wanted[cloudflare.RecordKey(r)] || cloudflare.ManagedByCloudflare(r.Type) {
			continue
		}
		out = append(out, CFDNSRecordChange{Action: "delete", Type: r.Type, Name: r.Name, From: r.Content})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].Action != out[j].Action {
			return out[i].Action < out[j].Action
		}
		if out[i].Name != out[j].Name {
			return out[i].Name < out[j].Name
		}
		return out[i].Type < out[j].Type
	})
	return out
}

// ExpandTarget turns a delta into the full record set at authoring time, so the
// pinned target and its base revision come from one read.
func (cfDNSRecordsProvider) ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeCFDNSRecordsTarget(target)
	if err != nil {
		return nil, err
	}
	if len(t.Ops) == 0 {
		return target, nil
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return nil, err
	}
	observed, truncated, err := cloudflare.ListDNSRecords(ctx, client, cfg, secret.Value, t.ZoneID)
	if err != nil {
		return nil, err
	}
	if truncated {
		return nil, fmt.Errorf("the zone has more records than the gateway reads in one pass")
	}
	desired, err := cloudflare.ApplyOps(managedRecords(observed), t.Ops)
	if err != nil {
		return nil, err
	}
	t.Records = desired
	t.BaseRevision = cloudflare.RecordsRevision(observed)
	t.Changes = CFDNSRecordChanges(observed, desired)
	t.Ops = nil
	return json.Marshal(t)
}

func init() { registerActionProvider(cfDNSRecordsProvider{}) }

func decodeCFDNSRecordsTarget(target json.RawMessage) (cfDNSRecordsTarget, error) {
	var t cfDNSRecordsTarget
	if len(target) == 0 {
		return t, fmt.Errorf("DNS target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("DNS target is unreadable")
	}
	return t, nil
}

// CloudflareDNSRecordRec is the dashboard and worker view of a DNS proposal.
type CloudflareDNSRecordRec struct {
	ID           string                 `json:"id"`
	RequestID    string                 `json:"requestId"`
	Worker       string                 `json:"worker"`
	Slug         string                 `json:"slug"`
	ConnectionID string                 `json:"connectionId"`
	AccountID    string                 `json:"accountId"`
	ZoneID       string                 `json:"zoneId"`
	Zone         string                 `json:"zone"`
	BaseRevision string                 `json:"baseRevision"`
	Records      []cloudflare.DNSRecord `json:"records"`
	Changes      []CFDNSRecordChange    `json:"changes"`
	Rationale    string                 `json:"rationale"`
	Revision     int                    `json:"revision"`
	Status       string                 `json:"status"` // proposed | applying | applied | failed | rejected | unknown
	Approved     bool                   `json:"approved"`
	Existed      bool                   `json:"existed,omitempty"`
	Retryable    bool                   `json:"retryable,omitempty"`
	Error        string                 `json:"error,omitempty"`
	Result       *cfDNSRecordsResult    `json:"result,omitempty"`
	CreatedAt    time.Time              `json:"createdAt"`
	UpdatedAt    time.Time              `json:"updatedAt"`
}

func cloudflareDNSRecordView(rec ExternalActionRec) (CloudflareDNSRecordRec, bool) {
	t, err := decodeCFDNSRecordsTarget(rec.Target)
	if err != nil {
		return CloudflareDNSRecordRec{}, false
	}
	out := CloudflareDNSRecordRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, AccountID: t.AccountID, ZoneID: t.ZoneID,
		Zone: t.Zone, BaseRevision: t.BaseRevision, Records: t.Records, Changes: t.Changes,
		Rationale: rec.Rationale, Revision: rec.Revision, Status: rec.Status,
		Approved: rec.Approved, Retryable: rec.Retryable, Error: rec.Error,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result cfDNSRecordsResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Verified != "" {
		out.Existed = result.Existed
		out.Result = &result
	}
	return out, true
}

// CloudflareDNSRecordChanges lists every DNS proposal, oldest first.
func (s *Store) CloudflareDNSRecordChanges() []CloudflareDNSRecordRec {
	actions := s.ExternalActionsByProvider(ProviderCloudflare)
	out := make([]CloudflareDNSRecordRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionDNSRecords {
			continue
		}
		if view, ok := cloudflareDNSRecordView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) CloudflareDNSRecordChange(id string) (CloudflareDNSRecordRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderCloudflare || rec.Action != ActionDNSRecords {
		return CloudflareDNSRecordRec{}, false
	}
	return cloudflareDNSRecordView(rec)
}

// ProposeCloudflareDNSRecords records a complete record set for a human
// decision. It performs no I/O: the caller reads the zone first and passes the
// digest it read, so the pinned target and the pinned revision always come from
// the same read.
//
// The diff is computed here from the observed set, so the card a human approves
// lists exactly the changes execution will make.
func (s *Store) ProposeCloudflareDNSRecords(caller WorkerRec, requestID, connectionID, zoneID, zone, baseRevision string, observed, records []cloudflare.DNSRecord, rationale string) (CloudflareDNSRecordRec, bool, error) {
	if strings.TrimSpace(baseRevision) == "" {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("baseRevision is required: read the zone first")
	}
	desired := make([]cloudflare.DNSRecord, 0, len(records))
	for _, r := range records {
		if err := cloudflare.ValidateRecord(r); err != nil {
			return CloudflareDNSRecordRec{}, false, err
		}
		desired = append(desired, cloudflare.NormalizeRecord(r))
	}
	if len(desired) == 0 {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("a DNS proposal must name at least one record")
	}
	if len(desired) > maxDNSRecords {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("a DNS proposal may name at most %d records", maxDNSRecords)
	}
	if cloudflare.RecordsRevision(observed) != baseRevision {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("the zone does not match the revision that was read; read it again")
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != cloudflare.Kind || secret.Cloudflare == nil || secret.Revoked {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("Cloudflare connection is unavailable to this worker")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return CloudflareDNSRecordRec{}, false, err
	}
	if !cfg.Permits(cloudflare.OpDNSWrite) {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("this Cloudflare connection does not permit DNS changes")
	}
	if err := cloudflare.ValidateZoneID(zoneID); err != nil {
		return CloudflareDNSRecordRec{}, false, err
	}
	target, err := json.Marshal(cfDNSRecordsTarget{
		AccountID:    cfg.AccountID,
		ZoneID:       strings.ToLower(zoneID),
		Zone:         zone,
		BaseRevision: baseRevision,
		Records:      desired,
		Changes:      CFDNSRecordChanges(observed, desired),
	})
	if err != nil {
		return CloudflareDNSRecordRec{}, false, fmt.Errorf("could not encode the DNS target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderCloudflare, ActionDNSRecords, requestID, connectionID, target, rationale)
	if err != nil {
		return CloudflareDNSRecordRec{}, false, err
	}
	view, _ := cloudflareDNSRecordView(rec)
	return view, created, nil
}

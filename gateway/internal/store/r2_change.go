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

// r2BucketTarget is the pinned payload of a bucket proposal. Creating a bucket
// is create-once rather than a replacement, so there is no base revision to pin
// against a read: the guard is the account and the bucket name, and execution is
// idempotent because the client checks for the bucket before it creates one.
//
// The account is pinned at proposal time. If the connection is repointed at
// another account before a human approves, execution is refused rather than
// creating the bucket somewhere nobody reviewed.
type r2BucketTarget struct {
	AccountID string `json:"accountId"`
	Bucket    string `json:"bucket"`
	Location  string `json:"location,omitempty"`
}

// r2BucketResult is what a successful create leaves behind.
type r2BucketResult struct {
	Bucket  cloudflare.Bucket `json:"bucket"`
	Existed bool              `json:"existed"`
}

// r2BucketProvider runs an approved bucket creation through the gateway. It is
// inline: one API call is fast enough to run inside the approval request, and a
// human approval is always required, because a bucket is a billable, globally
// named resource.
type r2BucketProvider struct{}

func (r2BucketProvider) Kind() string               { return ProviderCloudflare }
func (r2BucketProvider) Action() string             { return ActionR2BucketCreate }
func (r2BucketProvider) ConnectionKind() string     { return cloudflare.Kind }
func (r2BucketProvider) Inline() bool               { return true }
func (r2BucketProvider) InProgressStatus() string   { return "applying" }
func (r2BucketProvider) SuccessStatus() string      { return "applied" }
func (r2BucketProvider) MaxDuration() time.Duration { return 0 }
func (r2BucketProvider) Automatic(SecretRec) bool   { return false }

func (r2BucketProvider) Validate(target json.RawMessage) error {
	t, err := decodeR2BucketTarget(target)
	if err != nil {
		return err
	}
	if t.AccountID == "" {
		return fmt.Errorf("accountId is required")
	}
	if err := cloudflare.ValidateBucketName(t.Bucket); err != nil {
		return err
	}
	return cloudflare.ValidateLocation(t.Location)
}

func (r2BucketProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeR2BucketTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != cloudflare.Kind || secret.Cloudflare == nil {
		return fmt.Errorf("Cloudflare connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("creating a bucket requires a human approval")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return err
	}
	if cfg.AccountID != t.AccountID {
		return fmt.Errorf("Cloudflare connection destination changed; the bucket was not created")
	}
	if !cfg.Permits(cloudflare.OpR2BucketCreate) {
		return fmt.Errorf("this Cloudflare connection no longer permits creating buckets")
	}
	return nil
}

func (r2BucketProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeR2BucketTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return nil, err
	}
	bucket, existed, err := cloudflare.CreateBucket(ctx, client, cfg, secret.Value, t.Bucket, t.Location)
	if err != nil {
		// A name another account owns is not transient: retrying the same name
		// cannot succeed, and the fix is a different name. Anything else is
		// retryable, because the create checks for the bucket first.
		return nil, &ActionError{Retryable: !errors.Is(err, cloudflare.ErrBucketNameTaken), Err: err}
	}
	return json.Marshal(r2BucketResult{Bucket: bucket, Existed: existed})
}

func init() { registerActionProvider(r2BucketProvider{}) }

func decodeR2BucketTarget(target json.RawMessage) (r2BucketTarget, error) {
	var t r2BucketTarget
	if len(target) == 0 {
		return t, fmt.Errorf("bucket target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("bucket target is unreadable")
	}
	return t, nil
}

// R2BucketChangeRec is the dashboard and worker view of a bucket proposal: the
// pinned target, its state, and the provider result. It is a projection of the
// shared ExternalActionRec, so there is one durable record per mutation.
type R2BucketChangeRec struct {
	ID           string             `json:"id"`
	RequestID    string             `json:"requestId"`
	Worker       string             `json:"worker"`
	Slug         string             `json:"slug"`
	ConnectionID string             `json:"connectionId"`
	AccountID    string             `json:"accountId"`
	Bucket       string             `json:"bucket"`
	Location     string             `json:"location"`
	Rationale    string             `json:"rationale"`
	Revision     int                `json:"revision"`
	Status       string             `json:"status"` // proposed | applying | applied | failed | rejected | unknown
	Approved     bool               `json:"approved"`
	Existed      bool               `json:"existed,omitempty"`
	Retryable    bool               `json:"retryable,omitempty"`
	Error        string             `json:"error,omitempty"`
	Result       *cloudflare.Bucket `json:"result,omitempty"`
	CreatedAt    time.Time          `json:"createdAt"`
	UpdatedAt    time.Time          `json:"updatedAt"`
}

func r2BucketChangeView(rec ExternalActionRec) (R2BucketChangeRec, bool) {
	t, err := decodeR2BucketTarget(rec.Target)
	if err != nil {
		return R2BucketChangeRec{}, false
	}
	out := R2BucketChangeRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, AccountID: t.AccountID, Bucket: t.Bucket,
		Location: t.Location, Rationale: rec.Rationale, Revision: rec.Revision,
		Status: rec.Status, Approved: rec.Approved, Retryable: rec.Retryable,
		Error: rec.Error, CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result r2BucketResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Bucket.Name != "" {
		out.Existed = result.Existed
		out.Result = &result.Bucket
	}
	return out, true
}

// R2BucketChanges lists every bucket proposal, oldest first.
func (s *Store) R2BucketChanges() []R2BucketChangeRec {
	actions := s.ExternalActionsByProvider(ProviderCloudflare)
	out := make([]R2BucketChangeRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionR2BucketCreate {
			continue
		}
		if view, ok := r2BucketChangeView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

func (s *Store) R2BucketChange(id string) (R2BucketChangeRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderCloudflare || rec.Action != ActionR2BucketCreate {
		return R2BucketChangeRec{}, false
	}
	return r2BucketChangeView(rec)
}

// ProposeR2Bucket records a bucket creation for a human decision. It performs
// no I/O: the name and the connection are checked here, and the durable record
// is the shared external-action row.
//
// The connection must grant the operation. That check is the enforcement point
// for a restricted connection: without the grant there is no proposal to
// approve, whatever the API token itself would allow.
func (s *Store) ProposeR2Bucket(caller WorkerRec, requestID, connectionID, bucket, location, rationale string) (R2BucketChangeRec, bool, error) {
	location = cloudflare.NormalizeLocation(location)
	if err := cloudflare.ValidateBucketName(bucket); err != nil {
		return R2BucketChangeRec{}, false, err
	}
	if err := cloudflare.ValidateLocation(location); err != nil {
		return R2BucketChangeRec{}, false, err
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != cloudflare.Kind || secret.Cloudflare == nil || secret.Revoked {
		return R2BucketChangeRec{}, false, fmt.Errorf("Cloudflare connection is unavailable to this worker")
	}
	cfg, err := secret.Cloudflare.Normalize()
	if err != nil {
		return R2BucketChangeRec{}, false, err
	}
	if !cfg.Permits(cloudflare.OpR2BucketCreate) {
		return R2BucketChangeRec{}, false, fmt.Errorf("this Cloudflare connection does not permit creating buckets")
	}
	target, err := json.Marshal(r2BucketTarget{AccountID: cfg.AccountID, Bucket: bucket, Location: location})
	if err != nil {
		return R2BucketChangeRec{}, false, fmt.Errorf("could not encode the bucket target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderCloudflare, ActionR2BucketCreate, requestID, connectionID, target, rationale)
	if err != nil {
		return R2BucketChangeRec{}, false, err
	}
	view, _ := r2BucketChangeView(rec)
	return view, created, nil
}

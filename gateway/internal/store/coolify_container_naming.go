package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"piso/gateway/internal/coolify"
)

// coolifySetContainerNamingTarget is the pinned payload of a container-naming
// change. It carries only the settings the caller names; a nil field is left
// unchanged on the application.
//
// The base revision is pinned at authoring time from a live read. If the
// application changes before a human approves, execution is refused rather than
// applied to an application nobody reviewed. Coolify folds these settings into
// its config hash, which piso's revision hashes, so a naming change moves a
// pinned revision.
type coolifySetContainerNamingTarget struct {
	ApplicationUUID string  `json:"applicationUuid"`
	Consistent      *bool   `json:"consistent,omitempty"`
	InternalName    *string `json:"internalName,omitempty"`
	Prefix          *string `json:"prefix,omitempty"`
	BaseRevision    string  `json:"baseRevision,omitempty"`
	// The underscored spellings are accepted too, so a worker that copies
	// Coolify's field names is not silently ignored.
	ConsistentSnake   *bool   `json:"is_consistent_container_name_enabled,omitempty"`
	InternalNameSnake *string `json:"custom_internal_name,omitempty"`
	PrefixSnake       *string `json:"custom_container_name_prefix,omitempty"`
}

// namingPatch folds the alias fields into the canonical patch and clears the
// aliases, so a pinned target has one spelling. It refuses a target that names
// no setting, because that write is a no-op a worker did not intend.
func (t *coolifySetContainerNamingTarget) namingPatch() (coolify.ContainerNamingPatch, error) {
	consistent := t.Consistent
	if consistent == nil {
		consistent = t.ConsistentSnake
	}
	internal := t.InternalName
	if internal == nil {
		internal = t.InternalNameSnake
	}
	prefix := t.Prefix
	if prefix == nil {
		prefix = t.PrefixSnake
	}
	if consistent == nil && internal == nil && prefix == nil {
		return coolify.ContainerNamingPatch{}, fmt.Errorf("at least one of consistent, internalName or prefix is required")
	}
	if internal != nil && strings.TrimSpace(*internal) != "" && consistent != nil && !*consistent {
		return coolify.ContainerNamingPatch{}, fmt.Errorf("internalName needs consistent naming on")
	}
	t.Consistent = consistent
	t.InternalName = internal
	t.Prefix = prefix
	t.ConsistentSnake = nil
	t.InternalNameSnake = nil
	t.PrefixSnake = nil
	return coolify.ContainerNamingPatch{Consistent: consistent, InternalName: internal, Prefix: prefix}, nil
}

// coolifySetContainerNamingProvider edits an application's container-naming
// settings. It is inline: one PATCH is fast enough to run inside the approval
// request. A human approval is always required, because the change renames the
// container on the next deploy.
type coolifySetContainerNamingProvider struct{}

func (coolifySetContainerNamingProvider) Kind() string               { return ProviderCoolify }
func (coolifySetContainerNamingProvider) Action() string             { return ActionSetContainerNaming }
func (coolifySetContainerNamingProvider) ConnectionKind() string     { return coolify.Kind }
func (coolifySetContainerNamingProvider) Inline() bool               { return true }
func (coolifySetContainerNamingProvider) Automatic(SecretRec) bool   { return false }
func (coolifySetContainerNamingProvider) InProgressStatus() string   { return "applying" }
func (coolifySetContainerNamingProvider) SuccessStatus() string      { return "applied" }
func (coolifySetContainerNamingProvider) MaxDuration() time.Duration { return 0 }

func (coolifySetContainerNamingProvider) Validate(target json.RawMessage) error {
	t, err := decodeCoolifyContainerNamingTarget(target)
	if err != nil {
		return err
	}
	if strings.TrimSpace(t.ApplicationUUID) == "" {
		return fmt.Errorf("applicationUuid is required")
	}
	_, err = t.namingPatch()
	return err
}

func (coolifySetContainerNamingProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	return coolifyConnectionReady(secret, rec, human)
}

// ExpandTarget pins the live revision at authoring time. A plan that changes an
// application it is about to create cannot be expanded yet: the application is
// named by a $step: reference that resolves only at execute, so the target is
// left without a base revision and Execute reads-and-applies once it resolves.
func (p coolifySetContainerNamingProvider) ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeCoolifyContainerNamingTarget(target)
	if err != nil {
		return nil, err
	}
	if _, err := t.namingPatch(); err != nil {
		return nil, err
	}
	if isPlanReference(t.ApplicationUUID) {
		return json.Marshal(t)
	}
	if secret.Kind != coolify.Kind || secret.Coolify == nil {
		return nil, fmt.Errorf("Coolify connection is unavailable")
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	live, err := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, err
	}
	t.BaseRevision = live.Revision
	return json.Marshal(t)
}

func (p coolifySetContainerNamingProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeCoolifyContainerNamingTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	patch, err := t.namingPatch()
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Coolify.Normalize()
	if err != nil {
		return nil, err
	}
	if !isPlanReference(t.ApplicationUUID) {
		live, gerr := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
		if gerr != nil {
			return nil, gerr
		}
		if t.BaseRevision != "" && live.Revision != t.BaseRevision {
			return nil, &ActionError{Retryable: false, Err: coolify.ErrRevisionConflict}
		}
	}
	if err := coolify.SetApplicationContainerNaming(ctx, client, cfg, secret.Value, t.ApplicationUUID, patch); err != nil {
		return nil, &ActionError{Retryable: coolifyWriteRetryable(err), Err: err}
	}
	got, err := coolify.GetApplication(ctx, client, cfg, secret.Value, t.ApplicationUUID)
	if err != nil {
		return nil, err
	}
	naming := coolify.ContainerNaming{}
	if got.ContainerNaming != nil {
		naming = *got.ContainerNaming
	}
	return json.Marshal(coolifySetContainerNamingResult{
		ApplicationUUID: t.ApplicationUUID,
		ContainerNaming: naming,
		Revision:        got.Revision,
	})
}

func init() { registerActionProvider(coolifySetContainerNamingProvider{}) }

type coolifySetContainerNamingResult struct {
	ApplicationUUID string                  `json:"applicationUuid"`
	ContainerNaming coolify.ContainerNaming `json:"containerNaming"`
	Revision        string                  `json:"revision"`
}

func decodeCoolifyContainerNamingTarget(target json.RawMessage) (coolifySetContainerNamingTarget, error) {
	var t coolifySetContainerNamingTarget
	if len(target) == 0 {
		return t, fmt.Errorf("container-naming target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("container-naming target is unreadable")
	}
	return t, nil
}

// coolifyWriteRetryable reports whether a failed write is worth retrying. A
// revision conflict or a Coolify validation/conflict response is not: the same
// payload would fail the same way. A transport or 5xx error is transient.
func coolifyWriteRetryable(err error) bool {
	if errors.Is(err, coolify.ErrRevisionConflict) {
		return false
	}
	var api *coolify.APIError
	if errors.As(err, &api) {
		return api.Status == 0 || api.Status >= 500
	}
	return true
}

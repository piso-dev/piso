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

// nameserverChangeTarget is the pinned payload of a delegation change. Setting
// nameservers replaces the domain's whole delegation, so the exact list a human
// approves is what gets written, and the base revision is pinned when the
// proposal is made. If the delegation changes before approval, execution is
// refused rather than applied over a list nobody reviewed.
type nameserverChangeTarget struct {
	Domain       string   `json:"domain"`
	Host         string   `json:"host"`
	Mode         string   `json:"mode"` // custom | default
	Nameservers  []string `json:"nameservers,omitempty"`
	BaseRevision string   `json:"baseRevision"`
}

// nameserverChangeResult is what a successful write leaves behind: the
// delegation read back from the registry.
type nameserverChangeResult struct {
	Set namecheap.NameserverSet `json:"set"`
}

// nameserverChangeProvider runs an approved delegation change through the
// gateway. It is inline: one call is fast enough to run inside the approval
// request, and a human approval is always required, because delegation decides
// who answers for the domain.
type nameserverChangeProvider struct{}

func (nameserverChangeProvider) Kind() string               { return ProviderNamecheap }
func (nameserverChangeProvider) Action() string             { return ActionSetNameservers }
func (nameserverChangeProvider) ConnectionKind() string     { return namecheap.Kind }
func (nameserverChangeProvider) Inline() bool               { return true }
func (nameserverChangeProvider) InProgressStatus() string   { return "applying" }
func (nameserverChangeProvider) SuccessStatus() string      { return "applied" }
func (nameserverChangeProvider) MaxDuration() time.Duration { return 0 }
func (nameserverChangeProvider) Automatic(SecretRec) bool   { return false }

func (nameserverChangeProvider) Validate(target json.RawMessage) error {
	t, err := decodeNameserverTarget(target)
	if err != nil {
		return err
	}
	if _, _, err := namecheap.SplitDomain(t.Domain); err != nil {
		return err
	}
	if t.Host == "" {
		return fmt.Errorf("the connection host was not pinned")
	}
	switch strings.ToLower(strings.TrimSpace(t.Mode)) {
	case "default":
		return nil
	case "custom":
		return namecheap.ValidateNameservers(t.Nameservers)
	default:
		return fmt.Errorf("mode must be custom or default")
	}
}

func (nameserverChangeProvider) Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error {
	t, err := decodeNameserverTarget(rec.Target)
	if err != nil {
		return err
	}
	if secret.Kind != namecheap.Kind || secret.Namecheap == nil {
		return fmt.Errorf("Namecheap connection is unavailable")
	}
	if !rec.Approved && !human {
		return fmt.Errorf("changing nameservers requires a human approval")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return err
	}
	if !cfg.Permits(namecheap.OpNSWrite) {
		return fmt.Errorf("the Namecheap connection no longer permits nameserver changes")
	}
	if cfg.AllowedHost() != t.Host {
		return fmt.Errorf("Namecheap connection destination changed; the change was not attempted")
	}
	return nil
}

func (nameserverChangeProvider) Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, _ func(string) (string, bool)) (json.RawMessage, error) {
	t, err := decodeNameserverTarget(rec.Target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	var set namecheap.NameserverSet
	if strings.EqualFold(strings.TrimSpace(t.Mode), "default") {
		set, err = namecheap.SetDefaultNameservers(ctx, client, cfg, secret.Value, t.Domain, t.BaseRevision)
	} else {
		set, err = namecheap.SetCustomNameservers(ctx, client, cfg, secret.Value, t.Domain, t.BaseRevision, t.Nameservers)
	}
	if err != nil {
		// A moved delegation is not transient: retrying the same list would
		// overwrite whatever changed it.
		if errors.Is(err, namecheap.ErrNameserverRevisionConflict) {
			return nil, &ActionError{Retryable: false, Err: err}
		}
		return nil, err
	}
	return json.Marshal(nameserverChangeResult{Set: set})
}

func init() { registerActionProvider(nameserverChangeProvider{}) }

// ExpandTarget turns a delegation change into its pinned form at authoring time:
// the gateway reads the live nameservers and pins the revision, so the approval
// is of the list that exists now.
func (nameserverChangeProvider) ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error) {
	t, err := decodeNameserverTarget(target)
	if err != nil {
		return nil, err
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return nil, err
	}
	// The destination host is connection-derived; pin it or Validate refuses the
	// step before a human ever sees it.
	t.Host = cfg.AllowedHost()
	live, err := namecheap.GetNameservers(ctx, client, cfg, secret.Value, t.Domain)
	if err != nil {
		return nil, err
	}
	t.BaseRevision = live.Revision
	return json.Marshal(t)
}

func decodeNameserverTarget(target json.RawMessage) (nameserverChangeTarget, error) {
	var t nameserverChangeTarget
	if len(target) == 0 {
		return t, fmt.Errorf("nameserver target is missing")
	}
	if err := json.Unmarshal(target, &t); err != nil {
		return t, fmt.Errorf("nameserver target is unreadable")
	}
	return t, nil
}

// NameserverChangeRec is the dashboard and worker view of a delegation change.
type NameserverChangeRec struct {
	ID           string                   `json:"id"`
	RequestID    string                   `json:"requestId"`
	Worker       string                   `json:"worker"`
	Slug         string                   `json:"slug"`
	ConnectionID string                   `json:"connectionId"`
	Domain       string                   `json:"domain"`
	Mode         string                   `json:"mode"`
	Nameservers  []string                 `json:"nameservers,omitempty"`
	BaseRevision string                   `json:"baseRevision"`
	Rationale    string                   `json:"rationale"`
	Revision     int                      `json:"revision"`
	Status       string                   `json:"status"`
	Approved     bool                     `json:"approved"`
	Retryable    bool                     `json:"retryable,omitempty"`
	Error        string                   `json:"error,omitempty"`
	Result       *namecheap.NameserverSet `json:"result,omitempty"`
	CreatedAt    time.Time                `json:"createdAt"`
	UpdatedAt    time.Time                `json:"updatedAt"`
}

func nameserverChangeView(rec ExternalActionRec) (NameserverChangeRec, bool) {
	t, err := decodeNameserverTarget(rec.Target)
	if err != nil {
		return NameserverChangeRec{}, false
	}
	out := NameserverChangeRec{
		ID: rec.ID, RequestID: rec.RequestID, Worker: rec.Worker, Slug: rec.Slug,
		ConnectionID: rec.ConnectionID, Domain: t.Domain, Mode: t.Mode,
		Nameservers: append([]string{}, t.Nameservers...), BaseRevision: t.BaseRevision,
		Rationale: rec.Rationale, Revision: rec.Revision, Status: rec.Status,
		Approved: rec.Approved, Retryable: rec.Retryable, Error: rec.Error,
		CreatedAt: rec.CreatedAt, UpdatedAt: rec.UpdatedAt,
	}
	var result nameserverChangeResult
	if json.Unmarshal(rec.Result, &result) == nil && result.Set.Revision != "" {
		set := result.Set
		out.Result = &set
	}
	return out, true
}

// NameserverChanges lists every delegation change, oldest first.
func (s *Store) NameserverChanges() []NameserverChangeRec {
	actions := s.ExternalActionsByProvider(ProviderNamecheap)
	out := make([]NameserverChangeRec, 0, len(actions))
	for _, rec := range actions {
		if rec.Action != ActionSetNameservers {
			continue
		}
		if view, ok := nameserverChangeView(rec); ok {
			out = append(out, view)
		}
	}
	return out
}

// NameserverChange returns one delegation change by id.
func (s *Store) NameserverChange(id string) (NameserverChangeRec, bool) {
	rec, ok := s.ExternalAction(id)
	if !ok || rec.Provider != ProviderNamecheap || rec.Action != ActionSetNameservers {
		return NameserverChangeRec{}, false
	}
	return nameserverChangeView(rec)
}

// ProposeNameserverChange records a delegation change for a human decision. It
// performs no I/O: the caller has already read the current nameservers and
// pinned the base revision.
func (s *Store) ProposeNameserverChange(caller WorkerRec, requestID, connectionID, domain, mode, baseRevision string, nameservers []string, rationale string) (NameserverChangeRec, bool, error) {
	if _, _, err := namecheap.SplitDomain(domain); err != nil {
		return NameserverChangeRec{}, false, err
	}
	mode = strings.ToLower(strings.TrimSpace(mode))
	switch mode {
	case "default":
		nameservers = nil
	case "custom":
		if err := namecheap.ValidateNameservers(nameservers); err != nil {
			return NameserverChangeRec{}, false, err
		}
	default:
		return NameserverChangeRec{}, false, fmt.Errorf("mode must be custom or default")
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok || secret.Kind != namecheap.Kind || secret.Namecheap == nil || secret.Revoked {
		return NameserverChangeRec{}, false, fmt.Errorf("Namecheap connection is unavailable to this worker")
	}
	cfg, err := secret.Namecheap.Normalize()
	if err != nil {
		return NameserverChangeRec{}, false, err
	}
	if !cfg.Permits(namecheap.OpNSWrite) {
		return NameserverChangeRec{}, false, fmt.Errorf("this Namecheap connection does not permit nameserver changes")
	}
	target, err := json.Marshal(nameserverChangeTarget{
		Domain:       lowerDomain(domain),
		Host:         cfg.AllowedHost(),
		Mode:         mode,
		Nameservers:  append([]string{}, nameservers...),
		BaseRevision: baseRevision,
	})
	if err != nil {
		return NameserverChangeRec{}, false, fmt.Errorf("could not encode the nameserver target")
	}
	rec, created, err := s.ProposeExternalAction(caller, ProviderNamecheap, ActionSetNameservers, requestID, connectionID, target, rationale)
	if err != nil {
		return NameserverChangeRec{}, false, err
	}
	view, _ := nameserverChangeView(rec)
	return view, created, nil
}

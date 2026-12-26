package store

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/gitaccess"
)

// External action statuses. A provider may add its own terminal labels for
// success, but these are the shared phases the store orchestrates.
const (
	ActionStatusProposed = "proposed"
	ActionStatusReady    = "ready"
	ActionStatusApproved = "approved"
	ActionStatusRejected = "rejected"
	ActionStatusFailed   = "failed"
	ActionStatusUnknown  = "unknown"
)

// Provider and action identifiers for the connectors that expose external
// actions. The MCP tools and the control-plane routes reference these rather
// than repeating the strings.
const (
	ProviderGit        = "git"
	ProviderCoolify    = "coolify"
	ProviderNamecheap  = "namecheap"
	ProviderCloudflare = "cloudflare"
	ProviderBrevo      = "brevo"
	ProviderZoho       = "zoho"
	ProviderUmami      = "umami"
	ProviderGlitchTip  = "glitchtip"

	ActionCreateRepo          = "create_repo"
	ActionSetActionsSecrets   = "set_actions_secrets"
	ActionSetActionsVariables = "set_actions_variables"
	ActionWaitMerge           = "wait_merge"
	ActionWaitImage           = "wait_image"
	ActionWaitCI              = "wait_ci"
	ActionReadApp             = "read_app"
	ActionDeploy              = "deploy"
	ActionRedeploy            = "redeploy"
	ActionRestart             = "restart"
	ActionCancel              = "cancel"
	ActionSetCommit           = "set_commit"
	ActionSetEnv              = "set_env"
	ActionDeleteEnv           = "delete_env"
	ActionCreateApp           = "create_app"
	ActionDeleteApp           = "delete_app"
	ActionCreateProject       = "create_project"
	ActionUpdateProject       = "update_project"
	ActionDeleteProject       = "delete_project"
	ActionRotateKey           = "rotate_key"
	ActionSetAlert            = "set_alert"
	ActionCreateComposeApp    = "create_compose_app"
	ActionSetEnvMany          = "set_env_many"
	ActionSetDomains          = "set_domains"
	ActionCreateDB            = "create_db"
	ActionDeleteDB            = "delete_db"
	ActionSetHosts            = "dns_set_hosts"
	ActionSetNameservers      = "set_nameservers"

	ActionZoneCreate     = "zone_create"
	ActionDNSRecords     = "dns_records"
	ActionR2BucketCreate = "r2_bucket_create"
	ActionR2Credentials  = "r2_credentials"

	ActionRegisterDomain = "register_domain"

	ActionDomainAdd  = "domain_add"
	ActionDomainAuth = "domain_auth"
	ActionSenderAdd  = "sender_add"

	ActionDomainVerify  = "domain_verify"
	ActionDKIMAdd       = "dkim_add"
	ActionDKIMVerify    = "dkim_verify"
	ActionMXVerify      = "mx_verify"
	ActionSPFVerify     = "spf_verify"
	ActionMailboxCreate = "mailbox_create"

	ActionWebsiteEnsure      = "website_ensure"
	ActionWebsiteUpdate      = "website_update"
	ActionWebsiteShareCreate = "website_share_create"
	ActionWebsiteReset       = "website_reset"
	ActionWebsiteDelete      = "website_delete"
	ActionWebsiteTransfer    = "website_transfer"
	ActionLinkCreate         = "link_create"
	ActionLinkUpdate         = "link_update"
	ActionLinkShareCreate    = "link_share_create"
	ActionLinkDelete         = "link_delete"
)

// ExternalActionRec is one durable proposal for a mutation against an
// external service. A provider pins the exact target at submission, a human
// approves that revision, and the gateway is the only thing that executes it.
type ExternalActionRec struct {
	ID           string `json:"id"`
	RequestID    string `json:"requestId"`
	Worker       string `json:"worker"`
	Slug         string `json:"slug"`
	ConnectionID string `json:"connectionId"`
	Provider     string `json:"provider"`
	Action       string `json:"action"`
	// OwnerGatewayID pins execution to the gateway that holds the connection,
	// so a replicated copy on a peer never runs the same approval.
	OwnerGatewayID string          `json:"ownerGatewayId,omitempty"`
	Target         json.RawMessage `json:"target"`
	Rationale      string          `json:"rationale"`
	Revision       int             `json:"revision"`
	Status         string          `json:"status"`
	Automatic      bool            `json:"automatic,omitempty"`
	Approved       bool            `json:"approved,omitempty"`
	Retryable      bool            `json:"retryable,omitempty"`
	Error          string          `json:"error,omitempty"`
	// ErrorClass is the failure category (transient, conflict, mismatch,
	// invalid, ambiguous). The plan page uses it to tell a write that landed
	// but failed its readback from a definite refusal. Empty on success.
	ErrorClass string          `json:"errorClass,omitempty"`
	Result     json.RawMessage `json:"result,omitempty"`
	// PlanID groups this action as an ordered step of one deployment plan.
	// Empty means a standalone proposal with its own board card.
	PlanID    string `json:"planId,omitempty"`
	PlanOrder int    `json:"planOrder,omitempty"`
	// StepTitle is the human label on the plan page.
	StepTitle string `json:"stepTitle,omitempty"`
	// StepInputs declare the values and options the step needs from a human.
	StepInputs []PlanStepInput `json:"stepInputs,omitempty"`
	// StepOutputs declare the values the step produces.
	StepOutputs []PlanStepOutput `json:"stepOutputs,omitempty"`
	CreatedAt   time.Time        `json:"createdAt"`
	UpdatedAt   time.Time        `json:"updatedAt"`
	// StartedAt is when execution began. Unlike UpdatedAt it does not move on
	// each poll, so it is what the stuck-action timeout measures.
	StartedAt time.Time `json:"startedAt,omitempty"`
}

// PlanStepInput is a value or option a step needs from a human. The value is
// supplied at run time and never stored.
type PlanStepInput struct {
	Name     string   `json:"name"`
	Kind     string   `json:"kind"` // secret | text | option
	Label    string   `json:"label,omitempty"`
	Help     string   `json:"help,omitempty"`
	Required bool     `json:"required,omitempty"`
	Options  []string `json:"options,omitempty"`
}

// PlanStepOutput is a value a step produces. A secret output is never returned
// by a read. A connection-sourced output names the write-only connection field
// it reads, so the value never enters the plan record.
type PlanStepOutput struct {
	Name        string `json:"name"`
	Secret      bool   `json:"secret,omitempty"`
	Description string `json:"description,omitempty"`
	// ConnectionField names a write-only connection field this output reads,
	// as "<field>:<subkey>". Empty means the action produces the value itself,
	// for example a minted R2 key pair in the result's secretOutputs.
	ConnectionField string `json:"connectionField,omitempty"`
}

// ReadinessProvider is an optional interface. A provider that implements it
// reports whether a step may run now, with a reason when it may not. The store
// computes readiness on read and re-checks it before execute.
type ReadinessProvider interface {
	Ready(secret SecretRec, rec ExternalActionRec, prior map[string]json.RawMessage) (bool, string)
}

// RawTargetValidator is an optional interface. The store calls it with the
// un-resolved proposal target, before any $step:/$input:/$secret: reference is
// substituted. A provider uses it to refuse a payload that would persist a
// plaintext secret in the plan record. Validate still runs on the resolved
// target at readiness and execute time.
type RawTargetValidator interface {
	ValidateRawTarget(target json.RawMessage) error
}

// ExternalActionsForPlan returns a plan's steps in order.
// ExpandPlanStepTarget lets a provider expand a delta target at authoring time.
// It returns the target unchanged when the provider has no expander, so a
// caller can call it unconditionally.
func (s *Store) ExpandPlanStepTarget(ctx context.Context, client *http.Client, provider, action, connectionID string, target json.RawMessage) (json.RawMessage, error) {
	p, ok := lookupActionProvider(provider, action)
	if !ok {
		return target, nil
	}
	ex, ok := p.(TargetExpander)
	if !ok {
		return target, nil
	}
	secret, ok := s.SecretByID(connectionID)
	if !ok {
		return nil, fmt.Errorf("connection is unavailable")
	}
	return ex.ExpandTarget(ctx, client, secret, target)
}

func (s *Store) ExternalActionsForPlan(planID string) []ExternalActionRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.externalActionsForPlanLocked(planID)
}

// externalActionsForPlanLocked is ExternalActionsForPlan for a caller that
// already holds the store lock.
func (s *Store) externalActionsForPlanLocked(planID string) []ExternalActionRec {
	out := []ExternalActionRec{}
	for _, r := range s.state.ExternalActions {
		if r.PlanID == planID {
			out = append(out, r)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PlanOrder < out[j].PlanOrder })
	return out
}

// ActionError classifies a provider failure. Retryable says a repeated attempt
// can succeed; Ambiguous says the mutation may already have happened, so the
// record becomes unknown and is never replayed.
type ActionError struct {
	Retryable bool
	Ambiguous bool
	// Class is the failure category. It is finer than Retryable: a mismatch is
	// re-checked without repeating the write, a conflict is re-read and
	// rebased, and an invalid request is never repeated. Empty derives a class
	// from Retryable and Ambiguous, so existing callers keep their meaning.
	Class string
	Err   error
}

func (e *ActionError) Error() string { return e.Err.Error() }
func (e *ActionError) Unwrap() error { return e.Err }

// Action classes. A class names what should happen next, so the runner and the
// plan page do not have to infer it from one boolean.
const (
	// ActionClassTransient is a fault a repeated attempt can pass.
	ActionClassTransient = "transient"
	// ActionClassConflict is a concurrent change: re-read and rebase, do not
	// replay the same payload.
	ActionClassConflict = "conflict"
	// ActionClassMismatch is a write that may have landed but whose readback
	// did not compare. Re-check the desired state; do not repeat the write.
	ActionClassMismatch = "mismatch"
	// ActionClassInvalid is a definite refusal that a repeat cannot fix.
	ActionClassInvalid = "invalid"
	// ActionClassAmbiguous is a possible side effect that must be inspected,
	// never replayed.
	ActionClassAmbiguous = "ambiguous"
)

// ClassOf returns the effective failure category, deriving one from Retryable
// and Ambiguous when Class is unset.
func (e *ActionError) ClassOf() string {
	if e.Class != "" {
		return e.Class
	}
	switch {
	case e.Ambiguous:
		return ActionClassAmbiguous
	case e.Retryable:
		return ActionClassTransient
	default:
		return ActionClassInvalid
	}
}

// ActionProvider is the pluggable half of an external mutation. It is
// stateless; the store owns the record, the revision fence, and the human
// decision.
type ActionProvider interface {
	// Kind is the connector id ("git", "coolify").
	Kind() string
	// Action is the action id within that connector ("create_repo", "deploy").
	Action() string
	// ConnectionKind is the SecretRec.Kind a connection must have.
	ConnectionKind() string
	// Inline is true when execution is fast enough to run inside the approval
	// request. False means a human approval only queues the action.
	Inline() bool
	// Validate checks the pinned target at proposal time.
	Validate(target json.RawMessage) error
	// Revalidate re-checks the connection and the pinned target immediately
	// before execution.
	Revalidate(secret SecretRec, rec ExternalActionRec, human bool) error
	// Execute performs the mutation and returns the provider result.
	Execute(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(secretID string) (string, bool)) (json.RawMessage, error)
	// Automatic reports whether this connection allows execution without a
	// human approval.
	Automatic(secret SecretRec) bool
	// InProgressStatus and SuccessStatus are the provider's own status labels
	// for an in-flight execution and a terminal success.
	InProgressStatus() string
	SuccessStatus() string
	// MaxDuration bounds how long an in-progress operation may run before it
	// is declared unknown. Zero means no bound (inline actions).
	MaxDuration() time.Duration
}

// Verifier is an optional provider interface. A provider implements it when a
// step can confirm the desired state after a write whose readback did not
// compare. Verify performs read-only provider I/O and reports whether the
// pinned target now holds, so a mismatch can be cleared without repeating the
// mutation.
type Verifier interface {
	ActionProvider
	Verify(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (bool, error)
}

// GitCredential is the resolved configuration and token of a git connection.
// The token is gateway-only and is never written to a record.
type GitCredential struct {
	Config gitaccess.Config
	Token  string
}

// GitCredentialActionProvider is an ActionProvider that needs a git credential
// resolved at execution. The executor binds resolveGit to the store, which
// checks the connection kind, the repository host, and the worker scope. The
// token is gateway-only and is never written to the record.
type GitCredentialActionProvider interface {
	ActionProvider
	ExecuteWithGitCredential(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, resolve func(secretID string) (string, bool), resolveGit func(connectionID, repoURL string) (GitCredential, bool)) (json.RawMessage, error)
}

// AsyncActionProvider is a provider whose operation is submitted and then
// polled. The executor drives Submit once and Poll repeatedly, persisting the
// handle between steps so a restart resumes instead of guessing.
//
// A provider must not implement both this and Inline()==true.
type AsyncActionProvider interface {
	ActionProvider
	// Submit starts the operation and returns an opaque handle to persist.
	Submit(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec) (json.RawMessage, error)
	// Poll reports the operation's progress. A non-nil error is a transient
	// read failure and leaves the record unchanged for the next tick.
	Poll(ctx context.Context, client *http.Client, secret SecretRec, rec ExternalActionRec, handle json.RawMessage) (PollState, error)
}

// PollState is the progress of a submitted operation.
type PollState struct {
	Running bool   // still in progress
	Failed  bool   // terminal failure
	Detail  string // human-readable outcome
	// Result, when set on a successful poll, becomes the step result. It lets a
	// gate report the artifact it observed, for example the merged commit.
	Result json.RawMessage
}

// TargetExpander is an optional interface. The plan-step authoring path calls
// it to expand a delta target into the full target that will be pinned, so the
// gateway does the read at authoring time and the approval is of the exact
// resulting set. A provider that does not implement it stores its target
// unchanged.
type TargetExpander interface {
	ExpandTarget(ctx context.Context, client *http.Client, secret SecretRec, target json.RawMessage) (json.RawMessage, error)
}

// GateProvider is a read-only step that pauses a plan until an external
// condition holds. The executor polls it like a tracked operation, and the
// plan reads as waiting while it does. It performs no mutation.
type GateProvider interface {
	ActionProvider
	// Gate marks the provider as a wait condition rather than a mutation.
	Gate() bool
}

// ConnectionMatcher is an optional interface. A provider implements it when its
// connection kind is shared with another backend, so a resolver can discard
// connections that belong to the other backend. For example Grafana and
// GlitchTip both use the observability kind, so a GlitchTip step must not
// default to a Grafana connection.
type ConnectionMatcher interface {
	MatchesConnection(SecretRec) bool
}

var actionProviders = map[string]ActionProvider{}

func registerActionProvider(p ActionProvider) {
	actionProviders[p.Kind()+"/"+p.Action()] = p
}

func lookupActionProvider(kind, action string) (ActionProvider, bool) {
	p, ok := actionProviders[kind+"/"+action]
	return p, ok
}

// PlanStepConnection resolves the connection a plan step should use. An explicit
// id must name a connection of the provider's kind that is assigned to the
// worker. Without one, exactly one assigned connection of that kind must exist,
// because guessing between two could reach the wrong account. A provider that
// shares its kind with another backend narrows the candidates through
// ConnectionMatcher.
func (s *Store) PlanStepConnection(caller WorkerRec, provider, action, connectionID string) (string, error) {
	p, ok := lookupActionProvider(provider, action)
	if !ok {
		return "", fmt.Errorf("unknown action")
	}
	kind := p.ConnectionKind()
	candidates := []SecretRec{}
	for _, rec := range s.Secrets() {
		if rec.Kind != kind {
			continue
		}
		if m, ok := p.(ConnectionMatcher); ok && !m.MatchesConnection(rec) {
			continue
		}
		if !s.SecretAssignedToWorker(rec, caller.Slug) {
			continue
		}
		candidates = append(candidates, rec)
	}
	sort.Slice(candidates, func(i, j int) bool { return candidates[i].ID < candidates[j].ID })
	if connectionID != "" {
		for _, rec := range candidates {
			if rec.ID == connectionID {
				return rec.ID, nil
			}
		}
		return "", fmt.Errorf("no %s connection with that id is assigned to this worker; assigned: %s", provider, describeSecretConnections(candidates))
	}
	switch len(candidates) {
	case 0:
		return "", fmt.Errorf("no %s connection is assigned to this worker", provider)
	case 1:
		return candidates[0].ID, nil
	default:
		return "", fmt.Errorf("more than one %s connection is assigned to this worker; pass connectionId: %s", provider, describeSecretConnections(candidates))
	}
}

// describeSecretConnections names connections so an ambiguity error states which
// ids exist. It lists only connections the worker is already scoped to, so it
// reveals nothing new to it.
func describeSecretConnections(conns []SecretRec) string {
	if len(conns) == 0 {
		return "none"
	}
	parts := make([]string, 0, len(conns))
	for _, rec := range conns {
		if name := strings.TrimSpace(rec.Name); name != "" {
			parts = append(parts, rec.ID+" ("+name+")")
			continue
		}
		parts = append(parts, rec.ID)
	}
	return strings.Join(parts, ", ")
}

func (s *Store) ExternalActions() []ExternalActionRec {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return append([]ExternalActionRec{}, s.state.ExternalActions...)
}

func (s *Store) ExternalAction(id string) (ExternalActionRec, bool) {
	for _, r := range s.ExternalActions() {
		if r.ID == id {
			return r, true
		}
	}
	return ExternalActionRec{}, false
}

// ExternalActionsByProvider lists every action for one connector, oldest
// first. The dashboard uses it to render a provider's proposal column.
func (s *Store) ExternalActionsByProvider(kind string) []ExternalActionRec {
	out := []ExternalActionRec{}
	for _, r := range s.ExternalActions() {
		// Plan steps are shown on the plan page, never as their own card.
		if r.Provider == kind && r.PlanID == "" {
			out = append(out, r)
		}
	}
	return out
}

// ProposeExternalAction records an immutable proposal. It performs no provider
// I/O: the caller has already read the provider and pinned the target. A
// repeated requestId with the same payload returns the stored proposal instead
// of creating a second one.
func (s *Store) ProposeExternalAction(caller WorkerRec, kind, action, requestID, connectionID string, target json.RawMessage, rationale string) (ExternalActionRec, bool, error) {
	provider, ok := lookupActionProvider(kind, action)
	if !ok {
		return ExternalActionRec{}, false, fmt.Errorf("unknown external action")
	}
	requestID = strings.TrimSpace(requestID)
	rationale = strings.TrimSpace(rationale)
	if requestID == "" || len(requestID) > 128 || strings.ContainsAny(requestID, "\x00\r\n") {
		return ExternalActionRec{}, false, fmt.Errorf("requestId is required (maximum 128 characters)")
	}
	if rationale == "" || len(rationale) > 10000 {
		return ExternalActionRec{}, false, fmt.Errorf("rationale is required (maximum 10000 characters)")
	}
	if err := provider.Validate(target); err != nil {
		return ExternalActionRec{}, false, err
	}
	if rv, ok := provider.(RawTargetValidator); ok {
		if err := rv.ValidateRawTarget(target); err != nil {
			return ExternalActionRec{}, false, err
		}
	}
	// A redaction marker is a display placeholder, never a payload. Refuse it
	// so a read-modify-write cannot store the masked value.
	if TargetHasRedactionSentinel(target) {
		return ExternalActionRec{}, false, fmt.Errorf("the target contains the redaction marker %q; read the current target again and send the real value", redactionSentinel)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.state.ExternalActions {
		if r.Worker != caller.Name || r.RequestID != requestID {
			continue
		}
		if r.Provider != kind || r.Action != action || r.ConnectionID != connectionID || !bytes.Equal(r.Target, target) || r.Rationale != rationale {
			return ExternalActionRec{}, false, fmt.Errorf("requestId already belongs to a different %s payload", kind)
		}
		return r, false, nil
	}
	if caller.InternetDisabled {
		return ExternalActionRec{}, false, fmt.Errorf("internet access is disabled for this worker")
	}
	var secret SecretRec
	for _, r := range s.state.Secrets {
		if r.ID == connectionID {
			secret = r
			break
		}
	}
	if secret.ID == "" || secret.Kind != provider.ConnectionKind() || !s.secretAssignedLocked(secret, caller.Slug) {
		return ExternalActionRec{}, false, fmt.Errorf("%s connection is unavailable to this worker", kind)
	}
	now := time.Now().UTC()
	rec := ExternalActionRec{
		ID:             kind + "_" + randID(),
		RequestID:      requestID,
		Worker:         caller.Name,
		Slug:           caller.Slug,
		ConnectionID:   connectionID,
		Provider:       kind,
		Action:         action,
		OwnerGatewayID: s.state.GatewayID,
		Target:         append(json.RawMessage(nil), target...),
		Rationale:      rationale,
		Revision:       1,
		Status:         ActionStatusProposed,
		Automatic:      provider.Automatic(secret),
		CreatedAt:      now,
		UpdatedAt:      now,
	}
	if rec.Automatic {
		rec.Status = ActionStatusReady
	}
	s.state.ExternalActions = append(s.state.ExternalActions, rec)
	if err := s.save(); err != nil {
		s.state.ExternalActions = s.state.ExternalActions[:len(s.state.ExternalActions)-1]
		return ExternalActionRec{}, false, fmt.Errorf("could not persist %s proposal", kind)
	}
	return rec, true, nil
}

// ApproveExternalAction records a human approval. An inline provider executes
// within the request; a tracked provider is only queued, because the operation
// outlives an HTTP request.
func (s *Store) ApproveExternalAction(ctx context.Context, client *http.Client, id string, revision int) (ExternalActionRec, error) {
	rec, ok := s.ExternalAction(id)
	if !ok {
		return ExternalActionRec{}, fmt.Errorf("request not found")
	}
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return rec, fmt.Errorf("unknown external action")
	}
	if provider.Inline() {
		return s.ExecuteExternalAction(ctx, client, id, revision, true)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return ExternalActionRec{}, fmt.Errorf("request not found")
	}
	rec = s.state.ExternalActions[idx]
	if rec.Revision != revision {
		return rec, fmt.Errorf("request revision changed; reopen the card")
	}
	retryable := rec.Retryable || rec.PlanID != ""
	if !(rec.Status == ActionStatusProposed ||
		(rec.Status == ActionStatusFailed && retryable)) {
		return rec, fmt.Errorf("request cannot be approved in its current state")
	}
	rec.Approved = true
	rec.Status = ActionStatusApproved
	rec.Error = ""
	rec.Retryable = false
	rec.Revision++
	rec.UpdatedAt = time.Now().UTC()
	previous := s.state.ExternalActions[idx]
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, fmt.Errorf("could not persist approval")
	}
	return rec, nil
}

func (s *Store) RejectExternalAction(id string, revision int) (ExternalActionRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return ExternalActionRec{}, fmt.Errorf("request not found")
	}
	rec := s.state.ExternalActions[idx]
	if rec.Revision != revision || rec.Status != ActionStatusProposed {
		return rec, fmt.Errorf("request is no longer undecided; reopen the card")
	}
	previous := rec
	rec.Status = ActionStatusRejected
	rec.Revision++
	rec.UpdatedAt = time.Now().UTC()
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, err
	}
	return rec, nil
}

// ExecuteExternalAction runs one approved or automatic action. Revalidation and
// the provider call happen outside the store lock; the record is marked in
// progress and persisted before the side effect, so a restart is recoverable.
func (s *Store) ExecuteExternalAction(ctx context.Context, client *http.Client, id string, revision int, human bool) (ExternalActionRec, error) {
	rec, provider, secret, err := s.prepareExecution(id, revision, human)
	if err != nil {
		return rec, err
	}
	// A record that already reached its terminal success is a read: a repeated
	// approval must not run the provider again, and prepareExecution returns no
	// secret to check because there is nothing left to do.
	if rec.Status == provider.SuccessStatus() {
		return rec, nil
	}
	if err := provider.Revalidate(secret, s.resolvePlanAction(rec), human); err != nil {
		return rec, err
	}
	rec, err = s.markInProgress(id, revision, human)
	if err != nil {
		return rec, err
	}
	// The provider gets the resolved target; the stored record keeps the
	// authored $input:/$secret: references, so a resolved secret is never
	// written back and never returns from a read.
	exec := s.resolvePlanAction(rec)
	resolve := func(secretID string) (string, bool) {
		return s.ResolveSecretValue(secretID, exec.Slug)
	}
	var result json.RawMessage
	var execErr error
	if gcp, ok := provider.(GitCredentialActionProvider); ok {
		result, execErr = gcp.ExecuteWithGitCredential(ctx, client, secret, exec, resolve, func(connectionID, repoURL string) (GitCredential, bool) {
			return s.ResolveGitCredential(exec.Slug, connectionID, repoURL)
		})
	} else {
		result, execErr = provider.Execute(ctx, client, secret, exec, resolve)
	}
	return s.persistOutcome(id, rec, result, execErr)
}

// SubmitExternalAction starts a tracked operation and persists its handle. It
// is the executor's first step; a restart after this point resumes polling
// instead of declaring the outcome unknown.
func (s *Store) SubmitExternalAction(ctx context.Context, client *http.Client, id string) (ExternalActionRec, error) {
	cur, ok := s.ExternalAction(id)
	if !ok {
		return ExternalActionRec{}, fmt.Errorf("request not found")
	}
	rec, provider, secret, err := s.prepareExecution(id, cur.Revision, false)
	if err != nil {
		return rec, err
	}
	async, ok := provider.(AsyncActionProvider)
	if !ok {
		return rec, fmt.Errorf("action is not submitted asynchronously")
	}
	if err := provider.Revalidate(secret, s.resolvePlanAction(rec), false); err != nil {
		return rec, err
	}
	// One in-flight operation per connection: a second deployment on the same
	// instance waits for the first to finish.
	if s.connectionBusy(rec.ConnectionID, provider.InProgressStatus(), rec.ID) {
		return rec, fmt.Errorf("another action on this connection is in progress")
	}
	rec, err = s.markInProgress(id, cur.Revision, false)
	if err != nil {
		return rec, err
	}
	// The provider gets the resolved target; the record keeps the references.
	handle, err := async.Submit(ctx, client, secret, s.resolvePlanAction(rec))
	if err != nil {
		return s.persistOutcome(id, rec, nil, err)
	}
	rec.Result = handle
	rec.UpdatedAt = time.Now().UTC()
	return s.persistHandle(id, rec)
}

// PollExternalAction advances one tracked operation. The boolean reports
// whether the record reached a terminal state; a transient read error returns
// (running, false, err) and leaves the record for the next tick.
func (s *Store) PollExternalAction(ctx context.Context, client *http.Client, id string) (ExternalActionRec, bool, error) {
	s.mu.RLock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		s.mu.RUnlock()
		return ExternalActionRec{}, true, fmt.Errorf("request not found")
	}
	rec := s.state.ExternalActions[idx]
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	secret, _ := s.secretByIDLocked(rec.ConnectionID)
	s.mu.RUnlock()
	if !ok {
		return rec, true, fmt.Errorf("unknown external action")
	}
	async, ok := provider.(AsyncActionProvider)
	if !ok {
		return rec, true, fmt.Errorf("action is not polled")
	}
	if rec.Status != provider.InProgressStatus() || len(rec.Result) == 0 {
		return rec, true, nil
	}
	// A connection can be deleted or repointed while the operation runs. The
	// provider's Revalidate tolerates a missing secret, which Poll does not (it
	// dereferences the connection config), and a vanished connection makes the
	// outcome unknowable, so stop polling and record that instead of crashing.
	if err := provider.Revalidate(secret, rec, false); err != nil {
		saved, perr := s.persistOutcome(id, rec, nil, &ActionError{Ambiguous: true, Err: fmt.Errorf("the connection changed while the action was running: %w", err)})
		return saved, true, perr
	}
	state, err := async.Poll(ctx, client, secret, rec, rec.Result)
	if err != nil {
		return rec, false, err
	}
	if state.Running {
		rec.UpdatedAt = time.Now().UTC()
		saved, _ := s.persistHandle(id, rec)
		return saved, false, nil
	}
	if state.Failed {
		saved, perr := s.persistOutcome(id, rec, nil, &ActionError{Retryable: false, Err: fmt.Errorf("%s", state.Detail)})
		return saved, true, perr
	}
	result := rec.Result
	if len(state.Result) > 0 {
		result = state.Result
	}
	saved, perr := s.persistOutcome(id, rec, result, nil)
	return saved, true, perr
}

func (s *Store) persistHandle(id string, rec ExternalActionRec) (ExternalActionRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return rec, fmt.Errorf("request disappeared before its handle was stored")
	}
	previous := s.state.ExternalActions[idx]
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, fmt.Errorf("could not persist the submitted handle; inspect the provider before retrying")
	}
	return rec, nil
}

// connectionBusy reports whether another action on the same connection is in
// progress. It is the per-target serialization the executor relies on.
func (s *Store) connectionBusy(connectionID, inProgress, exceptID string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, r := range s.state.ExternalActions {
		if r.ID != exceptID && r.ConnectionID == connectionID && r.Status == inProgress {
			return true
		}
	}
	return false
}

// AdvanceExternalAction takes one step for a tracked action: submit if it is
// approved, poll if it has been submitted. A non-inline provider with no
// Submit/Poll handle is run synchronously here, because its approval only
// queues it. It is a no-op for any other state, so the executor can call it for
// every record without branching.
func (s *Store) AdvanceExternalAction(ctx context.Context, client *http.Client, id string) (bool, error) {
	rec, ok := s.ExternalAction(id)
	if !ok {
		return true, fmt.Errorf("request not found")
	}
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return true, fmt.Errorf("unknown external action")
	}
	if _, async := provider.(AsyncActionProvider); !async {
		// An inline provider runs inside its approval request, so it is never
		// picked up here. A non-inline provider with no Submit/Poll handle is
		// queued by its approval and must be run now. Without this branch a
		// queued step (for example namecheap/register_domain) would stay
		// approved forever, which the plan page renders as "running".
		if provider.Inline() {
			return true, nil
		}
		switch {
		case rec.Status == ActionStatusApproved:
			_, err := s.ExecuteExternalAction(ctx, client, id, rec.Revision, false)
			return true, err
		case rec.Status == ActionStatusReady && rec.Automatic:
			_, err := s.ExecuteExternalAction(ctx, client, id, rec.Revision, false)
			return true, err
		default:
			return true, nil
		}
	}
	switch {
	case rec.Status == ActionStatusApproved:
		_, err := s.SubmitExternalAction(ctx, client, id)
		return false, err
	case rec.Status == provider.InProgressStatus() && len(rec.Result) > 0:
		_, done, err := s.PollExternalAction(ctx, client, id)
		return done, err
	default:
		return true, nil
	}
}

// GatewayID is the gateway's stable identity, used to pin execution to the
// gateway that holds a connection.
func (s *Store) GatewayID() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.state.GatewayID
}

// ResolveSecretValue returns the plaintext of a local credential by id for a
// provider that must inject it into a request (an environment variable value).
// The credential must still be in the scope of the worker the action runs for:
// a proposal pins the reference at submission, and a scope change before
// approval must revoke the gateway's willingness to inject it. It is
// gateway-only: the value never reaches a worker or a proposal card.
func (s *Store) ResolveSecretValue(id, slug string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.secretByIDLocked(id)
	if !ok || rec.Value == "" || !s.secretAssignedLocked(rec, slug) {
		return "", false
	}
	return rec.Value, true
}

func (s *Store) secretByIDLocked(id string) (SecretRec, bool) {
	for _, r := range s.state.Secrets {
		if r.ID == id {
			return r, true
		}
	}
	return SecretRec{}, false
}

// ResolveGitToken returns the token of a git connection when the connection is a
// git credential, its host covers the repository URL, and it is in the scope of
// the worker the action runs for. It is gateway-only: the value never reaches a
// worker or a proposal card.
// ResolveGitCredential resolves the config and token of the git connection that
// covers repoURL and is in the worker's scope. It is the credential guard for a
// provider that must read the repository: the connection kind, the repository
// host, and the worker scope are all checked before the token is returned.
func (s *Store) ResolveGitCredential(slug, connectionID, repoURL string) (GitCredential, bool) {
	host := repoHost(repoURL)
	if host == "" {
		return GitCredential{}, false
	}
	s.mu.RLock()
	defer s.mu.RUnlock()
	rec, ok := s.secretByIDLocked(connectionID)
	if !ok || rec.Kind != gitaccess.Kind || rec.Git == nil || rec.Value == "" {
		return GitCredential{}, false
	}
	_, hosts, err := rec.Git.Normalize()
	if err != nil || !hostInList(host, hosts) {
		return GitCredential{}, false
	}
	if !s.secretAssignedLocked(rec, slug) {
		return GitCredential{}, false
	}
	return GitCredential{Config: *rec.Git, Token: rec.Value}, true
}

// ResolveGitToken is the token-only form of ResolveGitCredential.
func (s *Store) ResolveGitToken(slug, connectionID, repoURL string) (string, bool) {
	cred, ok := s.ResolveGitCredential(slug, connectionID, repoURL)
	return cred.Token, ok
}

func repoHost(repoURL string) string {
	u, err := url.Parse(strings.TrimSpace(repoURL))
	if err != nil || u.Hostname() == "" {
		return ""
	}
	return strings.ToLower(u.Hostname())
}

func hostInList(host string, hosts []string) bool {
	for _, h := range hosts {
		if strings.EqualFold(h, host) {
			return true
		}
	}
	return false
}

// prepareExecution does the lock-guarded checks and returns a snapshot. It
// performs no provider I/O.
func (s *Store) prepareExecution(id string, revision int, human bool) (ExternalActionRec, ActionProvider, SecretRec, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return ExternalActionRec{}, nil, SecretRec{}, fmt.Errorf("request not found")
	}
	rec := s.state.ExternalActions[idx]
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return rec, nil, SecretRec{}, fmt.Errorf("unknown external action")
	}
	if rec.Revision != revision {
		return rec, provider, SecretRec{}, fmt.Errorf("request revision changed; reopen the card")
	}
	if rec.Status == provider.SuccessStatus() {
		return rec, provider, SecretRec{}, nil
	}
	// A masked value that reached the record must not be sent to a provider.
	if TargetHasRedactionSentinel(rec.Target) {
		return rec, provider, SecretRec{}, fmt.Errorf("the target contains the redaction marker %q; a masked value was written back, so the step must be re-authored", redactionSentinel)
	}
	// A human may retry any failed plan step after fixing the cause: Retryable is
	// the automatic-retry heuristic and does not bind the human. A standalone
	// proposal still gates on Retryable, because a definite refusal (a taken
	// name, a moved price) must be re-proposed, not replayed. An unknown outcome
	// is excluded either way: a possible side effect must never be replayed.
	retryable := rec.Retryable || rec.PlanID != ""
	allowed := (human && (rec.Status == ActionStatusProposed ||
		(rec.Status == ActionStatusFailed && retryable))) ||
		rec.Status == ActionStatusApproved ||
		(!human && rec.Automatic && rec.Status == ActionStatusReady)
	if !allowed {
		return rec, provider, SecretRec{}, fmt.Errorf("request cannot execute in its current state")
	}
	var secret SecretRec
	for _, sr := range s.state.Secrets {
		if sr.ID == rec.ConnectionID {
			secret = sr
			break
		}
	}
	valid := secret.ID != "" && secret.Kind == provider.ConnectionKind() && s.secretAssignedLocked(secret, rec.Slug)
	for _, w := range s.state.Workers {
		if w.Name == rec.Worker && w.InternetDisabled {
			valid = false
		}
	}
	if !valid {
		return rec, provider, SecretRec{}, fmt.Errorf("connection or worker access changed; the action was not attempted")
	}
	return rec, provider, secret, nil
}

// markInProgress durably records the execution start. It re-checks the revision
// because prepareExecution ran outside the write lock.
func (s *Store) markInProgress(id string, revision int, human bool) (ExternalActionRec, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return ExternalActionRec{}, fmt.Errorf("request not found")
	}
	rec := s.state.ExternalActions[idx]
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return rec, fmt.Errorf("unknown external action")
	}
	if rec.Revision != revision {
		return rec, fmt.Errorf("request revision changed; reopen the card")
	}
	if rec.Status == provider.SuccessStatus() {
		return rec, nil
	}
	previous := rec
	rec.Approved = human || rec.Approved
	rec.Status = provider.InProgressStatus()
	rec.Error = ""
	rec.ErrorClass = ""
	rec.Retryable = false
	rec.Revision++
	rec.UpdatedAt = time.Now().UTC()
	rec.StartedAt = rec.UpdatedAt
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, fmt.Errorf("could not persist execution; the action was not attempted")
	}
	return rec, nil
}

func (s *Store) persistOutcome(id string, rec ExternalActionRec, result json.RawMessage, execErr error) (ExternalActionRec, error) {
	provider, _ := lookupActionProvider(rec.Provider, rec.Action)
	rec.Result = nil
	if execErr == nil {
		rec.Status = provider.SuccessStatus()
		rec.Result = result
	} else {
		rec.Status = ActionStatusFailed
		rec.Error = execErr.Error()
		var ae *ActionError
		switch {
		case errors.As(execErr, &ae):
			rec.Retryable = ae.Retryable
			rec.ErrorClass = ae.ClassOf()
			if ae.Ambiguous {
				rec.Status = ActionStatusUnknown
			}
		case errors.Is(execErr, context.DeadlineExceeded), errors.Is(execErr, context.Canceled):
			// The request was cut off, not rejected. It may have been applied.
			rec.Status = ActionStatusUnknown
			rec.Error = "the request did not complete; the provider may have applied it"
			rec.ErrorClass = ActionClassAmbiguous
		default:
			rec.ErrorClass = ActionClassInvalid
		}
	}
	rec.Revision++
	rec.UpdatedAt = time.Now().UTC()
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return rec, fmt.Errorf("request disappeared before its outcome was stored")
	}
	previous := s.state.ExternalActions[idx]
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, fmt.Errorf("could not persist the outcome; inspect the provider before taking further action")
	}
	kind, text := ActivityKindMilestone, "External action succeeded"
	if execErr != nil {
		kind, text = ActivityKindNote, "External action failed; inspect the request result"
	}
	if s.activitiesDB != nil {
		_, _ = s.InsertActivity(Activity{Worker: rec.Worker, Slug: rec.Slug, Kind: kind, Text: text})
	}
	return rec, nil
}

// PlanStepRecheck re-reads the provider and confirms a failed step's desired
// state without repeating the write. It is how a step that wrote correctly but
// failed its readback is cleared: the value is already live, so the only safe
// recovery is to confirm it. The provider must implement Verifier. It performs
// read-only provider I/O, then records success on a confirmation.
func (s *Store) PlanStepRecheck(ctx context.Context, client *http.Client, id string) (ExternalActionRec, error) {
	rec, ok := s.ExternalAction(id)
	if !ok {
		return ExternalActionRec{}, fmt.Errorf("step not found")
	}
	if rec.PlanID == "" {
		return rec, fmt.Errorf("only a plan step can be re-checked")
	}
	if rec.Status != ActionStatusFailed && rec.Status != ActionStatusUnknown {
		return rec, fmt.Errorf("the step is not in a re-checkable state")
	}
	secret, ok := s.SecretByID(rec.ConnectionID)
	if !ok {
		return rec, fmt.Errorf("connection is unavailable")
	}
	provider, ok := lookupActionProvider(rec.Provider, rec.Action)
	if !ok {
		return rec, fmt.Errorf("unknown action")
	}
	verifier, ok := provider.(Verifier)
	if !ok {
		return rec, fmt.Errorf("this step cannot be re-checked")
	}
	resolved := s.resolvePlanAction(rec)
	confirmed, err := verifier.Verify(ctx, client, secret, resolved)
	if err != nil {
		return rec, fmt.Errorf("the re-check could not read the provider: %w", err)
	}
	if !confirmed {
		return rec, fmt.Errorf("the step's desired state does not hold")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.actionIndexLocked(id)
	if idx < 0 {
		return rec, fmt.Errorf("step disappeared before its re-check was stored")
	}
	previous := s.state.ExternalActions[idx]
	rec = previous
	rec.Status = provider.SuccessStatus()
	rec.Error = ""
	rec.ErrorClass = ""
	rec.Retryable = false
	rec.Revision++
	rec.UpdatedAt = time.Now().UTC()
	s.state.ExternalActions[idx] = rec
	if err := s.save(); err != nil {
		s.state.ExternalActions[idx] = previous
		return previous, fmt.Errorf("could not persist the re-check")
	}
	if s.activitiesDB != nil {
		_, _ = s.InsertActivity(Activity{Worker: rec.Worker, Slug: rec.Slug, Kind: ActivityKindMilestone, Text: "External action re-checked and confirmed"})
	}
	return rec, nil
}

func (s *Store) actionIndexLocked(id string) int {
	for i, r := range s.state.ExternalActions {
		if r.ID == id {
			return i
		}
	}
	return -1
}

// ExpireExternalActions marks an in-progress operation whose provider-declared
// bound has passed as unknown. It is not a failure: the provider may still be
// running, so the record stops being polled and says so instead.
func (s *Store) ExpireExternalActions(now time.Time) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	expired := 0
	for i, rec := range s.state.ExternalActions {
		provider, ok := lookupActionProvider(rec.Provider, rec.Action)
		if !ok || rec.Status != provider.InProgressStatus() {
			continue
		}
		max := provider.MaxDuration()
		if max <= 0 || rec.StartedAt.IsZero() || now.Sub(rec.StartedAt) < max {
			continue
		}
		rec.Status = ActionStatusUnknown
		rec.Error = fmt.Sprintf("no terminal status within %s; inspect the provider before retrying", max)
		rec.ErrorClass = ActionClassAmbiguous
		rec.Retryable = false
		rec.Revision++
		rec.UpdatedAt = now
		s.state.ExternalActions[i] = rec
		expired++
	}
	if expired == 0 {
		return 0, nil
	}
	if err := s.save(); err != nil {
		return 0, err
	}
	return expired, nil
}

// recoverExternalActions never replays a mutation after a restart. A provider
// that can identify its in-flight operation resumes it in a later slice; until
// then any in-progress record becomes unknown.
func (s *Store) recoverExternalActions() error {
	changed := false
	for i, rec := range s.state.ExternalActions {
		provider, ok := lookupActionProvider(rec.Provider, rec.Action)
		if !ok || rec.Status != provider.InProgressStatus() {
			continue
		}
		// A submitted operation carries a handle the executor can poll, so a
		// restart resumes it instead of declaring the outcome unknown.
		if _, async := provider.(AsyncActionProvider); async && len(rec.Result) > 0 {
			continue
		}
		rec.Status = ActionStatusUnknown
		rec.Error = "Gateway restarted during execution. Inspect the provider; this request will not be retried."
		rec.ErrorClass = ActionClassAmbiguous
		rec.Retryable = false
		rec.Revision++
		s.state.ExternalActions[i] = rec
		changed = true
	}
	if changed {
		return s.save()
	}
	return nil
}

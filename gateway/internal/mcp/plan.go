package mcp

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"strings"
	"time"

	"piso/gateway/internal/store"
)

// Deployment-plan tools. A plan is an ordered list of steps that may span
// connectors. The agent targets a connector/action per step; a human runs the
// steps from the dashboard page. Secrets are declared as references and never
// returned.

func (h *Handler) registerPlan() {
	idProp := map[string]any{"type": "string", "description": "Plan id."}
	versionProp := map[string]any{"type": "integer", "description": "The version you last read. A mismatch returns the current plan."}
	connectionProp := map[string]any{"type": "string", "description": "Optional connection id. Omit it when exactly one connection of the provider's kind is assigned to this worker; the gateway uses that one. Pass it to choose among several, or to pin one explicitly."}

	h.Register(Tool{
		Name:        "deployment_plan_list",
		Description: "List your deployment plans, newest first: id, status, version, step count and the last action. Read-only.",
		InputSchema: map[string]any{"type": "object", "properties": map[string]any{}, "additionalProperties": false},
		Call:        h.toolPlanList,
	})
	h.Register(Tool{
		Name:        "deployment_plan_get",
		Description: "Read one of your plans in full: every step with its provider, action, state, reason, error, result and declared inputs and outputs. Secret values are never returned. Read-only.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"id": idProp},
			"required": []string{"id"}, "additionalProperties": false,
		},
		Call: h.toolPlanGet,
	})
	h.Register(Tool{
		Name:        "deployment_plan_validate",
		Description: "Report, per step, whether it can run now and why not. Read-only.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"id": idProp},
			"required": []string{"id"}, "additionalProperties": false,
		},
		Call: h.toolPlanValidate,
	})
	h.Register(Tool{
		Name:        "deployment_plan_create",
		Description: "Create an empty draft plan. Add steps with deployment_plan_step_add. Idempotent by requestId. Pass a short title that names this deployment for the human; derive it from the repository and the exchange with the user, for example 'Deploy v1-mono to production'. Pass session (your pi session id) so a plan failure can wake this session with the failing step and its error.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"requestId": map[string]any{"type": "string"},
				"title":     map[string]any{"type": "string", "description": "A short label for the plan, one line, at most 200 characters. The board card and the plan page header show it."},
				"session":   map[string]any{"type": "string", "description": "The pi session id to wake if the plan fails, for example tg-..., wn-... or ctl-...."},
			},
			"required": []string{"requestId", "title"}, "additionalProperties": false,
		},
		Write: true, Call: h.toolPlanCreate,
	})
	h.Register(Tool{
		Name:        "deployment_plan_step_add",
		Description: "Add a step to a draft plan. provider and action name the connector mutation (for example git/create_repo, git/set_actions_secrets, git/set_actions_variables, git/wait_merge, git/wait_image, git/wait_ci, namecheap/register_domain, cloudflare/zone_create, cloudflare/dns_records, cloudflare/r2_bucket_create, cloudflare/r2_credentials, brevo/domain_add, brevo/domain_auth, brevo/sender_add, zoho/domain_add, zoho/domain_verify, zoho/dkim_add, zoho/dkim_verify, zoho/mx_verify, zoho/spf_verify, zoho/mailbox_create, glitchtip/create_project, glitchtip/update_project, glitchtip/delete_project, glitchtip/rotate_key, glitchtip/set_alert, umami/website_ensure, umami/website_update, umami/website_share_create, umami/website_reset, umami/website_delete, umami/website_transfer, umami/link_create, umami/link_update, umami/link_delete, umami/link_share_create, coolify/create_project, coolify/create_compose_app, coolify/read_app, coolify/set_env, coolify/set_env_many, coolify/set_domains, coolify/deploy, coolify/redeploy). target is the provider's own payload. targets and inputs may reference an earlier step's result with $step:<id>.<field>, a connection secret with $secret:<id>.<name>, or a human value with $input:<name>. git/create_repo takes {owner, ownerType, name, description?, visibility} and creates the repository under the plan's approval; on Gitea it is initialized with a README and a first commit on master (GitHub repositories are created empty). git/set_actions_secrets takes {repository, secrets:[{name,value}]}; every value must be a $step:, $input: or $secret: reference, and the Git connection must enable Actions-secret writes. git/wait_merge takes {repository, branch, timeoutSeconds?} and pauses the plan, polling the branch, until a new commit lands; its result carries the merged commit as $step:<id>.commit. git/wait_image takes {owner, package, version, type?, timeoutSeconds?} and pauses until that package version is published at the Git server; it is the release image gate. coolify/read_app takes {applicationUuid} and returns the live {applicationUuid, name, revision, commit, fqdn, status}, for a release deploy to pin the revision that exists after the image tag is set. coolify/deploy takes {applicationUuid, commit, revision, force?, healthUrl?, healthPath?, tag?, stabilitySeconds?, healthTimeoutSeconds?}. It queues the deployment and polls Coolify's deployment status; when a health URL is routable (an explicit healthUrl, or the application's FQDN plus healthPath) it only succeeds after <healthUrl> returns {tag, startedAt, uptimeSeconds} with tag equal to the released tag and uptime within the stability window. When no URL is routable, the deployment succeeds on Coolify's status alone and the result records that the health check was skipped. The result carries applicationUuid, so a later step can reference the application without a separate read. glitchtip/create_project takes {team, name, org?, slug?, platform?} and creates the GlitchTip project (reusing an existing project with the same name), then returns {slug, dsn, reused}. Its connection is the GlitchTip observability connection, named by connectionId (an errors_list or glitchtip_teams_list call echoes the id); glitchtip_teams_list returns the organisation's team slugs, so team names an existing team. dsn is public by design; a later step wires it into the application, for example coolify/redeploy with envs:[{key:\"SENTRY_DSN\", value:\"$step:<id>.dsn\"}]. The app itself still needs its Sentry SDK configured. glitchtip/update_project takes {project, name?, slug?, platform?, eventThrottleRate?} and renames or updates it (project is the current slug); glitchtip/delete_project takes {project} and treats an already-deleted project as success; glitchtip/rotate_key takes {project, name, create?, deleteKeyIds?, deleteNames?}, ensures a DSN key with that name (reusing it on a retry), deletes the named old keys, and returns {keyId, name, dsn, created, deleted}; glitchtip/set_alert takes {project, name, timespanMinutes?, quantity?, uptime?, environments?, alertRecipients?} and upserts one alert rule by name. A recipient secret must be a $input: or $secret: reference. umami/website_ensure takes {id, name, domain, shareId?, teamId?} and creates an Umami website under a pinned UUID, reusing a matching record; umami/link_create takes {id, name, url, slug, teamId?} and does the same for a tracked link; umami/link_update takes {linkId, name?, url?, slug?}; umami/link_delete takes {linkId}; umami/link_share_create takes {linkId, name}. A umami/link_* step needs the connection's linkWrite grant. coolify/redeploy takes {applicationUuid, envs?:[{key,value}], commit?, force?, healthUrl?, healthPath?, tag?, stabilitySeconds?, healthTimeoutSeconds?}; it applies the environment variables and the commit, reads the application back, and deploys the revision it just read, in one tracked step. It is the one-step form of coolify/set_env + coolify/read_app + coolify/deploy, so the worker never handles the intermediate revision; an env value may be a $input: or $secret: reference. coolify/create_compose_app takes {projectUuid, serverUuid, name, gitConnectionId, gitRepository, gitBranch, servicePrefix, dockerComposeLocation?, portsExposes?}. dockerComposeLocation is a repository-absolute path; a leading slash is added when missing. portsExposes is the real exposed container port (or comma-separated list); Coolify forces 80 on a dockercompose create, so the gateway PATCHes the declared value after create. It creates or reconciles a git-backed dockercompose application: the compose file lives in the repository, and the private-repo token is resolved at run time from the git connection named by gitConnectionId (the id from user_repositories), so the token is never carried in the target. Docker Compose domains are per service: set them with coolify/set_domains, not a top-level domains field. servicePrefix is required: name every compose service <servicePrefix>-<service>, for example signaltracker-api, because Coolify derives the container name from the compose service name and Loki labels each log line by container name, so a service named only api yields api-<uuid>-<timestamp> and cannot be selected in logs. The gateway reads the compose file from the repository and refuses the step when a service does not start with <servicePrefix>-. git/set_actions_variables takes {repository, variables:[{name,value}]} and upserts plaintext Actions variables (for example an image name); it needs the Git connection's Actions-variables grant. git/wait_ci takes {repository, commit, event?, workflow?, timeoutSeconds?} and pauses the plan until the Actions run for the commit concludes; it succeeds on a green run and fails with a bounded log tail. It is the preferred release gate: a green gateway-owned workflow already implies the image was pushed. coolify/set_domains takes {applicationUuid, ops:[{op, service, domain, redirect?}]} where op is add, set, or remove, or the rename form {op:\"rename\", from, to} that moves every URL from one service key to another; the gateway reads the live per-service domain map, applies the ops, and pins the resulting full map, because Coolify replaces the whole map. A domain MAY be a comma-separated list for set. When applicationUuid is a $step: reference to an app an earlier step creates, the ops are kept and applied at run time instead. connectionId is optional: omit it when exactly one connection of the provider's kind is assigned to this worker, and the gateway uses that one. rationale is required. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": idProp, "expectedVersion": versionProp,
				"provider":     map[string]any{"type": "string"},
				"action":       map[string]any{"type": "string"},
				"connectionId": connectionProp,
				"title":        map[string]any{"type": "string", "description": "Optional human label for the step on the plan page."},
				"target":       map[string]any{"type": "object", "additionalProperties": true},
				"rationale":    map[string]any{"type": "string", "description": "Why this step is needed, in one or two sentences. Required; the human reads it before approving."},
				"inputs":       map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true}},
				"outputs":      map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true}},
			},
			"required":             []string{"id", "expectedVersion", "provider", "action", "target", "rationale"},
			"additionalProperties": false,
		},
		Write: true, Call: h.toolPlanStepAdd,
	})
	h.Register(Tool{
		Name:        "deployment_plan_step_edit",
		Description: "Edit a step in place: title, target, inputs and rationale. The step id, its position and its outputs do not change, so a later step's $step: reference still resolves. provider, action and connectionId are fixed; to change one of those, withdraw the plan and author a new one. A draft step is always editable. A step of a failed plan may be amended when the plan has stopped: no step is running, no step has an unknown outcome, and no later step has run. A changed payload invalidates an earlier approval. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": idProp, "expectedVersion": versionProp,
				"stepId":    map[string]any{"type": "string", "description": "Step id."},
				"title":     map[string]any{"type": "string"},
				"target":    map[string]any{"type": "object", "additionalProperties": true},
				"inputs":    map[string]any{"type": "array", "items": map[string]any{"type": "object", "additionalProperties": true}},
				"rationale": map[string]any{"type": "string", "description": "Optional replacement for why this step is needed, in one or two sentences. Omit to leave the current rationale."},
			},
			"required":             []string{"id", "expectedVersion", "stepId"},
			"additionalProperties": false,
		},
		Write: true, Call: h.toolPlanStepEdit,
	})
	h.Register(Tool{
		Name:        "deployment_plan_step_recheck",
		Description: "Re-read the provider and confirm a failed plan step's desired state without repeating the write. Use it when a step reports a readback mismatch (its state reads as unverified): the write may have landed, so a repeat would be a second mutation. A confirmation marks the step done and lets the plan continue.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id":     idProp,
				"stepId": map[string]any{"type": "string", "description": "Step id."},
			},
			"required":             []string{"id", "stepId"},
			"additionalProperties": false,
		},
		Write: true, Call: h.toolPlanStepRecheck,
	})
	h.Register(Tool{
		Name:        "deployment_plan_step_remove",
		Description: "Remove a step from a draft plan by id. Version-fenced.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": idProp, "expectedVersion": versionProp, "stepId": map[string]any{"type": "string"},
			},
			"required": []string{"id", "expectedVersion", "stepId"}, "additionalProperties": false,
		},
		Write: true, Call: h.toolPlanStepRemove,
	})
	h.Register(Tool{
		Name:        "deployment_plan_set_title",
		Description: "Replace a draft plan's title. Version-fenced. Use it when the name changes after the exchange with the user.",
		InputSchema: map[string]any{
			"type": "object",
			"properties": map[string]any{
				"id": idProp, "expectedVersion": versionProp,
				"title": map[string]any{"type": "string", "description": "A short label for the plan, one line, at most 200 characters."},
			},
			"required": []string{"id", "expectedVersion", "title"}, "additionalProperties": false,
		},
		Write: true, Call: h.toolPlanSetTitle,
	})
	h.Register(Tool{
		Name:        "deployment_plan_submit",
		Description: "Freeze a draft plan for a human to run. Version-fenced. After submit the plan cannot be edited.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"id": idProp, "expectedVersion": versionProp},
			"required": []string{"id", "expectedVersion"}, "additionalProperties": false,
		},
		Write: true, Call: h.toolPlanSubmit,
	})
	h.Register(Tool{
		Name:        "deployment_plan_withdraw",
		Description: "Delete a draft plan and its steps. Use it when the plan's shape must change in a way an edit cannot express, for example a different provider, action or connection. Version-fenced. Refused while a step has an unknown outcome.",
		InputSchema: map[string]any{
			"type": "object", "properties": map[string]any{"id": idProp, "expectedVersion": versionProp},
			"required": []string{"id", "expectedVersion"}, "additionalProperties": false,
		},
		Write: true, Call: h.toolPlanWithdraw,
	})
}

// planStepClient picks the HTTP client a provider's authoring-time read uses.
func (h *Handler) planStepClient(provider string) *http.Client {
	switch provider {
	case store.ProviderCloudflare:
		return h.CloudflareHTTPClient
	case store.ProviderBrevo:
		return h.BrevoHTTPClient
	case store.ProviderUmami:
		return h.UmamiHTTPClient
	case store.ProviderZoho:
		return h.ZohoHTTPClient
	case store.ProviderNamecheap:
		return h.NamecheapHTTPClient
	case store.ProviderCoolify:
		return h.CoolifyHTTPClient
	case store.ProviderGit:
		return h.GitHTTPClient
	default:
		return nil
	}
}

func (h *Handler) ownPlanRec(caller store.WorkerRec, id string) (store.PlanRec, *rpcError) {
	if h.Store == nil {
		return store.PlanRec{}, &rpcError{Code: codeInternal, Message: "plans unavailable"}
	}
	rec, ok := h.Store.Plan(id)
	if !ok || rec.Worker != caller.Name {
		return store.PlanRec{}, &rpcError{Code: codeInvalidParams, Message: "plan not found"}
	}
	return rec, nil
}

func (h *Handler) planStepsJSON(plan store.PlanRec) []map[string]any {
	steps := h.Store.ExternalActionsForPlan(plan.ID)
	out := []map[string]any{}
	for _, st := range steps {
		ready, reason := h.Store.PlanStepReadiness(st)
		out = append(out, map[string]any{
			"id": st.ID, "order": st.PlanOrder, "provider": st.Provider, "action": st.Action,
			"title": st.StepTitle, "state": store.StepState(st), "reason": reason,
			"ready": ready, "error": st.Error, "retryable": st.Retryable,
			"target": store.RedactStepTarget(st.Target, store.StepSecretNames(st)), "result": store.RedactStepResult(st.Result),
			"inputs": st.StepInputs, "outputs": st.StepOutputs,
		})
	}
	return out
}

// planURL is the absolute dashboard link to a plan. It is empty when the
// gateway does not know its own dashboard address.
func (h *Handler) planURL(id string) string {
	if h.WebBaseURL == nil || strings.TrimSpace(id) == "" {
		return ""
	}
	base := strings.TrimRight(strings.TrimSpace(h.WebBaseURL()), "/")
	if base == "" {
		return ""
	}
	return base + "/#/deployments/" + url.PathEscape(id)
}

func (h *Handler) toolPlanList(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "plans unavailable"}
	}
	out := []map[string]any{}
	for _, rec := range h.Store.Plans() {
		if rec.Worker != caller.Name {
			continue
		}
		out = append(out, map[string]any{
			"id": rec.ID, "title": rec.Title, "status": rec.Status, "version": rec.Version,
			"stepCount": len(rec.Steps), "lastAction": rec.LastAction, "updatedAt": rec.UpdatedAt,
			"url": h.planURL(rec.ID),
		})
	}
	return map[string]any{"plans": out}, nil
}

func (h *Handler) toolPlanGet(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id is required"}
	}
	rec, rerr := h.ownPlanRec(caller, in.ID)
	if rerr != nil {
		return nil, rerr
	}
	return map[string]any{
		"id": rec.ID, "title": rec.Title, "status": rec.Status, "version": rec.Version,
		"session": rec.Session, "lastAction": rec.LastAction, "steps": h.planStepsJSON(rec),
		"url": h.planURL(rec.ID),
	}, nil
}

func (h *Handler) toolPlanValidate(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id is required"}
	}
	rec, rerr := h.ownPlanRec(caller, in.ID)
	if rerr != nil {
		return nil, rerr
	}
	steps := h.Store.ExternalActionsForPlan(rec.ID)
	problems := []map[string]any{}
	for _, st := range steps {
		ready, reason := h.Store.PlanStepReadiness(st)
		if !ready {
			problems = append(problems, map[string]any{"step": st.ID, "reason": reason})
		}
	}
	return map[string]any{"complete": len(problems) == 0, "problems": problems}, nil
}

func (h *Handler) toolPlanCreate(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		RequestID string `json:"requestId"`
		Session   string `json:"session"`
		Title     string `json:"title"`
	}
	if err := json.Unmarshal(args, &in); err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "invalid arguments"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "plans unavailable"}
	}
	rec, _, err := h.Store.ProposePlan(caller, in.RequestID, in.Session, in.Title)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return map[string]any{"id": rec.ID, "status": rec.Status, "version": rec.Version, "url": h.planURL(rec.ID)}, nil
}

func (h *Handler) toolPlanStepAdd(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string                 `json:"id"`
		ExpectedVersion int                    `json:"expectedVersion"`
		Provider        string                 `json:"provider"`
		Action          string                 `json:"action"`
		ConnectionID    string                 `json:"connectionId"`
		Title           string                 `json:"title"`
		Target          json.RawMessage        `json:"target"`
		Rationale       string                 `json:"rationale"`
		Inputs          []store.PlanStepInput  `json:"inputs"`
		Outputs         []store.PlanStepOutput `json:"outputs"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" || in.Provider == "" || in.Action == "" || len(in.Target) == 0 {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id, provider, action and target are required"}
	}
	if _, rerr := h.ownPlanRec(caller, in.ID); rerr != nil {
		return nil, rerr
	}
	// A step may omit connectionId when exactly one connection of the provider's
	// kind is assigned. Resolve it here, before the authoring read, so the
	// expansion and the stored step name the same connection.
	connectionID, cerr := h.Store.PlanStepConnection(caller, in.Provider, in.Action, in.ConnectionID)
	if cerr != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: cerr.Error()}
	}
	// A provider may need a read to expand a delta into the pinned target. The
	// gateway does it here, at authoring, so the approval is of the exact set.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	expanded, eerr := h.Store.ExpandPlanStepTarget(ctx, h.planStepClient(in.Provider), in.Provider, in.Action, connectionID, in.Target)
	cancel()
	if eerr != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: eerr.Error()}
	}
	in.Target = expanded
	updated, step, conflict, err := h.Store.PlanAddStep(caller, in.ID, in.ExpectedVersion, in.Provider, in.Action, connectionID, in.Title, in.Target, in.Rationale, in.Inputs, in.Outputs)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": updated.Version, "plan": updated}, nil
	}
	return map[string]any{"ok": true, "version": updated.Version, "stepId": step.ID, "order": step.PlanOrder}, nil
}

func (h *Handler) toolPlanStepEdit(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string                 `json:"id"`
		ExpectedVersion int                    `json:"expectedVersion"`
		StepID          string                 `json:"stepId"`
		Title           *string                `json:"title"`
		Target          json.RawMessage        `json:"target"`
		Inputs          *[]store.PlanStepInput `json:"inputs"`
		Rationale       *string                `json:"rationale"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" || in.StepID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id and stepId are required"}
	}
	rec, rerr := h.ownPlanRec(caller, in.ID)
	if rerr != nil {
		return nil, rerr
	}
	if in.Title == nil && len(in.Target) == 0 && in.Inputs == nil && in.Rationale == nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: "provide title, target, inputs or rationale"}
	}
	// The step's own provider and action pick the authoring-time read for a
	// delta target, so read the step before the edit.
	var step store.ExternalActionRec
	for _, st := range h.Store.ExternalActionsForPlan(rec.ID) {
		if st.ID == in.StepID {
			step = st
			break
		}
	}
	if step.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "step not found"}
	}
	if len(in.Target) > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		expanded, eerr := h.Store.ExpandPlanStepTarget(ctx, h.planStepClient(step.Provider), step.Provider, step.Action, step.ConnectionID, in.Target)
		cancel()
		if eerr != nil {
			return nil, &rpcError{Code: codeInvalidParams, Message: eerr.Error()}
		}
		in.Target = expanded
	}
	updated, edited, conflict, err := h.Store.PlanEditStep(caller, in.ID, in.ExpectedVersion, in.StepID, store.PlanStepPatch{
		Title: in.Title, Target: in.Target, Inputs: in.Inputs, Rationale: in.Rationale,
	})
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": updated.Version, "plan": updated}, nil
	}
	return map[string]any{"ok": true, "version": updated.Version, "stepId": edited.ID}, nil
}

func (h *Handler) toolPlanStepRecheck(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID     string `json:"id"`
		StepID string `json:"stepId"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" || in.StepID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id and stepId are required"}
	}
	rec, rerr := h.ownPlanRec(caller, in.ID)
	if rerr != nil {
		return nil, rerr
	}
	var step store.ExternalActionRec
	for _, st := range h.Store.ExternalActionsForPlan(rec.ID) {
		if st.ID == in.StepID {
			step = st
			break
		}
	}
	if step.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "step not found"}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	updated, err := h.Store.PlanStepRecheck(ctx, h.planStepClient(step.Provider), in.StepID)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	return map[string]any{"ok": true, "stepId": updated.ID, "status": updated.Status, "version": rec.Version}, nil
}

func (h *Handler) toolPlanSetTitle(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
		Title           string `json:"title"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id is required"}
	}
	if _, rerr := h.ownPlanRec(caller, in.ID); rerr != nil {
		return nil, rerr
	}
	updated, conflict, err := h.Store.PlanSetTitle(caller, in.ID, in.ExpectedVersion, in.Title)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": updated.Version}, nil
	}
	return map[string]any{"ok": true, "title": updated.Title, "version": updated.Version}, nil
}

func (h *Handler) toolPlanStepRemove(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
		StepID          string `json:"stepId"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" || in.StepID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id and stepId are required"}
	}
	if _, rerr := h.ownPlanRec(caller, in.ID); rerr != nil {
		return nil, rerr
	}
	updated, conflict, err := h.Store.PlanRemoveStep(caller, in.ID, in.ExpectedVersion, in.StepID)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": updated.Version}, nil
	}
	return map[string]any{"ok": true, "version": updated.Version}, nil
}

func (h *Handler) toolPlanSubmit(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id is required"}
	}
	if _, rerr := h.ownPlanRec(caller, in.ID); rerr != nil {
		return nil, rerr
	}
	updated, conflict, err := h.Store.PlanSubmit(caller, in.ID, in.ExpectedVersion)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": updated.Version, "url": h.planURL(in.ID)}, nil
	}
	return map[string]any{"ok": true, "status": updated.Status, "version": updated.Version, "url": h.planURL(in.ID)}, nil
}

func (h *Handler) toolPlanWithdraw(caller store.WorkerRec, args json.RawMessage) (any, *rpcError) {
	var in struct {
		ID              string `json:"id"`
		ExpectedVersion int    `json:"expectedVersion"`
	}
	if err := json.Unmarshal(args, &in); err != nil || in.ID == "" {
		return nil, &rpcError{Code: codeInvalidParams, Message: "id is required"}
	}
	if h.Store == nil {
		return nil, &rpcError{Code: codeInternal, Message: "plans unavailable"}
	}
	rec, conflict, err := h.Store.PlanWithdraw(caller, in.ID, in.ExpectedVersion)
	if err != nil {
		return nil, &rpcError{Code: codeInvalidParams, Message: err.Error()}
	}
	if conflict {
		return map[string]any{"ok": false, "conflict": true, "currentVersion": rec.Version, "plan": rec}, nil
	}
	return map[string]any{"ok": true, "withdrawn": true}, nil
}

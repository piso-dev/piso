// Package policy turns scanner findings into a Decision. It is the gateway's
// enforcement point: placeholders substitute only when a rule exists; anything
// that looks like a real credential blocks unless a user exception applies;
// denied domains and internal targets hard-block.
package policy

import (
	"net"
	"regexp"
	"slices"
	"strings"
	"sync"

	"piso/gateway/internal/model"
	"piso/gateway/internal/scanner"
)

// DNS name of the gateway's own ingress/control plane, exempted from the
// internal-target block so the worker may reach the worker API on the vpc.
const (
	ControlHost    = "gateway.piso.local"
	InternalSuffix = ".piso.local"
)

// Input is everything the policy needs about a request + configured state.
type Input struct {
	Method              string
	Schema              string // "http" | "https"
	Host                string // hostname excluding port
	Path                string
	Body                string // raw body (for exception content matching)
	Scan                scanner.Result
	SecretByPlaceholder map[string]model.Secret // placeholder -> secret (enabled only)
	Rules               []model.Rule
	Domains             map[string]model.DomainPolicy // keyed by lowercase host
	Exceptions          []model.Exception
	// Worker is the origin worker SLUG (e.g. "demo", "monitor"). Used to
	// enforce Secret.Workers scoping: a secret whose Workers list is non-empty
	// only substitutes for a listed worker ("*" = all). A gateway-qualified
	// entry substitutes for a local worker only when that worker has a
	// confirmed secret link whose source matches the entry.
	Worker string
	// Workers and SecretGroupIDs are the caller's full identity set. An
	// application sidecar includes its project worker, so it shares the
	// worker's direct grants and group membership instead of standing alone.
	Workers          []string
	SecretGroupID    string
	SecretGroupIDs   []string
	SecretAccessRefs []model.WorkerRef
}

// Decide runs the pipeline and returns the action plus reasons.
func Decide(in Input) model.Decision {
	var reasons []model.Reason
	appendReason := func(r model.Reason) { reasons = append(reasons, r) }

	// 1. Internal / control-plane targets: loopback, link-local, private
	//    ranges and metadata are hard-blocked. .piso.local and container
	//    service names are the gateway's own and are allowed (the worker
	//    legitimately calls the control API — which is on the internal
	//    network and never passes through the egress proxy anyway).
	ip := net.ParseIP(in.Host)
	if isInternal(in.Host, ip) {
		appendReason(model.ReasonInternalTarget)
		return model.Decision{Action: model.ActionBlock, Reasons: reasons}
	}

	// 2. Denied domains hard-block regardless of credentials.
	if dp, ok := in.Domains[strings.ToLower(in.Host)]; ok && dp.Deny {
		appendReason(model.ReasonDeniedDomain)
		return model.Decision{Action: model.ActionBlock, Reasons: reasons}
	}

	// 3. Exact known real secrets always block (unless a host-wide exception).
	// Pattern-scoped exceptions never waive an exact real secret.
	if len(in.Scan.RealSecrets) > 0 {
		if hostWideExceptionApplies(in, in.Scan) {
			appendReason(model.ReasonAllowedException)
			return model.Decision{Action: model.ActionAllow, Reasons: reasons}
		}
		appendReason(model.ReasonRealSecret)
		if len(in.Scan.PatternHits) > 0 {
			appendReason(model.ReasonSecretPattern)
		}
		return model.Decision{Action: model.ActionBlock, Reasons: reasons}
	}

	// 4. Credential-looking patterns. Hits that are just a piso_ placeholder
	// (e.g. Authorization: Bearer piso_model_…) are not secrets — they fall
	// through to substitution. A leftover real-looking hit still blocks
	// unless every such hit is covered by an exception.
	leftover := egressPatternHits(in.Scan)
	if len(leftover) > 0 {
		if allHitsCovered(in, leftover) {
			if !in.Scan.HasPlaceholder() {
				appendReason(model.ReasonAllowedException)
				return model.Decision{Action: model.ActionAllow, Reasons: reasons}
			}
			// Excepted patterns plus placeholders: keep going so the
			// placeholder still substitutes.
		} else {
			appendReason(model.ReasonSecretPattern)
			return model.Decision{Action: model.ActionBlock, Reasons: reasons}
		}
	}

	// 5. Placeholders: substitute only with a matching rule; else block.
	// Pattern-scoped exceptions do not skip substitution.
	if in.Scan.HasPlaceholder() {
		if hostWideExceptionApplies(in, in.Scan) {
			appendReason(model.ReasonAllowedException)
			return model.Decision{Action: model.ActionAllow, Reasons: reasons}
		}
		substituted, ok := substituteAll(in)
		if ok {
			appendReason(model.ReasonAllowedDomain)
			if len(substituted) == 0 {
				// Chat-only / non-vault piso_… tokens: nothing to rewrite.
				return model.Decision{Action: model.ActionAllow, Reasons: reasons}
			}
			return model.Decision{Action: model.ActionSubstitute, Reasons: reasons, Substituted: substituted}
		}
		if placeholderNeedsMcpAuth(in) {
			appendReason(model.ReasonMcpAuthRequired)
		} else {
			appendReason(model.ReasonNoSecretRule)
		}
		return model.Decision{Action: model.ActionBlock, Reasons: reasons}
	}

	// 6. Plain request: allow by default.
	appendReason(model.ReasonAllowedDomain)
	return model.Decision{Action: model.ActionAllow, Reasons: reasons}
}

// substituteAll applies rules to every vault placeholder in a credential
// site (headers, credential query/form params, path, credential-named JSON
// fields). Tokens that are not in the secret store (piso_vpc, piso_egress) are
// not credentials and do not fail the request. Vault placeholders that appear
// *only* in payload (messages[], system, instructions, input, contents,
// tools[] description, arbitrary fields) are left as text — substituting them
// would put the real secret in front of the model. They do not require a host
// rule and do not no-secret-rule.
// It returns the substituted list and whether every credential-site vault
// placeholder resolved.
func substituteAll(in Input) ([]string, bool) {
	seen := map[string]bool{}
	credentialSite := map[string]bool{}
	var tokens []string
	for _, f := range in.Scan.Placeholders {
		if !isVaultPlaceholder(in, f.Token) {
			continue
		}
		if !seen[f.Token] {
			seen[f.Token] = true
			tokens = append(tokens, f.Token)
		}
		if !scanner.IsPayloadField(f.Location, f.Field) {
			credentialSite[f.Token] = true
		}
	}
	var out []string
	for _, tok := range tokens {
		if !credentialSite[tok] {
			continue // payload-only: do not substitute, do not block
		}
		if _, ok := lookupRule(in, tok); ok && in.secretAllowedForWorker(tok) {
			sec, has := in.SecretByPlaceholder[tok]
			if !has {
				return out, false
			}
			if strings.TrimSpace(sec.Value) == "" {
				return out, false // vault slot exists but login has not filled it
			}
			out = append(out, tok)
		} else {
			return out, false // any unresolvable credential-site vault placeholder blocks
		}
	}
	return out, true
}

// secretAllowedForWorker reports whether the origin worker may substitute this
// placeholder's secret. Secret.Workers scoping: non-empty list = ONLY those
// slugs may use it ("*" = all). A gateway-qualified entry
// "label@gateway:<id>" matches a local worker only when the worker has a
// confirmed secret link whose source matches that identity. A worker outside
// the list is treated as having no rule → blocked no-secret-rule (retryable).
func (in Input) secretAllowedForWorker(token string) bool {
	sec, ok := in.SecretByPlaceholder[token]
	if ok && (sec.GatewayOnly || sec.ScopeUnresolved) {
		return false
	}
	if !ok {
		return false
	}
	if sec.GroupID != "" && (sec.GroupID == in.SecretGroupID || slices.Contains(in.SecretGroupIDs, sec.GroupID)) {
		return true
	}
	if len(sec.Workers) == 0 {
		return sec.GroupID == ""
	}
	for _, w := range sec.Workers {
		if w == "*" || w == in.Worker || slices.Contains(in.Workers, w) {
			return true
		}
		ref, isRef := model.ParseWorkerRef(w)
		if !isRef {
			continue
		}

		for _, allowed := range in.SecretAccessRefs {
			if ref.WorkerLabel == allowed.WorkerLabel && ref.GatewayID == allowed.GatewayID {
				return true
			}
		}

	}
	return false
}

// isVaultPlaceholder reports whether token is an issued secret placeholder.
func isVaultPlaceholder(in Input, token string) bool {
	_, ok := in.SecretByPlaceholder[token]
	return ok
}

// placeholderNeedsMcpAuth reports a vault placeholder whose secret value is
// still empty (MCP dashboard login has not completed).
func placeholderNeedsMcpAuth(in Input) bool {
	for _, f := range in.Scan.Placeholders {
		if scanner.IsPayloadField(f.Location, f.Field) {
			continue
		}
		sec, ok := in.SecretByPlaceholder[f.Token]
		if !ok || strings.TrimSpace(sec.Value) != "" {
			continue
		}
		if _, has := lookupRule(in, f.Token); has && in.secretAllowedForWorker(f.Token) {
			return true
		}
	}
	return false
}

// lookupRule finds a substitution rule for placeholder on this host.
// A rule matches when: same placeholder, and its host pattern covers this
// host (exact, "*.suffix" subdomain, or the legacy any-host "*").
func lookupRule(in Input, placeholder string) (model.Rule, bool) {
	for _, r := range in.Rules {
		if r.Placeholder != placeholder {
			continue
		}
		if model.HostRuleMatch(r.Host, in.Host) {
			return r, true
		}
	}
	return model.Rule{}, false
}

// hostWideExceptionApplies reports whether any enabled exception without a
// PatternID matches the request. Used to waive real secrets and placeholders.
func hostWideExceptionApplies(in Input, s scanner.Result) bool {
	for _, e := range in.Exceptions {
		if e.PatternID != "" {
			continue
		}
		if exceptionRequestMatch(e, in, s) {
			return true
		}
	}
	return false
}

// egressPatternHits are pattern findings that are actually leaving as
// credentials: not a wrapped piso_ token, and not chat/message text.
// A JWT or sk- example inside messages[n].content is conversation, not
// an Authorization header.
func egressPatternHits(s scanner.Result) []model.Finding {
	var out []model.Finding
	for _, hit := range s.PatternHits {
		if patternHitIsPlaceholder(hit, s.Placeholders) {
			continue
		}
		if patternHitIsPayload(hit) {
			continue
		}
		out = append(out, hit)
	}
	return out
}

// patternHitIsPayload reports whether a credential-pattern hit sits in model
// content (messages, system, instructions, tool descriptions, …) rather than a
// request-level credential field. Prose in a prompt is not a credential use;
// the same text in Authorization still blocks. This mirrors the substitution
// allowlist so blocking and substituting agree on what a credential site is.
func patternHitIsPayload(hit model.Finding) bool {
	return scanner.IsPayloadField(hit.Location, hit.Field)
}

// patternHitIsPlaceholder reports whether a pattern finding is just a
// wrapped piso_ token, not a separate leaked credential.
func patternHitIsPlaceholder(hit model.Finding, phs []model.Finding) bool {
	for _, p := range phs {
		if p.Token != "" && strings.Contains(hit.Token, p.Token) {
			return true
		}
		if hit.Location != "" && hit.Location == p.Location && strings.EqualFold(hit.Field, p.Field) {
			return true
		}
	}
	return false
}

// allHitsCovered reports whether every given pattern finding is covered by
// some matching exception (host-wide or that PatternID).
func allHitsCovered(in Input, hits []model.Finding) bool {
	if len(hits) == 0 {
		return false
	}
	for _, hit := range hits {
		if !patternHitCovered(in, in.Scan, hit.PatternID) {
			return false
		}
	}
	return true
}

// patternHitCovered reports whether any enabled exception covers patternID.
func patternHitCovered(in Input, s scanner.Result, patternID string) bool {
	for _, e := range in.Exceptions {
		if e.PatternID != "" && e.PatternID != patternID {
			continue
		}
		if exceptionRequestMatch(e, in, s) {
			return true
		}
	}
	return false
}

// exceptionRequestMatch checks Enabled plus host/path/content/placeholder.
func exceptionRequestMatch(e model.Exception, in Input, s scanner.Result) bool {
	if !e.Enabled {
		return false
	}
	if e.HostRegex != "" && !regexMatch(e.HostRegex, in.Host) {
		return false
	}
	if e.PathRegex != "" && !regexMatch(e.PathRegex, in.Path) {
		return false
	}
	if e.ContentRegex != "" && !regexMatch(e.ContentRegex, in.Body) {
		return false
	}
	if e.Placeholder != "" {
		has := false
		for _, f := range s.Placeholders {
			if f.Token == e.Placeholder {
				has = true
				break
			}
		}
		if !has {
			return false
		}
	}
	return true
}

// regexMatch applies a RE2 pattern via a small sync.Map cache (exception
// checks are off the hot path, but pattern sets can be edited live).
var regexCache sync.Map // string -> *regexp.Regexp

func regexMatch(pattern, s string) bool {
	if v, ok := regexCache.Load(pattern); ok {
		return v.(*regexp.Regexp).MatchString(s)
	}
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	regexCache.Store(pattern, re)
	return re.MatchString(s)
}

// isInternal reports whether host is an internal/link-local/metadata target.
func isInternal(host string, ip net.IP) bool {
	if ip == nil {
		// The egress proxy dials from the gateway's own namespace, where the
		// control plane and the container network are reachable. Names that
		// point at the gateway's own plane are internal here. A worker reaches
		// the control API on GATEWAY_URL with NO_PROXY, not through this proxy.
		h := strings.ToLower(strings.TrimSuffix(host, "."))
		if strings.HasSuffix(h, InternalSuffix) {
			return true
		}
		if h == "localhost" || h == "gateway" || h == "worker" || strings.HasPrefix(h, "worker-") {
			return true
		}
		// Unknown hostnames resolve through the gateway's DNS. The dialer
		// checks every answer, so an external-looking name that resolves
		// internal is still refused at connect time.
		return false
	}
	if ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || ip.IsPrivate() || ip.IsUnspecified() {
		return true
	}
	return false
}

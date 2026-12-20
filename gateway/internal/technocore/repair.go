package technocore

import (
	"encoding/base64"
	"errors"
	"fmt"
	"log"
	"sort"
	"strings"
	"time"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/coolify"
	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
	"piso/gateway/internal/umami"
	"piso/gateway/internal/zohomail"
	tc "piso/internal/technocore"
)

// RepairOptions controls a sealed-connection repair run.
type RepairOptions struct {
	// Apply performs the revokes, deletes and stamp. False is a dry run that
	// only reports.
	Apply bool
	// ConfirmAllGatewaysUpgraded must be true for Apply. The repair revokes
	// coordinator resources, which cannot be undone, and a gateway still on the
	// old build keeps posting and would recreate them. The operator confirms
	// that every gateway is on the build that stamps sealed rows.
	ConfirmAllGatewaysUpgraded bool
}

// RepairReport is the dry-run and apply output. A dry run fills the same plan
// fields but performs nothing.
type RepairReport struct {
	DryRun      bool             `json:"dryRun"`
	Applied     bool             `json:"applied"`
	MarkerAt    string           `json:"repairSealedAt,omitempty"`
	Connections []RepairPlan     `json:"connections"`
	Unmatched   []RepairResource `json:"unmatchedResources"`
	Warnings    []string         `json:"warnings"`
}

// RepairResource is one coordinator resource, for the report.
type RepairResource struct {
	ResourceID       string `json:"resourceId"`
	Name             string `json:"name,omitempty"`
	ContentVersion   int    `json:"contentVersion"`
	ContentUpdatedAt string `json:"contentUpdatedAt,omitempty"`
	LocalRowID       string `json:"localRowId,omitempty"`
}

// RepairPlan is the decision for one connection.
type RepairPlan struct {
	Name           string   `json:"name"`
	Action         string   `json:"action"` // converged | plan | skipped
	Reason         string   `json:"reason,omitempty"`
	Kept           string   `json:"kept,omitempty"`
	KeptUpdatedAt  string   `json:"keptUpdatedAt,omitempty"`
	Revoke         []string `json:"revoke,omitempty"`
	KeepRow        string   `json:"keepRow,omitempty"`
	DeleteRows     []string `json:"deleteRows,omitempty"`
	RewrittenRules int      `json:"rewrittenRules,omitempty"`
	Stamped        bool     `json:"stamped,omitempty"`
}

// repairCopy is one coordinator resource with its decoded connection.
type repairCopy struct {
	resourceID string
	key        string
	name       string
	version    int
	updatedAt  *time.Time
	rec        store.SecretRec
	revoked    bool
}

// RepairSealedConnections converges the coordinator resources and local rows
// for sealed, gateway-only connections (Coolify, Namecheap, Observability).
//
// A bug left these rows unstamped: the publish succeeded, but the resource id
// was never recorded. Every reconcile pass then re-posted, and every pull
// created a fresh tc_... row, so one connection could hold several active
// coordinator resources and several local duplicates. The stamp fix stops the
// bleeding; this pass cleans up what already exists.
//
// It is operator-triggered, not automatic. A dry run (Apply false) only
// reports. Apply revokes and deletes, so it requires ConfirmAllGatewaysUpgraded
// and records a marker when it finishes.
//
// The resource to keep is chosen by the coordinator's content_updated_at, the
// time the sealed plaintext last changed, not by counting fields: an edit that
// removes a role or a server is newer, not smaller. A local row with an
// unpublished edit outranks every published copy, because it is the operator's
// latest intent. Two conflicting local edits are left for a human.
func RepairSealedConnections(st *store.Store, dataDir string, id tc.Identity, opts RepairOptions) (RepairReport, error) {
	report := RepairReport{DryRun: !opts.Apply, MarkerAt: st.RepairSealedAt()}
	if opts.Apply && !opts.ConfirmAllGatewaysUpgraded {
		return report, fmt.Errorf("refusing to apply without ConfirmAllGatewaysUpgraded")
	}
	if opts.Apply && report.MarkerAt != "" {
		report.Warnings = append(report.Warnings, fmt.Sprintf("this repair already ran at %s; applying again", report.MarkerAt))
	}
	envs, err := fetchEnvelopes(id)
	if err != nil {
		return report, err
	}
	remote := map[string][]repairCopy{}
	var all []repairCopy
	for _, e := range envs {
		rec, ok := decodeSealedEnvelope(id, e)
		if !ok {
			continue
		}
		key, ok := sealedConnectionKey(rec)
		if !ok {
			continue
		}
		c := repairCopy{resourceID: e.ResourceID, key: key, name: e.Name, version: e.ContentVersion, updatedAt: e.ContentUpdatedAt, rec: rec, revoked: e.Status == statusRevoked}
		all = append(all, c)
		if !c.revoked {
			remote[key] = append(remote[key], c)
		}
	}
	local := sealedGroups(st)
	referenced := map[string]string{}
	for _, rows := range local {
		for _, r := range rows {
			if r.TechnocoreID != "" {
				referenced[r.TechnocoreID] = r.ID
			}
		}
	}
	// Active resources no local row references: a copy left behind by a token
	// rotation or a rename. Listed, never revoked, because another gateway may
	// still own the live connection under that key.
	for _, c := range all {
		if c.revoked {
			continue
		}
		if _, ok := referenced[c.resourceID]; ok {
			continue
		}
		if _, ok := local[c.key]; ok {
			continue
		}
		report.Unmatched = append(report.Unmatched, resourceView(c, ""))
	}
	sort.Slice(report.Unmatched, func(i, j int) bool {
		return report.Unmatched[i].ResourceID < report.Unmatched[j].ResourceID
	})
	keys := make([]string, 0, len(local))
	for k := range local {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		report.Connections = append(report.Connections, repairGroup(st, dataDir, local[k], remote[k], opts, &report))
	}
	if opts.Apply {
		if err := st.MarkRepairSealed(time.Now().UTC()); err != nil {
			return report, err
		}
		report.Applied = true
		report.MarkerAt = st.RepairSealedAt()
	}
	return report, nil
}

func resourceView(c repairCopy, localRow string) RepairResource {
	v := RepairResource{ResourceID: c.resourceID, Name: c.name, ContentVersion: c.version, LocalRowID: localRow}
	if c.updatedAt != nil {
		v.ContentUpdatedAt = c.updatedAt.UTC().Format(time.RFC3339)
	}
	return v
}

// repairGroup plans and, when applying, performs one connection's converge.
func repairGroup(st *store.Store, dataDir string, rows []store.SecretRec, remote []repairCopy, opts RepairOptions, report *RepairReport) RepairPlan {
	plan := RepairPlan{}
	if len(rows) == 0 {
		return plan
	}
	plan.Name = rows[0].Name
	// Newest published copy first. A missing timestamp sorts last; the resource
	// id breaks a tie so every gateway chooses the same survivor.
	sort.Slice(remote, func(i, j int) bool {
		a, b := remote[i].updatedAt, remote[j].updatedAt
		switch {
		case a == nil && b == nil:
			return remote[i].resourceID < remote[j].resourceID
		case a == nil:
			return false
		case b == nil:
			return true
		case a.Equal(*b):
			return remote[i].resourceID < remote[j].resourceID
		default:
			return a.After(*b)
		}
	})
	var kept repairCopy
	if len(remote) > 0 {
		kept = remote[0]
	}
	// The survivor is the operator's own row when one exists; the tc_... rows
	// are replicas. The topology may live on either, so it is copied below.
	survivor := rows[0]
	for _, r := range rows {
		if !strings.HasPrefix(r.ID, "tc_") {
			survivor = r
			break
		}
	}
	// A local unpublished edit is the operator's latest intent. Two conflicting
	// edits cannot be ordered, so that connection is left for a human.
	var edits []store.SecretRec
	for _, r := range rows {
		if hasUnpublishedEdit(r) {
			edits = append(edits, r)
		}
	}
	if len(edits) > 1 {
		plan.Action = "skipped"
		plan.Reason = fmt.Sprintf("%d local rows carry unpublished edits; choose one manually", len(edits))
		return plan
	}
	var source store.SecretRec
	switch {
	case len(edits) == 1:
		source = edits[0]
		plan.Reason = "keeping an unpublished local edit"
	case kept.resourceID != "":
		source = kept.rec
	default:
		source = survivor
		plan.Reason = "no active coordinator copy"
	}
	plan.KeepRow = survivor.ID
	plan.Kept = kept.resourceID
	if kept.updatedAt != nil {
		plan.KeptUpdatedAt = kept.updatedAt.UTC().Format(time.RFC3339)
	}
	for _, c := range remote[1:] {
		plan.Revoke = append(plan.Revoke, c.resourceID)
	}
	for _, r := range rows {
		if r.ID != survivor.ID {
			plan.DeleteRows = append(plan.DeleteRows, r.ID)
		}
	}
	// Already converged: one resource, one row, stamped with it.
	if len(plan.Revoke) == 0 && len(plan.DeleteRows) == 0 && survivor.TechnocoreID == kept.resourceID {
		plan.Action = "converged"
		return plan
	}
	plan.Action = "plan"
	if !opts.Apply {
		return plan
	}
	// Revoke every resource but the kept one. Best-effort: a failure is reported
	// and left for the next run rather than blocking the converge.
	for _, c := range remote[1:] {
		if _, err := Revoke(dataDir, c.resourceID, c.version); err != nil {
			log.Printf("technocore: repair: revoke %s: %v", c.resourceID, err)
			report.Warnings = append(report.Warnings, fmt.Sprintf("revoke %s: %v", c.resourceID, err))
		}
	}
	// Rewrite rules that point at a row about to be deleted, so they keep
	// resolving against the survivor.
	for _, r := range rows {
		if r.ID == survivor.ID {
			continue
		}
		n, err := st.RewriteRuleSecretID(r.ID, survivor.ID)
		if err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("rewrite rules %s -> %s: %v", r.ID, survivor.ID, err))
			continue
		}
		plan.RewrittenRules += n
	}
	// The survivor takes the newest topology and the winner's worker scope, and
	// is stamped with the kept resource.
	next := survivor
	next.Git, next.Coolify, next.Namecheap, next.Observability = source.Git, source.Coolify, source.Namecheap, source.Observability
	next.Workers = source.Workers
	next.Revoked = false
	next.PublishFailures = 0
	next.PublishError = ""
	next.TechnocoreID = kept.resourceID
	if kept.resourceID != "" {
		next.PublishedHash = kept.rec.PublishedHash
		next.ContentVersion = kept.version
	} else {
		next.PublishedHash = ""
		next.ContentVersion = 0
	}
	if err := st.ReplaceSecretIfUnchanged(survivor, next); err != nil {
		plan.Action = "skipped"
		if errors.Is(err, store.ErrSecretConflict) {
			plan.Reason = "concurrent edit; left for the next run"
			report.Warnings = append(report.Warnings, fmt.Sprintf("%s changed during repair", survivor.ID))
			return plan
		}
		plan.Reason = err.Error()
		report.Warnings = append(report.Warnings, fmt.Sprintf("stamp %s: %v", survivor.ID, err))
		return plan
	}
	plan.Stamped = true
	if next.ContentVersion != survivor.ContentVersion {
		logVersion("repair_merge", next.ID, next.Name, survivor.ContentVersion, next.ContentVersion, fmt.Sprintf("coordinator=%s", kept.resourceID))
	}
	// Delete the duplicates only if unchanged since the plan read them, so an
	// edit to a tc_... row during the repair is not lost.
	for _, r := range rows {
		if r.ID == survivor.ID {
			continue
		}
		if err := st.DeleteSecretIfUnchanged(r); err != nil {
			report.Warnings = append(report.Warnings, fmt.Sprintf("delete %s: %v", r.ID, err))
		}
	}
	return plan
}

// hasUnpublishedEdit reports whether a row's local plaintext differs from the
// hash the coordinator last accepted. A row that was never published has no
// base to compare against and is not an edit.
func hasUnpublishedEdit(rec store.SecretRec) bool {
	if rec.Revoked || rec.PublishedHash == "" {
		return false
	}
	plain, ok := sharePlaintext(nil, rec)
	return ok && plaintextHash(plain) != rec.PublishedHash
}

// sealedGroups returns the local rows this pass may touch, grouped by
// connection identity. A row qualifies only when it is sealed, gateway-only,
// and carries no placeholder: the shape the stamp bug hit.
func sealedGroups(st *store.Store) map[string][]store.SecretRec {
	groups := map[string][]store.SecretRec{}
	for _, rec := range st.Secrets() {
		if rec.Revoked || !sealedBundleKind(rec.Kind) || !rec.GatewayOnly || rec.Placeholder != "" {
			continue
		}
		key, ok := sealedConnectionKey(rec)
		if !ok {
			continue
		}
		groups[key] = append(groups[key], rec)
	}
	return groups
}

// sealedConnectionKey identifies one logical connection. It includes the
// credential and the connection's origin, so two connections that share a token
// but point at different instances stay apart.
func sealedConnectionKey(rec store.SecretRec) (string, bool) {
	base := rec.Kind + "\x00" + rec.Name + "\x00" + rec.Value
	switch {
	case rec.Coolify != nil:
		return base + "\x00" + rec.Coolify.BaseURL, true
	case rec.Namecheap != nil:
		return base + "\x00" + rec.Namecheap.ApiUser + "\x00" + rec.Namecheap.ClientIP, true
	case rec.Observability != nil:
		return base + "\x00" + string(rec.Observability.Provider) + "\x00" + rec.Observability.BaseURL, true
	}
	return "", false
}

// decodeSealedEnvelope decrypts one envelope and returns the connection fields
// this pass needs. It reports false for kinds it does not repair, for a
// non-gateway-only or placeholder-bearing envelope, and for a plaintext that
// does not decode.
func decodeSealedEnvelope(id tc.Identity, obj envelope) (store.SecretRec, bool) {
	kind, _ := obj.Metadata["kind"].(string)
	if !sealedBundleKind(kind) {
		return store.SecretRec{}, false
	}
	gatewayOnly, _ := obj.Metadata["gatewayOnly"].(bool)
	placeholder, _ := obj.Metadata["placeholder"].(string)
	if !gatewayOnly || placeholder != "" {
		return store.SecretRec{}, false
	}
	if obj.Algorithm != "" && obj.Algorithm != tc.EnvelopeAlg {
		return store.SecretRec{}, false
	}
	ct, err := base64.StdEncoding.DecodeString(obj.Ciphertext)
	if err != nil {
		return store.SecretRec{}, false
	}
	nonce, err := base64.StdEncoding.DecodeString(obj.Nonce)
	if err != nil {
		return store.SecretRec{}, false
	}
	wrap, err := base64.StdEncoding.DecodeString(obj.WrappedDataKey)
	if err != nil {
		return store.SecretRec{}, false
	}
	plaintext, err := tc.OpenEnvelope(id, wrap, nonce, ct)
	if err != nil {
		return store.SecretRec{}, false
	}
	rec := store.SecretRec{Kind: kind, Name: obj.Name, GatewayOnly: true}
	switch kind {
	case coolify.Kind:
		b, err := coolify.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		rec.Coolify, rec.Value, rec.Workers = &b.Config, b.Token, b.Workers
	case namecheap.Kind:
		b, err := namecheap.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		rec.Namecheap, rec.Value, rec.Workers = &b.Config, b.APIKey, b.Workers
	case brevo.Kind:
		b, err := brevo.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		rec.Brevo, rec.Value, rec.Workers = &b.Config, b.APIKey, b.Workers
	case umami.Kind:
		b, err := umami.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		rec.Umami, rec.Value, rec.Workers = &b.Config, b.APIKey, b.Workers
	case zohomail.Kind:
		b, err := zohomail.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		credValue, cerr := zohomail.EncodeCredential(b.Credential)
		if cerr != nil {
			return store.SecretRec{}, false
		}
		rec.Zoho, rec.Value, rec.Workers = &b.Config, credValue, b.Workers
	case observability.Kind:
		b, err := observability.Decode(string(plaintext))
		if err != nil {
			return store.SecretRec{}, false
		}
		rec.Observability, rec.Value, rec.Workers = &b.Config, b.Token, b.Workers
	default:
		return store.SecretRec{}, false
	}
	rec.TechnocoreID = obj.ResourceID
	rec.ContentVersion = obj.ContentVersion
	rec.PublishedHash = plaintextHash(string(plaintext))
	return rec, true
}

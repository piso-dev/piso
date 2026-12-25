package technocore

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"slices"
	"strings"

	"piso/gateway/internal/brevo"
	"piso/gateway/internal/coolify"
	"piso/gateway/internal/gitaccess"
	"piso/gateway/internal/namecheap"
	"piso/gateway/internal/observability"
	"piso/gateway/internal/store"
	"piso/gateway/internal/umami"
	"piso/gateway/internal/zohomail"
	tc "piso/internal/technocore"
)

type remoteGateway struct {
	PrincipalID      string `json:"principal_id"`
	Name             string `json:"name"`
	Status           string `json:"status"`
	EncryptionPubKey string `json:"encryption_pubkey"`
	Fingerprint      string `json:"fingerprint"`
}

// StaleError reports that the coordinator refused a write because another
// gateway published a newer content_version first. It is not a failure: the
// writer pulls the snapshot it missed and re-applies its change on top, so two
// gateways editing different apps in one group never lose each other's work.
type StaleError struct{ Detail string }

func (e *StaleError) Error() string { return "stale content version: " + e.Detail }

// Stale reports whether err is a lost version race.
func Stale(err error) bool {
	var stale *StaleError
	return errors.As(err, &stale)
}

// ShareInput is a secret to wrap for enrolled gateways.
type ShareInput struct {
	// ID is the local vault row being published. The coordinator never sees
	// it; it lets stampAfterShare update exactly that row instead of
	// re-resolving one by placeholder, which can match a different row.
	ID   string
	Name string
	// Kind is the secret's subtype ("telegram", "git-token", ...). The
	// coordinator stores every envelope as a secret resource, so the subtype
	// travels in metadata: without it a peer receives the credential but cannot
	// tell what it is for.
	Kind         string
	Placeholder  string
	EnvKey       string
	AllowedHosts []string
	Plaintext    string
	Recipients   []string // principal ids or fingerprints; empty = all
	GatewayOnly  bool     // never substituted into worker traffic
	// AdminTokenSet travels in envelope metadata so every gateway and the
	// coordinator can see that the Git credential carries an admin token,
	// without the sealed bundle having to be opened. The token itself never
	// travels here.
	AdminTokenSet bool
	// Workers is the secret's worker scope. Entries are local slugs, "*", or
	// gateway-qualified "label@gateway:<gatewayID>" references; the scope
	// travels in envelope metadata so a peer grants the same workers.
	Workers     []string
	BaseVersion int
	Operation   string
	LeaseEpoch  uint64
}

// Share wraps plaintext for account gateways and POSTs ciphertext to the server.
// On success the matching local vault row is stamped with the coordinator
// resource_id, content hash, and recipient set so publishAllSecrets can skip
// an unchanged republish.
func Share(st *store.Store, dataDir string, in ShareInput) (map[string]any, error) {
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		return nil, fmt.Errorf("not enrolled: %w", err)
	}
	if id.Status != tc.StatusActive {
		return nil, fmt.Errorf("gateway is not enrolled")
	}
	gateways, err := fetchGateways(id)
	if err != nil {
		return nil, err
	}
	if err := configureSharing(st, id, gateways); err != nil {
		return nil, err
	}
	in.Workers = st.QualifyWorkers(in.Workers)
	out, recipients, err := shareWith(id, gateways, in, http.MethodPost, strings.TrimRight(id.ServerURL, "/")+"/api/v1/secrets")
	if err != nil {
		return nil, err
	}
	// The raw share endpoint publishes plaintext that may not belong to any
	// local row, so "no row to stamp" is not an error for this caller. Every
	// other stamp failure is real and must reach the caller.
	if err := stampAfterShare(st, in, out, recipients); err != nil && !errors.Is(err, errNoLocalRowForStamp) {
		return nil, err
	}
	return out, nil
}

func shareWith(id tc.Identity, gateways []remoteGateway, in ShareInput, method, url string) (map[string]any, []string, error) {
	want := map[string]bool{}
	for _, r := range in.Recipients {
		want[strings.ToLower(r)] = true
	}
	dek, nonce, ct, err := tc.SealPayload([]byte(in.Plaintext))
	if err != nil {
		return nil, nil, err
	}
	sum := sha256.Sum256([]byte(in.Plaintext))
	wraps := []map[string]string{}
	var recipientIDs []string
	for _, g := range gateways {
		if len(want) > 0 && !want[strings.ToLower(g.PrincipalID)] && !want[strings.ToLower(g.Fingerprint)] {
			continue
		}
		if g.EncryptionPubKey == "" {
			continue
		}
		blob, err := tc.WrapDEK(g.EncryptionPubKey, dek)
		if err != nil {
			return nil, nil, fmt.Errorf("wrap %s: %w", g.Name, err)
		}
		wraps = append(wraps, map[string]string{
			"principal_id":     g.PrincipalID,
			"wrapped_data_key": base64.StdEncoding.EncodeToString(blob),
		})
		recipientIDs = append(recipientIDs, g.PrincipalID)
	}
	if len(wraps) == 0 {
		return nil, nil, fmt.Errorf("no gateway encryption keys to wrap")
	}
	body, _ := json.Marshal(baseShareBody(in, sum[:], nonce, ct, wraps))
	req, err := http.NewRequest(method, url, bytes.NewReader(body))
	if err != nil {
		return nil, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := tc.SignRequest(req, id, body); err != nil {
		return nil, nil, err
	}
	res, err := serverHTTP.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 201 && res.StatusCode != 200 {
		if res.StatusCode == http.StatusConflict {
			// The coordinator already has a newer version: another gateway
			// wrote first. Not a failure — the caller pulls and retries on top
			// of what it published.
			logVersion("stale_refused", in.ID, in.Name, in.BaseVersion, in.BaseVersion, "http=409")
			return nil, nil, &StaleError{Detail: string(raw)}
		}
		return nil, nil, fmt.Errorf("share HTTP %d: %s", res.StatusCode, raw)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, nil, err
	}
	return out, recipientIDs, nil
}

func fetchGateways(id tc.Identity) ([]remoteGateway, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(id.ServerURL, "/")+"/api/v1/gateways", nil)
	if err != nil {
		return nil, err
	}
	if err := tc.SignRequest(req, id, nil); err != nil {
		return nil, err
	}
	res, err := serverHTTP.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("gateways HTTP %d: %s", res.StatusCode, raw)
	}
	var out struct {
		Gateways []remoteGateway `json:"gateways"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out.Gateways, nil
}

// PublishNow republishes every local secret immediately instead of waiting for
// the reconcile pass. Connecting a bot uses it so the new credential has a
// coordinator resource id before anything tries to use it: the allow-list and
// the claim code live on the coordinator, keyed by that id.
func PublishNow(st *store.Store, dataDir string) error {
	healBundles(st)
	return publishAllSecrets(st, dataDir)
}

// sealedBundleKind reports whether a secret carries its connection config
// inside the sealed plaintext rather than in envelope metadata. Such a bundle
// is authoritative for its own worker scope: the envelope's workers list is
// only a fallback for a bundle that predates worker scoping.
func sealedBundleKind(kind string) bool {
	switch kind {
	case gitaccess.Kind, coolify.Kind, namecheap.Kind, brevo.Kind, umami.Kind, zohomail.Kind, observability.Kind:
		return true
	}
	return false
}

// healBundles upgrades legacy rows that carry a sealed-bundle kind but no
// decoded config: gateways that predate sealed bundles stored the bundle JSON
// in Value verbatim, so the connection is present but invisible to the adapter
// API and skipped by the publish pass. The stored plaintext decodes locally;
// no coordinator round-trip is needed.
//
// The peer is the usual victim: an older build applied a bundle it could not
// decode, and a later build would otherwise preserve that row as if it were an
// unpublished local edit. Healing before every pull is what makes an upgrade
// converge without waiting for the source to republish. Rows whose plaintext
// is not a bundle are left untouched, and decoding never fails the reconcile
// pass.
func healBundles(st *store.Store) {
	for _, rec := range st.Secrets() {
		if rec.Revoked || rec.Value == "" {
			continue
		}
		local, hosts, ok := decodeLegacyBundle(rec, rec.Kind)
		if !ok {
			continue
		}
		// Sealed config is authoritative, matching applyEnvelope.
		if len(hosts) > 0 {
			local.AllowedHosts = hosts
		}
		if err := st.ReplaceSecret(local); err != nil {
			log.Printf("technocore: heal %s bundle %s: %v", rec.Kind, rec.ID, err)
			continue
		}
		log.Printf("technocore: healed legacy %s connection %s", rec.Kind, rec.ID)
	}
}

// decodeLegacyBundle recognizes a row written before its kind had a sealed
// bundle: the config pointer is nil but Value still holds the bundle JSON. It
// returns the healed row and the hosts implied by the bundle. A row that is
// already decoded, has no value, or does not decode is not a legacy bundle,
// so a caller can use it both to repair and to tell a stale format apart from
// an unpublished local edit.
func decodeLegacyBundle(rec store.SecretRec, kind string) (store.SecretRec, []string, bool) {
	if kind == "" {
		kind = rec.Kind
	}
	local := rec
	var hosts []string
	switch kind {
	case gitaccess.Kind:
		if rec.Git != nil {
			return rec, nil, false
		}
		bundle, err := gitaccess.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Git, local.Workers, local.Value, local.AdminValue = &bundle.Config, bundle.Workers, bundle.Token, bundle.AdminToken
		if _, h, err := bundle.Config.Normalize(); err == nil {
			hosts = h
		}
	case coolify.Kind:
		if rec.Coolify != nil {
			return rec, nil, false
		}
		bundle, err := coolify.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Coolify, local.Workers, local.Value = &bundle.Config, bundle.Workers, bundle.Token
		if h := bundle.Config.AllowedHost(); h != "" {
			hosts = []string{h}
		}
	case namecheap.Kind:
		if rec.Namecheap != nil {
			return rec, nil, false
		}
		bundle, err := namecheap.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Namecheap, local.Workers, local.Value = &bundle.Config, bundle.Workers, bundle.APIKey
		if h := bundle.Config.AllowedHost(); h != "" {
			hosts = []string{h}
		}
	case brevo.Kind:
		if rec.Brevo != nil {
			return rec, nil, false
		}
		bundle, err := brevo.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Brevo, local.Workers, local.Value = &bundle.Config, bundle.Workers, bundle.APIKey
		if h := bundle.Config.AllowedHost(); h != "" {
			hosts = []string{h}
		}
	case umami.Kind:
		if rec.Umami != nil {
			return rec, nil, false
		}
		bundle, err := umami.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Umami, local.Workers, local.Value = &bundle.Config, bundle.Workers, bundle.APIKey
		if h := bundle.Config.AllowedHost(); h != "" {
			hosts = []string{h}
		}
	case zohomail.Kind:
		if rec.Zoho != nil {
			return rec, nil, false
		}
		bundle, err := zohomail.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		credValue, cerr := zohomail.EncodeCredential(bundle.Credential)
		if cerr != nil {
			return rec, nil, false
		}
		local.Zoho, local.Workers, local.Value = &bundle.Config, bundle.Workers, credValue
		hosts = bundle.Config.AllowedHosts()
	case observability.Kind:
		if rec.Observability != nil {
			return rec, nil, false
		}
		bundle, err := observability.Decode(rec.Value)
		if err != nil {
			return rec, nil, false
		}
		local.Observability, local.Workers, local.Value = &bundle.Config, bundle.Workers, bundle.Token
		if h := bundle.Config.AllowedHost(); h != "" {
			hosts = []string{h}
		}
	default:
		return rec, nil, false
	}
	return local, hosts, true
}

// sharePlaintext seals tokens and connection metadata for enrolled gateways.
func sharePlaintext(st *store.Store, rec store.SecretRec) (string, bool) {
	if store.RetiredGitCredentialKind(rec.Kind) {
		return "", false
	}
	if rec.Revoked || rec.ScopeUnresolved {
		// A tombstone stays a tombstone: republishing it would resurrect
		// something a gateway deleted.
		return "", false
	}
	switch rec.Kind {
	case gitaccess.Kind:
		if rec.Git == nil || rec.Value == "" {
			return "", false
		}
		plain, err := gitaccess.Encode(*rec.Git, rec.Value, rec.AdminValue, rec.Workers)
		return plain, err == nil
	case coolify.Kind:
		if rec.Coolify == nil || rec.Value == "" {
			return "", false
		}
		plain, err := coolify.Encode(*rec.Coolify, rec.Value, rec.Workers)
		return plain, err == nil
	case namecheap.Kind:
		if rec.Namecheap == nil || rec.Value == "" {
			return "", false
		}
		plain, err := namecheap.Encode(*rec.Namecheap, rec.Value, rec.Workers)
		return plain, err == nil
	case brevo.Kind:
		if rec.Brevo == nil || rec.Value == "" {
			return "", false
		}
		plain, err := brevo.Encode(*rec.Brevo, rec.Value, rec.Workers)
		return plain, err == nil
	case umami.Kind:
		if rec.Umami == nil || rec.Value == "" {
			return "", false
		}
		plain, err := umami.Encode(*rec.Umami, rec.Value, rec.Workers)
		return plain, err == nil
	case zohomail.Kind:
		if rec.Zoho == nil || rec.Value == "" {
			return "", false
		}
		cred, err := zohomail.DecodeCredential(rec.Value)
		if err != nil {
			return "", false
		}
		plain, err := zohomail.Encode(*rec.Zoho, cred, rec.Workers)
		return plain, err == nil
	case observability.Kind:
		if rec.Observability == nil {
			return "", false
		}
		// An AuthNone connection has no credential to seal; the config alone is
		// what a peer needs, so an empty Value is publishable for that style.
		if rec.Value == "" && rec.Observability.Auth != observability.AuthNone {
			return "", false
		}
		plain, err := observability.Encode(*rec.Observability, rec.Value, rec.Workers)
		return plain, err == nil
	}
	return rec.Value, rec.Value != ""
}

// secretValue reads a gateway-only row's plaintext, reporting false when the
// row is missing, empty, or revoked.
func secretValue(st *store.Store, id string) (string, bool) {
	if id == "" {
		return "", false
	}
	rec, ok := st.SecretByID(id)
	if !ok || rec.Revoked || rec.Value == "" {
		return "", false
	}
	return rec.Value, true
}

// publishAllSecrets reconciles every local secret that has a value with
// Technocore. Synced tc_ rows are included so a newly enrolled gateway can
// still get wraps. Unchanged secrets (same coordinator id, content hash, and
// recipient set) are skipped so reconnects do not mint new rows or bump
// content_version.
func publishAllSecrets(st *store.Store, dataDir string) error {
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		return fmt.Errorf("not enrolled: %w", err)
	}
	if id.Status != tc.StatusActive {
		return fmt.Errorf("gateway is not enrolled")
	}
	gateways, err := fetchGateways(id)
	if err != nil {
		return err
	}
	if err := configureSharing(st, id, gateways); err != nil {
		return err
	}
	recipients := wrapRecipientIDs(gateways, nil)
	var first error
	for _, rec := range st.Secrets() {
		// A gateway that learned the coordinator holds an admin token but has not
		// received it must not publish an empty one over it: the coordinator is
		// authoritative, so an empty publish would drop the token everywhere. Wait
		// for the pull that carries it.
		if rec.Kind == gitaccess.Kind && rec.AdminValue == "" && rec.AdminTokenKnown {
			log.Printf("technocore: skip publish for %s (%s): coordinator holds an admin token this gateway has not received", rec.Name, rec.ID)
			continue
		}
		plain, ok := sharePlaintext(st, rec)
		if !ok {
			continue
		}
		hash := plaintextHash(plain)
		// An env rename is metadata only: it changes neither the plaintext nor
		// content_version, so the hash test alone would skip it and leave the
		// coordinator holding the old name, which the next pull would hand back.
		// PublishedEnvKey is empty only for rows that predate it; the first pull
		// fills it, so an upgrade does not republish the whole vault.
		renamed := rec.PublishedEnvKey != "" && rec.EnvKey != rec.PublishedEnvKey
		// Scope-only changes (worker grants, hosts, gateway-only) change
		// neither plaintext nor env key: without a revision stamp they would
		// never republish and peers would keep stale restrictions.
		scopeRev := store.SecretScopeRevision(store.SecretRec{Workers: rec.Workers, GatewayOnly: rec.GatewayOnly, AllowedHosts: rec.AllowedHosts, EnvKey: rec.EnvKey})
		if rec.TechnocoreID != "" && rec.PublishedHash == hash && sameRecipients(rec.PublishedRecipients, recipients) && !renamed && rec.PublishedScopeRev == scopeRev && !rec.ScopePending {
			continue
		}
		method := http.MethodPost
		url := strings.TrimRight(id.ServerURL, "/") + "/api/v1/secrets"
		// A stamped row whose plaintext or env_key changed must update that
		// resource. POST would 409 on the same placeholder and stall reconcile.
		if rec.TechnocoreID != "" && (rec.ScopePending || (rec.PublishedHash != "" && (rec.PublishedHash != hash || renamed || rec.PublishedScopeRev != scopeRev))) {
			method = http.MethodPut
			url += "/" + rec.TechnocoreID
		}
		var reasons []string
		if rec.TechnocoreID == "" {
			reasons = append(reasons, "new")
		}
		if rec.PublishedHash != hash {
			reasons = append(reasons, "content_changed")
		}
		if renamed {
			reasons = append(reasons, "renamed")
		}
		if rec.PublishedScopeRev != scopeRev {
			reasons = append(reasons, "scope_changed")
		}
		if rec.ScopePending {
			reasons = append(reasons, "scope_pending")
		}
		if !sameRecipients(rec.PublishedRecipients, recipients) {
			reasons = append(reasons, "recipients_changed")
		}
		logPublish(rec.ID, rec.Name, method, rec.ContentVersion, strings.Join(reasons, ","))
		in := ShareInput{
			// ID ties the stamp back to this exact row. Without it a gateway-only
			// sealed row has neither a placeholder nor a Value that equals the
			// sealed plaintext, so stampAfterShare cannot find it and the resource
			// id is never recorded.
			ID:            rec.ID,
			Name:          rec.Name,
			Kind:          rec.Kind,
			Placeholder:   rec.Placeholder,
			EnvKey:        rec.EnvKey,
			AllowedHosts:  rec.AllowedHosts,
			Plaintext:     plain,
			GatewayOnly:   rec.GatewayOnly,
			Workers:       rec.Workers,
			AdminTokenSet: rec.AdminValue != "",
			BaseVersion:   rec.ContentVersion,
		}
		out, wrapped, err := shareWith(id, gateways, in, method, url)
		if err != nil {
			log.Printf("technocore: publish %s: %v", rec.Placeholder, err)
			// Keep the edit pending so a later pass retries it, and remember that
			// it has now failed, so a permanent loss is visible instead of silent.
			st.MarkPublishFailed(rec.ID, err.Error())
			if first == nil {
				first = err
			}
			continue
		}
		// The coordinator accepted the envelope, but if the local row cannot be
		// stamped the resource id is lost. Treat that like a failed publish: keep
		// the failure visible, do not clear it, and do not report success.
		if err := stampAfterShare(st, in, out, wrapped); err != nil {
			log.Printf("technocore: publish %s: stamp failed: %v", rec.Placeholder, err)
			st.MarkPublishFailed(rec.ID, err.Error())
			if first == nil {
				first = err
			}
			continue
		}
		st.ClearPublishFailed(rec.ID)
		log.Printf("technocore: published %s as %s (%s)", rec.Placeholder, resourceIDOf(out), method)
	}
	return first
}

// PublishSecret wraps one local vault row for other gateways. It takes the row
// itself, so a caller that just created it publishes exactly that row; looking
// the row up by placeholder can match a different one that shares the name.
func PublishSecret(st *store.Store, dataDir string, rec store.SecretRec, recipients []string) (map[string]any, error) {
	plain, ok := sharePlaintext(st, rec)
	if !ok {
		return nil, errNoLocalValue(rec)
	}
	return Share(st, dataDir, ShareInput{
		ID:            rec.ID,
		Name:          rec.Name,
		Kind:          rec.Kind,
		Placeholder:   rec.Placeholder,
		EnvKey:        rec.EnvKey,
		AllowedHosts:  rec.AllowedHosts,
		Plaintext:     plain,
		Recipients:    recipients,
		GatewayOnly:   rec.GatewayOnly,
		Workers:       rec.Workers,
		AdminTokenSet: rec.AdminValue != "",
		BaseVersion:   rec.ContentVersion,
	})
}

// errNoLocalValue explains why a row cannot be wrapped for other gateways:
// publication needs the plaintext, and these states no longer have one.
func errNoLocalValue(rec store.SecretRec) error {
	switch {
	case store.RetiredGitCredentialKind(rec.Kind):
		return fmt.Errorf("secret %q (%s) uses a retired credential format and has no local value to publish", rec.Name, rec.Placeholder)
	case rec.Revoked:
		return fmt.Errorf("secret %q (%s) is revoked and has no local value to publish", rec.Name, rec.Placeholder)
	case rec.ScopeUnresolved:
		return fmt.Errorf("secret %q (%s) has an unresolved legacy scope; confirm its access before publishing", rec.Name, rec.Placeholder)
	case rec.Value == "":
		return fmt.Errorf("secret %q (%s) has no local value to publish", rec.Name, rec.Placeholder)
	}
	return fmt.Errorf("secret %q (%s) cannot be published", rec.Name, rec.Placeholder)
}

// PublishPlaceholder wraps an existing local vault secret for other gateways,
// resolving it by placeholder. Prefer PublishSecret when the row is in hand.
func PublishPlaceholder(st *store.Store, dataDir, placeholder string, recipients []string) (map[string]any, error) {
	rec, ok := st.SecretByPlaceholder(placeholder)
	if !ok {
		return nil, fmt.Errorf("unknown placeholder %s", placeholder)
	}
	return PublishSecret(st, dataDir, rec, recipients)
}

// Revoke tombstones a secret on the coordinator and returns the tombstone's
// content_version. Deleting the local row alone would leave every peer that
// still holds a copy free to publish it back, so the deletion is published as
// an ordinary version-ordered change instead.
func Revoke(dataDir, resourceID string, baseVersion int) (int, error) {
	if resourceID == "" {
		return 0, fmt.Errorf("no coordinator resource id")
	}
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		return 0, fmt.Errorf("not enrolled: %w", err)
	}
	if id.Status != tc.StatusActive {
		return 0, fmt.Errorf("gateway is not enrolled")
	}
	body, _ := json.Marshal(map[string]any{"base_version": baseVersion})
	url := strings.TrimRight(id.ServerURL, "/") + "/api/v1/secrets/" + resourceID
	req, err := http.NewRequest(http.MethodDelete, url, bytes.NewReader(body))
	if err != nil {
		return 0, err
	}
	req.Header.Set("Content-Type", "application/json")
	if err := tc.SignRequest(req, id, body); err != nil {
		return 0, err
	}
	res, err := serverHTTP.Do(req)
	if err != nil {
		return 0, err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		if res.StatusCode == http.StatusConflict {
			return 0, &StaleError{Detail: string(raw)}
		}
		return 0, fmt.Errorf("revoke HTTP %d: %s", res.StatusCode, raw)
	}
	var out struct {
		ContentVersion int `json:"content_version"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return 0, err
	}
	logVersion("revoke_accepted", resourceID, "", baseVersion, out.ContentVersion, "coordinator=delete")
	return out.ContentVersion, nil
}

func baseShareBody(in ShareInput, hash, nonce, ct []byte, wraps []map[string]string) map[string]any {
	body := map[string]any{
		"name":         in.Name,
		"algorithm":    tc.EnvelopeAlg,
		"nonce":        base64.StdEncoding.EncodeToString(nonce),
		"ciphertext":   base64.StdEncoding.EncodeToString(ct),
		"content_hash": hex.EncodeToString(hash),
		"metadata": map[string]any{
			"placeholder":  in.Placeholder,
			"envKey":       in.EnvKey,
			"allowedHosts": in.AllowedHosts,
			// kind travels with the ciphertext so a receiving gateway knows the
			// secret's subtype. The coordinator only stores secret resources, so
			// this is the only channel that can carry it.
			"kind": in.Kind,
			// gatewayOnly travels with the ciphertext so the receiving
			// gateway also refuses to substitute it into worker traffic.
			"gatewayOnly": in.GatewayOnly,
			// adminToken records that the sealed bundle carries an admin token,
			// so a gateway can see its presence without opening the bundle. The
			// token value never appears here.
			"adminToken": in.AdminTokenSet,
			// worker scope travels with the ciphertext so a peer grants the
			// same workers: local slugs or gateway-qualified references. An
			// absent key (older writer) means "no scope information"; a peer
			// must not erase a restriction it already holds.
			"workers":      in.Workers,
			"scopeVersion": 1,
		},
		"wraps": wraps,
	}
	if in.BaseVersion > 0 {
		body["base_version"] = in.BaseVersion
	}
	if in.Operation != "" {
		body["operation"] = in.Operation
		body["lease_epoch"] = in.LeaseEpoch
	}
	return body
}

func configureSharing(st *store.Store, id tc.Identity, gateways []remoteGateway) error {
	names := map[string]string{}
	for _, g := range gateways {
		names[g.PrincipalID] = g.Name
	}
	return st.ConfigureSecretSharing(id.PrincipalID, id.Name, names)
}

func plaintextHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])
}

func sameRecipients(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	as := append([]string(nil), a...)
	bs := append([]string(nil), b...)
	slices.Sort(as)
	slices.Sort(bs)
	return slices.Equal(as, bs)
}

func wrapRecipientIDs(gateways []remoteGateway, want map[string]bool) []string {
	var ids []string
	for _, g := range gateways {
		if len(want) > 0 && !want[strings.ToLower(g.PrincipalID)] && !want[strings.ToLower(g.Fingerprint)] {
			continue
		}
		if g.EncryptionPubKey == "" {
			continue
		}
		ids = append(ids, g.PrincipalID)
	}
	slices.Sort(ids)
	return ids
}

func resourceIDOf(out map[string]any) string {
	v, _ := out["resource_id"].(string)
	return strings.TrimSpace(v)
}

// errNoLocalRowForStamp reports that a successful share could not be tied back
// to a local vault row. The reconcile pass treats it as a failure, but the raw
// share endpoint publishes plaintext that owns no row, so it ignores this one
// case.
var errNoLocalRowForStamp = errors.New("no local vault row to stamp")

// stampAfterShare records the coordinator's acceptance on the local row:
// resource id, content hash, recipient set, and content version. It returns an
// error when the row cannot be found or written, so a silent stamp failure is
// no longer indistinguishable from a successful publish.
func stampAfterShare(st *store.Store, in ShareInput, out map[string]any, recipients []string) error {
	if st == nil {
		return fmt.Errorf("no store to stamp")
	}
	rid := resourceIDOf(out)
	if rid == "" {
		return fmt.Errorf("coordinator returned no resource id")
	}
	var rec store.SecretRec
	var ok bool
	if in.ID != "" {
		rec, ok = st.SecretByID(in.ID)
	}
	if !ok && in.Placeholder != "" {
		rec, ok = st.SecretByPlaceholder(in.Placeholder)
	}
	if !ok {
		for _, s := range st.Secrets() {
			if s.Value != "" && s.Value == in.Plaintext {
				rec, ok = s, true
				break
			}
		}
	}
	if !ok {
		return fmt.Errorf("%w for published secret %q", errNoLocalRowForStamp, in.Name)
	}
	ids := append([]string(nil), recipients...)
	slices.Sort(ids)
	version := 0
	if v, ok := out["content_version"].(float64); ok {
		version = int(v)
	}
	// A concurrent edit can land between the read above and the write below --
	// a topology save while the publish is in flight. Retry on conflict so the
	// stamp is applied to the row as it now stands instead of overwriting the
	// edit with the copy read before it.
	for attempt := 0; ; attempt++ {
		next := rec
		applyStamp(&next, in, rid, ids, version)
		err := st.ReplaceSecretIfUnchanged(rec, next)
		if err == nil {
			if version > 0 && version != rec.ContentVersion {
				logVersion("publish_accepted", next.ID, next.Name, rec.ContentVersion, version, fmt.Sprintf("coordinator=%s", rid))
			}
			return nil
		}
		if !errors.Is(err, store.ErrSecretConflict) || attempt >= stampRetries {
			return fmt.Errorf("stamp %s: %w", in.Name, err)
		}
		fresh, ok := st.SecretByID(rec.ID)
		if !ok {
			return fmt.Errorf("stamp %s: %w", in.Name, err)
		}
		rec = fresh
	}
}

// stampRetries bounds the conflict retry in stampAfterShare. A conflict means a
// dashboard write landed during the publish; a few attempts outlast any single
// writer.
const stampRetries = 4

// applyStamp sets the publication stamps on a copy of the row. It touches
// nothing but the stamps, so a concurrent config or credential edit survives.
func applyStamp(rec *store.SecretRec, in ShareInput, rid string, recipients []string, version int) {
	rec.TechnocoreID = rid
	rec.PublishedHash = plaintextHash(in.Plaintext)
	rec.PublishedRecipients = recipients
	// The coordinator has now accepted this env name, which is what stops
	// publishAllSecrets from sending the same rename on every pass.
	rec.PublishedEnvKey = in.EnvKey
	// Same idea for public scope: the accepted revision stops a scope-only
	// change from republishing forever, and makes a later local scope edit
	// look stale so the next pass pushes it.
	rec.PublishedScopeRev = store.SecretScopeRevision(store.SecretRec{Workers: in.Workers, GatewayOnly: in.GatewayOnly, AllowedHosts: in.AllowedHosts, EnvKey: in.EnvKey})
	// Do not acknowledge an access edit made while publication was in flight.
	if store.SecretScopeRevision(*rec) == rec.PublishedScopeRev {
		rec.ScopePending = false
	}
	rec.Revoked = false
	if version > 0 {
		rec.ContentVersion = version
	}
}

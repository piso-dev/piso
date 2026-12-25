package technocore

import (
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"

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

type envelope struct {
	ResourceID     string         `json:"resource_id"`
	Name           string         `json:"name"`
	Kind           string         `json:"kind"`
	Status         string         `json:"status"`
	Metadata       map[string]any `json:"metadata"`
	Algorithm      string         `json:"algorithm"`
	ContentVersion int            `json:"content_version"`
	ContentHash    string         `json:"content_hash"`
	// ContentUpdatedAt is the coordinator's recency signal for the sealed
	// plaintext. It moves only when content_hash changes, so it orders two
	// copies of one connection by when their content was last written. Nil on
	// an older coordinator that does not send it.
	ContentUpdatedAt *time.Time `json:"content_updated_at"`
	Ciphertext       string     `json:"ciphertext"`
	Nonce            string     `json:"nonce"`
	WrappedDataKey   string     `json:"wrapped_data_key"`
}

// Run watches identity.json. While unpaired it polls pairing status.
// Once enrolled it holds a WebSocket and refreshes envelopes on ready /
// envelopes_changed.
func Run(st *store.Store, dataDir string, rec *Reconciler) {
	path := tc.Path(dataDir)
	backoff := time.Second
	for {
		id, err := tc.Load(path)
		if err != nil {
			if !os.IsNotExist(err) {
				log.Printf("technocore: %v", err)
			}
			time.Sleep(5 * time.Second)
			continue
		}
		if id.Status == tc.StatusPending && id.PairingID != "" {
			if err := tickPending(path, id); err != nil {
				log.Printf("technocore: %v", err)
			}
			time.Sleep(2 * time.Second)
			continue
		}
		if id.Status != tc.StatusActive {
			time.Sleep(5 * time.Second)
			continue
		}
		log.Printf("technocore: connecting %s", id.ServerURL)
		ready, err := connectSession(id, dataDir, rec.Nudge, func(ev string) {
			switch ev {
			case "asks_changed":
				st.BroadcastAsks()
			case "telegram_changed":
				// The allow-list and claim code belong to the coordinator. Wake
				// the poller so it refetches instead of enforcing a stale list
				// until its next renewal.
				st.BroadcastTelegram()
			}
		})
		if err != nil {
			log.Printf("technocore: websocket: %v", err)
			now := time.Now().UTC()
			setLive(func(s *Status) {
				s.LastError = err.Error()
				if s.OfflineSince == nil {
					s.OfflineSince = &now
				}
			})
		}
		if ready {
			backoff = time.Second
			setLive(func(s *Status) {
				s.OfflineSince = nil
				s.LastError = ""
			})
		} else {
			time.Sleep(backoff)
			if backoff < 30*time.Second {
				backoff *= 2
			}
			continue
		}
		time.Sleep(backoff)
	}
}

// tickPending advances the pairing state machine. The phone's approve only
// moves the request to awaiting_gateway; this process never confirms on its
// own, because the confirm is the gateway operator's consent. Each branch
// writes only the pairing fields through tc.Update so a concurrent CLI write
// (placement, public URL) is not clobbered by a stale copy.
func tickPending(path string, id tc.Identity) error {
	state, err := tc.PollPairing(id)
	if err != nil {
		if !errors.Is(err, tc.ErrPollToken) {
			return err
		}
		if _, err := tc.Update(path, func(cur *tc.Identity) error {
			if cur.PairingID != id.PairingID {
				// A newer attempt replaced this one; leave it alone.
				return nil
			}
			resetPairFields(cur)
			return nil
		}); err != nil {
			return err
		}
		setLive(func(s *Status) {
			s.LastError = "the pairing request is no longer recognised; show a new code"
		})
		log.Printf("technocore: pairing token rejected; attempt cleared")
		return nil
	}

	_, err = tc.Update(path, func(cur *tc.Identity) error {
		if cur.PairingID != id.PairingID {
			return nil
		}
		switch state.Status {
		case tc.PairStatusPending:
			cur.PairPhase = tc.PairStatusPending
			cur.PairExpiresAt = state.ExpiresAt
			cur.PairApprover = ""
			cur.PairAccount = ""
		case tc.PairStatusAwaitingGateway:
			if cur.PairPhase != tc.PairStatusAwaitingGateway {
				log.Printf("technocore: phone approved; waiting for the dashboard confirm")
			}
			cur.PairPhase = tc.PairStatusAwaitingGateway
			cur.PairApprover = state.ApprovedBy
			cur.PairAccount = state.AccountName
			cur.PairExpiresAt = state.ExpiresAt
		case tc.PairStatusApproved:
			// Confirmed from this dashboard (or from `piso gateway launch
			// --yes`). The principal already exists on the coordinator.
			cur.Status = tc.StatusActive
			cur.PrincipalID = state.PrincipalID
			cur.PairPhase = ""
			cur.PairExpiresAt = ""
			cur.PairApprover = ""
			cur.PairAccount = ""
			log.Printf("technocore: pairing confirmed (%s)", state.PrincipalID)
		case tc.PairStatusRejected:
			resetPairFields(cur)
			setLive(func(s *Status) { s.LastError = "the pairing was declined" })
		case tc.PairStatusExpired:
			resetPairFields(cur)
			setLive(func(s *Status) { s.LastError = "the pairing code expired" })
		}
		return nil
	})
	return err
}

// resetPairFields returns an unenrolled identity to a clean slate while
// keeping the keys and the coordinator URL, so the next attempt reuses the
// same fingerprint.
func resetPairFields(cur *tc.Identity) {
	if cur.Status == tc.StatusActive {
		return
	}
	cur.Status = tc.StatusNew
	cur.PairingID = ""
	cur.PollToken = ""
	cur.PairPhase = ""
	cur.PairExpiresAt = ""
	cur.PairApprover = ""
	cur.PairAccount = ""
}

func syncAssignedWorkers(st *store.Store, id tc.Identity) error {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(id.ServerURL, "/")+"/api/v1/sync/workers", nil)
	if err != nil {
		return err
	}
	if err := tc.SignRequest(req, id, nil); err != nil {
		return err
	}
	res, err := serverHTTP.Do(req)
	if err != nil {
		return err
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if res.StatusCode != 200 {
		return fmt.Errorf("sync workers HTTP %d: %s", res.StatusCode, raw)
	}
	var out struct {
		Workers []struct {
			PrincipalID string `json:"principal_id"`
			Name        string `json:"name"`
			Pubkey      string `json:"pubkey"`
			Slug        string `json:"slug"`
			TokenHash   string `json:"token_hash"`
		} `json:"workers"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return err
	}
	rows := make([]store.WorkerRec, 0, len(out.Workers))
	for _, w := range out.Workers {
		slug := strings.TrimSpace(w.Slug)
		if slug == "" {
			slug = strings.TrimSpace(w.Name)
		}
		name := strings.TrimSpace(w.Name)
		if name == "" {
			name = "piso-worker-" + slug
		}
		if !strings.HasPrefix(name, "piso-worker-") {
			name = "piso-worker-" + slug
		}
		rows = append(rows, store.WorkerRec{
			Name:        name,
			Slug:        slug,
			TokenHash:   w.TokenHash,
			Pubkey:      w.Pubkey,
			PrincipalID: w.PrincipalID,
			Remote:      true,
		})
	}
	return st.ReplaceRemoteWorkers(rows)
}

// Pull applies the coordinator's current envelopes now. A writer that lost a
// version race uses it to rebase: the coordinator's snapshot is authoritative,
// so the caller re-applies its change to what the other gateway published
// instead of overwriting it.
func Pull(st *store.Store, dataDir string) error {
	id, err := tc.Load(tc.Path(dataDir))
	if err != nil {
		return fmt.Errorf("not enrolled: %w", err)
	}
	if id.Status != tc.StatusActive {
		return fmt.Errorf("gateway is not enrolled")
	}
	healBundles(st)
	return syncSecrets(st, dataDir, id)
}

// fetchEnvelopes reads every envelope the coordinator has wrapped for this
// gateway. It is the read half of syncSecrets, shared with the sealed-connection
// repair pass.
func fetchEnvelopes(id tc.Identity) ([]envelope, error) {
	req, err := http.NewRequest(http.MethodGet, strings.TrimRight(id.ServerURL, "/")+"/api/v1/sync/secrets", nil)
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
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode != 200 {
		return nil, fmt.Errorf("sync HTTP %d: %s", res.StatusCode, raw)
	}
	var out struct {
		Objects []envelope `json:"objects"`
	}
	if err := json.Unmarshal(raw, &out); err != nil {
		return nil, err
	}
	return out.Objects, nil
}

// syncSecrets replaces the local tc_ snapshot with a complete coordinator
// response. A non-200, a transport error, or a body that does not parse
// returns before any delete, so a restart blip cannot wipe the vault.
func syncSecrets(st *store.Store, dataDir string, id tc.Identity) error {
	if err := st.ConfigureSecretSharing(id.PrincipalID, id.Name, nil); err != nil {
		return err
	}
	objects, err := fetchEnvelopes(id)
	if err != nil {
		return err
	}
	// Names are display metadata, not an authorization prerequisite. Refresh
	// them on pull too, while retaining cached names if discovery is unavailable.
	if gateways, err := fetchGateways(id); err == nil {
		if err := configureSharing(st, id, gateways); err != nil {
			log.Printf("technocore: refresh gateway display names: %v", err)
		}
	}
	seen := map[string]bool{}
	applied := 0
	skipped := 0
	for _, obj := range objects {
		// AI Boost is materialized only by its encrypted vault client, never
		// as a plaintext SecretRec in state.json.
		if obj.Metadata["kind"] == "ai-boost" {
			continue
		}
		kept, err := applyEnvelope(st, id, obj)
		if err != nil {
			log.Printf("technocore: skip %s: %v", obj.ResourceID, err)
			skipped++
			continue
		}
		seen[kept] = true
		applied++
	}
	// The pointer may already be stored from an earlier pull. Apply it now
	// that this gateway's copy of the secret is in the vault.
	applyProviderPointer(st, dataDir)
	removed := 0
	for _, rec := range st.Secrets() {
		if !strings.HasPrefix(rec.ID, "tc_") {
			continue
		}
		if seen[rec.ID] {
			continue
		}
		if err := st.DeleteSecret(rec.ID); err != nil {
			log.Printf("technocore: delete %s: %v", rec.ID, err)
			continue
		}
		removed++
	}
	now := time.Now().UTC()
	setLive(func(s *Status) {
		s.LastSync = &now
		s.LastError = ""
		s.EnvelopeSkip = skipped
	})
	if applied > 0 || removed > 0 {
		log.Printf("technocore: applied %d envelopes, removed %d", applied, removed)
	}
	return nil
}

// statusRevoked is the coordinator's tombstone marker. A revoked resource is
// still delivered with a bumped content_version so every gateway learns about
// the deletion instead of inferring it from silence.
const statusRevoked = "revoked"

// appliedEnvelope reports what an envelope did to the vault.
type appliedEnvelope struct {
	RowID   string
	Kind    string
	Plain   string
	Applied bool
}

// applyEnvelope writes the sealed credential and connection metadata.
func applyEnvelope(st *store.Store, id tc.Identity, obj envelope) (string, error) {
	res, err := applySecretEnvelope(st, id, obj)
	if err != nil {
		return "", err
	}
	return res.RowID, nil
}

func localID() string {
	b := make([]byte, 6)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func applySecretEnvelope(st *store.Store, id tc.Identity, obj envelope) (appliedEnvelope, error) {
	// Older enrolled gateways can still publish historical App/session bundles.
	// Ignore them rather than exposing structured key material as a token.
	kind, _ := obj.Metadata["kind"].(string)
	if store.RetiredGitCredentialKind(kind) {
		return appliedEnvelope{}, nil
	}
	if obj.Algorithm != "" && obj.Algorithm != tc.EnvelopeAlg {
		return appliedEnvelope{}, fmt.Errorf("unsupported algorithm %q", obj.Algorithm)
	}
	ct, err := base64.StdEncoding.DecodeString(obj.Ciphertext)
	if err != nil {
		return appliedEnvelope{}, err
	}
	nonce, err := base64.StdEncoding.DecodeString(obj.Nonce)
	if err != nil {
		return appliedEnvelope{}, err
	}
	wrap, err := base64.StdEncoding.DecodeString(obj.WrappedDataKey)
	if err != nil {
		return appliedEnvelope{}, err
	}
	plaintext, err := tc.OpenEnvelope(id, wrap, nonce, ct)
	if err != nil {
		return appliedEnvelope{}, err
	}
	gatewayOnly, _ := obj.Metadata["gatewayOnly"].(bool)
	// The subtype ("telegram", ...) rides in metadata: the coordinator stores
	// every envelope as a secret resource, so this is the only place it can
	// travel. Empty means the envelope predates it, not that the secret has no
	// subtype.
	placeholder, _ := obj.Metadata["placeholder"].(string)
	if placeholder == "" && !gatewayOnly {
		// Gateway-only credentials are never substituted into worker traffic,
		// so minting a placeholder for them would only invent a token that no
		// rule should ever reference.
		idhex := strings.ReplaceAll(obj.ResourceID, "-", "")
		if len(idhex) > 16 {
			idhex = idhex[:16]
		}
		placeholder = "piso_tc_" + idhex
	}
	envKey, _ := obj.Metadata["envKey"].(string)
	hosts := stringSlice(obj.Metadata["allowedHosts"])
	// Worker scope: entries are local slugs, "*", or gateway-qualified
	// "label@gateway:<gatewayID>" references. Git bundles carry the scope
	// inside the sealed config (gitWorkers); everything else reads metadata.
	// An envelope without a workers key carries no scope information; only
	// a present key may set or clear the list, or a peer would lose
	// restrictions a writer predates.
	scopeVersion := 0
	if v, ok := obj.Metadata["scopeVersion"].(float64); ok {
		scopeVersion = int(v)
	}
	if v, ok := obj.Metadata["scopeVersion"].(int); ok {
		scopeVersion = v
	}
	if sealedBundleKind(kind) {
		// Sealed bundles carry their own worker scope and version, so the
		// envelope metadata cannot make them ambiguous.
		scopeVersion = 1
	}
	scopePresent := false
	var scopeWorkers []string
	if _, present := obj.Metadata["workers"]; present {
		scopePresent = true
		scopeWorkers = stringSlice(obj.Metadata["workers"])
	}
	secretID := "tc_" + obj.ResourceID
	plain := string(plaintext)
	hash := plaintextHash(plain)
	var gitConfig *gitaccess.Config
	var gitWorkers []string
	var gitAdminToken string
	gitAdminTokenSet, _ := obj.Metadata["adminToken"].(bool)
	if kind == gitaccess.Kind && obj.Status != statusRevoked {
		bundle, err := gitaccess.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		gitConfig, gitWorkers, gitAdminToken, plain = &bundle.Config, bundle.Workers, bundle.AdminToken, bundle.Token
		_, hosts, _ = bundle.Config.Normalize()
	}
	var coolifyConfig *coolify.Config
	var coolifyWorkers []string
	if kind == coolify.Kind && obj.Status != statusRevoked {
		bundle, err := coolify.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		coolifyConfig, coolifyWorkers, plain = &bundle.Config, bundle.Workers, bundle.Token
		if (hosts == nil || len(hosts) == 0) && bundle.Config.AllowedHost() != "" {
			hosts = []string{bundle.Config.AllowedHost()}
		}
	}
	var namecheapConfig *namecheap.Config
	var namecheapWorkers []string
	if kind == namecheap.Kind && obj.Status != statusRevoked {
		bundle, err := namecheap.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		namecheapConfig, namecheapWorkers, plain = &bundle.Config, bundle.Workers, bundle.APIKey
		if (hosts == nil || len(hosts) == 0) && bundle.Config.AllowedHost() != "" {
			hosts = []string{bundle.Config.AllowedHost()}
		}
	}
	var brevoConfig *brevo.Config
	var brevoWorkers []string
	if kind == brevo.Kind && obj.Status != statusRevoked {
		bundle, err := brevo.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		brevoConfig, brevoWorkers, plain = &bundle.Config, bundle.Workers, bundle.APIKey
		if (hosts == nil || len(hosts) == 0) && bundle.Config.AllowedHost() != "" {
			hosts = []string{bundle.Config.AllowedHost()}
		}
	}
	var umamiConfig *umami.Config
	var umamiWorkers []string
	if kind == umami.Kind && obj.Status != statusRevoked {
		bundle, err := umami.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		umamiConfig, umamiWorkers, plain = &bundle.Config, bundle.Workers, bundle.APIKey
		if (hosts == nil || len(hosts) == 0) && bundle.Config.AllowedHost() != "" {
			hosts = []string{bundle.Config.AllowedHost()}
		}
	}
	var zohoConfig *zohomail.Config
	var zohoWorkers []string
	if kind == zohomail.Kind && obj.Status != statusRevoked {
		bundle, err := zohomail.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		credValue, cerr := zohomail.EncodeCredential(bundle.Credential)
		if cerr != nil {
			return appliedEnvelope{}, cerr
		}
		zohoConfig, zohoWorkers, plain = &bundle.Config, bundle.Workers, credValue
		if hosts == nil || len(hosts) == 0 {
			hosts = bundle.Config.AllowedHosts()
		}
	}
	var observabilityConfig *observability.Config
	var observabilityWorkers []string
	if kind == observability.Kind && obj.Status != statusRevoked {
		bundle, err := observability.Decode(plain)
		if err != nil {
			return appliedEnvelope{}, err
		}
		observabilityConfig, observabilityWorkers, plain = &bundle.Config, bundle.Workers, bundle.Token
		if (hosts == nil || len(hosts) == 0) && bundle.Config.AllowedHost() != "" {
			hosts = []string{bundle.Config.AllowedHost()}
		}
	}
	local, found := matchLocalSecret(st, obj.ResourceID, secretID, placeholder, plain, kind)
	if found {
		// A rename the coordinator has not accepted yet is the metadata twin of
		// an unpublished plaintext edit: at the same content_version the
		// coordinator cannot have seen it, so adopting its env_key below would
		// undo a dashboard edit on the next reconcile pass. An envelope that
		// carries no env_key at all (older coordinator) must likewise not blank
		// a working name. A rename that did reach the coordinator arrives with a
		// bumped version, so it is not mistaken for a local edit.
		envKeyPending := local.EnvKey != "" && local.EnvKey != envKey && obj.ContentVersion == local.ContentVersion
		scopePending := local.ScopePending || (local.PublishedScopeRev != "" && store.SecretScopeRevision(local) != local.PublishedScopeRev)
		if scopePending && obj.ContentVersion == local.ContentVersion {
			// Reconcile pulls before publishing. Preserve a local scope edit until
			// the coordinator has accepted it; an unchanged old envelope is not a
			// new authorization decision. Tombstones still take precedence below.
			if obj.Status != statusRevoked {
				return appliedEnvelope{RowID: local.ID, Kind: kind}, nil
			}
		}
		if obj.Status == statusRevoked {
			// A tombstone is an ordinary version-ordered change: it wins unless
			// the local copy is strictly ahead, which means this envelope is
			// stale.
			if obj.ContentVersion >= local.ContentVersion {
				logVersion("tombstone", local.ID, local.Name, local.ContentVersion, obj.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
				return appliedEnvelope{RowID: local.ID, Kind: kind, Applied: true}, st.RevokeSecret(local.ID, obj.ContentVersion)
			}
			return appliedEnvelope{RowID: local.ID, Kind: kind}, nil
		}
		if obj.ContentVersion < local.ContentVersion {
			// Never roll a newer local copy back.
			logVersion("stale_skip", local.ID, local.Name, local.ContentVersion, obj.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
			return appliedEnvelope{RowID: local.ID, Kind: kind}, nil
		}
		// A version bump with unchanged sealed bytes: revocation and revival
		// move content_version because status changes must stay version-ordered.
		// If this gateway has a pending token/config edit, advance its
		// publication base but keep the edit. Otherwise pull-before-publish
		// silently restores the old token or drops a config-only edit such as
		// a Coolify topology change. Only rebase unchanged upstream content: a
		// genuinely changed bundle and revocation still follow the authoritative
		// version rules.
		if sealedBundleKind(kind) && obj.ContentVersion > local.ContentVersion &&
			local.PublishedHash != "" && hash == local.PublishedHash {
			localPlain, ok := sharePlaintext(st, local)
			if ok && plaintextHash(localPlain) != local.PublishedHash {
				logVersion("rebase_unchanged", local.ID, local.Name, local.ContentVersion, obj.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
				local.ContentVersion = obj.ContentVersion
				return appliedEnvelope{RowID: local.ID, Kind: kind}, st.ReplaceSecret(local)
			}
		}
		// A sealed bundle carries its config inside the sealed plaintext, not in
		// Value (which holds only the credential). A config-only edit therefore
		// leaves Value identical while the bundle bytes change, so the token
		// comparison below would miss it and the pull would overwrite the edit
		// before publishAllSecrets ever sees it. Compare the whole bundle for
		// every sealed kind, not just Git.
		localBundleChanged := false
		if sealedBundleKind(kind) && obj.ContentVersion == local.ContentVersion {
			localPlain, ok := sharePlaintext(st, local)
			localBundleChanged = !ok || plaintextHash(localPlain) != hash
		}
		// A row written before its kind had a sealed bundle holds the bundle
		// JSON in Value with a nil config pointer. That is a stale on-disk
		// format, not an unpublished local edit, so it must not win the
		// same-version race: the coordinator's decoded copy replaces it. The
		// heal pass normally repairs these before a pull, but Pull and a direct
		// sync can run without one, so recognize it here too.
		legacyBundle := false
		if obj.ContentVersion == local.ContentVersion && !local.Revoked {
			_, _, legacyBundle = decodeLegacyBundle(local, kind)
		}
		if obj.ContentVersion == local.ContentVersion && (local.Value != plain || local.Revoked || localBundleChanged) && !legacyBundle {
			// Same version, different bytes: the coordinator has not seen a
			// write at this version, so the local copy is an edit that has not
			// been published yet. Keep it; publishAllSecrets resolves the race.
			logVersion("local_edit_kept", local.ID, local.Name, local.ContentVersion, obj.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
			return appliedEnvelope{RowID: local.ID, Kind: kind}, nil
		}
		// The coordinator's copy is newer, so it is about to replace the local
		// one. If the local row carried an unpublished edit, it is lost here.
		// Say so, and clear a stale publish failure on the row itself: the
		// ReplaceSecret below persists the clear, and after the overwrite there is
		// nothing left to publish, so the flag would otherwise never clear.
		if local.PublishedHash != "" {
			if localPlain, ok := sharePlaintext(st, local); ok && plaintextHash(localPlain) != local.PublishedHash {
				log.Printf("technocore: discard unpublished local edit for %s (%s): coordinator %s v%d is newer than local v%d", local.Name, local.ID, obj.ResourceID, obj.ContentVersion, local.ContentVersion)
				local.PublishFailures = 0
				local.PublishError = ""
			}
		}
		// The coordinator's version is authoritative, so the plaintext and the
		// worker-facing flags come from the envelope either way.
		// Legacy metadata is not an authorization decision. Keep a confirmed
		// local scope while accepting newer credential bytes and tombstones.
		// Versioned scope updates remain authoritative at newer versions.
		preserveScope := scopeVersion != 1 && local.ScopeVersion == 1 && !local.ScopeUnresolved
		local.Value = plain
		if kind == gitaccess.Kind {
			local.Git = gitConfig
			local.Workers = gitWorkers
			// A bundle with no admin token must not erase one this gateway already
			// holds: an empty pull would otherwise drop it everywhere, because the
			// coordinator is authoritative.
			if gitAdminToken != "" || local.AdminValue == "" {
				local.AdminValue = gitAdminToken
			} else {
				log.Printf("technocore: preserved local admin token for %s (%s): coordinator bundle carried none", local.Name, local.ID)
			}
			local.AdminTokenKnown = local.AdminTokenKnown || local.AdminValue != "" || gitAdminTokenSet || gitAdminToken != ""
		}
		if kind == coolify.Kind {
			local.Coolify = coolifyConfig
			local.Workers = coolifyWorkers
		}
		if kind == namecheap.Kind {
			local.Namecheap = namecheapConfig
			local.Workers = namecheapWorkers
		}
		if kind == observability.Kind {
			local.Observability = observabilityConfig
			local.Workers = observabilityWorkers
		}
		if len(hosts) > 0 || len(local.AllowedHosts) == 0 {
			// An envelope with no host list must not erase a binding this
			// gateway already knows: destination binding is now mandatory, and
			// an older coordinator (or a peer that predates it) sends no hosts,
			// so blanking them would silently unbind a working secret.
			local.AllowedHosts = hosts
		}
		if !preserveScope {
			local.GatewayOnly = gatewayOnly
			local.ScopeVersion, local.ScopeUnresolved = scopeVersion, scopeVersion != 1
			local.ScopePending = false
		} else {
			local.ScopePending = true
		}
		if kind != "" {
			// Follow the value: the subtype describes the plaintext. An envelope
			// with no subtype must not erase one learned earlier.
			local.Kind = kind
		}
		if scopePresent && !preserveScope {
			// A present workers key is authoritative for ordinary secrets: it
			// sets or clears scope. A sealed bundle carries its own scope, so
			// metadata is only adopted when the sealed side carries none.
			if !sealedBundleKind(kind) || len(local.Workers) == 0 {
				local.Workers = scopeWorkers
			}
		}
		if local.ID == secretID {
			// Coordinator-owned row: refresh identity metadata too.
			local.Name = obj.Name
			local.Placeholder = placeholder
			if !envKeyPending {
				local.EnvKey = envKey
			}
		}
		// PublishedEnvKey records what the coordinator holds, not what this
		// gateway wants: it is the base the next publish pass diffs EnvKey
		// against to notice a rename the coordinator has not seen yet.
		local.PublishedEnvKey = envKey
		local.Revoked = false
		// Local-origin rows keep their id and placeholder so workers and rules stay valid.
		if local.TechnocoreID == "" {
			local.TechnocoreID = obj.ResourceID
		}
		// Any gateway may publish, so adopt the coordinator's hash: a gateway
		// that received a bundle it did not change must not republish it and
		// bounce content_version back and forth.
		local.PublishedHash = hash
		if !preserveScope {
			local.PublishedScopeRev = store.SecretScopeRevision(local)
		}
		logVersion("pull_authoritative", local.ID, local.Name, local.ContentVersion, obj.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
		local.ContentVersion = obj.ContentVersion
		if err := st.ReplaceSecret(local); err != nil {
			return appliedEnvelope{}, err
		}
		if err := st.SyncRulesForSecret(local); err != nil {
			return appliedEnvelope{RowID: local.ID, Kind: kind, Plain: plain, Applied: true}, err
		}
		return appliedEnvelope{RowID: local.ID, Kind: kind, Plain: plain, Applied: true}, nil
	}

	rec := store.SecretRec{
		ScopeVersion: scopeVersion, ScopeUnresolved: scopeVersion != 1,
		ID:              secretID,
		Git:             gitConfig,
		Coolify:         coolifyConfig,
		Namecheap:       namecheapConfig,
		Brevo:           brevoConfig,
		Umami:           umamiConfig,
		Zoho:            zohoConfig,
		Observability:   observabilityConfig,
		Workers:         gitWorkers,
		Name:            obj.Name,
		Kind:            kind,
		Placeholder:     placeholder,
		Value:           plain,
		AdminValue:      gitAdminToken,
		AdminTokenKnown: gitAdminTokenSet || gitAdminToken != "",
		EnvKey:          envKey,
		// The envelope is the coordinator's state, so its env_key is already
		// confirmed: no publish is owed for this row.
		PublishedEnvKey: envKey,
		AllowedHosts:    hosts,
		GatewayOnly:     gatewayOnly,
		CreatedAt:       time.Now().UTC(),
		TechnocoreID:    obj.ResourceID,
		PublishedHash:   hash,
		ContentVersion:  obj.ContentVersion,
	}
	if scopePresent && (!sealedBundleKind(kind) || len(gitWorkers) == 0 && len(coolifyWorkers) == 0 && len(namecheapWorkers) == 0 && len(brevoWorkers) == 0 && len(umamiWorkers) == 0 && len(zohoWorkers) == 0 && len(observabilityWorkers) == 0) {
		// Metadata scope for ordinary secrets; fallback for sealed bundles
		// whose config predates worker scoping.
		rec.Workers = scopeWorkers
	}
	if kind == coolify.Kind && len(coolifyWorkers) > 0 {
		rec.Workers = coolifyWorkers
	}
	if kind == namecheap.Kind && len(namecheapWorkers) > 0 {
		rec.Workers = namecheapWorkers
	}
	if kind == brevo.Kind && len(brevoWorkers) > 0 {
		rec.Workers = brevoWorkers
	}
	if kind == umami.Kind && len(umamiWorkers) > 0 {
		rec.Workers = umamiWorkers
	}
	if kind == zohomail.Kind && len(zohoWorkers) > 0 {
		rec.Workers = zohoWorkers
	}
	if kind == observability.Kind && len(observabilityWorkers) > 0 {
		rec.Workers = observabilityWorkers
	}
	rec.PublishedScopeRev = store.SecretScopeRevision(rec)
	if obj.Status == statusRevoked {
		rec.Value = ""
		rec.AdminValue = ""
		rec.Revoked = true
	}
	if err := st.AddSecret(rec); err != nil {
		return appliedEnvelope{}, err
	}
	logVersion("pull_new", rec.ID, rec.Name, 0, rec.ContentVersion, fmt.Sprintf("coordinator=%s", obj.ResourceID))
	if err := st.SyncRulesForSecret(rec); err != nil {
		return appliedEnvelope{RowID: rec.ID, Kind: kind, Plain: plain, Applied: true}, err
	}
	return appliedEnvelope{RowID: rec.ID, Kind: kind, Plain: plain, Applied: true}, nil
}

// matchLocalSecret finds a vault row that is the same coordinator secret:
// stamped resource id, synced tc_ id, placeholder, or identical plaintext.
// Matching by value is what stops independently minted piso_ suffixes from
// becoming a second local row after inbound sync.
func matchLocalSecret(st *store.Store, resourceID, secretID, placeholder, plain, kind string) (store.SecretRec, bool) {
	if rec, ok := st.SecretByTechnocoreID(resourceID); ok {
		return rec, true
	}
	if rec, ok := st.SecretByID(secretID); ok {
		return rec, true
	}
	if placeholder != "" {
		if rec, ok := st.SecretByPlaceholder(placeholder); ok {
			return rec, true
		}
	}
	// A sealed bundle's credential is not its identity: two coordinator
	// resources can share a token while carrying different connection configs.
	// Matching by the token would collapse them onto one row and let a stale
	// one overwrite a newer config. Only non-sealed secrets match by value.
	if sealedBundleKind(kind) || plain == "" {
		return store.SecretRec{}, false
	}
	for _, rec := range st.Secrets() {
		if rec.Value == plain {
			return rec, true
		}
	}
	return store.SecretRec{}, false
}

func stringSlice(v any) []string {
	switch t := v.(type) {
	case []string:
		return t
	case []any:
		out := make([]string, 0, len(t))
		for _, item := range t {
			s, _ := item.(string)
			if s != "" {
				out = append(out, s)
			}
		}
		return out
	}
	return nil
}

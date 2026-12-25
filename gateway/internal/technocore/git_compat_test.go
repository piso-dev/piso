package technocore

import (
	"encoding/json"
	"testing"

	"piso/gateway/internal/gitaccess"
	tc "piso/internal/technocore"
)

// Matches the bundle encoder shipped before repository-creation proposals.
// A rolling upgrade must not continually add/remove a default-false field.
func legacyGitBundle(t *testing.T, token string) string {
	t.Helper()
	type config struct {
		Provider  string            `json:"provider"`
		TokenType string            `json:"tokenType"`
		BaseURL   string            `json:"baseURL"`
		Hints     map[string]string `json:"hints"`
	}
	b, err := json.Marshal(struct {
		Version int      `json:"version"`
		Config  config   `json:"config"`
		Token   string   `json:"token"`
		Workers []string `json:"workers,omitempty"`
	}{1, config{"gitea", "user", "https://git.example.test", map[string]string{"read": "allowed"}}, token, []string{"demo"}})
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestGitDefaultPolicyDoesNotChangeLegacyBundleHash(t *testing.T) {
	legacy := legacyGitBundle(t, "test-token")
	decoded, err := gitaccess.Decode(legacy)
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := gitaccess.Encode(decoded.Config, decoded.Token, decoded.AdminToken, decoded.Workers)
	if err != nil {
		t.Fatal(err)
	}
	if encoded != legacy {
		t.Fatal("default-off repo policy changes unchanged legacy bundle bytes, causing mixed-version republish churn")
	}
	decoded.Config.AllowRepoCreationWithoutApproval = true
	enabled, err := gitaccess.Encode(decoded.Config, decoded.Token, decoded.AdminToken, decoded.Workers)
	if err != nil {
		t.Fatal(err)
	}
	round, err := gitaccess.Decode(enabled)
	if err != nil || !round.Config.AllowRepoCreationWithoutApproval {
		t.Fatal("explicit enabled policy lost")
	}
	if enabled == legacy {
		t.Fatal("enabled policy must change bundle hash")
	}
}

func TestGitLegacySnapshotRemainsCleanAcrossPullsAndRotation(t *testing.T) {
	st := testStore(t)
	id, err := tc.Generate("https://server.invalid", "peer")
	if err != nil {
		t.Fatal(err)
	}
	incoming := legacyGitBundle(t, "old-test-token")
	var row string
	for version := 1; version <= 5; version++ {
		obj := testEnvelope(t, id, "git-resource", "Git", "piso_git_compat", incoming)
		obj.Metadata["kind"] = gitaccess.Kind
		obj.Metadata["envKey"] = "TEA_TOKEN"
		obj.ContentVersion = version
		row, err = applyEnvelope(st, id, obj)
		if err != nil {
			t.Fatal(err)
		}
		received, ok := st.SecretByID(row)
		if !ok {
			t.Fatal("missing imported connection")
		}
		outbound, ok := sharePlaintext(st, received)
		if !ok {
			t.Fatal("cannot encode received connection")
		}
		if plaintextHash(outbound) != received.PublishedHash {
			t.Fatalf("cycle %d: receiving unchanged legacy content invents a local edit", version)
		}
		if received.Value != "old-test-token" {
			t.Fatal("token changed without edit")
		}
		// The legacy peer re-encodes the same token; bytes must stay stable.
		if outbound != incoming {
			t.Fatal("legacy/current encoders disagree")
		}
	}
	rec, _ := st.SecretByID(row)
	rec.Value = "replacement-test-token"
	if err := st.ReplaceSecret(rec); err != nil {
		t.Fatal(err)
	}
	updated, _ := sharePlaintext(st, rec)
	if updated != legacyGitBundle(t, "replacement-test-token") {
		t.Fatal("rotated bundle is incompatible with legacy encoder")
	}
	// Remote receipt of the actual replacement must converge too.
	peer := testStore(t)
	obj := testEnvelope(t, id, "git-resource", "Git", "piso_git_compat", updated)
	obj.Metadata["kind"] = gitaccess.Kind
	obj.ContentVersion = 6
	peerID, err := applyEnvelope(peer, id, obj)
	if err != nil {
		t.Fatal(err)
	}
	received, _ := peer.SecretByID(peerID)
	if received.Value != "replacement-test-token" {
		t.Fatal("replacement not received")
	}
	again, _ := sharePlaintext(peer, received)
	if plaintextHash(again) != received.PublishedHash {
		t.Fatal("rotation invented a new local edit")
	}
}

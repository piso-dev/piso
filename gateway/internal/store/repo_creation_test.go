package store

import (
	"context"
	"encoding/json"
	"path/filepath"
	"testing"

	"piso/gateway/internal/gitaccess"
)

// A plan-authored git/create_repo step has no ProposeRepoCreation call to pin
// the connection destination, so the authoring hook must do it. Without this
// the step validates and submits, then fails at run time in Revalidate as a
// changed destination.
func gitPlanStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := (gitaccess.Config{Provider: "gitea", BaseURL: "https://git.test"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "git1", Kind: gitaccess.Kind, Git: &cfg, Value: "real-token",
		Workers: []string{"demo"}, AllowedHosts: []string{"git.test"},
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestGitRepoPlanStepPinsDestination(t *testing.T) {
	st := gitPlanStore(t)
	// The worker authors only the creation fields. It cannot know the host.
	authored := json.RawMessage(`{"creation":{"owner":"complex","ownerType":"user","name":"rubix","visibility":"private"}}`)

	secret, ok := st.SecretByID("git1")
	if !ok {
		t.Fatal("git connection missing")
	}
	// Before expansion the destination is empty, so Revalidate would refuse the
	// step at run time. This is the bug the authoring hook fixes.
	unpinned := ExternalActionRec{Provider: ProviderGit, Action: ActionCreateRepo, ConnectionID: "git1", Target: authored}
	if err := (gitRepoProvider{}).Revalidate(secret, unpinned, true); err == nil {
		t.Fatal("an unpinned destination was accepted")
	}

	out, err := st.ExpandPlanStepTarget(context.Background(), nil, ProviderGit, ActionCreateRepo, "git1", authored)
	if err != nil {
		t.Fatalf("expand: %v", err)
	}
	var tgt repoCreationTarget
	if err := json.Unmarshal(out, &tgt); err != nil {
		t.Fatal(err)
	}
	if tgt.HostProvider != "gitea" || tgt.BaseURL != "https://git.test" || tgt.TokenType != "user" {
		t.Fatalf("destination not pinned: %s", out)
	}
	if err := (gitRepoProvider{}).Validate(out); err != nil {
		t.Fatalf("the expanded step is refused: %v", err)
	}
	pinned := ExternalActionRec{Provider: ProviderGit, Action: ActionCreateRepo, ConnectionID: "git1", Target: out}
	if err := (gitRepoProvider{}).Revalidate(secret, pinned, true); err != nil {
		t.Fatalf("Revalidate refused the pinned step: %v", err)
	}
}

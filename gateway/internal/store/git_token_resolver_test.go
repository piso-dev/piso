package store

import (
	"path/filepath"
	"testing"

	"piso/gateway/internal/gitaccess"
)

func gitTokenStore(t *testing.T) *Store {
	t.Helper()
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	cfg, _, err := (gitaccess.Config{Provider: "gitea", BaseURL: "https://git.example.com"}).Normalize()
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "git-1", Kind: gitaccess.Kind, Git: &cfg, Value: "gitea-token",
		Workers: []string{"demo"}, GatewayOnly: true,
	}); err != nil {
		t.Fatal(err)
	}
	return st
}

// The resolver is the credential guard: it accepts only a git connection whose
// host covers the repository and which is in the action worker's scope.
func TestResolveGitTokenChecksKindHostAndScope(t *testing.T) {
	st := gitTokenStore(t)
	if tok, ok := st.ResolveGitToken("demo", "git-1", "https://git.example.com/ns23-dev/v1-mono.git"); !ok || tok != "gitea-token" {
		t.Fatalf("expected the token, got %q %v", tok, ok)
	}
	if _, ok := st.ResolveGitToken("demo", "git-1", "https://other.example.com/x.git"); ok {
		t.Fatal("a foreign host resolved")
	}
	if _, ok := st.ResolveGitToken("other", "git-1", "https://git.example.com/x.git"); ok {
		t.Fatal("an out-of-scope worker resolved")
	}
	if _, ok := st.ResolveGitToken("demo", "missing", "https://git.example.com/x.git"); ok {
		t.Fatal("a missing connection resolved")
	}
}

// A non-git credential must never be resolved as a git token, even when the
// worker can see it.
func TestResolveGitTokenRejectsNonGitConnection(t *testing.T) {
	st := planStore(t) // holds coolify connection "conn"
	if _, ok := st.ResolveGitToken("demo", "conn", "https://coolify.example.com/x.git"); ok {
		t.Fatal("a Coolify connection resolved as a git token")
	}
}

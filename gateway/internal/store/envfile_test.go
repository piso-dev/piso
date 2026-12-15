package store

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piso/gateway/internal/gitaccess"
)

func TestRenderPlaceholdersEnvOmitsValues(t *testing.T) {
	body := RenderPlaceholdersEnv([]SecretRec{
		{EnvKey: "ANTHROPIC_API_KEY", Placeholder: "piso_anthropic_abc", Value: "sk-SUPER-SECRET"},
		{EnvKey: "OPENAI_API_KEY", Placeholder: "piso_openai_xyz", Value: "sk-also-secret"},
		{Name: "no-env", Placeholder: "piso_x", Value: "leak-me"},
		{EnvKey: "9BAD", Placeholder: "piso_bad", Value: "nope"},
	})
	if strings.Contains(body, "sk-") || strings.Contains(body, "SECRET") || strings.Contains(body, "leak") {
		t.Fatalf("value leaked into env file:\n%s", body)
	}
	if !strings.Contains(body, "ANTHROPIC_API_KEY=piso_anthropic_abc") {
		t.Fatalf("missing anthropic line:\n%s", body)
	}
	if !strings.Contains(body, "OPENAI_API_KEY=piso_openai_xyz") {
		t.Fatalf("missing openai line:\n%s", body)
	}
	if strings.Contains(body, "9BAD") {
		t.Fatal("invalid env key should be skipped")
	}
}

// A cloud ship has no gateway on its host to write the env file, so the worker
// API hands it the same bytes a colocated worker reads off disk: the Git
// connection list has to be in there, or HTTPS clones still fail, and no real
// value may be.
func TestWorkerPlaceholdersEnvServesTheWrittenFile(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(filepath.Join(WorkersDir(state), "demo"), 0o700); err != nil {
		t.Fatal(err)
	}
	st, err := New(state, filepath.Join(dir, "log.jsonl"), filepath.Join(dir, "patterns.json"),
		filepath.Join(dir, "activities.db"), 20)
	if err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "sec_git", Name: "Git", Kind: gitaccess.Kind, EnvKey: "TEA_TOKEN",
		Placeholder: "piso_git_one", Value: "real-git-token",
		Git: &gitaccess.Config{Provider: "gitea", BaseURL: "https://git.example.test", TokenType: "user"},
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddSecret(SecretRec{
		ID: "sec_other", Name: "Other", EnvKey: "OTHER_TOKEN",
		Placeholder: "piso_other", Value: "real-other", Workers: []string{"someone-else"},
	}); err != nil {
		t.Fatal(err)
	}
	// writeWorkerEnvsLocked is the authoritative writer; the served body has to
	// be byte-identical to what it leaves on disk, or a ship drifts from a
	// colocated worker.
	if err := st.writeWorkerEnvsLocked(); err != nil {
		t.Fatal(err)
	}
	onDisk, err := os.ReadFile(WorkerPlaceholdersEnvPath(state, "demo"))
	if err != nil {
		t.Fatal(err)
	}
	body := st.WorkerPlaceholdersEnv("demo")
	if body != string(onDisk) {
		t.Fatalf("served %q, on disk %q", body, onDisk)
	}
	if strings.Contains(body, "real-") {
		t.Fatalf("a real value reached the served env:\n%s", body)
	}
	if !strings.Contains(body, "TEA_TOKEN=piso_git_one") {
		t.Fatalf("the worker's own placeholder is missing:\n%s", body)
	}
	if strings.Contains(body, "OTHER_TOKEN") {
		t.Fatalf("another worker's secret was served:\n%s", body)
	}
	if !strings.Contains(body, "PISO_GIT_CONNECTIONS=") {
		t.Fatalf("Git connections missing; HTTPS clones would still fail:\n%s", body)
	}
}

func TestWritePlaceholdersEnv(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	if err := WritePlaceholdersEnv(state, []SecretRec{
		{EnvKey: "FOO_KEY", Placeholder: "piso_foo_1", Value: "real-must-not-appear"},
	}); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, PlaceholdersEnvName))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(b), "real-must-not-appear") {
		t.Fatal("value written to disk")
	}
	if !strings.Contains(string(b), "FOO_KEY=piso_foo_1") {
		t.Fatalf("got %s", b)
	}
}

func TestSecretVisibleToWorker(t *testing.T) {
	st, err := New(filepath.Join(t.TempDir(), "state.json"), "", "", "", 100)
	if err != nil {
		t.Fatal(err)
	}
	all := SecretRec{EnvKey: "A_KEY", Placeholder: "piso_a"}
	if !st.SecretVisibleToWorker(all, "proj-a") || !st.SecretVisibleToWorker(all, "proj-b") {
		t.Fatal("empty workers should be visible to all")
	}
	star := SecretRec{EnvKey: "A_KEY", Placeholder: "piso_a", Workers: []string{"*"}}
	if !st.SecretVisibleToWorker(star, "proj-b") {
		t.Fatal("* should be visible to all")
	}
	scoped := SecretRec{EnvKey: "A_KEY", Placeholder: "piso_a", Workers: []string{"proj-a"}}
	if !st.SecretVisibleToWorker(scoped, "proj-a") || st.SecretVisibleToWorker(scoped, "proj-b") {
		t.Fatal("scoped visibility")
	}
	if st.SecretVisibleToWorker(SecretRec{Placeholder: "piso_a"}, "proj-a") {
		t.Fatal("missing env key should be hidden")
	}
}

func TestWriteAllWorkerEnvsFiltersScope(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, "state.json")
	if err := os.MkdirAll(filepath.Join(dir, "workers", "alpha"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(dir, "workers", "beta"), 0o700); err != nil {
		t.Fatal(err)
	}
	secrets := []SecretRec{
		{EnvKey: "SHARED_KEY", Placeholder: "piso_shared", Value: "REAL-SHARED"},
		{EnvKey: "ALPHA_ONLY", Placeholder: "piso_alpha", Value: "REAL-ALPHA", Workers: []string{"alpha"}},
	}
	if err := WriteAllWorkerEnvs(state, secrets); err != nil {
		t.Fatal(err)
	}
	a, err := os.ReadFile(filepath.Join(dir, "workers", "alpha", PlaceholdersEnvName))
	if err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(dir, "workers", "beta", PlaceholdersEnvName))
	if err != nil {
		t.Fatal(err)
	}
	as, bs := string(a), string(b)
	if strings.Contains(as, "REAL") || strings.Contains(bs, "REAL") {
		t.Fatal("value leaked")
	}
	if !strings.Contains(as, "SHARED_KEY=piso_shared") || !strings.Contains(as, "ALPHA_ONLY=piso_alpha") {
		t.Fatalf("alpha file: %s", as)
	}
	if !strings.Contains(bs, "SHARED_KEY=piso_shared") {
		t.Fatalf("beta missing shared: %s", bs)
	}
	if strings.Contains(bs, "ALPHA_ONLY") {
		t.Fatalf("beta should not see alpha-only: %s", bs)
	}
}

func TestDeriveEnvKey(t *testing.T) {
	if got := DeriveEnvKey("anthropic"); got != "ANTHROPIC" {
		t.Fatalf("basic: %q", got)
	}
	if got := DeriveEnvKey("CLD2 SSH"); got != "CLD2_SSH" {
		t.Fatalf("spaces: %q", got)
	}
	if got := DeriveEnvKey("my-key-1"); got != "MY_KEY_1" {
		t.Fatalf("dash: %q", got)
	}
	if got := DeriveEnvKey("not_"); got != "NOT" {
		t.Fatalf("edge trim: %q", got)
	}
	if got := DeriveEnvKey("`` ``"); got != "" {
		t.Fatalf("all-symbols should be empty: %q", got)
	}
	if got := DeriveEnvKey("1abc"); got != "_1ABC" {
		t.Fatalf("leading digit: %q", got)
	}
	if !ValidEnvKey(DeriveEnvKey("CLD2 SSH")) {
		t.Fatal("derived key must be valid")
	}
}

func TestValidEnvKey(t *testing.T) {
	if !ValidEnvKey("ANTHROPIC_API_KEY") || !ValidEnvKey("_X") {
		t.Fatal("expected valid")
	}
	if ValidEnvKey("") || ValidEnvKey("1A") || ValidEnvKey("A-B") || ValidEnvKey("A B") {
		t.Fatal("expected invalid")
	}
}

// A worker can receive the same environment key at several scopes. The most
// specific grant must win, so a group secret overrides a global one and a
// direct grant overrides both.
func TestRenderPlaceholdersEnvPrecedence(t *testing.T) {
	global := SecretRec{ID: "gl", EnvKey: "API_KEY", Placeholder: "piso_global", Value: "v"}
	group := SecretRec{ID: "gr", EnvKey: "API_KEY", Placeholder: "piso_group", Value: "v", GroupID: "grp"}
	direct := SecretRec{ID: "dr", EnvKey: "API_KEY", Placeholder: "piso_direct", Value: "v", Workers: []string{"alpha"}}

	got := renderForWorker([]SecretRec{global, group, direct}, "alpha", nil, "grp")
	if !strings.Contains(got, "API_KEY=piso_direct") || strings.Contains(got, "piso_group") || strings.Contains(got, "piso_global") {
		t.Fatalf("direct grant should win:\n%s", got)
	}

	got = renderForWorker([]SecretRec{global, group}, "beta", nil, "grp")
	if !strings.Contains(got, "API_KEY=piso_group") || strings.Contains(got, "piso_global") {
		t.Fatalf("group should override global:\n%s", got)
	}

	// Shadowing is per worker: a non-member still gets the global grant.
	got = renderForWorker([]SecretRec{global, group}, "gamma", nil, "")
	if !strings.Contains(got, "API_KEY=piso_global") {
		t.Fatalf("non-member should keep the global grant:\n%s", got)
	}

	// A different key is not shadowed by another key's precedence.
	other := SecretRec{ID: "ot", EnvKey: "OTHER_KEY", Placeholder: "piso_other", Value: "v"}
	got = renderForWorker([]SecretRec{global, group, other}, "gamma", nil, "")
	if !strings.Contains(got, "API_KEY=piso_global") || !strings.Contains(got, "OTHER_KEY=piso_other") {
		t.Fatalf("distinct keys must both appear:\n%s", got)
	}
}

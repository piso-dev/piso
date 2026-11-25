package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWorkspacePatternsConfirmationAndSafeOutput(t *testing.T) {
	t.Setenv("PISO_DATA", t.TempDir()) // No vault or custom patterns required.
	root := t.TempDir()
	key := "ghp_" + strings.Repeat("a", 36)
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("unmatched-sensitive-context\nTOKEN="+key), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{"", "\n", "n\n", "no\n", "maybe\n", "y\n", "YES\n"} {
		t.Run(strings.ReplaceAll(input, "\n", "newline"), func(t *testing.T) {
			var out bytes.Buffer
			err := checkWorkspacePatterns(&out, strings.NewReader(input), root)
			allow := input == "y\n" || input == "YES\n"
			if (err == nil) != allow {
				t.Fatalf("input %q: %v", input, err)
			}
			for _, want := range []string{`".env":2:7`, `pattern "github-pat"`, "[y/N]"} {
				if !strings.Contains(out.String(), want) {
					t.Fatalf("missing %q: %s", want, &out)
				}
			}
			for _, forbidden := range []string{key, key[:12], "unmatched-sensitive-context", "TOKEN="} {
				if strings.Contains(out.String(), forbidden) {
					t.Fatal("source text leaked")
				}
			}
		})
	}
}

func TestWorkspacePatternsOverridesAndCleanSummary(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	config := `[{"id":"custom","regex":"CUSTOM_[a-z]+","enabled":true}]`
	if err := os.WriteFile(filepath.Join(data, "patterns.json"), []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("CUSTOM_sensitive"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := checkWorkspacePatterns(&out, strings.NewReader("n\n"), root); err == nil {
		t.Fatal("custom match passed")
	}
	if !strings.Contains(out.String(), `pattern "custom"`) || strings.Contains(out.String(), "CUSTOM_") {
		t.Fatal("unsafe or missing custom report")
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("ordinary text"), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := checkWorkspacePatterns(&out, strings.NewReader(""), root); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "no credential-like patterns found") || strings.Contains(out.String(), "[y/N]") {
		t.Fatalf("clean output: %s", &out)
	}
}

func TestWorkspacePreflightCannotWaiveVaultSecrets(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	value := "known-vault-value"
	writeVault(t, data, map[string]string{"s": value})
	if err := os.WriteFile(filepath.Join(root, "f"), []byte(value), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := checkWorkspacePreflight(&out, strings.NewReader("yes\n"), root); err == nil {
		t.Fatal("confirmation waived vault secret")
	}
	if strings.Contains(out.String(), "[y/N]") || strings.Contains(out.String(), value) {
		t.Fatal("vault check offered bypass or leaked a value")
	}
}

// writeOnRead simulates a file change while the user reviews the prompt.
type writeOnRead struct {
	t     *testing.T
	path  string
	value string
}

func (r writeOnRead) Read(p []byte) (int, error) {
	if err := os.WriteFile(r.path, []byte(r.value), 0600); err != nil {
		r.t.Fatal(err)
	}
	return copy(p, "yes\n"), nil
}

func TestWorkspacePreflightRechecksVaultAfterConsent(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	value := "known-vault-value"
	writeVault(t, data, map[string]string{"s": value})
	path := filepath.Join(root, ".env")
	if err := os.WriteFile(path, []byte("-----BEGIN PRIVATE KEY-----"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := checkWorkspacePreflight(&out, writeOnRead{t, path, value}, root); err == nil {
		t.Fatal("file changed to vault secret during confirmation passed")
	}
	if !strings.Contains(out.String(), "[y/N]") || strings.Contains(out.String(), value) {
		t.Fatal("missing prompt or leaked value")
	}
}

func TestWorkspacePatternsCustomFilenames(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "app.private"), []byte("-----BEGIN PRIVATE KEY-----"), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := checkWorkspacePatterns(&out, strings.NewReader(""), root); err != nil {
		t.Fatal(err)
	}
	file := filepath.Join(data, "secret-scan-filenames.json")
	if err := os.WriteFile(file, []byte(`["*.private"]`), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	if err := checkWorkspacePatterns(&out, strings.NewReader("no\n"), root); err == nil {
		t.Fatal("custom filename match passed")
	}
	if !strings.Contains(out.String(), `"app.private":1:1`) {
		t.Fatal("custom filename not reported")
	}
	if err := os.WriteFile(file, []byte(`["sensitive-source["]`), 0600); err != nil {
		t.Fatal(err)
	}
	out.Reset()
	err := checkWorkspacePatterns(&out, strings.NewReader("yes\n"), root)
	if err == nil || strings.Contains(err.Error()+out.String(), "sensitive-source") {
		t.Fatal("invalid filename library passed or leaked")
	}
}

func TestWorkspacePatternsBadLibraryFailsWithoutLeaking(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	if err := os.WriteFile(filepath.Join(data, "patterns.json"), []byte(`[{"id":"custom","regex":"sensitive-source[","enabled":true}]`), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	err := checkWorkspacePatterns(&out, strings.NewReader("yes\n"), t.TempDir())
	if err == nil {
		t.Fatal("invalid library passed")
	}
	if strings.Contains(err.Error()+out.String(), "sensitive-source") {
		t.Fatal("invalid regex leaked")
	}
}

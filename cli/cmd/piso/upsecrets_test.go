package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"piso/internal/secretscan"
)

// vaultStatePath is exercised implicitly through checkWorkspaceSecrets.
func writeVault(t *testing.T, dir string, secrets map[string]string) {
	t.Helper()
	type rec struct {
		ID      string `json:"id"`
		Value   string `json:"value"`
		Revoked bool   `json:"revoked,omitempty"`
	}
	recs := []rec{}
	i := 0
	for id, value := range secrets {
		recs = append(recs, rec{ID: id, Value: value})
		i++
		_ = i
	}
	raw, err := json.Marshal(map[string]any{"secrets": recs})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "state.json"), raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestWorkspaceCheckScansLocalVaultOnly(t *testing.T) {
	data := t.TempDir()
	writeVault(t, data, map[string]string{"s": "known-vault-value", "gone": ""})
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=unregistered\nTOKEN=piso_example"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := checkWorkspaceSecrets(&out, root); err != nil {
		t.Fatalf("non-vault content refused: %v", err)
	}
	if out.Len() != 0 {
		t.Fatalf("clean scan not silent: %q", out.String())
	}
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte("KEY=known-vault-value"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := checkWorkspaceSecrets(&out, root); err == nil {
		t.Fatal("vault match passed")
	}
	if !strings.Contains(out.String(), ".env") || strings.Contains(out.String(), "known-vault-value") {
		t.Fatalf("report must name paths, not values: %q", out.String())
	}
}

func TestWorkspaceCheckFailsClosedOnCorruptVault(t *testing.T) {
	data := t.TempDir()
	if err := os.WriteFile(filepath.Join(data, "state.json"), []byte("{broken"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PISO_DATA", data)
	if err := checkWorkspaceSecrets(&bytes.Buffer{}, t.TempDir()); err == nil {
		t.Fatal("corrupt vault passed")
	}
}

func TestWorkspaceCheckVaultChangeDetected(t *testing.T) {
	data := t.TempDir()
	writeVault(t, data, map[string]string{"s": "first"})
	t.Setenv("PISO_DATA", data)
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "f"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	// Rewrite the vault between the two reads; the compare must notice.
	if err := os.WriteFile(filepath.Join(data, "state.json"), []byte(`{"secrets":[{"id":"s","value":"second"}]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	// VaultValues itself is re-run by checkWorkspaceSecrets; simulate a race
	// by checking SameVault directly.
	if secretscan.SameVault([]string{"first"}, []string{"second"}) {
		t.Fatal("vault change not detected")
	}
}

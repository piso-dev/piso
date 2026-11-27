package main

import (
	"errors"
	"fmt"
	"io"

	"piso/cli/internal/pisoconfig"
	"piso/internal/secretscan"
)

// vaultStatePath is the gateway's state.json on this host: the same file the
// gateway reads, resolved the same way. Reading it needs no gateway process;
// it is host-only storage by design.
func vaultStatePath() (string, error) {
	dataDir, err := pisoconfig.DataDir()
	if err != nil {
		return "", err
	}
	return dataDir + "/state.json", nil
}

// checkWorkspaceSecrets scans the workspace for exact vault values before a
// worker is created or recreated. The host holds both sides of this
// comparison — the vault file and the project tree — so the scan runs
// entirely on the host: no workspace contents are sent anywhere, and secret
// values never reach a worker, a log line, or the model.
func checkWorkspaceSecrets(w io.Writer, dir string) error {
	statePath, err := vaultStatePath()
	if err != nil {
		return fmt.Errorf("workspace vault check failed: locate vault: %w", err)
	}
	values, err := secretscan.VaultValues(statePath)
	if err != nil {
		return fmt.Errorf("workspace vault check failed: %w", err)
	}
	before := values
	paths, err := secretscan.Scan(dir, values)
	if err != nil {
		return fmt.Errorf("workspace vault check failed: %w", err)
	}
	after, err := secretscan.VaultValues(statePath)
	if err != nil {
		return fmt.Errorf("workspace vault check failed: re-read vault: %w", err)
	}
	if !secretscan.SameVault(before, after) {
		return errors.New("vault changed during workspace check; retry")
	}
	if len(paths) == 0 {
		return nil
	}
	fmt.Fprintln(w, "piso: refusing worker startup: exact vault values found in workspace files:")
	for _, path := range paths {
		fmt.Fprintf(w, "  %q\n", path)
	}
	fmt.Fprintln(w, "Remove the plaintext values from these files or replace them with gateway placeholders, then retry.")
	return errors.New("workspace contains vault secrets")
}

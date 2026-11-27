package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"

	"piso/cli/internal/pisoconfig"
	"piso/internal/patterns"
	"piso/internal/secretscan"
)

// checkWorkspacePreflight gates local piso up before worker creation. Pattern
// consent must never waive the exact-vault check, including changes while the
// user was reviewing findings.
func checkWorkspacePreflight(w io.Writer, in io.Reader, dir string) error {
	if err := checkWorkspaceSecrets(w, dir); err != nil {
		return err
	}
	if err := checkWorkspacePatterns(w, in, dir); err != nil {
		return err
	}
	return checkWorkspaceSecrets(w, dir)
}

// checkWorkspacePatterns is advisory, unlike the exact-vault check. Explicit
// consent is required for this startup only; EOF and empty input decline.
func checkWorkspacePatterns(w io.Writer, in io.Reader, dir string) error {
	dataDir, err := pisoconfig.DataDir()
	if err != nil {
		return fmt.Errorf("workspace pattern check failed: locate library: %w", err)
	}
	library, err := patterns.Load(filepath.Join(dataDir, "patterns.json"))
	if err != nil {
		// A malformed custom library can contain credentials in its regex or
		// JSON error. Do not echo parser errors or pattern expressions.
		return errors.New("workspace pattern check failed: cannot load credential pattern library")
	}
	filenames, err := secretscan.LoadFilenames(filepath.Join(dataDir, "secret-scan-filenames.json"))
	if err != nil {
		return errors.New("workspace pattern check failed: cannot load filename library")
	}
	fmt.Fprintln(w, "piso: checking filename-selected workspace files for credential-like patterns...")
	findings, err := secretscan.ScanPatternsWithFilenames(dir, library, filenames)
	if err != nil {
		return fmt.Errorf("workspace pattern check failed: %w", err)
	}
	if len(findings) == 0 {
		fmt.Fprintln(w, "piso: no credential-like patterns found in filename-selected files (other filenames were not checked; not a guarantee that files contain no secrets).")
		return nil
	}
	fmt.Fprintf(w, "piso: found %d credential-like pattern matches (values and source text omitted):\n", len(findings))
	for _, f := range findings {
		fmt.Fprintf(w, "  %q:%d:%d  pattern %q\n", f.Path, f.Line, f.Column, f.PatternID)
	}
	fmt.Fprintln(w, "Locations use one-based lines and byte columns. Overlapping patterns can report the same location.")
	fmt.Fprintln(w, "These may be fixtures or false positives. Continuing exposes these files to the worker; gateway credential checks remain enforced.")
	fmt.Fprint(w, "Continue worker startup anyway? [y/N]: ")
	sc := bufio.NewScanner(in)
	if sc.Scan() && sc.Err() == nil {
		switch strings.ToLower(strings.TrimSpace(sc.Text())) {
		case "y", "yes":
			fmt.Fprintln(w, "piso: continuing with credential-pattern findings for this startup.")
			return nil
		}
	}
	return errors.New("worker startup cancelled: workspace contains credential-like patterns")
}

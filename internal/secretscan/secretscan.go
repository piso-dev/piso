// Package secretscan checks workspace files for exact vault values on the
// host. The vault file lives on the same host as the CLI (mode 0600, written
// atomically by the gateway), so the trusted CLI reads it into memory, scans
// the project tree locally, and reports matching paths only. Values never
// reach a worker, a log line, or an LLM.
package secretscan

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
)

// chunkBytes bounds how much of one file is held in memory at a time. It only
// bounds memory: matching is exact over chunk+overlap windows, so any secret
// no longer than the window is found wherever it sits in the file.
const chunkBytes = 1 << 20

// VaultValues reads the gateway's state.json once and returns every live,
// non-empty secret value, sorted. A missing file is an unused vault. A corrupt
// file is an error: the caller must not scan against nothing.
func VaultValues(statePath string) ([]string, error) {
	data, err := os.ReadFile(statePath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("read vault %s: %w", statePath, err)
	}
	var state struct {
		Secrets []struct {
			Value   string `json:"value"`
			Revoked bool   `json:"revoked"`
		} `json:"secrets"`
	}
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("parse vault %s: %w", statePath, err)
	}
	values := make([]string, 0, len(state.Secrets))
	for _, rec := range state.Secrets {
		if rec.Value != "" && !rec.Revoked {
			values = append(values, rec.Value)
		}
	}
	sort.Strings(values)
	return values, nil
}

// SameVault reports whether two vault snapshots hold identical values.
func SameVault(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

// Scan reports the project-relative paths of files whose bytes contain any of
// values as an exact substring. Every regular file is checked — hidden,
// gitignored, dependency, binary, and large files alike; there are no filename
// rules, regexes, or exemptions. Unreadable paths and non-regular files are
// errors, never silent passes. A dangling symlink is skipped: it cannot be
// opened through, so it cannot hide a value. A symlink leaving the tree is
// followed rather than failed: its name lives inside the tree, so a regular
// target is scanned and reported under the link's path, while a target
// without file bytes (a device, directory, or socket) is skipped. A symlink
// loop still fails closed.
func Scan(root string, values []string) ([]string, error) {
	if len(values) == 0 {
		return nil, nil
	}
	maxLen := 0
	for _, v := range values {
		maxLen = max(maxLen, len(v))
	}
	if maxLen > chunkBytes {
		return nil, errors.New("vault value exceeds the workspace check window; refusing to scan")
	}
	return scanTree(root, func(path, rel string) (bool, error) {
		return scanFile(path, maxLen-1, values)
	})
}

// scanTree shares the same traversal and fail-closed policy between detectors.
func scanTree(root string, check func(string, string) (bool, error)) ([]string, error) {
	return scanSelectedTree(root, nil, check)
}

// A nil selection checks every file (the known-secret policy).
func scanSelectedTree(root string, selected func(string) bool, check func(string, string) (bool, error)) ([]string, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, errors.New("cannot resolve workspace")
	}
	abs, err = filepath.EvalSymlinks(abs)
	if err != nil {
		return nil, errors.New("cannot resolve workspace")
	}
	info, err := os.Stat(abs)
	if err != nil || !info.IsDir() {
		return nil, errors.New("workspace is not a readable directory")
	}
	var findings []string
	err = filepath.WalkDir(abs, func(p string, d fs.DirEntry, walkErr error) error {
		rel, relErr := filepath.Rel(abs, p)
		if relErr != nil {
			return relErr
		}
		rel = filepath.ToSlash(rel)
		if walkErr != nil {
			// The root itself must fail loudly: a typo'd directory is not a
			// clean project. Deeper unreadable paths fail closed too.
			return fmt.Errorf("cannot inspect workspace path %q", rel)
		}
		if d.IsDir() {
			return nil
		}
		if selected != nil && !selected(rel) {
			return nil
		}
		if d.Type()&os.ModeSymlink != 0 {
			// A resolved link inside the tree adds nothing: WalkDir reaches the
			// target as its own entry. A dangling link (a build tool's stale
			// pointer at a path that no longer exists) cannot be opened
			// through either, so it cannot expose vault content; skip it
			// rather than failing the whole scan.
			target, e := filepath.EvalSymlinks(p)
			if e != nil {
				if errors.Is(e, fs.ErrNotExist) {
					return nil
				}
				return fmt.Errorf("cannot resolve workspace symlink %q", rel)
			}
			r, e := filepath.Rel(abs, target)
			if e == nil && filepath.IsLocal(r) && selected == nil {
				return nil
			}
			// Distro-style trees (a sysroot under .local, vendored
			// toolchains) legitimately link outside the project: systemd
			// masks point at /dev/null and fontconfig entries at absolute
			// /usr/share paths. The link name lives inside the tree, so scan
			// the target's bytes and report any vault value under the link's
			// name. Targets without file bytes (devices, directories, sockets)
			// cannot hide a value, so skip them like dangling links. A target
			// that cannot be inspected or changed mid-read still fails closed.
			info, e := os.Stat(target)
			if e != nil {
				return fmt.Errorf("cannot inspect workspace symlink target %q", rel)
			}
			if !info.Mode().IsRegular() {
				return nil
			}
			matched, e := check(target, rel)
			if e != nil {
				return fmt.Errorf("workspace symlink target %q: %w", rel, e)
			}
			if matched {
				findings = append(findings, rel)
			}
			return nil
		}
		if !d.Type().IsRegular() {
			return fmt.Errorf("cannot scan non-regular workspace path %q", rel)
		}
		matched, e := check(p, rel)
		if e != nil {
			return fmt.Errorf("workspace path %q: %w", rel, e)
		}
		if matched {
			findings = append(findings, rel)
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return findings, nil
}

// scanFile streams one file in chunkBytes windows whose overlap carries the
// last overlap bytes forward, so a value straddling a chunk boundary still
// appears whole in a later window. The file's identity, size, and mtime are
// checked after reading; a change mid-read fails the whole scan.
func scanFile(path string, overlap int, values []string) (bool, error) {
	f, err := os.Open(path)
	if err != nil {
		return false, errors.New("cannot open file")
	}
	defer f.Close()
	before, err := f.Stat()
	if err != nil || !before.Mode().IsRegular() {
		return false, errors.New("cannot inspect regular file")
	}
	buf := make([]byte, chunkBytes+overlap)
	kept := 0
	var total int64
	matched := false
	for {
		n, readErr := f.Read(buf[kept : kept+chunkBytes])
		if n > 0 {
			total += int64(n)
			block := buf[:kept+n]
			for _, v := range values {
				if bytes.Contains(block, []byte(v)) {
					matched = true
					break
				}
			}
			kept = min(overlap, len(block))
			copy(buf, block[len(block)-kept:])
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			return false, errors.New("cannot read file")
		}
	}
	after, err := os.Stat(path)
	if err != nil || !os.SameFile(before, after) ||
		before.Size() != total || after.Size() != total ||
		!before.ModTime().Equal(after.ModTime()) {
		return false, errors.New("file changed during workspace check; retry")
	}
	return matched, nil
}

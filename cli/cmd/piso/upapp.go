package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"

	"piso/cli/internal/pisoconfig"
)

// appEnvPaths resolves the values Compose needs as interpolation input, using
// the real on-disk path (symlinks resolved), so pasted lines keep working when
// the data dir is referenced through /var/... or a user-level symlink.
func appEnvPaths(slug string) (caFile, envFile, tokenFile string, err error) {
	var data string
	if data, err = pisoconfig.DataDir(); err != nil {
		return
	}
	if data, err = filepath.EvalSymlinks(data); err != nil {
		return
	}
	env, err := pisoconfig.WorkerPlaceholdersEnvPath(slug)
	if err != nil {
		return
	}
	if env, err = filepath.EvalSymlinks(env); err != nil {
		return
	}
	return filepath.Join(data, "ca.crt"), env, appTokenPath(slug), nil
}

func appTokenPath(slug string) string {
	data, err := pisoconfig.DataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(data, "applications", slug, "token")
}

// printAppEnv prints Compose interpolation values, never credential values.
func printAppEnv(w io.Writer, slug string) error {
	caFile, envFile, tokenFile, err := appEnvPaths(slug)
	if err != nil {
		return err
	}
	fmt.Fprintf(w, "\n\n\npiso: application identity %s\nAdd these lines to your Compose .env file (paths only):\n\n", slug)
	for _, v := range [][2]string{
		{"PISO_CA_FILE", caFile},
		{"PISO_APP_ENV", envFile},
		{"PISO_EGRESS_TOKEN_FILE", tokenFile},
	} {
		if strings.ContainsAny(v[1], "\r\n") {
			return fmt.Errorf("Compose paths cannot contain newlines")
		}
		fmt.Fprintf(w, "%s='%s'\n", v[0], strings.ReplaceAll(v[1], "'", "\\'"))
	}
	fmt.Fprint(w, "\n")
	fmt.Fprintln(w, "Use image: git.armortron9000.com/piso-dev/piso-egress:master in Compose")
	fmt.Fprintln(w, "(override PISO_EGRESS_IMAGE to pin a sha or use a local build). Grant credentials to this application in Access > Secrets.")
	fmt.Fprintln(w, "Set `dns: [172.30.98.10]` and `PISO_EGRESS_DNS: 172.30.98.10` on the egress service (the gateway's pinned piso_dns address) so external names resolve through the gateway.")
	fmt.Fprintln(w, "\nNext, configure your development Compose services to use piso egress.")
	fmt.Fprintln(w, "Sample prompt for your coding agent:")
	fmt.Fprintln(w)
	for _, line := range strings.Split(appComposePrompt, "\n") {
		fmt.Fprintf(w, "  %s\n", line)
	}
	fmt.Fprintln(w)
	return nil
}

// appComposePrompt points to the published booster rather than duplicating
// its integration details in startup output.
const appComposePrompt = `Integrate piso egress into this project's development Compose configuration
using the “Piso egress: integrate a development Docker Compose project”
booster. Ask me which services to route and which local connections to allow.
Keep application code and production configuration unchanged.`

// appEnvConfigured detects saved paths, not whether Compose actually uses them.
// Report every file containing sidecar variables, without printing values or
// prompting. Keep looking after a complete match so duplicate locations show up.
// An explicit file replaces discovery; relative paths use the project root.
func appEnvConfigured(w io.Writer, dir, explicit, caFile, envFile, tokenFile string) bool {
	keys := []string{"PISO_CA_FILE", "PISO_APP_ENV", "PISO_EGRESS_TOKEN_FILE"}
	expected := []string{caFile, envFile, tokenFile}
	found := 0
	inspect := func(path string) {
		info, err := os.Lstat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
			return
		}
		f, err := os.Open(path)
		if err != nil {
			return
		}
		raw, err := io.ReadAll(io.LimitReader(f, (1<<20)+1))
		f.Close()
		if err != nil || len(raw) > 1<<20 {
			return
		}
		values := map[string]string{}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			line = strings.TrimPrefix(line, "export ")
			key, value, ok := strings.Cut(line, "=")
			if ok {
				values[strings.TrimSpace(key)] = strings.Trim(strings.TrimSpace(value), "'\"")
			}
		}
		var present []string
		for i, key := range keys {
			if value, ok := values[key]; ok {
				present = append(present, key)
				if value == expected[i] {
					found |= 1 << i
				}
			}
		}
		if len(present) > 0 {
			display, err := filepath.Rel(dir, path)
			if err != nil {
				display = path
			}
			fmt.Fprintf(w, "piso: sidecar variables found in %q (%s). Review this file if you want to change them; continuing.\n", display, strings.Join(present, ", "))
		}
	}
	if explicit != "" {
		if !filepath.IsAbs(explicit) {
			explicit = filepath.Join(dir, explicit)
		}
		inspect(explicit)
	} else {
		// WalkDir does not follow symlinks. Four directory levels cover common
		// .docker/development layouts without scanning dependency/build trees.
		_ = filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return nil // discovery is advisory, never a startup blocker
			}
			if entry.IsDir() {
				if path == dir {
					return nil
				}
				switch entry.Name() {
				case ".git", "node_modules", ".piso", "vendor", ".tmp", ".tools", ".venv", "venv", "dist", "build":
					return filepath.SkipDir
				}
				rel, err := filepath.Rel(dir, path)
				if err != nil || strings.Count(rel, string(filepath.Separator)) >= 4 {
					return filepath.SkipDir
				}
				return nil
			}
			name := entry.Name()
			if name == ".env" || strings.HasPrefix(name, ".env.") || strings.HasSuffix(name, ".env") {
				inspect(path)
			}
			return nil
		})
	}
	return found == 7
}

// prepareApplication provisions a token-only identity with the host-signed API.
// Token bytes are never printed, placed in Compose env, or stored in the repo.
func prepareApplication(project pisoconfig.Project) (string, error) {
	slug, err := prepareAppEnvironment(project.Slug)
	if err != nil {
		return "", err
	}
	data, err := pisoconfig.DataDir()
	if err != nil {
		return "", err
	}
	path := filepath.Join(data, "applications", slug, "token")
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return "", err
	}
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		raw := make([]byte, 32)
		if _, err := rand.Read(raw); err != nil {
			return "", err
		}
		b = []byte(hex.EncodeToString(raw))
		f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
		if err != nil {
			return "", err
		}
		_, err = f.Write(b)
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
	} else if err != nil {
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if raw, err := hex.DecodeString(token); err != nil || len(raw) != 32 {
		return "", fmt.Errorf("invalid application token file: %s", path)
	}
	hash := sha256.Sum256([]byte(token))
	if err := gatewayAuthCall("POST", "/api/v1/applications", map[string]string{"slug": slug, "dir": project.Dir, "tokenHash": hex.EncodeToString(hash[:])}, nil); err != nil {
		return "", err
	}
	return slug, nil
}

func prepareAppEnvironment(projectSlug string) (string, error) {
	slug := projectSlug + "-app"
	return slug, pisoconfig.EnsureWorkerPlaceholdersEnv(slug)
}

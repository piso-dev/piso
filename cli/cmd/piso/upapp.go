package main

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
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
	fmt.Fprintln(w, "Use image: piso-egress:dev in Compose. Grant credentials to this application in Access > Secrets.")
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

// appEnvConfigured reports whether the project's Compose .env files already
// carry every value printed below. `piso up` stays quiet in that case: paste
// the section once, never again. Silent matching (no notice) is deliberate:
// the config is present, so printing would be noise on every run.
func appEnvConfigured(dir, caFile, envFile, tokenFile string) bool {
	found := 0
	for _, name := range []string{".env", "compose.env", "compose.override.env"} {
		raw, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(raw), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") || !strings.Contains(line, "=") {
				continue
			}
			key, value, _ := strings.Cut(line, "=")
			value = strings.Trim(strings.TrimSpace(value), "'\"")
			switch strings.TrimSpace(key) {
			case "PISO_CA_FILE":
				if value == caFile {
					found |= 1
				}
			case "PISO_APP_ENV":
				if value == envFile {
					found |= 2
				}
			case "PISO_EGRESS_TOKEN_FILE":
				if value == tokenFile {
					found |= 4
				}
			}
		}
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

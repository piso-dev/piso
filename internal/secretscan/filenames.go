package secretscan

import (
	"encoding/json"
	"errors"
	"os"
	"path"
	"strings"
)

// DefaultFilenames selects candidates for heuristic scanning only. Basename
// globs match at any depth. Globs containing / match trailing path components.
// Matching is case-insensitive; ** is not supported. Directory names alone
// never exclude a candidate (e.g. node_modules/pkg/.env is still scanned).
var DefaultFilenames = []string{
	".env", ".env.*", "*.env", "*.env.*",
	"config.json", "config.*.json", "config.yaml", "config.yml", "config.*.yaml", "config.*.yml", "config.toml", "config.ini", "config.php",
	"settings.py", "settings.json", "settings.yaml", "settings.yml", "settings.toml", "settings.ini",
	"application.properties", "application-*.properties", "application.yml", "application-*.yml", "application.yaml", "application-*.yaml",
	"appsettings.json", "appsettings.*.json", "database.yml", "database.yaml", "wp-config.php", "web.config",
	".npmrc", ".yarnrc", ".yarnrc.yml", ".pypirc", ".netrc", "pip.conf", "nuget.config", "auth.json",
	"credentials", "credentials.*", "service-account*.json", "service_account*.json", "client_secret*.json",
	"*.tfvars", "*.tfvars.json", "*.tfstate", "*.tfstate.backup",
	"secret.json", "secret.yaml", "secret.yml", "secrets.json", "secrets.yaml", "secrets.yml", "secrets.toml",
	"*.pem", "*.key", "id_rsa", "id_dsa", "id_ecdsa", "id_ed25519", "*.p12", "*.pfx", "*.jks", "*.keystore",
	".git-credentials", ".aws/config", ".pgpass", ".my.cnf", "kubeconfig", "kubeconfig.*", "*.kubeconfig", ".kube/config", ".docker/config.json",
	".github/workflows/*.yml", ".github/workflows/*.yaml", ".gitlab-ci.yml", "Jenkinsfile", "bitbucket-pipelines.yml", ".circleci/config.yml",
	"compose.yml", "compose.yaml", "compose.*.yml", "compose.*.yaml",
	"docker-compose.yml", "docker-compose.yaml", "docker-compose.*.yml", "docker-compose.*.yaml",
}

// Filenames is a validated filename library, separate from credential regexes.
type Filenames struct{ globs []string }

// LoadFilenames merges defaults with an optional JSON array of additional globs.
// Missing files use defaults. Invalid libraries fail without echoing contents.
func LoadFilenames(file string) (*Filenames, error) {
	globs := append([]string(nil), DefaultFilenames...)
	if file != "" {
		data, err := os.ReadFile(file)
		if err != nil && !os.IsNotExist(err) {
			return nil, errors.New("cannot read filename library")
		}
		if err == nil {
			var extra []string
			if json.Unmarshal(data, &extra) != nil || extra == nil {
				return nil, errors.New("filename library must be a JSON array of globs")
			}
			globs = append(globs, extra...)
		}
	}
	for i, glob := range globs {
		if glob == "" || strings.HasPrefix(glob, "/") || strings.Contains(glob, "\\") || strings.Contains(glob, "**") || path.Clean(glob) != glob || glob == "." || glob == ".." || strings.HasPrefix(glob, "../") {
			return nil, errors.New("invalid filename library glob")
		}
		if _, err := path.Match(glob, ""); err != nil {
			return nil, errors.New("invalid filename library glob")
		}
		globs[i] = strings.ToLower(glob)
	}
	return &Filenames{globs: globs}, nil
}

// Match accepts a slash-separated workspace-relative file path.
func (f *Filenames) Match(rel string) bool {
	rel = strings.ToLower(rel)
	for _, glob := range f.globs {
		candidate := path.Base(rel)
		if strings.Contains(glob, "/") {
			candidate = rel
			// Align the suffix to the glob's number of path components.
			for strings.Count(candidate, "/") > strings.Count(glob, "/") {
				candidate = candidate[strings.IndexByte(candidate, '/')+1:]
			}
		}
		if ok, _ := path.Match(glob, candidate); ok {
			return true
		}
	}
	return false
}

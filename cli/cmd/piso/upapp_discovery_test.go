package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestAppEnvDiscoveryNotices(t *testing.T) {
	root := t.TempDir()
	ca, env, token := "/host/ca.crt", "/host/placeholders.env", "/host/token"
	body := "PISO_CA_FILE='" + ca + "'\nPISO_APP_ENV='" + env + "'\nPISO_EGRESS_TOKEN_FILE='" + token + "'\n"
	write := func(name, content string) {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".docker/development/.env", body)
	write("config/local.env", body)
	write("config/.env.local", body)
	write("unrelated.env", "OTHER=private-value\n")
	var out bytes.Buffer
	if !appEnvConfigured(&out, root, "", ca, env, token) {
		t.Fatal("nested env not detected")
	}
	for _, path := range []string{".docker/development/.env", "config/local.env", "config/.env.local"} {
		if !strings.Contains(out.String(), filepath.FromSlash(path)) {
			t.Fatalf("missing notice for %s: %s", path, out.String())
		}
	}
	if strings.Count(out.String(), "continuing.") != 3 {
		t.Fatal("must continue searching after complete match", out.String())
	}
	for _, value := range []string{ca, env, token, "private-value", "unrelated.env"} {
		if strings.Contains(out.String(), value) {
			t.Fatalf("leaked value or unrelated file: %s", out.String())
		}
	}
	for _, explicit := range []string{".docker/development/.env", filepath.Join(root, ".docker/development/.env")} {
		out.Reset()
		if !appEnvConfigured(&out, root, explicit, ca, env, token) {
			t.Fatal("explicit path not found")
		}
		if strings.Count(out.String(), "continuing.") != 1 {
			t.Fatal("explicit file must override discovery")
		}
	}
	write("stale.env", "PISO_CA_FILE='/wrong/path'\n")
	out.Reset()
	if appEnvConfigured(&out, root, "stale.env", ca, env, token) {
		t.Fatal("stale paths matched")
	}
	if !strings.Contains(out.String(), "stale.env") || strings.Contains(out.String(), "/wrong/path") {
		t.Fatal("stale file should be flagged without its values", out.String())
	}
	out.Reset()
	if appEnvConfigured(&out, root, "missing.env", ca, env, token) {
		t.Fatal("missing file matched")
	}
}

func TestAppEnvDiscoveryBounds(t *testing.T) {
	for _, name := range []string{"node_modules/pkg/.env", ".git/.env", "vendor/pkg/.env", ".piso/.env", ".tmp/.env", ".tools/.env", ".venv/.env", "a/b/c/d/e/.env"} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, name)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte("PISO_CA_FILE=ca\nPISO_APP_ENV=env\nPISO_EGRESS_TOKEN_FILE=token\n"), 0600); err != nil {
				t.Fatal(err)
			}
			var out bytes.Buffer
			if appEnvConfigured(&out, root, "", "ca", "env", "token") || out.Len() != 0 {
				t.Fatal("excluded file scanned")
			}
		})
	}
}

func TestAppEnvDuplicateAssignment(t *testing.T) {
	root := t.TempDir()
	body := "PISO_CA_FILE=ca\nPISO_CA_FILE=wrong\nPISO_APP_ENV=env\nPISO_EGRESS_TOKEN_FILE=token\n"
	if err := os.WriteFile(filepath.Join(root, ".env"), []byte(body), 0600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if appEnvConfigured(&out, root, "", "ca", "env", "token") {
		t.Fatal("earlier duplicate assignment incorrectly matched")
	}
}

func TestAppEnvFileFlag(t *testing.T) {
	opts, err := parseUpArgs([]string{"--app-env-file", ".docker/development/.env", "project"})
	if err != nil {
		t.Fatal(err)
	}
	if opts.AppEnvFile != ".docker/development/.env" || opts.Dir != "project" {
		t.Fatalf("unexpected options: %+v", opts)
	}
}

package main

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPrepareApplicationEnvironment(t *testing.T) {
	data := filepath.Join(t.TempDir(), "data with spaces")
	t.Setenv("PISO_DATA", data)
	slug, err := prepareAppEnvironment("demo")
	if err != nil {
		t.Fatal(err)
	}
	if slug != "demo-app" {
		t.Fatal(slug)
	}
	path := filepath.Join(data, "workers", slug, "placeholders.env")
	if _, err := os.Stat(path); err != nil {
		t.Fatal(err)
	}
	content := "API_KEY=piso_demo\n"
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := prepareAppEnvironment("demo"); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(path)
	if err != nil || string(b) != content {
		t.Fatal("existing environment overwritten", err)
	}
	var out bytes.Buffer
	if err := printAppEnv(&out, slug); err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"PISO_CA_FILE='" + filepath.Join(data, "ca.crt") + "'", "PISO_APP_ENV='" + path + "'"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %s in %s", want, out.String())
		}
	}
	if strings.Contains(out.String(), "piso_demo") {
		t.Fatal("environment content printed")
	}
	// One token variable only: the name the sidecar and the Compose example
	// actually consume. A second alias would invite drift between the two.
	if strings.Contains(out.String(), "PISO_APP_TOKEN_FILE") {
		t.Fatal("PISO_APP_TOKEN_FILE should no longer be printed")
	}
	if !strings.Contains(out.String(), "PISO_EGRESS_TOKEN_FILE='") {
		t.Fatal("PISO_EGRESS_TOKEN_FILE missing from output")
	}
	// Keep startup guidance concise; integration details belong in the booster.
	guidance := "Next, configure your development Compose services to use piso egress.\nSample prompt for your coding agent:\n\n  " + strings.ReplaceAll(appComposePrompt, "\n", "\n  ") + "\n\n"
	if !strings.Contains(out.String(), guidance) {
		t.Fatal("compose guidance or padded prompt missing")
	}
	if !strings.Contains(appComposePrompt, "Piso egress: integrate a development Docker Compose project") ||
		!strings.Contains(appComposePrompt, "Ask me which services") ||
		!strings.Contains(appComposePrompt, "Keep application code and production configuration unchanged.") {
		t.Fatal("prompt must name the booster and preserve the integration scope")
	}
	if len(strings.Split(appComposePrompt, "\n")) > 4 ||
		strings.Contains(out.String(), "does not route traffic through piso yet") ||
		strings.Contains(appComposePrompt, "network_mode:") {
		t.Fatal("verbose wiring or unverified routing claim in startup guidance")
	}
	// Paths survive a symlinked PISO_DATA: EvalSymlinks resolves it, so pasted
	// values keep working when a launcher hands Compose the real path.
	real, err := filepath.EvalSymlinks(data)
	if err != nil {
		t.Fatal(err)
	}
	if real != data && strings.Contains(out.String(), data) {
		t.Fatalf("printed symlinked path %s instead of %s", data, real)
	}
}

func TestAppEnvConfigured(t *testing.T) {
	data := t.TempDir()
	t.Setenv("PISO_DATA", data)
	project := t.TempDir()
	caFile := filepath.Join(data, "ca.crt")
	envFile := filepath.Join(data, "workers", "demo-app", "placeholders.env")
	tokenFile := filepath.Join(data, "applications", "demo-app", "token")
	if appEnvConfigured(io.Discard, project, "", caFile, envFile, tokenFile) {
		t.Fatal("empty project must not count as configured")
	}
	write := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(project, name), []byte(body), 0600); err != nil {
			t.Fatal(err)
		}
	}
	write(".env", "OTHER=1\nPISO_CA_FILE="+caFile+"\n")
	if appEnvConfigured(io.Discard, project, "", caFile, envFile, tokenFile) {
		t.Fatal("partial configuration must not count")
	}
	write(".env", "PISO_CA_FILE='"+caFile+"'\nPISO_APP_ENV=\""+envFile+"\"\nPISO_EGRESS_TOKEN_FILE="+tokenFile+"\n")
	if !appEnvConfigured(io.Discard, project, "", caFile, envFile, tokenFile) {
		t.Fatal("quoted values across .env should match")
	}
	// A stale token path (old slug) must not silence the section.
	write(".env", "PISO_CA_FILE="+caFile+"\nPISO_APP_ENV="+envFile+"\nPISO_EGRESS_TOKEN_FILE="+filepath.Join(data, "applications", "other-app", "token")+"\n")
	if appEnvConfigured(io.Discard, project, "", caFile, envFile, tokenFile) {
		t.Fatal("stale token path must not count as configured")
	}
	// A second env file in the list can supply the remaining value.
	write(".env", "PISO_CA_FILE="+caFile+"\nPISO_APP_ENV="+envFile+"\n")
	write("compose.override.env", "PISO_EGRESS_TOKEN_FILE="+tokenFile+"\n")
	if !appEnvConfigured(io.Discard, project, "", caFile, envFile, tokenFile) {
		t.Fatal("values split across env files should match")
	}
}

package secretscan

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"piso/internal/patterns"
)

func TestFilenameLibrary(t *testing.T) {
	lib, err := LoadFilenames("")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", "app/.env.production", "app/local.env", "nested/APPSETTINGS.Production.JSON", "pkg/config.yaml", "node_modules/pkg/.npmrc", "infra/terraform.tfstate.backup", "certs/server.key", "nested/.aws/config", "nested/.github/workflows/test.yml", "compose.override.yaml"} {
		if !lib.Match(name) {
			t.Errorf("missed %s", name)
		}
	}
	for _, name := range []string{"README.md", "main.go", "bundle.js", "bin/program", ".git/objects/pack/pack.idx", "build/large.bin", "foo/config", ".github/workflows/not-yaml.txt"} {
		if lib.Match(name) {
			t.Errorf("unexpected candidate %s", name)
		}
	}
}

func TestFilenameLibraryExtensionsAndErrors(t *testing.T) {
	file := filepath.Join(t.TempDir(), "filenames.json")
	lib, err := LoadFilenames(file)
	if err != nil || !lib.Match(".env") {
		t.Fatal("missing library lost defaults")
	}
	if err := os.WriteFile(file, []byte(`["*.private", "deploy/*.manifest"]`), 0600); err != nil {
		t.Fatal(err)
	}
	lib, err = LoadFilenames(file)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nested/keys.private", "nested/deploy/app.manifest", ".env"} {
		if !lib.Match(name) {
			t.Errorf("missed %s", name)
		}
	}
	for _, bad := range []string{`{}`, `null`, `[3]`, `["["]`, `[""]`, `["**/*.yaml"]`, `["../secret"]`, `["/absolute"]`} {
		if err := os.WriteFile(file, []byte(bad), 0600); err != nil {
			t.Fatal(err)
		}
		if _, err := LoadFilenames(file); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestFilenameSelectionDoesNotWeakenKnownSecretScan(t *testing.T) {
	root := t.TempDir()
	value := "-----BEGIN PRIVATE KEY-----"
	fixture(t, root, "build/artifact.bin", []byte(value))
	lib, err := patterns.Load("")
	if err != nil {
		t.Fatal(err)
	}
	got, err := ScanPatterns(root, lib)
	if err != nil || len(got) != 0 {
		t.Fatalf("unselected file was scanned: %v %v", got, err)
	}
	known, err := Scan(root, []string{value})
	if err != nil || !reflect.DeepEqual(known, []string{"build/artifact.bin"}) {
		t.Fatalf("known secret missed: %v %v", known, err)
	}
	// An allowed link name must scan its target even if the target name is
	// unselected and lives within the same workspace.
	link(t, root, "local.key", filepath.Join(root, "build/artifact.bin"))
	got, err = ScanPatterns(root, lib)
	want := []PatternFinding{{Path: "local.key", Line: 1, Column: 1, PatternID: "private-key"}}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("selected link: %v %v", got, err)
	}
}

func TestUnselectedFileIsNotOpened(t *testing.T) {
	root := t.TempDir()
	// Resolving this link would fail. Filename filtering must happen first.
	link(t, root, "ignored.bin", filepath.Join(root, "ignored.bin"))
	lib, err := patterns.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ScanPatterns(root, lib); err != nil {
		t.Fatal(err)
	}
	if _, err := Scan(root, []string{"known"}); err == nil {
		t.Fatal("known scan stopped checking unselected files")
	}
}

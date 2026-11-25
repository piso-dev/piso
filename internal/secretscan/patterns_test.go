package secretscan

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"piso/internal/patterns"
)

func TestScanPatternsAllLocationsAndNoSamples(t *testing.T) {
	root := t.TempDir()
	lib, err := patterns.Load("")
	if err != nil {
		t.Fatal(err)
	}
	key := "ghp_" + strings.Repeat("a", 36)
	fixture(t, root, ".env", []byte("hello\r\nX="+key+" "+key+"\n"))
	fixture(t, root, "node_modules/config.json", []byte("\x00"+key))
	fixture(t, root, "placeholder.env", []byte("Bearer piso_"+strings.Repeat("a", 40)))
	fixture(t, root, "disabled.env", []byte(strings.Repeat("f", 64)))
	got, err := ScanPatterns(root, lib)
	if err != nil {
		t.Fatal(err)
	}
	want := []PatternFinding{
		{Path: ".env", Line: 2, Column: 3, PatternID: "github-pat"},
		{Path: ".env", Line: 2, Column: 44, PatternID: "github-pat"},
		{Path: "node_modules/config.json", Line: 1, Column: 2, PatternID: "github-pat"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScanPatternsCustomMultilineAndLargeFile(t *testing.T) {
	root := t.TempDir()
	config := filepath.Join(t.TempDir(), "patterns.json")
	if err := os.WriteFile(config, []byte(`[{"id":"custom","regex":"BEGIN[\\s\\S]*END","enabled":true},{"id":"github-pat","regex":"ghp_.*","enabled":false}]`), 0600); err != nil {
		t.Fatal(err)
	}
	lib, err := patterns.Load(config)
	if err != nil {
		t.Fatal(err)
	}
	fixture(t, root, "large.env", []byte(strings.Repeat(".", chunkBytes-2)+"BEGIN\n"+strings.Repeat(".", chunkBytes)+"END"))
	fixture(t, root, "disabled.env", []byte("ghp_"+strings.Repeat("a", 36)))
	got, err := ScanPatterns(root, lib)
	if err != nil {
		t.Fatal(err)
	}
	want := []PatternFinding{{Path: "large.env", Line: 1, Column: chunkBytes - 1, PatternID: "custom"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
}

func TestScanPatternsTraversal(t *testing.T) {
	root := t.TempDir()
	lib, err := patterns.Load("")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := ScanPatterns(filepath.Join(root, "missing"), lib); err == nil {
		t.Fatal("missing root passed")
	}
	outside := t.TempDir()
	fixture(t, outside, "key", []byte("-----BEGIN PRIVATE KEY-----"))
	link(t, root, "external.key", filepath.Join(outside, "key"))
	link(t, root, "dangling.key", filepath.Join(root, "absent"))
	got, err := ScanPatterns(root, lib)
	if err != nil {
		t.Fatal(err)
	}
	want := []PatternFinding{{Path: "external.key", Line: 1, Column: 1, PatternID: "private-key"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %+v, want %+v", got, want)
	}
	link(t, root, "loop.key", filepath.Join(root, "loop.key"))
	if _, err := ScanPatterns(root, lib); err == nil {
		t.Fatal("symlink loop passed")
	}
}

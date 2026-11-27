package secretscan

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func fixture(t *testing.T, root, path string, data []byte) {
	t.Helper()
	p := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, data, 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestScanExactVaultOnly(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, ".env", []byte("TOKEN=piso_example\nDEBUG=1"))
	fixture(t, root, "tls.key", []byte("-----BEGIN PRIVATE KEY-----\nunregistered"))
	fixture(t, root, "unknown.txt", []byte("ghp_abcdefghijklmnopqrstuvwxyz0123456789"))
	fixture(t, root, "node_modules/pkg/data.bin", []byte("\x00prefixknown-value-suffix\x00"))
	fixture(t, root, ".git/config", []byte("known-value"))
	fixture(t, root, "docs.md", []byte("readme mentions KNOWN-VALUE in prose"))

	paths, err := Scan(root, []string{"known-value"})
	if err != nil {
		t.Fatal(err)
	}
	want := []string{".git/config", "node_modules/pkg/data.bin"}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths = %v, want %v", paths, want)
	}
}

func TestScanCaseSensitive(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "a", []byte("KNOWN-VALUE"))
	paths, err := Scan(root, []string{"known-value"})
	if err != nil || len(paths) != 0 {
		t.Fatalf("case-insensitive match: %v %v", paths, err)
	}
}

func TestScanOverlapAcrossChunks(t *testing.T) {
	root := t.TempDir()
	const secret = "boundary-secret"
	// One secret straddling the 1 MiB window, one fully inside, one that needs
	// the overlap buffer to hold the whole value's prefix.
	data := []byte(strings.Repeat("x", chunkBytes-3) + secret + strings.Repeat("y", 3*chunkBytes) + "mid-" + secret)
	fixture(t, root, "large.bin", data)
	paths, err := Scan(root, []string{secret, "mid-" + secret})
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(paths, []string{"large.bin"}) {
		t.Fatalf("paths = %v", paths)
	}
}

func TestScanFailClosed(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "ok", []byte("plain"))
	if _, err := Scan(filepath.Join(root, "absent"), []string{"x"}); err == nil {
		t.Fatal("missing root passed")
	}
	if err := os.Symlink(filepath.Join(root, "gone"), filepath.Join(root, "dangling")); err != nil {
		t.Skipf("symlinks unavailable: %v", err)
	}
	// A dangling symlink (e.g. a build tool's stale link to a path that no
	// longer exists) cannot be opened through, so it is skipped rather than
	// failing the whole scan.
	if paths, err := Scan(root, []string{"x"}); err != nil {
		t.Fatalf("dangling symlink failed the scan: %v", err)
	} else if len(paths) != 0 {
		t.Fatalf("dangling symlink produced findings: %v", paths)
	}
	outside := t.TempDir()
	fixture(t, outside, "file", []byte("clean"))
	link(t, root, "external", filepath.Join(outside, "file"))
	// External regular-file links are scanned through their target rather
	// than failing the scan: the link name lives inside the tree, so its
	// reachable bytes must be checked, not skipped.
	if paths, err := Scan(root, []string{"not-a-vault-value"}); err != nil || len(paths) != 0 {
		t.Fatalf("benign external symlink failed the scan: %v %v", paths, err)
	}
	fixture(t, outside, "file", []byte("known-value"))
	if paths, err := Scan(root, []string{"known-value"}); err != nil || !reflect.DeepEqual(paths, []string{"external"}) {
		t.Fatalf("vault value through external symlink not reported: %v %v", paths, err)
	}
}

func TestScanEmptyVault(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, ".env", []byte("anything"))
	paths, err := Scan(root, nil)
	if err != nil || len(paths) != 0 {
		t.Fatalf("empty vault: %v %v", paths, err)
	}
}

func TestVaultValues(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "state.json")
	values, err := VaultValues(path)
	if err != nil || len(values) != 0 {
		t.Fatalf("missing vault: %v %v", values, err)
	}
	fixture(t, dir, "state.json", []byte(`{"secrets":[
		{"id":"a","value":"one"},
		{"id":"b","value":"","envKey":"X"},
		{"id":"c","value":"two","revoked":true},
		{"id":"d","value":"three"}]}`))
	values, err = VaultValues(path)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(values, []string{"one", "three"}) {
		t.Fatalf("values = %q", values)
	}
	if SameVault([]string{"a"}, []string{"a", "b"}) || SameVault([]string{"a"}, []string{"b"}) || !SameVault([]string{"a"}, []string{"a"}) {
		t.Fatal("SameVault comparison wrong")
	}
	fixture(t, dir, "broken.json", []byte("{not json"))
	if _, err := VaultValues(filepath.Join(dir, "broken.json")); err == nil {
		t.Fatal("corrupt vault passed")
	}
}

func TestScanValueLongerThanWindow(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "big", []byte(strings.Repeat("z", chunkBytes)))
	if _, err := Scan(root, []string{strings.Repeat("z", chunkBytes+1)}); err == nil {
		t.Fatal("oversized value should fail closed")
	}
}

// A project can carry a distro-style sysroot (e.g. .local/sysroot) whose
// symlinks legitimately leave the tree: systemd masks point at /dev/null and
// fontconfig entries at absolute /usr/share paths. Those links cannot be
// resolved as tree entries, so the scan follows the target itself: a regular
// file is scanned for vault values and reported under the link's name, while
// targets that hold no file bytes (devices, directories, dangling pointers)
// are skipped like dangling links. `piso up` must not be blocked by a benign
// toolchain checkout.
func TestScanExternalSymlinks(t *testing.T) {
	root := t.TempDir()
	outside := t.TempDir()
	// A systemd-style mask. /dev/null is absent in some sandboxes; the other
	// cases cover the behavior either way.
	if _, err := os.Stat("/dev/null"); err == nil {
		link(t, root, ".local/sysroot/lib/systemd/system/cryptdisks-early.service", "/dev/null")
	} else {
		t.Log("/dev/null unavailable; mask case covered via dangling link")
	}
	if err := os.MkdirAll(filepath.Join(outside, "fonts"), 0o700); err != nil {
		t.Fatal(err)
	}
	link(t, root, ".local/sysroot/etc/fonts/conf.d", filepath.Join(outside, "fonts"))
	fixture(t, outside, "fontconfig/absolute.conf", []byte("clean system file"))
	link(t, root, ".local/sysroot/etc/fonts/65-nonlatin.conf", filepath.Join(outside, "fontconfig/absolute.conf"))
	link(t, root, ".local/sysroot/etc/fonts/leaked.conf", filepath.Join(outside, "fontconfig/leaked.conf"))
	fixture(t, outside, "fontconfig/leaked.conf", []byte("oops known-value"))
	link(t, root, ".local/bin/aws", filepath.Join(root, "gone"))
	paths, err := Scan(root, []string{"known-value"})
	if err != nil {
		t.Fatalf("benign external symlinks failed the scan: %v", err)
	}
	if !reflect.DeepEqual(paths, []string{".local/sysroot/etc/fonts/leaked.conf"}) {
		t.Fatalf("paths = %v", paths)
	}
}

// Following targets outside the tree must not weaken the old guarantee: a
// symlink loop is unresolvable and still fails closed.
func TestScanSymlinkLoopStillFailsClosed(t *testing.T) {
	root := t.TempDir()
	link(t, root, "self", filepath.Join(root, "self"))
	if _, err := Scan(root, []string{"x"}); err == nil {
		t.Fatal("symlink loop passed")
	}
}

func link(t *testing.T, root, linkPath, target string) {
	t.Helper()
	p := filepath.Join(root, linkPath)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, p); err != nil {
		t.Fatal(err)
	}
}

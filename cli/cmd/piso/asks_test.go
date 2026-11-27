package main

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestSelectAsksKeepsOnlyPendingHostAsksForOneWorker(t *testing.T) {
	asks := []hostAsk{
		{ID: "a", Kind: "human", Category: "host", Worker: "alpha", Script: &askScript{Kind: "inline", Contents: "ls"}},
		{ID: "b", Kind: "human", Category: "host", Worker: "beta", Script: &askScript{Kind: "inline", Contents: "ls"}},
		{ID: "c", Kind: "human", Category: "dns", Worker: "alpha"},                           // no script, not host
		{ID: "d", Kind: "approval", Category: "host", Worker: "alpha", Script: &askScript{}}, // not a human ask
		{ID: "e", Kind: "human", Category: "host", Worker: "alpha", Status: "completed", Script: &askScript{Kind: "inline", Contents: "ls"}},
		{ID: "f", Kind: "human", Category: "host", Worker: "alpha", Script: &askScript{Kind: "file", Path: ".piso/x.sh"}},
	}

	got := selectAsks(asks, "alpha", false, nil)
	ids := make([]string, len(got))
	for i, a := range got {
		ids[i] = a.ID
	}
	if strings.Join(ids, ",") != "a,f" {
		t.Fatalf("worker scope = %v, want [a f]", ids)
	}

	// --all ignores the worker but not the kind, the status, or runnability.
	all := selectAsks(asks, "", true, nil)
	for _, a := range all {
		if a.Worker != "alpha" && a.Worker != "beta" {
			t.Fatalf("unexpected ask %q", a.ID)
		}
		if a.ID == "c" || a.ID == "d" || a.ID == "e" {
			t.Fatalf("--all kept %q, which is not a runnable pending human ask", a.ID)
		}
	}

	// A skipped ask is not offered again in the same session.
	after := selectAsks(asks, "alpha", false, map[string]bool{"a": true})
	if len(after) != 1 || after[0].ID != "f" {
		t.Fatalf("skip did not stick: %v", after)
	}
}

// A human action's stored status is "requested", not "pending". An allowlist of
// statuses dropped every real ask, which is exactly the bug this covers.
func TestOpenAcceptsBothStatusVocabularies(t *testing.T) {
	for _, st := range []string{"", "pending", "requested", "open", "working"} {
		if !(hostAsk{Status: st}).open() {
			t.Fatalf("status %q must count as open", st)
		}
	}
	for _, st := range []string{"completed", "rejected", "expired", "cancelled", "withdrawn"} {
		if (hostAsk{Status: st}).open() {
			t.Fatalf("status %q is terminal and must not be offered", st)
		}
	}
}

// The coordinator often cannot say which worker filed an ask. Those asks must
// still be reachable, or `watch <slug>` is silently empty.
func TestUnattributedAsksAreStillOffered(t *testing.T) {
	asks := []hostAsk{
		{ID: "u", Category: "host", Status: "requested", Script: &askScript{Kind: "inline", Contents: "ls"}},
		{ID: "other", Category: "host", Worker: "beta", Status: "requested", Script: &askScript{Kind: "inline", Contents: "ls"}},
	}
	got := selectAsks(asks, "alpha", false, nil)
	if len(got) != 1 || got[0].ID != "u" {
		t.Fatalf("want the unattributed ask only, got %v", got)
	}
}

func TestOwnerReadsEveryAttributionField(t *testing.T) {
	if got := (hostAsk{From: "alpha"}).owner(); got != "alpha" {
		t.Fatalf("owner from `from` = %q", got)
	}
	if got := (hostAsk{WorkerSlug: "beta"}).owner(); got != "beta" {
		t.Fatalf("owner from workerSlug = %q", got)
	}
	if got := (hostAsk{}).owner(); got != "" {
		t.Fatalf("an unattributed ask must report empty, not a guess: %q", got)
	}
}

// The script is the thing being approved, so the terminal must show all of it.
// A 200-line migration is exactly the case where the interesting part is at the
// end, and a preview would be an approval of something the person never read.
func TestPrintAskShowsEveryScriptLine(t *testing.T) {
	var body strings.Builder
	for i := 0; i < 200; i++ {
		fmt.Fprintf(&body, "echo line-%03d\n", i)
	}
	a := hostAsk{
		ID: "a-1", Category: "host", Status: "requested",
		Title:  "Host: migrate.sh",
		Script: &askScript{Kind: "inline", Filename: "migrate.sh", Language: "bash", Contents: body.String()},
	}
	out := captureStdout(t, func() { printAsk(a) })
	for _, want := range []string{"line-000", "line-099", "line-199"} {
		if !strings.Contains(out, want) {
			t.Fatalf("printAsk dropped %q; the whole script must be shown", want)
		}
	}
	if strings.Contains(out, "more lines") {
		t.Fatalf("printAsk still truncates:\n%s", out)
	}
}

// The same for a legacy ask whose command lives in instructions.
func TestPrintAskShowsEveryInstructionLine(t *testing.T) {
	var body strings.Builder
	for i := 0; i < 60; i++ {
		fmt.Fprintf(&body, "step-%02d\n", i)
	}
	out := captureStdout(t, func() { printAsk(hostAsk{ID: "h", Category: "host", Instructions: body.String()}) })
	if !strings.Contains(out, "step-59") || strings.Contains(out, "more lines") {
		t.Fatalf("instructions were truncated:\n%s", out)
	}
}

// Skipping a task-linked ask strands a worker; skipping an untracked one costs
// nothing. The terminal must say which it is.
func TestPrintAskSaysWhatIsBlocked(t *testing.T) {
	tracked := captureStdout(t, func() { printAsk(hostAsk{Title: "t", TaskID: "task-9"}) })
	if !strings.Contains(tracked, "blocks task task-9") {
		t.Fatalf("a task-linked ask must name the task it blocks:\n%s", tracked)
	}
	untracked := captureStdout(t, func() { printAsk(hostAsk{Title: "t"}) })
	if !strings.Contains(untracked, "skipping blocks nothing") {
		t.Fatalf("an untracked ask must say skipping is safe:\n%s", untracked)
	}
}

func TestRunnableIncludesLegacyInstructions(t *testing.T) {
	legacy := hostAsk{Kind: "human", Category: "host", Instructions: "docker build ."}
	if !legacy.runnable() {
		t.Fatal("a legacy host ask carries its command in instructions and must be runnable")
	}
	if (hostAsk{Kind: "human", Category: "dns", Instructions: "add a TXT record"}).runnable() {
		t.Fatal("a DNS ask is not something the CLI should execute")
	}
}

func TestCaptureKeepsHeadTailAndExactCount(t *testing.T) {
	c := newCapture()
	for i := 0; i < 500; i++ {
		c.add(strings.Repeat("x", 3))
	}
	if c.count != 500 {
		t.Fatalf("count = %d, want 500", c.count)
	}
	if len(c.head) != c.headCap {
		t.Fatalf("head = %d lines, want %d", len(c.head), c.headCap)
	}
	if len(c.tail) != c.tailCap {
		t.Fatalf("tail = %d lines, want %d", len(c.tail), c.tailCap)
	}
	if len(c.lines()) != c.headCap+c.tailCap {
		t.Fatalf("lines() returned %d, want capped set", len(c.lines()))
	}
}

func TestStreamScannerSplitsPartialLines(t *testing.T) {
	c := newCapture()
	s := newStreamScanner(c)
	_, _ = s.Write([]byte("one\ntw"))
	_, _ = s.Write([]byte("o\nthree"))
	if c.count != 2 {
		t.Fatalf("count = %d, want 2 complete lines", c.count)
	}
	s.flush()
	if c.count != 3 {
		t.Fatalf("flush did not keep the trailing partial line: %d", c.count)
	}
}

// The coordinator stores evidence through SanitizeLabel, which collapses
// newlines to spaces and cuts at 500 bytes. A multi-line digest therefore
// arrives flattened and is truncated from the end, so the digest must already
// be one line, short, and must name the log before any output text.
func TestBuildDigestFitsTheCoordinatorBudget(t *testing.T) {
	dir := t.TempDir()
	out := newCapture()
	errs := newCapture()
	for i := 0; i < 800; i++ {
		out.add("stdout line " + strings.Repeat("y", 60))
	}
	for i := 0; i < 20; i++ {
		errs.add("stderr line " + strings.Repeat("z", 60))
	}
	log := &runLog{
		exit: 1, lang: "bash", hash: "0011223344556677", dur: 2 * time.Second,
		out: out, err: errs,
		outPath: filepath.Join(dir, ".piso", "host-actions", "abc.out.log"),
		errPath: filepath.Join(dir, ".piso", "host-actions", "abc.err.log"),
	}
	digest := buildDigest(log, dir)
	t.Logf("digest (%d bytes): %s", len(digest), digest)

	if strings.Contains(digest, "\n") {
		t.Fatalf("digest must be one line: newlines are collapsed downstream anyway\n%s", digest)
	}
	if len(digest) > 500 {
		t.Fatalf("digest is %d bytes; the coordinator keeps exactly 500\n%s", len(digest), digest)
	}
	if !strings.Contains(digest, "exit 1") {
		t.Fatalf("digest must state the exit code:\n%s", digest)
	}
	// The log path is the part the worker cannot reconstruct, so it has to
	// survive the cut: it belongs in the header, not after the output.
	logAt := strings.Index(digest, ".piso/host-actions/abc.out.log")
	if logAt < 0 {
		t.Fatalf("digest dropped the log path:\n%s", digest)
	}
	if outAt := strings.Index(digest, "stderr:"); outAt >= 0 && outAt < logAt {
		t.Fatalf("output text precedes the log path, so truncation can drop it:\n%s", digest)
	}
	if !strings.Contains(digest, "out 800/err 20") {
		t.Fatalf("digest must give the true counts, not just the kept lines:\n%s", digest)
	}
	if !strings.Contains(digest, "stderr:") {
		t.Fatalf("digest must include stderr, which is what explains a failure:\n%s", digest)
	}
}

// One enormous line must not crowd the header out of the budget.
func TestBuildDigestSurvivesAGiantLine(t *testing.T) {
	dir := t.TempDir()
	out := newCapture()
	out.add(strings.Repeat("x", 4000))
	log := &runLog{
		exit: 0, lang: "bash", hash: "0011223344556677",
		out: out, err: newCapture(),
		outPath: filepath.Join(dir, ".piso", "host-actions", "big.out.log"),
	}
	digest := buildDigest(log, dir)
	if len(digest) > 500 {
		t.Fatalf("digest is %d bytes over budget:\n%s", len(digest), digest)
	}
	if !strings.Contains(digest, "big.out.log") {
		t.Fatalf("a giant line pushed the log path out:\n%s", digest)
	}
}

func TestScrubRemovesPlaceholders(t *testing.T) {
	in := "token piso_github_44cbb507172e and piso_aimlapi used"
	got := scrub(in)
	if strings.Contains(got, "44cbb507172e") || strings.Contains(got, "piso_aimlapi") {
		t.Fatalf("scrub left a placeholder: %q", got)
	}
	if !strings.Contains(got, "piso_…") {
		t.Fatalf("scrub lost the marker entirely: %q", got)
	}
}

func TestInterpreterForKnownAndUnknownLanguages(t *testing.T) {
	for _, lang := range []string{"bash", "sh", "python3", "python", "pwsh"} {
		if _, err := interpreterFor(lang, "", t.TempDir()); err != nil {
			t.Fatalf("interpreterFor(%q): %v", lang, err)
		}
	}
	if _, err := interpreterFor("ruby", "", t.TempDir()); err == nil {
		t.Fatal("an unknown language must be refused, not guessed")
	}
	if got, err := interpreterFor("", "setup.py", t.TempDir()); err != nil || got[0] != "python3" {
		t.Fatalf("filename should imply the interpreter, got %v %v", got, err)
	}
}

func TestInsideProjectRefusesEscape(t *testing.T) {
	dir := t.TempDir()
	if _, err := insideProject("../etc/passwd", dir); err == nil {
		t.Fatal("a path leaving the project must be refused")
	}
	if _, err := insideProject("/etc/passwd", dir); err == nil {
		t.Fatal("an absolute path must be refused: the worker mount is not the host path")
	}
	got, err := insideProject(".piso/host-actions/action.sh", dir)
	if err != nil {
		t.Fatalf("project-relative path refused: %v", err)
	}
	if got != filepath.Join(dir, ".piso", "host-actions", "action.sh") {
		t.Fatalf("resolved to %q", got)
	}
}

func TestResolveCommandRunsInlineAndRefusesMissingFile(t *testing.T) {
	dir := t.TempDir()
	a := hostAsk{Script: &askScript{Kind: "inline", Language: "bash", Filename: "x.sh", Contents: "echo hi"}}
	body, cmd, err := resolveCommand(a, dir)
	if err != nil {
		t.Fatalf("inline: %v", err)
	}
	if body != "echo hi" || !strings.HasSuffix(cmd.Args[len(cmd.Args)-1], "echo hi") {
		t.Fatalf("inline command = %v", cmd.Args)
	}

	missing := hostAsk{Script: &askScript{Kind: "file", Path: ".piso/nope.sh", Language: "bash"}}
	if _, _, err := resolveCommand(missing, dir); err == nil {
		t.Fatal("a file script that does not exist must fail loudly")
	}

	// A file script is hashed by its contents, which is what gets executed.
	path := filepath.Join(dir, ".piso", "run.sh")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte("echo file\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	body, _, err = resolveCommand(hostAsk{Script: &askScript{Kind: "file", Path: ".piso/run.sh", Language: "bash"}}, dir)
	if err != nil || body != "echo file\n" {
		t.Fatalf("file script body = %q, %v", body, err)
	}
}

func TestShortHashIsStableAndDistinguishesContent(t *testing.T) {
	if shortHash("a") != shortHash("a") {
		t.Fatal("hash is not stable")
	}
	if shortHash("a") == shortHash("b") {
		t.Fatal("different scripts share a hash")
	}
	if len(shortHash("a")) != 16 {
		t.Fatalf("hash length = %d, want 16 hex chars", len(shortHash("a")))
	}
}

func TestClipAddsTruncationNote(t *testing.T) {
	body := strings.Repeat("line\n", 100)
	got := clip(body, 10, 1<<20)
	if !strings.Contains(got, "[digest truncated") {
		t.Fatal("a clipped digest must say so, or the worker cannot tell it is partial")
	}
	if n := strings.Count(got, "\n"); n > 11 {
		t.Fatalf("clipped to %d lines", n)
	}
}

// captureStdout runs fn with os.Stdout redirected to a pipe.
func captureStdout(t *testing.T, fn func()) string {
	t.Helper()
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdout
	os.Stdout = w
	done := make(chan string, 1)
	go func() {
		var b strings.Builder
		_, _ = io.Copy(&b, r)
		done <- b.String()
	}()
	fn()
	_ = w.Close()
	os.Stdout = orig
	return <-done
}

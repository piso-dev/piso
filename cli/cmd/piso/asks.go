package main

// Host asks from the terminal.
//
// The dashboard already lists pending asks and shows the script a host request
// wants run, but the loop is manual: copy the script out of a browser, run it,
// paste the output back into a text box, press Done. `piso ask watch` keeps the
// same human-in-the-loop contract with fewer steps:
//
//	ask arrives → we show it → you approve running it → it runs in your
//	terminal, output visible, written to .piso/host-actions/<id>.{out,err}.log
//	→ we show a digest → you approve sending it → the ask resolves
//
// Two approvals, never one. Running the script and telling the worker it ran
// are separate decisions, and the second is the only one that can lie to the
// model. Nothing is posted for an ask you never ran, and nothing runs for an ask
// you only read.
//
// Delivery is not a push: resolving the ask with evidence.summary is what the
// worker reads when its task resumes. The full log stays on the host, reachable
// through the shared project mount, which is why the digest must say where it
// is.

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"piso/cli/internal/pisoconfig"
)

// askScript mirrors gateway/internal/mcp.HostScript. Display-only there; here it
// is the thing we are about to execute, so the two fields that matter are the
// hash of the bytes shown and the guarantee they do not change afterwards.
type askScript struct {
	Kind     string `json:"kind"`
	Filename string `json:"filename,omitempty"`
	Language string `json:"language"`
	Contents string `json:"contents,omitempty"`
	Path     string `json:"path,omitempty"`
}

// hostAsk is the subset of the coordinator's ask row this client acts on.
// Unknown fields are ignored, so the coordinator can grow without breaking an
// older CLI.
type hostAsk struct {
	ID           string     `json:"id"`
	Kind         string     `json:"kind"`
	Category     string     `json:"category"`
	Title        string     `json:"title"`
	Instructions string     `json:"instructions"`
	Explanation  string     `json:"explanation"`
	Verification string     `json:"verification"`
	ResultPath   string     `json:"resultPath"`
	TaskID       string     `json:"taskId"`
	Worker       string     `json:"worker"`
	Slug         string     `json:"slug"`
	WorkerSlug   string     `json:"workerSlug"`
	TargetSlug   string     `json:"targetSlug"`
	From         string     `json:"from"`
	Status       string     `json:"status"`
	Script       *askScript `json:"script"`
}

func (a hostAsk) owner() string {
	// The coordinator does not reliably attribute an ask to a worker: a human
	// action row carries no worker field at all, and only a proposal carries
	// `from`. Read every spelling that has ever appeared and treat "no owner"
	// as unattributed rather than as a mismatch.
	for _, v := range []string{a.Worker, a.Slug, a.WorkerSlug, a.TargetSlug, a.From} {
		if s := strings.TrimSpace(v); s != "" {
			return s
		}
	}
	return ""
}

// terminalStatuses are the states an ask can never come back from. Everything
// else is open and worth offering: the two halves of the queue use different
// vocabularies (approvals say "pending", human actions say "requested"), so an
// allowlist here silently drops work.
var terminalStatuses = map[string]bool{
	"completed": true,
	"rejected":  true,
	"cancelled": true,
	"canceled":  true,
	"expired":   true,
	"failed":    true,
	"withdrawn": true,
}

func (a hostAsk) open() bool {
	return !terminalStatuses[strings.ToLower(strings.TrimSpace(a.Status))]
}

// runnable reports whether this ask has something we can execute ourselves.
func (a hostAsk) runnable() bool {
	// An approval is a decision about a task, not a command for the host: there
	// is nothing to run, and the board is the right place to answer it.
	if a.Kind == "approval" {
		return false
	}
	if a.Script != nil {
		if a.Script.Kind == "file" {
			return strings.TrimSpace(a.Script.Path) != ""
		}
		return strings.TrimSpace(a.Script.Contents) != ""
	}
	// Legacy asks carry the command as prose in instructions.
	return a.Category == "host" && strings.TrimSpace(a.Instructions) != ""
}

func cmdAsk(args []string) error {
	if len(args) == 0 {
		return errors.New("usage: piso ask watch <worker-slug> [--all] [--once] [--yes] | piso ask list [--all] [--json]")
	}
	switch args[0] {
	case "watch":
		return cmdAskWatch(args[1:])
	case "list":
		return cmdAskList(args[1:])
	default:
		return errors.New("usage: piso ask watch <worker-slug> [--all] [--once] [--yes] | piso ask list [--all] [--json]")
	}
}

func fetchAsks() ([]hostAsk, error) {
	url := pisoconfig.GatewayURL() + "/api/v1/asks"
	resp, err := controlClient.Get(url)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("gateway %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var doc struct {
		Asks []hostAsk `json:"asks"`
	}
	if err := json.Unmarshal(body, &doc); err != nil {
		return nil, fmt.Errorf("decode asks: %w", err)
	}
	return doc.Asks, nil
}

func cmdAskList(args []string) error {
	fs := flag.NewFlagSet("ask list", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "every worker, not just the one named")
	asJSON := fs.Bool("json", false, "raw rows, for scripts")
	if err := fs.Parse(args); err != nil {
		return err
	}
	asks, err := fetchAsks()
	if err != nil {
		return err
	}
	slug := ""
	if fs.NArg() > 0 {
		slug = fs.Arg(0)
	}
	asks = selectAsks(asks, slug, *all, nil)
	if *asJSON {
		enc := json.NewEncoder(os.Stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(asks)
	}
	if len(asks) == 0 {
		fmt.Println("no pending asks")
		return nil
	}
	for _, a := range asks {
		owner := a.owner()
		if owner == "" {
			owner = "unattributed"
		}
		fmt.Printf("%s  %-9s %-13s %-11s %s\n", a.ID, a.Category, owner, a.Status, a.Title)
	}
	return nil
}

// selectAsks keeps the asks this watch is responsible for: open, runnable, and
// owned by the named worker unless --all was passed. An ask the coordinator did
// not attribute to anyone is offered rather than hidden, because "the gateway
// does not know who asked" is not a reason to make a person approve blind.
func selectAsks(asks []hostAsk, slug string, all bool, skipped map[string]bool) []hostAsk {
	out := make([]hostAsk, 0, len(asks))
	for _, a := range asks {
		if !a.open() {
			continue
		}
		if !a.runnable() {
			continue
		}
		if !all && slug != "" {
			if owner := a.owner(); owner != "" && owner != slug {
				continue
			}
		}
		if skipped[a.ID] {
			continue
		}
		out = append(out, a)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

func cmdAskWatch(args []string) error {
	fs := flag.NewFlagSet("ask watch", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	all := fs.Bool("all", false, "watch every worker, not just one")
	once := fs.Bool("once", false, "poll once and exit")
	yes := fs.Bool("yes", false, "run without the first confirmation (delivery is still confirmed)")
	interval := fs.Duration("interval", 2*time.Second, "poll interval")
	if err := fs.Parse(args); err != nil {
		return err
	}
	slug := ""
	if fs.NArg() > 0 {
		slug = fs.Arg(0)
	}
	if slug == "" && !*all {
		return errors.New("usage: piso ask watch <worker-slug> [--all]")
	}

	proj, err := pisoconfig.ProjectFromCWD()
	if err != nil {
		return err
	}
	dir := filepath.Join(proj.Dir, ".piso", "host-actions")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}

	in := bufio.NewReader(os.Stdin)
	skipped := map[string]bool{}
	scope := slug
	if *all {
		scope = "all workers"
	}
	fmt.Printf("piso: watching asks for %s (project %s)\n", scope, proj.Dir)

	for {
		asks, err := fetchAsks()
		if err != nil {
			fmt.Fprintf(os.Stderr, "piso: %v\n", err)
		}
		for _, a := range selectAsks(asks, slug, *all, skipped) {
			if err := handleAsk(in, a, proj.Dir, dir, *yes); err != nil {
				fmt.Fprintf(os.Stderr, "piso: %s: %v\n", a.ID, err)
			}
			// handleAsk records its own outcome; a skip or a failed delivery
			// must not re-prompt on the next poll of the same ask.
			skipped[a.ID] = true
		}
		if *once {
			return nil
		}
		time.Sleep(*interval)
	}
}

// handleAsk runs the two-phase loop for a single ask.
func handleAsk(in *bufio.Reader, a hostAsk, projectDir, logDir string, yes bool) error {
	printAsk(a)

	script, cmd, err := resolveCommand(a, projectDir)
	if err != nil {
		// Nothing safe to run: still let the person resolve it by hand.
		fmt.Printf("  cannot run automatically: %v\n", err)
		return offerManualResolution(in, a, logDir)
	}
	fmt.Printf("\n  sha256 %s  (of the bytes above)\n", shortHash(script))
	fmt.Println()

	if !yes {
		choice := prompt(in, "  [r]un  [s]kip  [d]eny  › ", "s", "r", "s", "d")
		switch choice {
		case "s":
			fmt.Println("  skipped; it stays pending on the board")
			return nil
		case "d":
			return reject(in, a, "")
		}
	}
	// Nothing is re-fetched between the two prompts, so the bytes that run are
	// the bytes whose hash was printed.
	log, err := runScript(cmd, projectDir, logDir, a.ID)
	if log != nil {
		log.hash = shortHash(script)
		log.lang = scriptLanguage(a, script)
	}
	if err != nil {
		fmt.Fprintf(os.Stderr, "  run failed to start: %v\n", err)
		return offerManualResolution(in, a, logDir)
	}

	return offerDelivery(in, a, log, projectDir)
}

// scriptLanguage names what ran, for the digest: the declared language of an
// inline script, or the interpreter implied by a file.

func scriptLanguage(a hostAsk, executed string) string {
	if a.Script == nil {
		return "bash (instructions)"
	}
	if a.Script.Kind == "file" {
		return filepath.Base(a.Script.Path)
	}
	if strings.TrimSpace(a.Script.Language) != "" {
		return a.Script.Language
	}
	return "bash"
}

func printAsk(a hostAsk) {
	owner := a.owner()
	if owner == "" {
		owner = "unattributed"
	}

	fmt.Printf("\n  %s\n", dim(strings.Repeat("─", 66)))
	fmt.Printf("  \033[1m%s\033[0m\n", a.Title)
	fmt.Printf("  %s · %s\n", owner, a.Category)
	fmt.Printf("  %s\n", dim(a.ID))
	fmt.Printf("  %s\n\n", dim(a.blocking()))

	if e := strings.TrimSpace(a.Explanation); e != "" {
		fmt.Println("  Why")
		for _, line := range wrap(e, 74) {
			fmt.Printf("    %s\n", line)
		}
		fmt.Println()
	}

	// The script is printed whole. It is the thing being approved: a preview
	// that stops at 24 lines is an approval of something other than what runs,
	// and the interesting part of a long script is usually at the end.
	if a.Script != nil {
		label := a.Script.Filename
		body := a.Script.Contents
		switch a.Script.Kind {
		case "file":
			label = a.Script.Path
			body = "(read from " + a.Script.Path + " on the host)"
		}
		lang := a.Script.Language
		if lang == "" {
			lang = "bash"
		}
		fmt.Printf("  Script  %s (%s, %s)\n", label, lang, plural(lineCount(a.Script.Contents), "line"))
		for _, line := range strings.Split(strings.TrimRight(body, "\n"), "\n") {
			fmt.Printf("  \033[2m│\033[0m %s\n", line)
		}
		fmt.Println()
	} else if s := strings.TrimSpace(a.Instructions); s != "" {
		fmt.Println("  Command")
		for _, line := range strings.Split(strings.TrimRight(s, "\n"), "\n") {
			fmt.Printf("  \033[2m│\033[0m %s\n", line)
		}
		fmt.Println()
	}

	if a.Verification != "" {
		fmt.Printf("  Writes to   %s\n", a.Verification)
	}
}

// blocking says what skipping this ask costs, which the terminal cannot see
// otherwise: an untracked ask is free to ignore, a task-linked one leaves a
// worker waiting forever.
func (a hostAsk) blocking() string {
	if strings.TrimSpace(a.TaskID) == "" {
		return "untracked · skipping blocks nothing"
	}
	return "blocks task " + a.TaskID
}

func plural(n int, word string) string {
	if n == 1 {
		return "1 " + word
	}
	return fmt.Sprintf("%d %ss", n, word)
}

// resolveCommand turns the ask into something exec can run, and the bytes worth
// hashing for display. Both the inline contents and an interpreted file are
// executed exactly as shown.
func resolveCommand(a hostAsk, projectDir string) (script string, cmd *exec.Cmd, err error) {
	if a.Script != nil {
		switch a.Script.Kind {
		case "inline":
			body := a.Script.Contents
			if strings.TrimSpace(body) == "" {
				return "", nil, errors.New("inline script is empty")
			}
			interp, err := interpreterFor(a.Script.Language, a.Script.Filename, projectDir)
			if err != nil {
				return "", nil, err
			}
			return body, exec.Command(interp[0], append(interp[1:], "-c", body)...), nil
		case "file":
			path, err := insideProject(a.Script.Path, projectDir)
			if err != nil {
				return "", nil, err
			}
			body, err := os.ReadFile(path)
			if err != nil {
				return "", nil, err
			}
			return string(body), exec.Command(path), nil
		default:
			return "", nil, fmt.Errorf("unknown script kind %q", a.Script.Kind)
		}
	}
	body := strings.TrimSpace(a.Instructions)
	interp, err := interpreterFor("bash", "", projectDir)
	if err != nil {
		return "", nil, err
	}
	return body, exec.Command(interp[0], append(interp[1:], "-c", body)...), nil
}

// interpreterFor picks the interpreter for a declared language. Only languages
// we can hand a `-c` body to are accepted; anything else has to be a file.
func interpreterFor(language, filename, projectDir string) ([]string, error) {
	lang := strings.ToLower(strings.TrimSpace(language))
	if lang == "" && filename != "" {
		switch strings.ToLower(filepath.Ext(filename)) {
		case ".sh", ".bash":
			lang = "bash"
		case ".py":
			lang = "python3"
		case ".ps1":
			lang = "powershell"
		}
	}
	switch lang {
	case "bash", "sh", "shell":
		return []string{"bash", "--noprofile", "--norc"}, nil
	case "zsh":
		return []string{"zsh", "-f"}, nil
	case "python", "python3":
		return []string{"python3"}, nil
	case "powershell", "pwsh":
		return []string{"pwsh", "-NoProfile", "-Command"}, nil
	}
	return nil, fmt.Errorf("no interpreter for language %q; use a file script or run it yourself", language)
}

// insideProject rejects paths that leave the project, matching the gateway's
// rule for what it will accept as a host path.
func insideProject(p, projectDir string) (string, error) {
	p = strings.TrimSpace(p)
	if p == "" {
		return "", errors.New("script path is empty")
	}
	if filepath.IsAbs(p) {
		return "", fmt.Errorf("script path %q must be project-relative", p)
	}
	full := filepath.Join(projectDir, filepath.FromSlash(p))
	rel, err := filepath.Rel(projectDir, full)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("script path %q leaves the project", p)
	}
	return full, nil
}

// capture keeps the head and tail of a stream and an exact count, so a
// thousand-line build is still summarisable without holding all of it.
type capture struct {
	head     []string
	tail     []string
	count    int
	headCap  int
	tailCap  int
	maxBytes int
	bytes    int
}

func newCapture() *capture {
	return &capture{headCap: 20, tailCap: 40, maxBytes: 1 << 20}
}

func (c *capture) add(line string) {
	c.count++
	c.bytes += len(line) + 1
	if len(c.head) < c.headCap {
		c.head = append(c.head, line)
		return
	}
	if len(c.tail) == c.tailCap {
		copy(c.tail, c.tail[1:])
		c.tail = c.tail[:c.tailCap-1]
	}
	c.tail = append(c.tail, line)
}

// lines returns the whole stream in order when it was small enough to keep.
func (c *capture) lines() []string {
	return append(append([]string{}, c.head...), c.tail...)
}

type runLog struct {
	exit    int
	lang    string
	hash    string
	dur     time.Duration
	out     *capture
	err     *capture
	outPath string
	errPath string
	logErr  error
}

func runScript(cmd *exec.Cmd, projectDir, logDir, id string) (*runLog, error) {
	short := id
	if len(short) > 12 {
		short = short[:12]
	}
	log := &runLog{
		out:     newCapture(),
		err:     newCapture(),
		outPath: filepath.Join(logDir, short+".out.log"),
		errPath: filepath.Join(logDir, short+".err.log"),
	}
	outFile, err := os.Create(log.outPath)
	if err != nil {
		return nil, err
	}
	defer outFile.Close()
	errFile, err := os.Create(log.errPath)
	if err != nil {
		return nil, err
	}
	defer errFile.Close()

	scanOut := newStreamScanner(log.out)
	scanErr := newStreamScanner(log.err)
	cmd.Dir = projectDir
	cmd.Stdin = os.Stdin // sudo and ssh-agent prompts belong to the person
	cmd.Stdout = io.MultiWriter(os.Stdout, outFile, scanOut)
	cmd.Stderr = io.MultiWriter(os.Stderr, errFile, scanErr)

	start := time.Now()
	runErr := cmd.Run()
	log.dur = time.Since(start)
	scanOut.flush()
	scanErr.flush()

	log.exit = 0
	if runErr != nil {
		var exitErr *exec.ExitError
		if errors.As(runErr, &exitErr) {
			log.exit = exitErr.ExitCode()
		} else {
			return nil, runErr
		}
	}
	log.logErr = appendRunNote(outFile, log)
	return log, nil
}

// appendRunNote records the run in the log itself, so a person reading the file
// tomorrow sees how it ended without consulting the CLI's state.
func appendRunNote(outFile *os.File, log *runLog) error {
	_, err := fmt.Fprintf(outFile, "\n# exit %d after %s\n", log.exit, log.dur.Round(time.Millisecond))
	return err
}

// streamScanner splits a live stream into lines for capture without buffering
// the whole thing. A partial final line is flushed when the command exits.
type streamScanner struct {
	c   *capture
	buf []byte
}

func newStreamScanner(c *capture) *streamScanner { return &streamScanner{c: c} }

func (s *streamScanner) Write(p []byte) (int, error) {
	s.buf = append(s.buf, p...)
	for {
		i := bytes.IndexByte(s.buf, '\n')
		if i < 0 {
			break
		}
		s.c.add(string(s.buf[:i]))
		s.buf = s.buf[i+1:]
	}
	// A single gigantic line must not grow without bound.
	if len(s.buf) > 4096 {
		s.c.add(string(s.buf))
		s.buf = s.buf[:0]
	}
	return len(p), nil
}

func (s *streamScanner) flush() {
	if len(s.buf) > 0 {
		s.c.add(string(s.buf))
		s.buf = s.buf[:0]
	}
}

const (
	// The coordinator stores evidence through SanitizeLabel: control characters
	// (newlines included) collapse to spaces, and the whole string is cut at 500
	// bytes. A digest designed as several lines therefore reaches the worker as
	// one flattened string, and anything past the cut is gone. Budget for that
	// here instead of finding out on the far side: one line, log path first.
	digestMaxBytes = 480
	// One pathological line must not consume the whole budget.
	digestLineBytes = 160
)

// buildDigest is what the worker will read. It answers "did it work, and if not
// what said so" in one line, and names the full log, because the digest is
// capped at 500 bytes downstream and the worker can read the file through the
// shared mount.
//
// The log path is emitted first, immediately after the counts: it is the only
// part of the message that survives if anything truncates again, and it is the
// only part the worker cannot reconstruct.
func buildDigest(log *runLog, projectDir string) string {
	var b strings.Builder
	fmt.Fprintf(&b, "exit %d · %s · %s · out %d/err %d · %s · log %s",
		log.exit, log.lang, trimHash(log.hash), log.out.count, log.err.count,
		log.dur.Round(time.Millisecond), relTo(projectDir, log.outPath))

	// Stderr explains a failure; stdout shows what a success produced. Keep the
	// lines closest to the end, which is where the error or the result is.
	addSection(&b, "stderr", tailLines(log.err, 6))
	addSection(&b, "stdout", tailLines(log.out, 4))
	return scrub(b.String())
}

// trimHash trims a digest hash to the part a person can compare by eye.
func trimHash(h string) string {
	if h == "" {
		return "?"
	}
	if len(h) > 12 {
		return h[:12]
	}
	return h
}

// addSection appends " | label: a · b · c" while the budget allows, so a single
// verbose command cannot crowd out the header that names the log.
func addSection(b *strings.Builder, label string, lines []string) {
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if len(line) > digestLineBytes {
			line = line[:digestLineBytes] + "…"
		}
		candidate := " | " + label + ": " + strings.Join(append(kept, line), " · ")
		if b.Len()+len(candidate) > digestMaxBytes {
			break
		}
		kept = append(kept, line)
	}
	if len(kept) == 0 {
		return
	}
	fmt.Fprintf(b, " | %s: %s", label, strings.Join(kept, " · "))
}

func headLines(c *capture, n int) []string {
	all := c.head
	if n > len(all) {
		n = len(all)
	}
	return all[:n]
}

func tailLines(c *capture, n int) []string {
	all := c.tail
	if c.count <= c.headCap {
		all = c.head
	}
	if n > len(all) {
		n = len(all)
	}
	return all[len(all)-n:]
}

// placeholders are secrets the gateway substitutes. They are not real
// credentials, but they still should not be copied around in a summary.
var placeholderRe = regexp.MustCompile(`piso_[A-Za-z0-9_\-]{6,}`)

func scrub(s string) string {
	return placeholderRe.ReplaceAllString(s, "piso_…")
}

func clip(s string, maxLines, maxBytes int) string {
	lines := strings.Split(s, "\n")
	truncated := false
	if len(lines) > maxLines {
		lines = lines[:maxLines]
		truncated = true
	}
	out := strings.Join(lines, "\n")
	if len(out) > maxBytes {
		out = out[:maxBytes]
		if i := strings.LastIndexByte(out, '\n'); i > 0 {
			out = out[:i]
		}
		truncated = true
	}
	if truncated {
		out += "\n[digest truncated; the full log is on disk]"
	}
	return out
}

// offerDelivery is the second, non-skippable human decision: what the worker is
// told. delivery is never automatic, not even with --yes.
func offerDelivery(in *bufio.Reader, a hostAsk, log *runLog, projectDir string) error {
	digest := buildDigest(log, projectDir)
	for {
		// Show the exact bytes that will be stored, only wrapped for the
		// terminal: the coordinator flattens the summary to one line, so a
		// prettier multi-line preview would be a preview of something else.
		fmt.Printf("\n  --- what the worker will see (%d bytes) ---\n", len(digest))
		for _, line := range wrapKeep(digest, 74) {
			fmt.Printf("  %s\n", line)
		}
		fmt.Println()
		choice := prompt(in, "  [d]eliver this/[e]dit/[o]pen full log/[r]eject/[s]kip: ", "d", "d", "e", "o", "r", "s")
		switch choice {
		case "s":
			fmt.Println("  not delivered; the answer stays pending and this ask will be skipped")
			return nil
		case "o":
			fmt.Printf("  %s\n  %s\n", log.outPath, log.errPath)
			if body, err := os.ReadFile(log.outPath); err == nil {
				for _, line := range head(strings.Split(string(body), "\n"), 120) {
					fmt.Printf("  │ %s\n", line)
				}
			}
			if body, err := os.ReadFile(log.errPath); err == nil && len(body) > 0 {
				fmt.Println("  │ --- stderr ---")
				for _, line := range head(strings.Split(string(body), "\n"), 60) {
					fmt.Printf("  │ %s\n", line)
				}
			}
		case "e":
			edited := editDigest(in, digest)
			if strings.TrimSpace(edited) == "" {
				fmt.Println("  empty; keeping the original digest")
				continue
			}
			edited = strings.Join(strings.Fields(edited), " ")
			if len(edited) > 500 {
				fmt.Printf("  %d bytes; the coordinator keeps 500 and would cut the rest\n", len(edited))
			}
			digest = scrub(edited)
		case "r":
			return reject(in, a, "")
		case "d":
			return deliver(a, digest)
		}
	}
}

// editDigest lets a person trim the summary before it is sent. Line-based, not
// an editor: this is a few sentences, and dropping the noisy lines is the whole
// point.
func editDigest(in *bufio.Reader, digest string) string {
	fmt.Println("  paste the replacement summary, then a line containing only '.' (empty line keeps a blank line):")
	var out []string
	for {
		line, err := in.ReadString('\n')
		line = strings.TrimRight(line, "\r\n")
		if line == "." || (err != nil && line == "") {
			break
		}
		out = append(out, line)
		if err != nil {
			break
		}
	}
	return strings.Join(out, "\n")
}

func deliver(a hostAsk, summary string) error {
	body, _ := json.Marshal(map[string]any{
		"status":   "completed",
		"evidence": map[string]string{"summary": summary},
	})
	if err := resolveAsk(a.ID, body); err != nil {
		return err
	}
	fmt.Println("  delivered; the worker resumes with that summary")
	return nil
}

func reject(in *bufio.Reader, a hostAsk, reason string) error {
	if reason == "" {
		fmt.Print("  reason for the worker (optional): ")
		line, _ := in.ReadString('\n')
		reason = strings.TrimSpace(line)
	}
	body, _ := json.Marshal(map[string]any{
		"status":   "rejected",
		"evidence": map[string]string{"summary": reason},
	})
	if err := resolveAsk(a.ID, body); err != nil {
		return err
	}
	fmt.Println("  rejected")
	return nil
}

// offerManualResolution covers the asks we will not run ourselves: the person
// can still report what they did, which is the old dashboard flow.
func offerManualResolution(in *bufio.Reader, a hostAsk, logDir string) error {
	choice := prompt(in, "  [d]one by hand/[r]eject/[s]kip: ", "s", "d", "r", "s")
	switch choice {
	case "d":
		fmt.Println("  describe what happened (one line):")
		line, _ := in.ReadString('\n')
		return deliver(a, strings.TrimSpace(line))
	case "r":
		return reject(in, a, "")
	}
	fmt.Println("  left pending")
	return nil
}

func resolveAsk(id string, body []byte) error {
	url := pisoconfig.GatewayURL() + "/api/v1/asks/human-actions/" + id + "/resolve"
	req, err := http.NewRequest(http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := controlClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<16))
	// A second watcher or a dashboard click already answered this ask. That is a
	// benign race, not a failure: the worker has its answer either way.
	if resp.StatusCode == http.StatusConflict {
		fmt.Println("  already decided elsewhere; leaving it alone")
		return nil
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("gateway %d: %s", resp.StatusCode, strings.TrimSpace(string(out)))
	}
	return nil
}

func prompt(in *bufio.Reader, label string, def string, allowed ...string) string {
	for {
		fmt.Print(label)
		line, err := in.ReadString('\n')
		line = strings.ToLower(strings.TrimSpace(line))
		if line == "" && def != "" {
			return def
		}
		for _, a := range allowed {
			if line == a {
				return a
			}
		}
		if err != nil {
			return def
		}
	}
}

func shortHash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func relTo(base, path string) string {
	rel, err := filepath.Rel(base, path)
	if err != nil {
		return path
	}
	return filepath.ToSlash(rel)
}

func lineCount(s string) int {
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

func head(lines []string, n int) []string {
	if n > len(lines) {
		n = len(lines)
	}
	return lines[:n]
}

// wrap folds prose at width, keeping existing line breaks.
func wrap(s string, width int) []string {
	var out []string
	for _, line := range strings.Split(s, "\n") {
		out = append(out, wrapKeep(line, width)...)
	}
	out = append(out, "")
	return out[:len(out)-1]
}

func wrapKeep(s string, width int) []string {
	if len(s) <= width {
		return []string{s}
	}
	var out []string
	cur := ""
	for _, word := range strings.Fields(s) {
		if cur == "" {
			cur = word
			continue
		}
		if len(cur)+1+len(word) > width {
			out = append(out, cur)
			cur = word
			continue
		}
		cur += " " + word
	}
	if cur != "" {
		out = append(out, cur)
	}
	return out
}

func dim(s string) string { return "\033[2m" + s + "\033[0m" }

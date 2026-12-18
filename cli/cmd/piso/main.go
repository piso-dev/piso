// Command piso is the piso CLI: `piso up` starts gateway + worker for the
// current directory, `piso attach` enters the worker running pi, and the rest
// control the gateway (secrets, expose, logs, dashboard).
package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"piso/cli/internal/dockernet"
	"piso/cli/internal/piprofile"
	"piso/cli/internal/pisoconfig"
	"piso/cli/internal/pkgstamp"
	"piso/cli/internal/workerhash"
	sharedprofile "piso/internal/piprofile"
	"piso/internal/technocore"
)

var version = "dev"

func main() {
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd := os.Args[1]
	args := os.Args[2:]
	var err error
	switch cmd {
	case "up":
		err = cmdUp(args)
	case "down":
		err = cmdDown(args)
	case "attach":
		err = cmdAttach(args)
	case "status":
		err = cmdStatus(args)
	case "secrets":
		err = cmdSecrets(args)
	case "expose":
		err = cmdExpose(args)
	case "sync":
		err = cmdSync(args)
	case "logs":
		err = cmdLogs(args)
	case "dashboard":
		err = cmdDashboard(args)
	case "ask":
		err = cmdAsk(args)
	case "gateway":
		err = cmdGateway(args)
	case "worker":
		err = cmdWorker(args)
	case "setup":
		err = cmdSetup(args)
	case "harden":
		err = cmdHarden(args)
	case "update":
		err = cmdUpdate(args)
	case "whitenoise":
		err = cmdWhiteNoise(args)
	case "version":
		fmt.Println("piso", version)
	case "help", "-h", "--help":
		usage()
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "piso:", err)
		os.Exit(1)
	}
}

func usage() {
	fmt.Print(`piso — isolate an AI agent in a Docker worker behind a MITM gateway

Usage:
  piso up [dir] [--name n] [--proxy-port N] [--ctrl-port N] [--ingress-port N]
                         [--reset-worker-key] [--app-env-file path]
                         ensure gateway + worker for [dir] (default: cwd).
                         Name defaults to the git origin repo, else the folder.
                         Confirms the name when that worker does not exist (--name skips).
                         --reset-worker-key deletes the channel key on the agent
                         volume before recreate; the next boot generates a new one.
                         --app-env-file selects the sidecar env file to inspect
                         (relative to the project root); otherwise searches nested env files.
                         Reports found locations without stopping or changing files.
                         Refuses worker startup if workspace files contain exact
                         vault values, or the vault check cannot complete.
  piso down              stop this project's worker (gateway stays up)
  piso attach [dir] [--shell] [--new] [--session <id|path>]
                         enter the worker and run pi (new session if none exist;
                         dir picks the worker mounted on that directory, --new
                         forces a fresh one, --session opens a specific one,
                         --shell drops into bash)
  piso status            show gateway + worker state
  piso secrets list|add|rm|share|publish
  piso up [dir] --secret-group <name-or-id> | --choose-secret-group
                         manage gateway secrets (real values never leave it;
                         share/publish wrap ciphertext for other gateways)
  piso secrets add ... --workers label-a,label-b
                         grant local worker labels; stored with this gateway's
                         identity on sync, not automatically granted to same-
                         label workers on other gateways
  piso expose <port> [--name n]  reverse-proxy a worker port as https://n.piso.local
  piso sync [--watch]     reconcile /etc/hosts with gateway routes; --watch keeps
                           syncing live as auto routes appear/expire
  piso sync daemon[-status|-restart|-stop|-uninstall]
                           manage the global hosts-sync service (auto-starts on
                           piso up; run restart manually after a sudo make install)
  piso logs [--follow]   tail the gateway request log (SSE when --follow)
  piso dashboard         open the gateway web UI (https://piso.local)
  piso ask watch <worker-slug> [--all] [--once] [--yes] [--interval 2s]
                         sit on pending host asks for that worker: show the
                         script, run it on the host after confirming, then
                         confirm the digest that is sent back to the worker.
                         Running and delivering are two separate approvals.
  piso ask list [worker-slug] [--all] [--json]
                         print pending asks without acting on them
  piso gateway launch [--name n] [--server url] [--no-qr] [--standalone] [--url https://host]
                         pair this machine (QR + fingerprint; phone approves).
                         --standalone marks an always-on host that can run
                         launched workers, and turns the project-manager monitor
                         off (the monitor is a worker; it must not share a host
                         with the vault). --url is a public worker-facing HTTPS
                         endpoint (implies --standalone). Omit the port when a
                         front proxy (Caddy on 443) forwards to the gateway.
                         Without --url, remote workers reverse-tunnel through
                         the coordinator.
  piso gateway status    show technocore enrollment and dashboard login state
  piso gateway auth enroll [--host h] [--ttl 10m]
                         print a single-use link that registers a passkey or a
                         nostr signer for the dashboard. Root on the gateway host
                         is what authorises it; nothing is emailed or logged.
  piso gateway auth add-nostr [--label L] <pubkey|npub>...
                         add a nostr key from the host, no browser. Run it on
                         each gateway the key should work on: the key is
                         portable, the authorisation is per-gateway.
  piso gateway auth status        who may sign in (host-signed)
  piso gateway auth logout-all    revoke every dashboard session at once
  piso gateway auth remove <id>   delete one credential
  piso worker launch --server url [--name n] [--ca file]
                         [--no-ca-fetch] [--no-qr] [workspace-dir]
                         --server is required and names the coordinator.
                         enroll a cloud-ship worker on THIS machine and attach it
                         to an available standalone gateway (never this host).
                         Refuses if this machine is already a standalone gateway.
                         Defaults to ~/piso-work: a scratch root that tasks clone
                         repositories into, named after the machine (or --name),
                         not after a project.
  piso worker status [dir] [--name n]
                         show this project's worker enrollment
  piso setup [--rebuild] [--no-monitor|--monitor]
                         import leftover data and (with --rebuild) recreate the
                         gateway. --no-monitor leaves out the project-manager
                         worker (persisted in host.json; PISO_MONITOR=0 does the
                         same for one run). A standalone gateway host never runs
                         it: the monitor is a worker, so placement standalone
                         forces it off and --monitor only warns there.
  piso harden [--role R] --admin-ips CIDR[,CIDR...] [--allow-users L] [--dry-run]
                         harden THIS host: key-only SSH, ufw limited to the
                         role's ports and ADMIN_IPS, unattended upgrades. Run as
                         root (it elevates with sudo). --role is gateway|worker|
                         coordinator|gateway+worker|gateway+coordinator; the
                         default detects the piso containers. The coordinator
                         host has no piso CLI, so run
                         'make harden ROLE=coordinator ADMIN_IPS=...' there.
  piso update [version] [--dry-run] [--force]  refresh host extensions, pin a pi version,
                         rebuild the shared worker image once, and recreate every worker
                         that is enabled on this host (including the monitor unless
                         PISO_MONITOR=0; its in-flight pi is killed). Confirm before
                         applying.
  piso whitenoise build|start|status
                         build, run, or report the White Noise connector image.
                         'piso up' never starts White Noise and no gateway start
                         builds it: the connector image carries a Rust build of
                         upstream Marmot, so it is built once, explicitly, and
                         reused from then on.

Host ports default to 8080 (proxy), 80 (plain control API for the CLI) and 443
(TLS web: dashboard at https://piso.local AND every route at
https://<label>.piso.local, dispatched by Host — no port in any URL). Browsers
need the gateway CA trusted for the TLS listener; piso up/update prints the
command. 8082 remains as the legacy ingress alias.
On Windows the control port defaults to 8081 (port 80 is often reserved).
If a port is taken, piso up exits with the flag to override
(--proxy-port, --ctrl-port, --ingress-port, --web-tls-port). Env: PISO_*_PORT.
On a standalone gateway the web-TLS port is auto-picked off a front proxy's 443
and a warning names the pin; an explicit 443 is never overridden.
make install (Unix) or scripts/install.ps1 (Windows) runs piso setup --rebuild
so an existing install is replaced in place (binaries, share tree, gateway
image, and state.json schema).
`)
}

// ---- up / down ----

func cmdUp(args []string) error {
	opts, err := parseUpArgs(args)
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(opts.Dir)
	if err != nil {
		return err
	}
	proj, err := pisoconfig.Resolve(abs)
	if err != nil {
		return err
	}
	slug, err := chooseWorkerSlug(proj.Dir, opts.Name, "")
	if err != nil {
		return err
	}
	proj.Slug = slug
	if home, err := pisoconfig.Home(); err == nil {
		fmt.Printf("piso: using %s\n", home)
	}
	fmt.Printf("piso: project %q (slug %s)\n", proj.Dir, proj.Slug)

	// A standalone gateway host never runs a worker: it may be root elsewhere,
	// and a worker must not share a host with the vault. So `piso up` there
	// means "bring the gateway up" — the same thing `piso setup --rebuild`
	// does — and the per-project worker is skipped with a pointer at the
	// supported path (a different machine, `piso worker launch`).
	standaloneGatewayHost := pisoconfig.IsStandaloneGatewayHost()

	if err := dockernet.AssertLinuxEngine(); err != nil {
		return err
	}
	ports, adj, err := pisoconfig.ResolveHostPortsReport(opts.Ports)
	if err != nil {
		return err
	}
	printPortAdjustment(adj)
	if err := pisoconfig.EnsurePisoLocal(); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: %v\n", err)
		fmt.Fprintf(os.Stderr, "piso: dashboard loopback: %s\n", pisoconfig.ControlAPIURL())
	}
	// Both files exist only for containers this host will actually run: a
	// placeholders.env written for one that never starts is how a stale
	// piso_<slug>_… placeholder ends up in the secrets vault.
	if !standaloneGatewayHost {
		if err := pisoconfig.EnsureWorkerPlaceholdersEnv(proj.Slug); err != nil {
			return err
		}
	}
	if pisoconfig.MonitorEnabled() {
		if err := pisoconfig.EnsureWorkerPlaceholdersEnv("monitor"); err != nil {
			return err
		}
	}
	if err := pisoconfig.EnsurePiProfileFiles(); err != nil {
		return err
	}
	if err := pisoconfig.EnsureCAFiles(); err != nil {
		return err
	}
	// If our control plane is already healthy, the host ports are ours.
	// Otherwise fail before compose if something else owns them.
	if !healthy(pisoconfig.ControlAPIURL()) {
		if err := pisoconfig.CheckHostPortsFree(ports); err != nil {
			return err
		}
	}

	// 0. Build the shared worker image BEFORE the gateway: the gateway compose
	// includes a monitor service that runs `image: piso-worker`, so the image
	// must exist before `docker compose up -f gateway.yaml` creates it. On a
	// fresh machine this is the first build; otherwise it's a cheap no-op.
	if upNeedsWorkerImage(standaloneGatewayHost, pisoconfig.MonitorEnabled()) {
		if n, err := prepareWorkerBuild(); err != nil {
			return err
		} else if n > 0 {
			fmt.Printf("piso: baking %d host extensions into the worker image\n", n)
		}
		if workerNeedsBuild() {
			fmt.Println("piso: building shared worker image")
			if err := buildSharedWorker(); err != nil {
				return err
			}
		}
	}

	// 1. gateway (shared, one per machine). Compose will not flip Internal on
	// an already-created piso_vpc, so tear down a leaky one first. No White
	// Noise: it is not used locally, and starting it here made a `piso up`
	// depend on a Rust build of upstream Marmot. `piso whitenoise start` runs it.
	if err := startGateway(false, false); err != nil {
		return err
	}
	if err := waitGatewayHealthy(); err != nil {
		return err
	}
	// The privileged hosts-sync daemon owns /etc/hosts and reconciles on the
	// gateway's route stream. When it is already running, a direct write here
	// would fail for an unprivileged user and warn about a job that is already
	// handled, so skip it. Without a ready daemon, fall back to a one-shot write.
	if st, err := pisoconfig.SyncDaemonStatus(); err == nil && st.Running && st.Ready {
		fmt.Printf("piso: hosts sync daemon: ready (pid %s)\n", st.Pid)
	} else if err := syncIngressHosts(); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: hosts sync: %v\n", err)
	}
	if err := syncPiProfile(); err != nil {
		return err
	}
	if standaloneGatewayHost {
		fmt.Println("piso: gateway up; no worker on this host (standalone gateway — " +
			"run `piso worker launch` on another machine)")
		printTrustCAHint()
		return nil
	}
	// The gateway must be available to compare workspace bytes with its vault.
	// Gateway-only startup above has no project mount and is exempt.
	if err := checkWorkspacePreflight(os.Stderr, os.Stdin, proj.Dir); err != nil {
		return err
	}
	// 2. worker (per-project). The image is already built (step 0); just render
	// the project's compose and create the container. After buildSharedWorker
	// stamps piso.worker.hash, startup uses --no-build rather than letting
	// Compose compile implicitly or use a different cache key and redo
	// apt/bun/npm.
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	workerFile, err := pisoconfig.WriteWorkerCompose(proj)
	if err != nil {
		return err
	}
	upArgs := []string{"compose", "-f", workerFile, "-p", "piso-" + proj.Slug, "up", "-d", "--no-build", "-t", "0"}
	if err := runEnv("docker", upArgs, composeEnv); err != nil {
		return fmt.Errorf("worker up: %w", err)
	}
	// Register the worker's slug↔IP identity with the gateway so request logs
	// can be tagged with the project slug. Refreshed on every `piso up`.
	if err := registerWorkerWithGateway(proj); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: worker registration: %v\n", err)
	}
	// Compose up returns when the container is created, NOT when the
	// entrypoint has copied ~650MB of extensions into a fresh agent volume.
	// Attach before that finishes is the first-start exit 137.
	if err := waitWorkerReady(proj.WorkerName()); err != nil {
		return err
	}
	if err := chooseSecretGroup(proj.Slug, opts.SecretGroup, opts.ChooseSecretGroup); err != nil {
		return fmt.Errorf("secret sharing: %w", err)
	}
	fmt.Printf("piso: worker %s ready. Run `piso attach`.\n", proj.WorkerName())
	appSlug, err := prepareApplication(proj)
	if err != nil {
		return fmt.Errorf("application environment: %w", err)
	}
	caFile, envFile, tokenFile, err := appEnvPaths(appSlug)
	if err != nil {
		return fmt.Errorf("application environment: %w", err)
	}
	if appEnvConfigured(os.Stdout, proj.Dir, opts.AppEnvFile, caFile, envFile, tokenFile) {
		return nil
	}
	return printAppEnv(os.Stdout, appSlug)
}

// upNeedsWorkerImage decides whether `piso up` pays for the shared worker image
// build. It is needed exactly when this host will run a piso-worker container:
// the project's own worker (never on a standalone gateway host), or the monitor
// (only where placement does not forbid it).
func upNeedsWorkerImage(standaloneGatewayHost, monitorEnabled bool) bool {
	return !standaloneGatewayHost || monitorEnabled
}

type upOpts struct {
	Dir            string
	Name           string
	Ports          pisoconfig.HostPorts
	ResetWorkerKey bool
	AppEnvFile     string
 SecretGroup string
 ChooseSecretGroup bool
}

// parseUpArgs reads `piso up [dir] [--name n] [--proxy-port N] [--ctrl-port N] [--ingress-port N]`.
// Port flags of 0 mean "keep saved / default".
func parseUpArgs(args []string) (upOpts, error) {
	fs := flag.NewFlagSet("up", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	var opts upOpts
	fs.StringVar(&opts.Name, "name", "", "worker slug (first piso up only)")
 fs.StringVar(&opts.SecretGroup,"secret-group","","join this secret group (name or ID)")
 fs.BoolVar(&opts.ChooseSecretGroup,"choose-secret-group",false,"revisit secret group membership")
	fs.IntVar(&opts.Ports.Proxy, "proxy-port", 0, "host port for the egress proxy")
	fs.IntVar(&opts.Ports.Control, "ctrl-port", 0, "host port for the dashboard / control API")
	fs.IntVar(&opts.Ports.Ingress, "ingress-port", 0, "host port for name.piso.local ingress")
	fs.IntVar(&opts.Ports.WebTLS, "web-tls-port", 0, "host port for the TLS dashboard/ingress listener (default 443)")
	fs.BoolVar(&opts.ResetWorkerKey, "reset-worker-key", false, "delete the worker channel key before recreate")
	fs.StringVar(&opts.AppEnvFile, "app-env-file", "", "sidecar env file to inspect, relative to the project root (default: discover nested env files)")
	if err := fs.Parse(args); err != nil {
		return upOpts{}, err
	}
	opts.Dir = "."
	if rest := fs.Args(); len(rest) > 0 {
		opts.Dir = rest[0]
	}
	return opts, nil
}

// registerWorkerWithGateway tells the gateway this worker's name/slug and its
// vpc IPs, so the proxy can tag request logs with the slug. Best-effort: a
// failure here must never fail `piso up`.
func registerWorkerWithGateway(proj pisoconfig.Project) error {
	ips, err := dockernet.ContainerIPs(proj.WorkerName())
	if err != nil {
		return err
	}
	body, _ := json.Marshal(pisoconfig.WorkerIn{
		Name: proj.WorkerName(), Slug: proj.Slug, Dir: proj.Dir, IPs: ips,
	})
	gw := pisoconfig.GatewayURL()
	resp, err := controlClient.Post(gw+"/api/v1/workers", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("gateway %d %s", resp.StatusCode, strings.TrimSpace(string(b)))
	}
	var registered struct {
		PrincipalID string `json:"principalId"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&registered); err != nil {
		return fmt.Errorf("worker registration response: %w", err)
	}
	if registered.PrincipalID == "" {
		fmt.Fprintln(os.Stderr, "piso: coordinator worker enrollment pending; local startup continues and gateway retries automatically")
	} else {
		fmt.Printf("piso: coordinator worker enrolled (%s)\n", registered.PrincipalID)
	}
	return nil
}

// workerImageName is the shared worker image. Compose project names differ
// per directory; the image must not, or every `piso up` in a new folder
// rebuilds (or ships an empty stub and hangs on runtime npm install).
const workerImageName = "piso-worker"

func workerNeedsBuild() bool {
	buildDir, err := pisoconfig.WorkerBuildDir()
	if err != nil {
		return true
	}
	want, err := workerhash.ContextHash(buildDir)
	if err != nil {
		return true
	}
	if hash, ok := imageLabel(workerImageName, "piso.worker.hash"); ok && hash == want {
		return false
	}
	// Reuse a per-project bake from before the image name was shared.
	if adoptWorkerImage(want) {
		return false
	}
	return true
}

func adoptWorkerImage(want string) bool {
	out, err := exec.Command("docker", "images", "-q", "--filter", "label=piso.worker.hash="+want).Output()
	if err != nil {
		return false
	}
	id := ""
	for _, line := range strings.Split(string(out), "\n") {
		if id = strings.TrimSpace(line); id != "" {
			break
		}
	}
	if id == "" {
		return false
	}
	if err := exec.Command("docker", "tag", id, workerImageName).Run(); err != nil {
		return false
	}
	return true
}

func imageLabel(name, label string) (string, bool) {
	out, err := exec.Command("docker", "inspect", "-f", "{{index .Config.Labels \""+label+"\"}}", name).Output()
	if err != nil {
		return "", false
	}
	v := strings.TrimSpace(string(out))
	if v == "" || v == "<no value>" {
		return "", false
	}
	return v, true
}

func syncPiProfile() error {
	dataDir, err := pisoconfig.DataDir()
	if err != nil {
		return err
	}
	agent, err := piprofile.AgentDir()
	if err != nil {
		return err
	}
	dest := piprofile.ProfileDir(dataDir)
	hostSettings, _ := os.ReadFile(piprofile.SettingsPath(agent))
	destSettings, _ := os.ReadFile(filepath.Join(dest, "settings.json"))
	// Adopt the host's settings (theme, tools, prompts, packages, ...) without
	// importing its model selection. The dashboard owns that, and a host
	// defaultModel or enabledModels would otherwise outrank the dashboard
	// choice in pi's startup resolution. No host profile keeps dest verbatim.
	settings := sharedprofile.AdoptHostSettings(hostSettings, destSettings)
	// Inject the informant prompt template so the worker's pi loads the Tier B
	// convention automatically (emit progress/milestone/etc.). Preserves the
	// user's other settings; dedupes.
	settings = piprofile.EnsureInformantPrompts(settings)
	// The dashboard's default model is authoritative for new workers. Re-apply
	// it after adopting the host settings or the next `piso up` would drop it.
	// If the gateway is down or too old to report the field, preserve the
	// destination default, not the host copy.
	if providerID, modelID, known := dashboardDefault(); known {
		settings = sharedprofile.WithProviderDefault(settings, sharedprofile.CanonicalProviderID(providerID), modelID)
	} else {
		var saved struct {
			Provider string `json:"defaultProvider"`
			Model    string `json:"defaultModel"`
		}
		// A multi-provider stack uses "piso-<id>" keys, so accept anything in
		// the dashboard namespace rather than only the legacy names.
		if json.Unmarshal(destSettings, &saved) == nil && sharedprofile.ManagedProviderKey(saved.Provider) && strings.TrimSpace(saved.Model) != "" {
			settings = sharedprofile.WithProviderDefault(settings, sharedprofile.CanonicalProviderID(saved.Provider), saved.Model)
		}
	}
	rawModels, modelsErr := os.ReadFile(piprofile.ModelsPath(agent))
	destModels, _ := os.ReadFile(filepath.Join(dest, "models.json"))
	// A dashboard-written profile already has the shared provider. Do not
	// replace it with the host agent's models.json on a later piso up, and do
	// not run it through the host import: that import skips piso_ keys and
	// SanitizeModelsJSON would then write apiKey as empty.
	if sharedprofile.KeepDashboardModels(destModels) {
		rawModels, modelsErr = nil, os.ErrNotExist
	}
	srcModels, fromHost := piprofile.HostOrDest(rawModels, modelsErr, destModels)
	placeholders := map[string]string{}
	var models []byte
	if fromHost {
		keys, err := piprofile.ExtractProviderKeys(srcModels)
		if err != nil {
			return err
		}
		imported, err := importPiKeys(keys)
		if err != nil {
			return err
		}
		for _, r := range imported {
			placeholders[r.Name] = r.Placeholder
			fmt.Printf("piso: imported %s → %s on %s\n", r.Name, r.Placeholder, r.Host)
		}
		models, err = piprofile.SanitizeModelsJSON(srcModels, placeholders)
		if err != nil {
			return err
		}
		extracted, _ := piprofile.ExtractProviderKeys(srcModels)
		for _, k := range extracted {
			if k.APIKey != "" && strings.Contains(string(models), k.APIKey) {
				return fmt.Errorf("refusing to write profile: real key would leak")
			}
		}
	} else {
		// No host ~/.pi/agent/models.json: keep a hand-written dest profile.
		models = srcModels
	}
	return piprofile.WriteProfile(dest, settings, sharedprofile.MigrateProviderModels(models))
}

type piKeyImportResult struct {
	Name        string `json:"name"`
	Placeholder string `json:"placeholder"`
	EnvKey      string `json:"envKey"`
	Host        string `json:"host"`
}

// dashboardDefault reads the model the dashboard activated for new workers.
// known is false when the control plane can't be reached or can't express the
// field, so a sync never clears a previously applied default just because the
// gateway is down. Current gateways return the activated profile in the stack
// view; older ones return the flat legacy fields.
func dashboardDefault() (provider, model string, known bool) {
	gw := pisoconfig.ControlAPIURL()
	resp, err := (&http.Client{Timeout: 5 * time.Second}).Get(gw + "/api/v1/pi-provider")
	if err != nil {
		return "", "", false
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return "", "", false
	}
	var view struct {
		DefaultProvider string  `json:"defaultProvider"`
		DefaultModel    *string `json:"defaultModel"`
		ActiveID        string  `json:"activeId"`
		Providers       []struct {
			ID             string `json:"id"`
			DefaultModel   string `json:"defaultModel"`
			EffectiveModel string `json:"effectiveModel"`
			Active         bool   `json:"active"`
		} `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&view); err != nil {
		return "", "", false
	}
	if len(view.Providers) > 0 {
		// The stack view: effectiveModel already applies the catalog fallback
		// the worker will need, so prefer it over a bare defaultModel.
		activeID := strings.TrimSpace(view.ActiveID)
		for _, p := range view.Providers {
			if activeID != "" {
				if p.ID != activeID {
					continue
				}
			} else if !p.Active {
				continue
			}
			if m := strings.TrimSpace(p.EffectiveModel); m != "" {
				return p.ID, m, true
			}
			return p.ID, strings.TrimSpace(p.DefaultModel), true
		}
		return "", "", false
	}
	if view.DefaultModel == nil {
		// A gateway that predates defaultModel omits it. Absence is not an
		// explicit clear and must not erase a saved choice.
		return "", "", false
	}
	model = strings.TrimSpace(*view.DefaultModel)
	provider = strings.TrimSpace(view.DefaultProvider)
	if model != "" && provider == "" {
		// A pre-stack gateway only knew the legacy provider namespace; with no
		// provider in the payload, that is the one it meant.
		provider = sharedprofile.ProviderName
	}
	return provider, model, true
}

func importPiKeys(keys []piprofile.ProviderKey) ([]piKeyImportResult, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	body := map[string]any{"providers": keys}
	raw, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	gw := pisoconfig.ControlAPIURL()
	resp, err := controlClient.Post(gw+"/api/v1/imports/pi-keys", "application/json", bytes.NewReader(raw))
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		b, _ := io.ReadAll(resp.Body)
		return nil, fmt.Errorf("import keys: %s", strings.TrimSpace(string(b)))
	}
	var out struct {
		Providers []piKeyImportResult `json:"providers"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		return nil, err
	}
	return out.Providers, nil
}

func prepareWorkerBuild() (int, error) {
	agent, err := piprofile.AgentDir()
	if err != nil {
		return 0, err
	}
	settings, _ := os.ReadFile(piprofile.SettingsPath(agent))
	pkgs, err := piprofile.ReadSettingsPackages(settings)
	if err != nil {
		return 0, err
	}
	hostRaw, _ := os.ReadFile(piprofile.HostPackageJSON(agent))
	hostDeps, err := pkgstamp.DepsFromHostPackageJSON(hostRaw)
	if err != nil {
		return 0, err
	}
	deps := pkgstamp.MergeDeps(hostDeps, pkgstamp.DepsFromPackages(pkgs))
	pkgJSON, err := pkgstamp.PackageJSON(deps)
	if err != nil {
		return 0, err
	}
	dest, err := pisoconfig.WorkerBuildDir()
	if err != nil {
		return 0, err
	}
	if err := pisoconfig.CopyWorkerSkeleton(dest); err != nil {
		return 0, err
	}
	if err := os.WriteFile(filepath.Join(dest, "package.json"), pkgJSON, 0o600); err != nil {
		return 0, fmt.Errorf("stage package.json: %w", err)
	}
	return len(deps), nil
}

func cmdDown(args []string) error {
	proj, err := pisoconfig.ProjectFromCWD()
	if err != nil {
		return err
	}
	workerFile, err := pisoconfig.WriteWorkerCompose(proj)
	if err != nil {
		return err
	}
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	if err := runEnv("docker", []string{"compose", "-f", workerFile, "-p", "piso-" + proj.Slug, "down"}, composeEnv); err != nil {
		return err
	}
	if err := unregisterWorkerWithGateway(pisoconfig.GatewayURL(), proj.WorkerName()); err != nil {
		return fmt.Errorf("worker stopped, but project removal failed (retry piso down): %w", err)
	}
	fmt.Println("piso: worker stopped and project removed (gateway left running)")
	return nil
}

func cmdAttach(args []string) error {
	// --shell drops into bash instead of pi; --new always starts a fresh pi
	// session instead of the restore picker; --session <id|path> opens a
	// specific session (id or .jsonl path, resolved by pi). --shell wins if
	// combined with anything else; --new conflicts with --session. A positional
	// directory picks which workspace to open: a ship serves many repositories,
	// so attaching from the workspace root must not depend on the cwd.
	var shell bool
	var fresh bool
	var sess string
	var dir string
	for i := 0; i < len(args); i++ {
		switch a := args[i]; a {
		case "--shell":
			shell = true
		case "--new":
			fresh = true
		case "--session":
			if i+1 >= len(args) || strings.HasPrefix(args[i+1], "-") {
				return fmt.Errorf("usage: piso attach [dir] [--shell] [--new] [--session <id|path>]")
			}
			sess, i = args[i+1], i+1
		default:
			if strings.HasPrefix(a, "-") {
				return fmt.Errorf("usage: piso attach [dir] [--shell] [--new] [--session <id|path>]")
			}
			dir = a
		}
	}
	if sess != "" && fresh {
		return fmt.Errorf("--new and --session are mutually exclusive")
	}
	proj, err := pisoconfig.ProjectFromDir(dir)
	if err != nil {
		return err
	}
	inner := "set -a; if [ -f /etc/piso/placeholders.env ]; then . /etc/piso/placeholders.env; fi; set +a; "
	if shell {
		inner += "exec /bin/bash"
	} else if sess != "" {
		inner += "exec pi --session " + shq(sess)
	} else if fresh {
		inner += "exec pi"
	} else {
		// pi -r is the session picker for the CURRENT project. Sessions are
		// namespaced by cwd under ~/.pi/agent/sessions/<--cwd-->/ (pi's
		// sanitization: --<cwd with / and : → - >--). The worker always mounts
		// the project at /workspace → dir "--workspace--". Only show the
		// picker when THIS project has sessions; a jsonl under a *different*
		// project's dir must not trigger pi -r (which would open an empty
		// picker for the new project).
		inner += `sd=/root/.pi/agent/sessions/--workspace--; if [ -d "$sd" ] && find "$sd" -name '*.jsonl' -print -quit 2>/dev/null | grep -q .; then exec pi -r; else exec pi; fi`
	}
	// Surface profile drift before the session starts: a random model is
	// usually a stale worker profile, not a start-up race. Attach still runs.
	if err := profileDrift(); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: %v\n", err)
	}
	if err := waitWorkerReady(proj.WorkerName()); err != nil {
		return err
	}
	cmdArgs := []string{"exec", "-it", proj.WorkerName(), "bash", "-lc", inner}
	bin, err := dockernet.LookPath()
	if err != nil {
		return err
	}
	c := exec.Command(bin, cmdArgs...)
	c.Stdin, c.Stdout, c.Stderr = os.Stdin, os.Stdout, os.Stderr
	return attachExecErr(c.Run())
}

// profileDrift reports a worker profile whose default disagrees with the
// provider the dashboard activated. It is advisory: attach must still work
// when the gateway is down or no provider is configured yet.
func profileDrift() error {
	provider, model, known := dashboardDefault()
	if !known || provider == "" || model == "" {
		return nil
	}
	dataDir, err := pisoconfig.DataDir()
	if err != nil {
		return nil
	}
	raw, err := os.ReadFile(filepath.Join(piprofile.ProfileDir(dataDir), "settings.json"))
	if err != nil {
		return nil
	}
	var saved struct {
		Provider string `json:"defaultProvider"`
		Model    string `json:"defaultModel"`
	}
	if json.Unmarshal(raw, &saved) != nil {
		return nil
	}
	if sharedprofile.CanonicalProviderID(saved.Provider) == sharedprofile.CanonicalProviderID(provider) &&
		strings.TrimSpace(saved.Model) == model {
		return nil
	}
	return fmt.Errorf("worker profile default is %q/%q but the dashboard expects %q/%q; run `piso up` to re-sync",
		saved.Provider, saved.Model, provider, model)
}

// attachExecErr rewrites docker-exec deaths that are otherwise just
// "exit status 137". 137 is 128+SIGKILL: the OOM killer, not a pi error.
func attachExecErr(err error) error {
	if err == nil {
		return nil
	}
	if isKilled137(err) {
		return fmt.Errorf("pi was killed (exit 137 / SIGKILL). First attach after a fresh worker often OOMs while ~650MB of extensions are still seeding; retry attach, or raise Docker's memory limit")
	}
	return err
}

func isKilled137(err error) bool {
	var ee *exec.ExitError
	if !errors.As(err, &ee) {
		return false
	}
	// docker exec maps SIGKILL to 137 (128+9). A direct child reports the
	// signal instead (ExitCode -1). processSignaledKill is Unix-only.
	if ee.ExitCode() == 137 {
		return true
	}
	return processSignaledKill(ee)
}

// shq single-quotes s so it embeds losslessly in the worker's bash -lc
// string (a session id never needs it, but paths with spaces/quotes do).
func shq(s string) string {
	return "'" + strings.Join(strings.Split(s, "'"), "'\\''") + "'"
}

// ---- status / secrets / expose / logs / dashboard ----

func cmdStatus(args []string) error {
	gw := pisoconfig.GatewayURL()
	if healthy(gw) {
		fmt.Printf("gateway: live (%s)  dashboard: %s\n", gw, pisoconfig.DashboardURL())
	} else {
		fmt.Println("gateway: DOWN (run `piso up`)")
	}
	exists, internal, err := dockernet.InspectVPC()
	switch {
	case err != nil:
		fmt.Printf("piso_vpc: inspect failed: %v\n", err)
	case !exists:
		fmt.Println("piso_vpc: missing")
	case internal:
		fmt.Println("piso_vpc: internal")
	default:
		fmt.Println("piso_vpc: NOT internal (workers can bypass the gateway)")
	}
	out, _ := exec.Command("docker", "ps", "--format", "{{.Names}}\t{{.Status}}").Output()
	for _, line := range strings.Split(strings.TrimSpace(string(out)), "\n") {
		if strings.Contains(line, "piso-") {
			fmt.Println("  ", line)
		}
	}
	return nil
}

func cmdSecrets(args []string) error {
	gw := pisoconfig.GatewayURL()
	if len(args) == 0 || args[0] == "list" {
		var ss []pisoconfig.SecretSummary
		if err := getJSON(gw+"/api/v1/secrets", &ss); err != nil {
			return err
		}
		if len(ss) == 0 {
			fmt.Println("no secrets. `piso secrets add` or use the dashboard.")
			return nil
		}
		fmt.Printf("%-24s %-32s %s\n", "NAME", "PLACEHOLDER", "HOSTS")
		for _, s := range ss {
			fmt.Printf("%-24s %-32s %s\n", s.Name, s.Placeholder, strings.Join(s.AllowedHosts, ","))
		}
		return nil
	}
	switch args[0] {
	case "share":
		return cmdSecretsShare(args[1:])
	case "publish":
		return cmdSecretsPublish(args[1:])
	case "add-monitor":
		// One-command provisioning of the monitor's scoped model key:
		//   piso secrets add-monitor api.anthropic.com sk-ant-...
		if len(args) < 3 {
			return fmt.Errorf("usage: piso secrets add-monitor <host> <value>")
		}
		host := args[1]
		value := args[2]
		ph := "piso_monitor_" + strings.ToLower(fmt.Sprintf("%x", time.Now().UnixNano()))
		body, _ := json.Marshal(pisoconfig.SecretIn{
			Name: "monitor-model", Placeholder: ph, Value: value,
			AllowedHosts: []string{host},
			Workers:      []string{"monitor"},
		})
		resp, err := controlClient.Post(gw+"/api/v1/secrets", "application/json", bytes.NewReader(body))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			b, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("gateway: %s", string(b))
		}
		fmt.Println("monitor secret added:", ph, "(scoped to workers: monitor; rule:", host+")")
		return nil
	case "add":
		if len(args) < 4 {
			return fmt.Errorf("usage: piso secrets add <name> <placeholder> <value> <host[,host...]> [--any-host] [--workers label-a,label-b]\n--workers selects local worker labels; synced grants are qualified by this gateway identity")
		}
		name := args[1]
		ph := args[2]
		val := args[3]
		var hosts []string
		var workers []string
		anyHost := false
		i := 4
		for i < len(args) {
			switch args[i] {
			case "--workers":
				if i+1 < len(args) {
					workers = splitCSV(args[i+1 : i+2])
					i++
				}
			case "--any-host":
				anyHost = true
			default:
				hosts = append(hosts, splitCSV(args[i:i+1])...)
			}
			i++
		}
		if len(hosts) == 0 && !anyHost {
			return fmt.Errorf("hosts required: list the destinations this secret may be substituted on, or pass --any-host to disable destination binding")
		}
		if anyHost {
			hosts = []string{"*"}
		}
		body, _ := json.Marshal(pisoconfig.SecretIn{
			Name: name, Placeholder: ph, Value: val,
			AllowedHosts: hosts,
			Workers:      workers,
		})
		resp, err := controlClient.Post(gw+"/api/v1/secrets", "application/json", bytes.NewReader(body))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 201 {
			b, _ := io.ReadAll(resp.Body)
			return fmt.Errorf("gateway: %s", string(b))
		}
		scope := ""
		if len(workers) > 0 {
			scope = " (workers: " + strings.Join(workers, ",") + ")"
		}
		fmt.Println("secret added:", ph, scope, "(rule:", strings.Join(hosts, ",")+")")
		if anyHost {
			fmt.Println("WARNING: --any-host disables destination binding: this secret can be substituted on ANY host.")
		}
		return nil
	case "rm":
		if len(args) < 2 {
			return fmt.Errorf("usage: piso secrets rm <id>")
		}
		req, _ := http.NewRequest("DELETE", gw+"/api/v1/secrets/"+args[1], nil)
		resp, err := controlClient.Do(req)
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		if resp.StatusCode != 204 {
			return fmt.Errorf("gateway: %d", resp.StatusCode)
		}
		fmt.Println("secret deleted")
		return nil
	default:
		return fmt.Errorf("unknown secrets subcommand %q", args[0])
	}
}

func cmdExpose(args []string) error {
	if len(args) < 1 {
		return fmt.Errorf("usage: piso expose <port> [--name n] [--worker name]")
	}
	var port int
	if _, err := fmt.Sscanf(args[0], "%d", &port); err != nil {
		return err
	}
	name := fmt.Sprintf("p%d", port)
	worker := ""
	for i := 1; i < len(args); i++ {
		switch args[i] {
		case "--name":
			if i+1 < len(args) {
				name, i = args[i+1], i+1
			}
		case "--worker":
			if i+1 < len(args) {
				worker, i = args[i+1], i+1
			}
		}
	}
	if worker == "" {
		proj, err := pisoconfig.ProjectFromCWD()
		if err != nil {
			return err
		}
		worker = proj.WorkerName()
	}
	body, _ := json.Marshal(pisoconfig.RouteIn{Name: name, Worker: worker, Port: port})
	gw := pisoconfig.GatewayURL()
	resp, err := controlClient.Post(gw+"/api/v1/routes", "application/json", bytes.NewReader(body))
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 201 {
		b, _ := io.ReadAll(resp.Body)
		return fmt.Errorf("gateway: %s", string(b))
	}
	if err := syncIngressHosts(); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: %v\n", err)
	}
	// The web entrypoint (WebHandler) serves both dashboard and routes on the
	// TLS web port, dispatched by Host — so a route's canonical URL is
	// portless (https://<name>.piso.local) or uses that port when =/= 443.
	p := pisoconfig.LoadHostPorts().WebTLS
	if p == 443 || p == 0 {
		fmt.Printf("piso: https://%s.piso.local → %s:%d\n", name, worker, port)
	} else {
		fmt.Printf("piso: https://%s.piso.local:%d → %s:%d\n", name, p, worker, port)
	}
	return nil
}

// cmdSync reconciles /etc/hosts with the gateway's routes.
//
//	piso sync                     one-shot reconcile
//	piso sync --watch             foreground reconcile loop (polling + SSE hints)
//	piso sync daemon              same loop, as the managed service body
//	piso sync daemon-status       pidfile+ps probe (no root needed)
//	piso sync daemon-restart      install/reload the global service (root)
//	piso sync daemon-stop         stop it (root)
//	piso sync daemon-uninstall    stop + remove managed config (root)
func cmdSync(args []string) error {
	if len(args) == 0 {
		if err := syncIngressHosts(); err != nil {
			return err
		}
		fmt.Println("piso: hosts in sync")
		return nil
	}
	switch args[0] {
	case "--watch":
		fmt.Println("piso: watching hosts (startup, route events, and every two seconds)")
		return syncWatchLoop(pisoconfig.GatewayURL())
	case "daemon":
		return syncDaemonLoop(pisoconfig.GatewayURL())
	case "daemon-status":
		st, err := pisoconfig.SyncDaemonStatus()
		if err != nil {
			return err
		}
		if st.Running {
			fmt.Printf("piso: hosts sync daemon: running (pid %s), ready=%t, last success=%s\n", st.Pid, st.Ready, st.LastSuccess.Format(time.RFC3339))
			if st.LastError != "" {
				fmt.Printf("piso: last sync error: %s\n", st.LastError)
			}
		} else {
			fmt.Println("piso: hosts sync daemon: stopped")
		}
		return nil
	case "daemon-restart":
		fmt.Println("piso: hosts sync daemon: (re)starting…")
		return pisoconfig.SyncDaemonInstallRestart()
	case "daemon-stop":
		return pisoconfig.SyncDaemonStop()
	case "daemon-uninstall":
		return pisoconfig.SyncDaemonUninstall()
	default:
		return fmt.Errorf("usage: piso sync [--watch|daemon|daemon-status|daemon-restart|daemon-stop|daemon-uninstall]")
	}
}

// ensureSyncDaemon converges the host on the global hosts-sync service.
// Called by `piso up` (after the gateway is healthy) for EVERY project — the
// daemon is host-scoped, not per-worker, so different projects share the one
// service. Running → leave it; stopped → install/restart it. Errors are the
// caller's to downgrade (piso up warns instead of failing).
func ensureSyncDaemon() error {
	if !pisoconfig.SyncDaemonSupported() {
		return pisoconfig.ErrSyncDaemonUnsupported
	}
	st, err := pisoconfig.SyncDaemonStatus()
	if err != nil {
		return err
	}
	if st.Running && st.Ready {
		fmt.Printf("piso: hosts sync daemon: ready (pid %s)\n", st.Pid)
		return nil
	}
	fmt.Println("piso: hosts sync daemon: not ready — (re)starting (may prompt for sudo)")
	return pisoconfig.SyncDaemonInstallRestart()
}

func cmdLogs(args []string) error {
	gw := pisoconfig.GatewayURL()
	follow := len(args) > 0 && args[0] == "--follow"
	if !follow {
		var recs []pisoconfig.LogRecord
		if err := getJSON(gw+"/api/v1/requests", &recs); err != nil {
			return err
		}
		printRecords(recs)
		return nil
	}
	// SSE stream
	req, _ := http.NewRequest("GET", gw+"/api/v1/requests/stream", nil)
	resp, err := controlClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	var rec pisoconfig.LogRecord
	for sc.Scan() {
		line := sc.Text()
		if strings.HasPrefix(line, "data: ") {
			if err := json.Unmarshal([]byte(strings.TrimPrefix(line, "data: ")), &rec); err == nil {
				printRecord(rec)
			}
		}
	}
	return sc.Err()
}

func cmdDashboard(args []string) error {
	gw := pisoconfig.DashboardURL()
	fmt.Println("opening", gw)
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", gw)
	case "linux":
		cmd = exec.Command("xdg-open", gw)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", gw)
	default:
		return fmt.Errorf("unsupported platform: %s", runtime.GOOS)
	}
	return cmd.Start()
}

// cmdSetup is the post-install hook. `make install` calls it as the login
// user (never as root) so ~/.piso stays owned by that user and Docker
// Desktop / OrbStack sockets remain reachable.
func cmdSetup(args []string) error {
	fs := flag.NewFlagSet("setup", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	rebuild := fs.Bool("rebuild", false, "rebuild and recreate the gateway container")
	noMonitor := fs.Bool("no-monitor", false, "do not run the project-manager worker on this host")
	withMonitor := fs.Bool("monitor", false, "run the project-manager worker on this host (default)")
	if err := fs.Parse(args); err != nil {
		return err
	}
	if *noMonitor && *withMonitor {
		return errors.New("--monitor conflicts with --no-monitor")
	}

	dst, err := pisoconfig.DataDir()
	if err != nil {
		return err
	}
	if err := pisoconfig.EnsurePlaceholdersEnv(); err != nil {
		return err
	}
	if from := strings.TrimSpace(os.Getenv("PISO_MIGRATE_FROM")); from != "" {
		copied, migErr := pisoconfig.ImportLegacyData(from, dst)
		if migErr != nil {
			return fmt.Errorf("migrate data: %w", migErr)
		}
		if len(copied) > 0 {
			fmt.Printf("piso: imported %s from %s\n", strings.Join(copied, ", "), from)
		} else {
			fmt.Printf("piso: data dir %s already present (no files imported)\n", dst)
		}
	}

	// Persist defaults if ports.json is missing so compose interpolation
	// matches the next gateway recreate.
	if _, adj, err := pisoconfig.ResolveHostPortsReport(pisoconfig.HostPorts{}); err != nil {
		return err
	} else {
		printPortAdjustment(adj)
	}

	if err := pisoconfig.EnsurePisoLocal(); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: %v\n", err)
	}

	// Persist the monitor choice before any compose call so COMPOSE_PROFILES
	// below is already correct.
	//
	// PISO_MONITOR also persists here (not only for the current run), because
	// `make install` can only pass a choice as an environment variable — a
	// one-shot value would silently resurrect the monitor on the next
	// `piso setup --rebuild`.
	wantMonitor, monitorSet := false, false
	switch {
	case *noMonitor:
		wantMonitor, monitorSet = false, true
	case *withMonitor:
		wantMonitor, monitorSet = true, true
	default:
		if v, ok := pisoconfig.MonitorEnvValue(); ok {
			wantMonitor, monitorSet = v, true
		}
	}
	// A standalone gateway host may not run a worker, monitor included
	// (docs/technocore-setup.md). Refusing to *write* true is not enough here:
	// `piso setup --monitor` on such a host should warn and carry on with the
	// gateway, not fail the install. Nothing is persisted — placement alone
	// already answers "off", and a written false would outlive a later
	// demotion to `local`.
	if wantMonitor && pisoconfig.IsStandaloneGatewayHost() {
		if forced, ok := pisoconfig.MonitorEnvValue(); ok && forced {
			// PISO_MONITOR is the operator override; it really does win, so say
			// that instead of claiming the monitor "stays off".
			fmt.Printf("piso: warning: %s=%s forces the project-manager monitor on a "+
				"standalone gateway host\n", pisoconfig.MonitorEnvEnv, os.Getenv(pisoconfig.MonitorEnvEnv))
		} else {
			fmt.Printf("piso: warning: standalone gateway host (placement: standalone) — " +
				"its worker must not run next to the vault; monitor stays off\n")
		}
		wantMonitor, monitorSet = false, false
	}

	effective := pisoconfig.MonitorEnabled()
	if monitorSet {
		got, err := pisoconfig.SetMonitorEnabled(wantMonitor)
		if err != nil {
			return err
		}
		effective = got
		if got != wantMonitor {
			fmt.Printf("piso: warning: %s overrides the requested monitor state; staying %s\n",
				pisoconfig.MonitorEnvEnv, onOff(got))
		}
	}
	// Always print it, with the reason: a monitor-less gateway must never be a
	// silent surprise, and "no flag passed" is not an explanation.
	fmt.Printf("piso: project-manager monitor: %s%s\n", onOff(effective), monitorReason(effective))

	if !*rebuild {
		return nil
	}
	return rebuildGateway()
}

// rebuildGateway force-rebuilds the gateway image and recreates its
// container. The gateway store migrates state.json on startup. Workers
// are left running.
func rebuildGateway() error {
	if err := dockernet.AssertLinuxEngine(); err != nil {
		return err
	}
	// ResolveHostPorts (not LoadHostPorts) so a standalone gateway's web-TLS
	// publish is moved off a front proxy's 443 and persisted before compose.
	ports, adj, err := pisoconfig.ResolveHostPortsReport(pisoconfig.HostPorts{})
	if err != nil {
		return err
	}
	printPortAdjustment(adj)
	if !healthy(pisoconfig.ControlAPIURL()) {
		if err := pisoconfig.CheckHostPortsFree(ports); err != nil {
			return err
		}
	}
	// The gateway compose includes the monitor (image: piso-worker) unless this
	// host opted out with PISO_MONITOR=0; the shared worker image must exist
	// before `docker compose up` creates it. On a monitor-less standalone
	// gateway nothing else here needs piso-worker, so skip a multi-minute build.
	if pisoconfig.MonitorEnabled() {
		if _, err := prepareWorkerBuild(); err != nil {
			return err
		}
		if workerNeedsBuild() {
			if err := buildSharedWorker(); err != nil {
				return err
			}
		}
		// The monitor needs its placeholders.env (scoped model key) too.
		if err := pisoconfig.EnsureWorkerPlaceholdersEnv("monitor"); err != nil {
			return err
		}
	}
	if err := pisoconfig.EnsurePiProfileFiles(); err != nil {
		return err
	}
	if err := pisoconfig.EnsureCAFiles(); err != nil {
		return err
	}
	if err := startGateway(true, true); err != nil {
		return err
	}
	if err := waitGatewayHealthy(); err != nil {
		return err
	}
	// A disabled profile leaves the previous container behind: compose only
	// skips CREATING it, it does not remove one that is already running.
	if !pisoconfig.MonitorEnabled() {
		if err := removeMonitor(); err != nil {
			fmt.Fprintf(os.Stderr, "piso: warning: remove monitor: %v\n", err)
		}
	}
	fmt.Println("piso: gateway rebuilt")
	printTrustCAHint()
	return nil
}

// printPortAdjustment tells the operator the gateway's TLS listener moved off a
// front proxy's 443, and how to pin the chosen port.
func printPortAdjustment(adj *pisoconfig.PortAdjustment) {
	if adj == nil {
		return
	}
	fmt.Fprintf(os.Stderr, "piso: warning: %s\n", adj.Reason)
	fmt.Fprintf(os.Stderr, "piso: using web-TLS port %d; pin it with PISO_WEB_TLS_PORT=%d (or `piso up --web-tls-port %d`).\n", adj.To, adj.To, adj.To)
}

func printTrustCAHint() {
	dir, err := pisoconfig.DataDir()
	if err != nil {
		return
	}
	ca := filepath.Join(dir, "ca.crt")
	fmt.Println("piso: trust the gateway CA to use https://piso.local and https://*.piso.local:")
	switch runtime.GOOS {
	case "windows":
		fmt.Printf("  certutil -addstore -user Root %s\n", ca)
	case "darwin":
		fmt.Printf("  sudo security add-trusted-cert -d -r trustRoot -k /Library/Keychains/System.keychain %s\n", ca)
	default:
		fmt.Printf("  sudo cp %s /usr/local/share/ca-certificates/piso-gateway.crt && sudo update-ca-certificates\n", ca)
		fmt.Println("  (Firefox keeps its own store: Settings → Privacy & Security → Certificates → View Certificates → Authorities → Import)")
	}
}

// updateDecision is the cmdUpdate gate: for a given pinned/current pi version,
// force flag, and package-set before/after the extension refresh, decide whether
// to proceed. Exported as a pure function so the logic is unit-testable without
// npm/docker round-trips.
type updateDecision int

const (
	updateDecisionNothing  = 0 // already current and nothing changed
	updateDecisionPackages = 1 // extensions changed — re-stage + rebuild
	updateDecisionRollPi   = 2 // pi pin changed — normal rollout
)

// decideUpdate decides the cmdUpdate gate: nothing to do vs proceed.
func decideUpdate(old, version string, force, pkgsOk bool, pkgsBefore, pkgsAfter string) updateDecision {
	if old != version {
		return updateDecisionRollPi
	}
	if force {
		return updateDecisionRollPi
	}
	if pkgsOk && pkgsBefore != "" && pkgsAfter != "" && pkgsBefore != pkgsAfter {
		return updateDecisionPackages
	}
	return updateDecisionNothing
}

// cmdUpdate rolls out a pinned pi version to all workers: resolve the target
// version, pin it in the staged worker Dockerfile (which changes the build
// hash), rebuild the shared piso-worker image once, and recreate each worker.
func cmdUpdate(args []string) error {
	fs := flag.NewFlagSet("update", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	dryRun := fs.Bool("dry-run", false, "show what would change without building")
	force := fs.Bool("force", false, "rebuild and recreate even when the staged version already matches")
	if err := fs.Parse(args); err != nil {
		return err
	}
	version := strings.TrimSpace(fs.Arg(0))

	// 0. hash the CURRENT package set BEFORE refreshing extensions so we can
	// tell whether the refresh changed anything (a package-only update must
	// still roll to workers even when the pi pin is already current).
	pkgsBefore, pkgErr := stagedPackagesHash()
	if pkgErr != nil {
		// Not fatal: if we cannot hash the pre-refresh state we conservatively
		// treat it as "no package change" so the pi-pin (or --force) decides;
		// the updateDecision guard below stays Nothing for packages.
		pkgsBefore = ""
	}
	// 0a. drop pi's host-local lastChangelogVersion from the staged profile.
	// `piso update` does not re-run syncPiProfile, so a profile staged by an
	// older CLI would otherwise replay "What's New" in every new worker
	// session: the profile is a read-only mount, so pi cannot advance the
	// marker itself. Best-effort; the rollout matters more than the marker.
	if !*dryRun {
		refreshProfileChangelog()
	}
	// 0. refresh extensions on the host first: updates ~/.pi/agent/npm/
	// package.json (+ settings packages), which piso re-stages into the worker
	// build context — so the rebuilt image bakes the newer extension versions
	// alongside the new pi. Best-effort: a failure here is a warning, not fatal
	// (the pi pin itself can still roll out).
	if !*dryRun {
		if err := updateHostExtensions(); err != nil {
			fmt.Fprintf(os.Stderr, "piso: warning: extension refresh failed: %v\n", err)
		} else {
			fmt.Println("piso: refreshed host extensions")
		}
	}

	// 1. resolve the target version (latest from npm when not specified)
	if version == "" {
		v, err := npmLatestPiVersion()
		if err != nil {
			return fmt.Errorf("resolve latest pi: %w", err)
		}
		version = v
		fmt.Printf("piso: latest pi is %s\n", version)
	} else {
		fmt.Printf("piso: pinning pi %s\n", version)
	}

	// 2. rewrite the staged Dockerfile's ARG (staged copy, not the repo)
	buildDir, err := pisoconfig.WorkerBuildDir()
	if err != nil {
		return err
	}
	dfPath := filepath.Join(buildDir, "Dockerfile")
	df, err := os.ReadFile(dfPath)
	if err != nil {
		return fmt.Errorf("staged Dockerfile: %w (run piso up first)", err)
	}
	if !bytes.Contains(df, []byte("PISO_PI_VERSION")) {
		return fmt.Errorf("staged Dockerfile missing PISO_PI_VERSION arg; re-run piso up to re-stage")
	}

	// current pinned version (persisted; the staged Dockerfile is ephemeral)
	old := pisoconfig.LoadPiVersion()
	pkgsAfter, _ := stagedPackagesHash()
	enough := decideUpdate(old, version, *force, pkgErr == nil, pkgsBefore, pkgsAfter)
	if enough == updateDecisionNothing {
		fmt.Printf("piso: already on pi %s (use --force to rebuild anyway)\n", version)
		return nil
	}
	if enough == updateDecisionPackages {
		fmt.Println("piso: extension packages changed — rebuilding to bake them")
	}
	if old == version && *force {
		fmt.Printf("piso: already on pi %s — forcing build + recreate\n", version)
	}

	// 2b. fail-closed session guard: probe every running worker for a live pi.
	// An in-flight user attach dies when the container is recreated, so abort
	// before any build or confirm. The monitor's pi -p is not a user session:
	// it shares the worker image and must be recreated, so it is killed as
	// part of the rollout. --force does not override a user attach (there is
	// no --kill-sessions). In dry-run the same scan runs but only reports.
	var recs []pisoconfig.WorkerRec
	if err := getJSON(pisoconfig.GatewayURL()+"/api/v1/workers", &recs); err != nil {
		return fmt.Errorf("list workers: %w", err)
	}
	recs = ensureMonitorRec(recs)
	sessions := scanActivePiSessions(recs)
	busy := blockingSessions(sessions)
	if mons := monitorSessions(sessions); len(mons) > 0 {
		fmt.Println("piso: monitor pi will be restarted with the new image:")
		for _, s := range mons {
			printSession(s)
		}
	}
	if infra := infraSessions(sessions); len(infra) > 0 {
		fmt.Println("piso: supervisor pi will be restarted with the new image:")
		for _, s := range infra {
			printSession(s)
		}
	}
	if len(busy) > 0 {
		fmt.Println("piso: active pi session(s) detected:")
		for _, s := range busy {
			printSession(s)
		}
		if *dryRun {
			fmt.Printf("piso: --dry-run: would NOT proceed (%d worker(s) busy)\n", len(busy))
			return nil
		}
		return fmt.Errorf("active pi session(s) in %d worker(s); close pi and re-run (--force does not kill user sessions)", len(busy))
	}

	if *dryRun {
		what := fmt.Sprintf("pin %s → %s", old, version)
		if enough == updateDecisionPackages {
			what += " + refreshed extension packages"
		}
		fmt.Printf("piso: --dry-run: would %s, rebuild piso-worker, recreate workers including monitor\n", what)
		return nil
	}

	// 3. confirm before applying (explicit version skips the prompt)
	if fs.Arg(0) == "" {
		what := fmt.Sprintf("Roll out pi %s → %s", old, version)
		if enough == updateDecisionPackages {
			what += " + refreshed extension packages"
		}
		if !confirm(what + " to all workers") {
			fmt.Println("piso: cancelled")
			return nil
		}
	}

	// 4. persist the pin + rewrite the staged Dockerfile ARG
	if err := pisoconfig.SavePiVersion(version); err != nil {
		return fmt.Errorf("save pi version: %w", err)
	}
	updated := pisoconfig.RewriteWorkerDockerfileARG(string(df), version)
	if err := os.WriteFile(dfPath, []byte(updated), 0o600); err != nil {
		return fmt.Errorf("write staged Dockerfile: %w", err)
	}
	fmt.Printf("piso: staged pi %s in worker build context\n", version)

	// 4b. re-stage the extension package.json (fresh pins after updateHostExtensions)
	// + re-stage the Dockerfile (CopyWorkerSkeleton re-injects the persisted pi
	// pin). The rebuild hash then covers BOTH the pi pin and extension pins.
	if _, err := prepareWorkerBuild(); err != nil {
		return fmt.Errorf("re-stage worker build: %w", err)
	}

	// 5. enumerate workers + build + recreate
	return rolloutWorkers(old, version)
}

// updateHostExtensions refreshes the host's installed pi extensions by running
// `pi update --extensions`. This updates ~/.pi/agent/npm/package.json (plus the
// settings.json package pins), which the next image build re-stages into the
// worker — so the rebuilt worker ships the newer extension versions alongside
// the new pi. Best-effort: returns an error (treated as a warning by callers)
// if pi is missing or the update fails.
func updateHostExtensions() error {
	piBin, err := exec.LookPath("pi")
	if err != nil {
		return fmt.Errorf("pi not on PATH: %w", err)
	}
	return exec.Command(piBin, "update", "--extensions").Run()
}

// refreshProfileChangelog re-applies the worker-local marker drop to the
// already-staged shared profile. `piso up` does this while staging; `piso
// update` does not touch the profile, so this also repairs a profile written
// by an older CLI. Best-effort: a failure is a warning, not a rollout abort.
// The write is atomic (temp + rename) so a worker's 15s profile poll never
// reads a half-written file.
func refreshProfileChangelog() {
	dataDir, err := pisoconfig.DataDir()
	if err != nil {
		return
	}
	path := filepath.Join(piprofile.ProfileDir(dataDir), "settings.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		return
	}
	stripped := sharedprofile.DropChangelogVersion(raw)
	if bytes.Equal(stripped, raw) {
		return
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, stripped, 0o600); err != nil {
		fmt.Fprintf(os.Stderr, "piso: warning: drop lastChangelogVersion: %v\n", err)
		return
	}
	if err := os.Rename(tmp, path); err != nil {
		_ = os.Remove(tmp)
		fmt.Fprintf(os.Stderr, "piso: warning: drop lastChangelogVersion: %v\n", err)
	}
}

// stagedPackagesHash returns the hash of the extension package set that WOULD
// be staged into the worker build context (host package.json + settings
// packages merged). Read-only: does not write or re-stage. Used by cmdUpdate to
// detect whether a package-only refresh changed anything, so the early-return
// "already on pi X" does not silently skip rolling new packages to workers.
func stagedPackagesHash() (string, error) {
	agent, err := piprofile.AgentDir()
	if err != nil {
		return "", err
	}
	settings, _ := os.ReadFile(piprofile.SettingsPath(agent))
	pkgs, err := piprofile.ReadSettingsPackages(settings)
	if err != nil {
		return "", err
	}
	hostRaw, _ := os.ReadFile(piprofile.HostPackageJSON(agent))
	hostDeps, err := pkgstamp.DepsFromHostPackageJSON(hostRaw)
	if err != nil {
		return "", err
	}
	deps := pkgstamp.MergeDeps(hostDeps, pkgstamp.DepsFromPackages(pkgs))
	return pkgstamp.Hash(deps), nil
}

// npmLatestPiVersion queries the npm registry for the latest pi version.
func npmLatestPiVersion() (string, error) {
	resp, err := http.Get("https://registry.npmjs.org/@earendil-works/pi-coding-agent/latest")
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var d struct {
		Version string `json:"version"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&d); err != nil {
		return "", err
	}
	if d.Version == "" {
		return "", fmt.Errorf("npm gave empty version")
	}
	return d.Version, nil
}

// confirm asks a yes/no on stdin (no TTY → default no).
func confirm(prompt string) bool {
	fmt.Printf("%s [y/N]: ", prompt)
	sc := bufio.NewScanner(os.Stdin)
	if sc.Scan() {
		ans := strings.ToLower(strings.TrimSpace(sc.Text()))
		return ans == "y" || ans == "yes"
	}
	return false
}

// rolloutWorkers enumerates registered workers, builds the shared worker image
// once (the staged ARG change makes workerNeedsBuild fire), recreates each
// project worker via its compose file, then recreates the monitor (same image,
// gateway compose). Skips workers that aren't running. User attaches were
// already gated in cmdUpdate; the monitor's pi -p is killed by the recreate.
func rolloutWorkers(old, version string) error {
	// enumerate registered workers
	var recs []pisoconfig.WorkerRec
	if err := getJSON(pisoconfig.GatewayURL()+"/api/v1/workers", &recs); err != nil {
		return fmt.Errorf("list workers: %w", err)
	}

	// build the shared image once (hash change → --build)
	if err := buildSharedWorker(); err != nil {
		return err
	}
	fmt.Printf("piso: built piso-worker (pi %s → %s)\n", old, version)

	// recreate each registered running project worker
	updated := 0
	var failures []error
	for _, w := range recs {
		if isMonitorWorker(w.Name, w.Slug) {
			continue // gateway compose, not a per-project file; see recreateMonitor
		}
		if w.Dir == "" {
			fmt.Printf("  %s: no project dir registered, skipping\n", w.Name)
			continue
		}
		if !containerRunning(w.Name) {
			fmt.Printf("  %s: not running, skipping\n", w.Name)
			continue
		}
		if err := recreateWorker(w); err != nil {
			fmt.Printf("  %s: recreate failed: %v\n", w.Name, err)
			failures = append(failures, fmt.Errorf("worker %s: %w", w.Name, err))
			continue
		}
		fmt.Printf("  %s: recreated\n", w.Name)
		updated++
	}
	if !pisoconfig.MonitorEnabled() {
		fmt.Printf("  %s: monitor disabled on this host, skipping\n", monitorWorkerName)
	} else if !containerRunning("piso-gateway") {
		fmt.Printf("  %s: gateway not running, skipping\n", monitorWorkerName)
	} else if err := recreateMonitor(); err != nil {
		fmt.Printf("  %s: recreate failed: %v\n", monitorWorkerName, err)
	} else {
		fmt.Printf("  %s: recreated\n", monitorWorkerName)
		updated++
	}
	fmt.Printf("piso: rollout complete (%d workers recreated)\n", updated)
	return errors.Join(failures...)
}

// workerBuildArgs is the `docker build` argv for the shared piso-worker image.
// PISO_WORKER_HASH must be passed so the image label matches ContextHash;
// otherwise workerNeedsBuild() stays true (label defaults to "dev") and
// `piso up` runs a second compose --build. --network=host matches
// compose/worker.yaml.tmpl so the two builders share BuildKit cache.
func workerBuildArgs(buildDir, hash string) []string {
	return []string{
		"build",
		"--network=host",
		"-t", workerImageName,
		"--build-arg", "PISO_WORKER_HASH=" + hash,
		buildDir,
	}
}

// buildSharedWorker rebuilds piso-worker from the staged context and stamps
// piso.worker.hash so the next workerNeedsBuild() check is a no-op.
func buildSharedWorker() error {
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	buildDir, err := pisoconfig.WorkerBuildDir()
	if err != nil {
		return err
	}
	hash, err := workerhash.ContextHash(buildDir)
	if err != nil {
		return fmt.Errorf("worker context hash: %w", err)
	}
	return runEnv("docker", workerBuildArgs(buildDir, hash), composeEnv)
}

// containerRunning reports whether a named container is up.
func containerRunning(name string) bool {
	out, err := dockerOutputLite("ps", "--filter", "name="+name, "--filter", "status=running", "--format", "{{.Names}}")
	if err != nil {
		return false
	}
	return strings.Contains(out, name)
}

// recreateWorker recreates a worker's compose service (image change → recreate).
// resetWorkerKey deletes the channel identity on the agent volume. The
// next entrypoint generates a new key; the gateway then sees a mismatch
// and raises a rebind row. No-op when the container is not running.
func resetWorkerKey(container string) error {
	bin, err := dockernet.LookPath()
	if err != nil {
		return err
	}
	out, err := exec.Command(bin, "inspect", "-f", "{{.State.Running}}", container).Output()
	if err != nil {
		return nil
	}
	if strings.TrimSpace(string(out)) != "true" {
		return nil
	}
	cmd := exec.Command(bin, "exec", container, "rm", "-f", "/root/.pi/agent/piso/identity.json")
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("reset worker key: %w", err)
	}
	return nil
}

func recreateWorker(w pisoconfig.WorkerRec) error {
	if err := checkWorkspaceSecrets(os.Stderr, w.Dir); err != nil {
		return err
	}
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	file, err := pisoconfig.WriteWorkerCompose(pisoconfig.Project{Dir: w.Dir, Slug: w.Slug})
	if err != nil {
		return err
	}
	return runEnv("docker", []string{"compose", "-f", file, "-p", "piso-" + w.Slug, "up", "-d", "--no-build", "-t", "0"}, composeEnv)
}

// recreateMonitor replaces the project-manager container from the gateway
// compose project. --no-deps leaves piso-gateway alone; --force-recreate +
// -t 0 picks up the rebuilt piso-worker image and kills any in-flight pi -p.
//
// Naming the service explicitly auto-enables its compose profile, so the
// PISO_MONITOR=0 opt-out has to be checked here: compose would otherwise start
// a worker this host deliberately does not run.
func recreateMonitor() error {
	if !pisoconfig.MonitorEnabled() {
		return nil
	}
	// `piso update` builds the image before calling this, but a host that
	// disabled the monitor and just re-enabled it has no piso-worker yet.
	if workerNeedsBuild() {
		if _, err := prepareWorkerBuild(); err != nil {
			return err
		}
		if err := buildSharedWorker(); err != nil {
			return err
		}
	}
	if err := pisoconfig.EnsureWorkerPlaceholdersEnv(monitorSlug); err != nil {
		return err
	}
	gatewayFile, err := pisoconfig.GatewayCompose()
	if err != nil {
		return err
	}
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	return runEnv("docker", []string{
		"compose", "-f", gatewayFile, "-p", "piso",
		"up", "-d", "--no-build", "-t", "0", "--no-deps", "--force-recreate", "monitor",
	}, composeEnv)
}

// removeMonitor stops and removes the project-manager container. The
// piso-agent-monitor volume is left alone so re-enabling keeps its history.
// A disabled profile only stops compose from CREATING the service; an existing
// container keeps running until it is removed.
func removeMonitor() error {
	gatewayFile, err := pisoconfig.GatewayCompose()
	if err != nil {
		return err
	}
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	// --profile monitor is required, not decorative: the caller removes the
	// monitor precisely when the profile is DISABLED, and compose refuses to
	// name a service whose profile is off. Enabling it for this one command
	// selects nothing else, because the service is named explicitly.
	if err := runEnv("docker", []string{
		"compose", "--profile", "monitor", "-f", gatewayFile, "-p", "piso",
		"rm", "-s", "-f", "monitor",
	}, composeEnv); err != nil {
		return err
	}
	fmt.Printf("piso: %s removed (volume piso-agent-monitor kept)\n", monitorWorkerName)
	return nil
}

func onOff(v bool) string {
	if v {
		return "on"
	}
	return "off"
}

// monitorReason says WHY the project-manager worker is on or off, so a
// monitor-less host (or an overridden one) is never a silent surprise: an
// explicit PISO_MONITOR setting, the placement rule (a standalone gateway host
// runs no worker), or an opt-out recorded in host.json.
func monitorReason(enabled bool) string {
	env := ""
	_, envSet := pisoconfig.MonitorEnvValue()
	if envSet {
		env = " (" + pisoconfig.MonitorEnvEnv + "=" + os.Getenv(pisoconfig.MonitorEnvEnv) + ")"
	}
	standalone := pisoconfig.IsStandaloneGatewayHost()
	switch {
	case enabled && envSet && standalone:
		return env + " forced on a standalone gateway host — the monitor is a worker and " +
			"must not share this host with the vault"
	case enabled && envSet:
		return env
	case enabled && standalone:
		// Unreachable in practice (MonitorEnabled derives off); say so rather
		// than print "on" with no explanation.
		return " (standalone gateway host, but explicitly enabled)"
	case enabled:
		return ""
	case !enabled && envSet:
		return env
	case !enabled && standalone:
		return " (standalone gateway host: a worker must not share it with the vault)"
	default:
		return " (opt-out recorded in host.json; `piso setup --rebuild --monitor` re-enables)"
	}
}

// ---- shared helpers ----

// startGateway brings up the shared gateway compose project. forceRecreate
// rebuilds the image and replaces the container so `make install` picks up
// new gateway code and runs store migrations against ~/.piso/state.json.
//
// withWhiteNoise starts the connector companion too. `piso up` passes false: a
// local machine does not use White Noise, and the connector is an independent
// side service (see cli/cmd/piso/whitenoise.go). Either way the companion is
// started from an existing image only — this path never builds it.
func startGateway(forceRecreate, withWhiteNoise bool) error {
	if err := dockernet.EnsureInternal(); err != nil {
		return err
	}
	gatewayFile, err := pisoconfig.GatewayCompose()
	if err != nil {
		return err
	}
	composeEnv, err := dockerComposeEnv()
	if err != nil {
		return err
	}
	if err := launchGatewayCore(gatewayFile, composeEnv, forceRecreate, pisoconfig.MonitorEnabled(), runEnv); err != nil {
		return err
	}
	if withWhiteNoise {
		// A missing image is the normal state of a host that never built the
		// connector. Say so once, here, instead of compiling it: this is the
		// only place an operator would look for it.
		err := startWhiteNoiseCompanion(gatewayFile, composeEnv)
		switch {
		case errors.Is(err, errWhiteNoiseNotBuilt):
			fmt.Fprintln(os.Stderr, "piso: White Noise connector not started: no local image (run `piso whitenoise build` once; the gateway is unaffected)")
		case err != nil:
			fmt.Fprintf(os.Stderr, "piso: White Noise unavailable: %v (gateway remains running; retry with `piso whitenoise start`)\n", err)
		}
	}
	return dockernet.AssertInternal()
}

// launchGatewayCore separates the only core build (gateway) from startup.
// Startup must not compile any service in the shared Compose project, even if
// Compose expands its service selection. Callers prepare piso-worker first
// when the monitor is enabled. Connector builds remain explicitly opt-in.
func launchGatewayCore(file string, env map[string]string, forceRecreate, monitorEnabled bool, run func(string, []string, map[string]string) error) error {
	// Compose may validate the external connector volume even when it is not
	// selected. Creation is idempotent and preserves cryptographic state.
	if err := run("docker", []string{"volume", "create", whiteNoiseVolume}, env); err != nil {
		return fmt.Errorf("prepare gateway project volumes: %w", err)
	}
	if err := run("docker", []string{"compose", "-f", file, "-p", "piso", "build", "gateway"}, env); err != nil {
		return fmt.Errorf("gateway build: %w", err)
	}
	args := []string{"compose", "-f", file, "-p", "piso", "up", "-d", "--no-build", "-t", "0"}
	if forceRecreate {
		args = append(args, "--force-recreate")
	}
	args = append(args, "gateway")
	if monitorEnabled {
		args = append(args, "monitor")
	}
	if err := run("docker", args, env); err != nil {
		return fmt.Errorf("gateway up: %w", err)
	}
	return nil
}

// waitGatewayHealthy polls the control plane until it answers or 30s elapses.
func waitGatewayHealthy() error {
	gw := pisoconfig.ControlAPIURL()
	dash := pisoconfig.DashboardURL()
	var last string
	for i := 0; i < 30; i++ {
		ok, why := healthStatus(gw)
		if ok {
			fmt.Printf("piso: gateway live — dashboard: %s\n", dash)
			return nil
		}
		last = why
		time.Sleep(time.Second)
	}
	return fmt.Errorf("gateway did not become healthy within 30s (%s → %s). Check: docker logs piso-gateway; docker port piso-gateway", gw+"/api/v1/health", last)
}

const workerReadyTimeout = 2 * time.Minute

// waitWorkerReady blocks until the entrypoint has finished seeding (extension
// copy, node-gyp headers, identity checkin) and exec'd CMD. `docker compose up`
// returns earlier; attaching during the copy is the first-start exit 137.
func waitWorkerReady(name string) error {
	deadline := time.Now().Add(workerReadyTimeout)
	started := time.Now()
	var announced bool
	for time.Now().Before(deadline) {
		if !containerRunning(name) {
			if time.Since(started) > 5*time.Second {
				return fmt.Errorf("worker %s is not running (run `piso up` first)", name)
			}
			time.Sleep(250 * time.Millisecond)
			continue
		}
		if workerIsReady(name) {
			return nil
		}
		if !announced {
			fmt.Fprintf(os.Stderr, "piso: waiting for %s to finish seeding extensions\n", name)
			announced = true
		}
		time.Sleep(400 * time.Millisecond)
	}
	return fmt.Errorf("worker %s did not finish seeding within %s; check `docker logs %s`", name, workerReadyTimeout, name)
}

// workerIsReady is true once /run/piso-ready exists (new images) or once the
// entrypoint process has exec'd CMD (old images that never write the flag).
func workerIsReady(name string) bool {
	if _, err := dockerOutputLite("exec", name, "test", "-f", "/run/piso-ready"); err == nil {
		return true
	}
	_, err := dockerOutputLite("exec", name, "python3", "-c", `import os, sys
for p in os.listdir("/proc"):
    if not p.isdigit():
        continue
    try:
        cmd = open("/proc/%s/cmdline" % p, "rb").read().replace(b"\0", b" ").decode("utf-8", "replace")
    except Exception:
        continue
    if "piso-entrypoint" in cmd:
        sys.exit(1)
`)
	return err == nil
}

// publicBindFor picks the host interface the worker TLS mux is published on,
// from the gateway's advertised public URL.
//
// A portless URL means a front proxy terminates :443 and forwards to the
// container (the colocated Caddy deploy), so the mux needs no host publish at
// all — loopback keeps it off the machine's interfaces and off the firewall.
// An explicit port means workers dial this host directly, so it has to be
// reachable on all interfaces. This is a property of the identity rather than
// an environment variable on purpose: a shell export is lost the moment someone
// runs `sudo piso setup --rebuild` or a systemd unit, which would silently
// republish the mux to the internet. PISO_PUBLIC_BIND still overrides both.
func publicBindFor(publicURL string) string {
	u := strings.TrimSpace(publicURL)
	if u == "" {
		return "127.0.0.1"
	}
	parsed, err := url.Parse(u)
	if err != nil {
		// Unparseable: assume the conservative thing, loopback.
		return "127.0.0.1"
	}
	if parsed.Port() != "" {
		return "0.0.0.0"
	}
	return "127.0.0.1"
}

// dockerComposeEnv is required for compose interpolation of ${PISO_DATA}
// (gateway bind-mount) and for BuildKit on image builds.
func dockerComposeEnv() (map[string]string, error) {
	data, err := pisoconfig.DataDir()
	if err != nil {
		return nil, err
	}
	p := pisoconfig.LoadHostPorts()
	web, err := pisoconfig.GatewayWebEnv()
	if err != nil {
		return nil, fmt.Errorf("load gateway web settings: %w", err)
	}
	// The remote-worker TLS mux is published loopback-only unless the gateway
	// advertises a public URL WITH a port — see publicBindFor.
	publicBind := "127.0.0.1"
	if path, err := identityPath(); err == nil {
		if id, err := technocore.Load(path); err == nil {
			publicBind = publicBindFor(id.PublicURL)
		}
	}
	if v := strings.TrimSpace(os.Getenv("PISO_PUBLIC_BIND")); v != "" {
		publicBind = v
	}
	publicPort := "8443"
	if v := strings.TrimSpace(os.Getenv("PISO_PUBLIC_PORT")); v != "" {
		publicPort = v
	}
	// PISO_WEB_PORT is the port the gateway advertises in generated URLs
	// (PISO_INGRESS_PORT inside the container). It defaults to the dashboard
	// host port so piso.local stays portless; a TLS front proxy serving the
	// gateway on 443 sets it to 80.
	webPort := os.Getenv("PISO_WEB_PORT")
	if strings.TrimSpace(webPort) == "" {
		webPort = fmt.Sprintf("%d", p.Control)
	}
	return map[string]string{
		"DOCKER_BUILDKIT":   buildkitMode(),
		"PISO_DATA":         pisoconfig.ComposeHostPath(data),
		"PISO_PROXY_PORT":   fmt.Sprintf("%d", p.Proxy),
		"PISO_CTRL_PORT":    fmt.Sprintf("%d", p.Control),
		"PISO_INGRESS_PORT": fmt.Sprintf("%d", p.Ingress),
		"PISO_WEB_TLS_PORT": fmt.Sprintf("%d", p.WebTLS),
		"PISO_WEB_PORT":     webPort,
		"PISO_PUBLIC_BIND":  publicBind,
		"PISO_PUBLIC_PORT":  publicPort,
		// Empty here is meaningful: it disables the monitor's compose
		// profile, so `compose up` leaves the project-manager worker out
		// (~/.piso/host.json, PISO_MONITOR).
		"COMPOSE_PROFILES": pisoconfig.ComposeProfiles(),
		// Dashboard authentication is derived from where the request arrived,
		// so both of these are usually empty. They exist for the operator:
		// PISO_DASHBOARD_AUTH forces the gate on (or, deliberately, off) and
		// PISO_DASHBOARD_HOST names the public dashboard origin, which is what
		// makes a request addressed to it count as off-host.
		"PISO_DASHBOARD_AUTH": envOrEmpty("PISO_DASHBOARD_AUTH"),
		"PISO_DASHBOARD_HOST": web.DashboardHost,
		// Standalone enrollment saves proxy trust; local defaults remain empty.
		"PISO_TRUSTED_PEER_CIDRS": web.TrustedPeerCIDRs,
	}, nil
}

func healthy(gw string) bool {
	ok, _ := healthStatus(gw)
	return ok
}

// buildkitMode is the DOCKER_BUILDKIT value for compose and docker build.
//
// Compose v2 drives builds through the buildx CLI plugin; a Docker CLI without
// it (common in slim/container hosts, where the plugin is a separate package)
// fails every build with "BuildKit is enabled but the buildx component is
// missing". Our Dockerfiles use no BuildKit-only syntax (no RUN --mount, no
// COPY --link), so the legacy builder produces identical images — fall back
// to it instead of blocking an install, and say why once.
func buildkitMode() string {
	// An explicit setting wins, so a user can force either builder:
	//   DOCKER_BUILDKIT=0 piso setup --rebuild
	if v := strings.TrimSpace(os.Getenv("DOCKER_BUILDKIT")); v != "" {
		return v
	}
	buildkitOnce.Do(func() {
		buildkitValue = "1"
		if _, err := dockerOutputLite("buildx", "version"); err != nil {
			buildkitValue = "0"
			fmt.Fprintln(os.Stderr, "piso: buildx plugin not found — building with the legacy Docker builder")
			fmt.Fprintln(os.Stderr, "piso: install it for faster builds: https://docs.docker.com/go/buildx")
		}
	})
	return buildkitValue
}

var (
	buildkitOnce  sync.Once
	buildkitValue string
)

func healthStatus(gw string) (bool, string) {
	client := &http.Client{Timeout: 2 * time.Second}
	resp, err := client.Get(gw + "/api/v1/health")
	if err != nil {
		return false, err.Error()
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return false, fmt.Sprintf("HTTP %d", resp.StatusCode)
	}
	return true, ""
}

func getJSON(url string, v any) error {
	resp, err := controlClient.Get(url)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != 200 {
		return fmt.Errorf("gateway %d", resp.StatusCode)
	}
	return json.NewDecoder(resp.Body).Decode(v)
}

func printRecords(recs []pisoconfig.LogRecord) {
	for _, r := range recs {
		printRecord(r)
	}
}

func printRecord(r pisoconfig.LogRecord) {
	f := ""
	if len(r.Findings) > 0 {
		var parts []string
		for _, x := range r.Findings {
			parts = append(parts, x.Kind)
		}
		f = " [" + strings.Join(parts, ",") + "]"
	}
	slug := strings.TrimSpace(r.Slug)
	if slug == "" {
		slug = strings.TrimSpace(r.Worker)
	}
	if slug == "" {
		slug = "?"
	}
	fmt.Printf("%s %-8s %-11s %-3d %-5s %s://%s%s  %s%s\n",
		r.Ts.Format("15:04:05"), slug, r.Action, r.Status, r.Method,
		r.Scheme, r.Host, r.Path, strings.Join(r.Reasons, "+"), f)
}

func splitCSV(parts []string) []string {
	var out []string
	for _, p := range parts {
		for _, s := range strings.Split(p, ",") {
			if s = strings.TrimSpace(s); s != "" {
				out = append(out, s)
			}
		}
	}
	return out
}

func run(name string, args ...string) error {
	return runEnv(name, args, nil)
}

func runEnv(name string, args []string, env map[string]string) error {
	if name == "docker" {
		resolved, err := dockernet.LookPath()
		if err != nil {
			return err
		}
		name = resolved
	}
	// Worker image bake (apt + bun + pi + host npm) should finish well
	// under this; CommandContext SIGKILLs docker if it does not.
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Minute)
	defer cancel()
	c := exec.CommandContext(ctx, name, args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if env != nil {
		c.Env = append(os.Environ(), envPairs(env)...)
	}
	if err := c.Run(); err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return fmt.Errorf("timed out after 20m running %s %s", name, strings.Join(args, " "))
		}
		return err
	}
	return nil
}

func envPairs(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k, v := range m {
		out = append(out, k+"="+v)
	}
	return out
}

// envOrEmpty returns a trimmed environment value, or "".
func envOrEmpty(key string) string {
	return strings.TrimSpace(os.Getenv(key))
}

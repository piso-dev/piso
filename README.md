# piso

> **Public mirror.** This repository is a read-only mirror published from an
> upstream private repository; pull requests cannot be merged here. See
> [CONTRIBUTING.md](https://github.com/piso-dev/piso/blob/main/CONTRIBUTING.md).

Isolate an AI coding agent (pi) inside a Docker worker, with all egress gated
through a MITM gateway that substitutes fake credentials for real ones and
blocks anything that looks like a real credential.

```
you (terminal: piso / host browser)
   │                 │  1 published port on gateway (TLS via its CA)
   ▼                 ▼
GATEWAY  ── control plane (UI: secrets, patterns, log; API: expose, retry)
   │  egress MITM (CONNECT → substitute piso_ placeholders / block real creds)
   │  ingress  (name.piso.local → worker:port)
   ▼
WORKER (pi, Bun)  ── named volume ~/.pi/agent (sessions persist)
   └─ mount: project dir (rw)     piso_vpc is internal ⇒ gateway is the only egress
```

## Core guarantees

- **The worker never holds real credentials.** Only `piso_...` placeholders.
  Real values live in the gateway's secrets file (host-mounted, gateway-only).
  Before local worker startup/recreation, `piso up` and `piso update` refuse
  workspace files containing exact vault values. The host checks locally —
  it holds both the vault file and the tree — so nothing is uploaded. Exact
  vault matches cannot be bypassed; incomplete checks fail closed.
  `piso up` also scans with the enabled credential-pattern library (defaults
  plus `$PISO_DATA/patterns.json`, normally `~/.piso/patterns.json`), **only
  on files selected by its filename library**. Defaults cover environment,
  app configuration, credential, key, infrastructure, CI, and Compose files
  (see `internal/secretscan/filenames.go`). Extend these with a JSON array in
  `$PISO_DATA/secret-scan-filenames.json`, e.g. `["*.private", "deploy/*.manifest"]`.
  Globs are case-insensitive: basename globs match at any depth, globs with `/`
  match trailing path components, and `**` is not supported. Findings
  list relative paths, one-based lines/byte columns, and pattern IDs, never
  values, truncated samples, or surrounding source text. Pattern findings
  require an explicit `y`/`yes` to continue that startup (`[y/N]`; empty input,
  EOF, or any other answer cancels). No findings produces a summary, not a
  guarantee that the tree is secret-free. Selected files are checked even when
  hidden, ignored, inside dependencies, or binary; other filenames are skipped
  without reading their contents. Directory traversal still covers the tree.
  **Known-secret checks remain unrestricted by filename.** Unknown secrets in
  unselected files, outside the pattern library, or added after startup are
  not reliably detected. Pattern scanning reads one
  file at a time in full to support arbitrary multiline regexes; memory use
  scales with the largest file and its match count. `piso update` retains
  its exact-vault-only check.
- **Any request that carries a real credential — or anything that *looks* like
  one — is blocked and flagged.** Detection uses a comprehensive, updatable
  regex library (plus exact matches against known real values) so a leaked key
  can't ride out even if the worker never saw it in the vault.
- **Blocked requests are first-class objects** with an id, a captured request,
  and a retry button: add a secret/exception, retry, done.
- **Everything is gated**: the worker's only egress is the gateway (`piso_vpc`
  is a Docker internal network — off-bridge forwarding is dropped), and its
  only ingress is the gateway's reverse proxy.

## Layout

```
cli/     Go CLI: piso          (up, attach, expose, logs, secrets, dashboard)
gateway/ Go MITM proxy + control plane + request log + web UI
worker/  Docker image: pi/Bun + CA trust + hardening
compose/ docker-compose (worker + gateway, piso_vpc internal)
```

## Quick start

```bash
git clone https://github.com/piso-dev/piso.git && cd piso
make install                 # sudo if PREFIX=/usr/local is not writable
# or: make install PREFIX=$HOME/.local   # then ensure ~/.local/bin is on PATH
cd /path/to/your/project
piso up          # ensure gateway + worker for the current dir
                 # (name = git origin repo, else folder; --name to override)
piso attach      # enter the worker, run pi (waits for extension seeding)
piso attach <dir>  # same, for the worker mounted on that directory
piso attach --new  # start a fresh session instead of restoring
piso attach --session <id>  # open a specific session
piso dashboard   # open https://piso.local
piso expose 5173 --name preview   # reverse-proxy a worker dev server
```

`make install` (including `sudo make install` over an existing copy) replaces `$(PREFIX)/bin/piso` and `$(PREFIX)/share/piso`, then runs `piso setup --rebuild` as the login user. That imports any leftover repo `.piso` files that `~/.piso` does not already have, rebuilds the gateway image, recreates the container, and migrates `state.json` on startup. Live secrets in `~/.piso` are kept. Gateway secrets/CA/logs live in `~/.piso` (`PISO_DATA` overrides). Override the share tree with `PISO_HOME`. Secrets filled in the dashboard **Blocked secrets** modal are stored in the gateway; the next `piso attach` exports placeholders only (`ANTHROPIC_API_KEY=piso_…`) from `~/.piso/placeholders.env`. Existing workers need one `piso up` to mount that file.

### Cloud-ship install (worker only)

On a machine that will only run a launched worker — its own box, never the
gateway host — use `make install-worker` instead:

```bash
sudo make install-worker     # CLI + share tree; no gateway image, no gateway or
                             # monitor container, no hosts-sync daemon
piso worker launch --server https://gateway.example.com
```

That second command is the whole flow: it pairs, then the ship pulls tasks on
its own. A gateway signs its own certificate with the private piso CA, which a
fresh machine cannot verify, so `worker launch` fetches that CA from the
gateway's public `/ca.crt` (or `/api/v1/ca.pem` on a dashboard-hosted gateway),
prints its sha256, and pins it at
`~/.piso/technocore/workers/<slug>/gateway-ca.crt`. Compare that fingerprint
with `piso gateway status` on the gateway host before approving the pairing. If
the gateway has a publicly trusted certificate (Caddy with ACME), nothing is
fetched and nothing changes. `--ca <file>` supplies the CA yourself and skips
the fetch; `--no-ca-fetch` restores the fail-with-instructions behaviour.

It copies the same share tree as `make install` (so `piso up` still works if
the box is later promoted) but builds **only the CLI** — `bin/gateway` is a
gateway-host artifact, and its `modernc.org/sqlite` compile is the ~3GB step
that gets OOM-killed on a small VM — then stops after `piso setup --no-monitor`,
which records the opt-out in `~/.piso/host.json`. The first `piso worker launch`
still bakes the `piso-worker` image on this host; nothing else is built.

A ship is **not tied to one project**. With no directory argument, `worker
launch` creates `~/piso-work` and mounts it at `/workspace`; each task names the
repository it wants, and the worker clones it to `/workspace/<owner>/<repo>` and
works there. The worker is named after the machine (or `--name`), not the
directory, and it pulls tasks from the queue by itself — there is nothing to
attach to. `piso worker launch <dir>` still mounts an explicit directory if you
want one checkout instead.

A launched worker is **root on its own machine**: `compose/worker-remote.yaml.tmpl`
runs it privileged with the host's `pid`/`ipc`/`uts`/`cgroup` namespaces, the
whole host filesystem at `/host`, and the host Docker socket — so it can install
packages, manage host services, and run sibling containers. Its boundary
contract is `worker/CAPABILITIES.ship.md` (selected by `PISO_HULL=cloud_ship`),
not the guest contract `worker/CAPABILITIES.md` that a local worker gets. The
one thing it still does not do is route model/API egress around the assigned
gateway: that is a property of the machine's routing, and it is what keeps the
vault — which lives on the gateway, not here — out of reach.

### Piso model providers

The dashboard manages a stack of model providers. Each profile pairs a
secret, an API base URL, and an optional default model; one is active and is
written as `defaultProvider`/`defaultModel` in the shared `settings.json`.
Every profile is written into the shared `models.json` under the `piso`
namespace, so workers can switch with `/model` as well. Requests carry only
the profile's `piso_…` placeholder; the gateway substitutes the real
credential.

Piso's bundled pi extension registers every profile and refreshes its catalog
from `<baseUrl>/models` when pi's `/model` selector opens. Successful catalogs
are cached in the worker's persistent `~/.pi/agent/models-store.json` and are
also written back to `models.json` as an offline fallback. A catalog fetch is
advisory: saving or activating a provider never waits on it, and a provider
with no reachable catalog still saves and activates. When no default model is
known, the extension resolves the first registered model at session start.

That first-model fallback applies only to a profile with **no** saved default.
A saved default the session's catalog does not contain is never swapped for
"whatever came first": the session keeps its current model and logs one
warning naming the missing `provider/model`, which is what a stale default
looks like after a provider's catalog changes.

`piso up` copies the host pi profile's settings (`theme`, `tools`, `prompts`,
`packages`, …) into the shared profile, but never its model selection: if the
shared profile names a dashboard provider, the host's `defaultProvider`,
`defaultModel`, and `enabledModels` are dropped, because `enabledModels`
outranks `defaultModel` in pi's start-up resolution. A machine with its own pi
install therefore cannot change which model a worker starts on. `piso attach`
warns when the shared profile's default disagrees with the dashboard; run
`piso up` to re-sync.

The dashboard loads a provider's catalog as soon as its API base URL and
secret are present, even in the Add provider dialog before it is saved, so the
default model can be picked on the first pass. The same loaded list is kept on
the provider card instead of reporting a pending catalog.

The shared profile is a read-only mount. A running session re-reads it every
15 seconds and applies provider or default changes at its next idle boundary,
so selecting a provider does not require a restart or `/reload`.

#### Approved models

Each profile has a default model and an optional list of approved model ids.
The list is what the gateway's model pin enforces: a generation request through
that provider must name one of them. An empty list means **only the default
model**, never "whatever the catalog returns", so a profile saved without a list
behaves exactly as it did before the list existed.

The default model is always usable in addition to the list, because it is the
model new sessions start on: a list that excluded it would leave the provider
unable to serve its own start state. Saving a list that omits the default says
so on the provider card, and the resolved set is reported as `allowedModels`
next to the stored `approvedModels`, and as `providers[<id>]` for every provider
in the stack at once. An approved id the provider's last known
catalog does not list is saved with a warning rather than refused — a catalog
change must not lock the operator out of editing the list that fixes it.

Saving a provider without the `approvedModels` field keeps the stored list; an
explicit empty array clears it. That split is what stops a dashboard older than
the field from erasing a list configured through the API every time the
provider is edited.

#### Default thinking level

The active profile also carries a default thinking level, set in the same
dialog and written as pi's `defaultThinkingLevel` in the shared
`settings.json`. The empty value is meaningful and is the default: it removes
the key, so pi applies its own level. A level is refused at save time when pi
would not recognise it — `off`, `minimal`, `low`, `medium`, `high`, `xhigh`,
`max` are pi's own values — because that file is read by pi, not by the
gateway, and an unknown level there fails silently.

A worker override may set its own level. It travels in the worker's model
answer rather than the shared file, which every worker mounts at once, and the
extension applies it after switching the model: pi clamps a level to the
capabilities of the model it is set against, so applying it first would judge
the new level by the model being replaced. A level set by hand mid-session
sticks until the dashboard's answer changes. Clearing a level on the dashboard
reaches new sessions through `settings.json`; a level that is already applied
in a running session is left alone rather than reset, since there is no
gateway-side way to distinguish a deliberate local choice from a stale one.

A refused request answers **403** with a body that names the requested model and
the ids that would have been accepted, plus `X-Piso-Reason` (`model-not-allowed`,
`model-required`, `model-provider-mismatch`, or `model-pin-unresolved`) and
`X-Piso-Allowed-Models`. `model-not-allowed` replaces the former
`model-mismatch`, which answered with a bare code and no expected model.

### Per-worker overrides

The active provider is the default for every worker. When one worker needs a
different model, the dashboard's **Worker overrides** list pins that worker to
another profile from the same stack — it does not add a provider, a key, or a
second profile. A worker with no override keeps following the active provider,
so an empty override list is exactly the previous behaviour.

The override is keyed by the worker **slug** and stores only a provider id, so
there is at most one per worker: adding a second replaces the first, and
deleting a worker drops its row (a later project that claims the same slug
starts clean). It lives in `state.json` and is never synced to Technocore, the
same way a per-worker internet toggle is local to this gateway.

Workers read their own answer from `GET /api/v1/worker/model` on the same
15-second tick that re-reads the shared profile, and cache it in
`~/.pi/agent/piso-model.json`. That is why an override needs no container
restart and also reaches remote ("cloud-ship") workers, whose `/etc/piso` the
gateway cannot write: the cache carries the last answer, so a worker that boots
while the gateway is down still starts on its pinned provider and corrects
itself on the next successful poll. Precedence is override → active provider →
first registered model, resolved in one place on the gateway.

That answer also carries, per provider, what this worker may actually run
(`providers`), and the pi extension builds each provider's `/model` catalog from
it: the ids in tab order, with the catalog supplying metadata only, so an
approved id discovery has not returned yet is still offered. `models.json` is one
shared read-only mount, so it lists a provider's whole catalog for every worker;
showing all of it would offer ids the gateway refuses, turning a policy into a
403 mid-session.

"What this worker may run" is narrower than the tab, because the pin is a
per-worker boundary rather than a per-provider preference. A worker's generation
requests are judged against the one provider it is pinned to and any other host
is refused as `model-provider-mismatch`, so a model approved on a second remote
provider is a model this worker cannot use: the tab keeps that provider's list
for whichever worker is pinned to it, and this one is told nothing is usable
there. Pinning the worker to that provider in **Model overrides** moves the menu
with it on the next poll. A local (Tinfoil) provider is not exempt. Its base
URL is loopback, which `NO_PROXY` keeps off the proxy, so the pin never sees its
requests and the worker extension is the only place that boundary can be
enforced: an unpinned local provider is told nothing is usable there, exactly
like a remote one, and its stream adapter refuses to generate. A worker pinned
elsewhere therefore cannot spend on Tinfoil behind the dashboard's back. The
shaping is applied wherever the catalog is assembled — the cached
`models-store.json`, the `models.json` fallback, and both branches of a refresh —
and the result is what gets persisted, so a stale cache cannot put removed models
back one session later.

Two absences are deliberately different. A provider **present with an empty
list** is the gateway saying "nothing usable here for this worker": it registers
no models, and its `refreshModels` returns nothing before any network call. A
provider **absent from the map** is a gateway that did not answer for it — an
older gateway, or an unreachable one with no cache — and the catalog is
registered as before, so an upgrade in either direction never blanks a menu. For
the same reason a legacy cached answer, which predates the map, speaks only for
the provider it pins and only when it names models. Providers the tab does not
own at all (a built-in family whose API key reached the worker, a `models.json`
entry from an older namespace) are registered with only their non-chat models,
so a stray credential cannot put 400 models back in `/model`. If the list shrinks
under a running session, the extension switches to an approved model and says so
once rather than leaving every request to 403 until restart.

The provider must already be in the stack, and its secret must be granted to
that worker: an override whose placeholder the worker never receives could
only fail with a 403, so the dashboard refuses the pick and names the fix
(**Access → Secrets**). A provider with nothing to pin to is refused the same
way: with no default model and no approved model, every request through it
would 403 as `model-pin-unresolved`, so the dashboard disables the option and
says which fix unlocks it. If a pinned provider is later deleted the row stays
visible and marked, and the worker falls back to the active provider until the
provider is recreated or the override is removed.

A row is edited in place from the list: the worker is the key, so the dialog
shows it as fixed text instead of a second chance to change it. A row whose
provider was deleted reopens on an explicit **Provider removed — choose one**
entry rather than a `<select>` that silently reports the first provider and
repoints the worker on save. Editing prefills the row's **pinned** model, not
the substitute a drifted worker is currently running, so saving a drifted row
records what was intended rather than quietly rewriting it.

An override pins a provider and, optionally, one model within it. A worker may
use any model on that provider's approved list; the override's `model` narrows
that to a single id. An empty `model` means "that provider's default", which
is why it is optional: the row keeps resolving if the default later moves
instead of freezing a copy of it. A pin outside the approved list is refused
when it is saved, with the allowed ids named, rather than stored as a 403
waiting for the worker's next poll.

#### Model drift

A provider's catalog is a moving target, so the dashboard compares the ids it
is configured with — the default, each approved model, each worker's pinned
model — against the last catalog the gateway fetched, and shows what is no
longer listed. **Drift is a report, never a repair**: nothing on the read path
edits a provider or removes an approved model, because a model that left a
catalog may be a deprecation, a rename, or a bad fetch, and only a human can
tell which.

Three states, and the difference between the first two is the whole feature:

- **`missing`** — absent from a catalog we hold, with no recorded fetch error.
  Real drift, and the only state that is rendered as a problem.
- **`unknown`** — no catalog yet, the last fetch failed, the provider is local
  (its catalog is served inside the worker, so the gateway cannot check it),
  or the catalog looks truncated. "We did not look" is not "it is gone", and
  rendering it as drift would paint a working provider red.
- **`ok`** — listed.

Severity follows the role rather than the list. A missing **default model** is
the loud one: every new session on that provider starts on a model the provider
no longer serves. Missing **approved** models are a shrinking menu, reported as
a count. A missing **pinned** model is the sharp case, and it falls back: the
worker runs the provider's default, the override row shows `pinned → running`
with a `drifted` badge, and the resolved answer carries a warning. A worker
that refuses to start is worse than one running a documented substitute that
the dashboard is already flagging, and only ever the provider's default is used
— never "the first model the catalog listed", which is the arbitrary-model
symptom this pin exists to prevent.

A catalog less than half the size of the one before it is stored but flagged
`suspect`, and suppresses drift verdicts: providers answer with partial lists
while reindexing, and one such response would otherwise declare every approved
model missing at once. The next fetch that agrees with it clears the flag, so a
real mass deprecation costs one quiet refresh and a one-off glitch costs
nothing. Every report carries the catalog's age, so the claim is always "not in
the catalog checked 12m ago" rather than "invalid". When a missing id differs
from a listed one only by case, the report names the listed id: a renamed case
is the most common "deleted" model.

The dashboard re-reads every provider's catalog each time the provider view is
displayed, so drift is judged against what the provider serves now. The
finished refresh loads the provider list once more (that is what recomputes the
verdicts server-side), and the resulting render does not start another one.

### Windows

The worker and gateway are still Linux containers. Native `piso.exe` talks to Docker Desktop (Linux engine). Cloning inside WSL2 and following the Unix install above is simpler and faster for project bind-mounts; use this path when you want a Windows CLI.

Prereqs: Git for Windows, Go (see `go.mod`), Docker Desktop **Linux containers**, Windows Terminal.

```powershell
git clone https://github.com/piso-dev/piso.git
cd piso
.\scripts\install.ps1
cd \path\to\your\project
piso up
piso attach
piso dashboard
```

`install.ps1` builds `piso.exe`, copies it to `%LOCALAPPDATA%\piso\` (`bin\` + `share\piso\`), adds that bin dir to your user PATH, and runs `piso setup --rebuild`. Open a new terminal after the first install so PATH is picked up.

- First `piso up` bakes the Linux worker image (minutes) and may prompt Docker Desktop to share the drive that holds your project.
- Control port defaults to **8081** on Windows (port 80 is often reserved). Dashboard: `https://piso.local` (web TLS port 443). The plain control API stays on `http://127.0.0.1:8081` for the CLI.
- Writing `C:\Windows\System32\drivers\etc\hosts` needs an elevated terminal (`piso sync`). Without it, `piso up` still starts; use the loopback URL.
- There is no hosts-sync Windows service yet; re-run elevated `piso sync` when auto-expose adds a route.
- For `https://*.piso.local` in Edge/Chrome, trust the MITM CA:
  `certutil -addstore -user Root $env:USERPROFILE\.piso\ca.crt`
- Bind-mounting `C:\...` into Linux is slower than a WSL ext4 path. Prefer WSL checkouts if pi feels disk-bound.
- `.gitattributes` forces LF for shell scripts copied into the Linux image. Do not recrlf them.

### Project visibility

`piso down` stops the current worker and unregisters it from the gateway, removing its project row on the dashboard's next refresh. Activity history is retained; `piso up` registers the project again. If the gateway cannot be reached, the CLI reports that removal failed; retry `piso down` once it is available.

Use **Hide** on an individual project to remove it from the default stack without stopping its worker. Select **Show → Hidden projects** to find hidden projects and **Restore** them. Visibility is stored in the gateway and shared across browsers; it does not dismiss requests in **Needs you**. Unregistering a worker clears its visibility preference, so a later `piso up` starts visible again.

The dashboard is **https://piso.local** (host port 443 → container 8444, TLS). The plain control API stays on host port 80 → container 8081 for the CLI and health checks. `piso up` adds `127.0.0.1 piso.local` to `/etc/hosts` when it can; otherwise it prints the line to add.

The TLS listener uses the gateway CA, so trust it once or the browser shows a certificate warning. `piso up`/`piso update` prints the exact command for your OS; it is also the same CA used for `https://*.piso.local` ingress.

On a **local** host, if 443 is taken, `piso up` fails and names the port to set. On a **standalone** gateway behind a front proxy, piso moves its own TLS listener to a free port and prints a warning naming the pin. Either way:

```bash
piso up --web-tls-port 8443   # then https://piso.local:8443
piso up --ctrl-port 8081      # plain control API for the CLI only
```

`--proxy-port` and `--ingress-port` work the same way. A taken port is a hard error, not a silent remap. Chosen ports are saved in `~/.piso/ports.json`.

### Hosts sync daemon (auto subdomains)

`piso up` also converges the host on a global hosts-sync service so every
**<slug>-<port>.piso.local** resolves the moment a worker server starts — no
manual `piso expose` or hosts lines. It is managed as root (`sudo make install`
restarts it with the new binary; `make uninstall` stops it):

```bash
piso sync daemon-status    # running? (no sudo needed)
piso sync daemon-restart   # (re)install/start; piso up does this automatically
```

On macOS it is a launchd service (`com.piso.sync`, survives reboots); elsewhere
a nohup+pidfile fallback is used. The daemon only needs `/etc/hosts` write
access and the gateway's control-plane port — workers do not need to run for it
to stay alive.

The daemon reconciles the complete route table on startup, on SSE hints, and
every two seconds. Missed events or stalled streams do not prevent updates;
failed fetches preserve the last good hosts entries. All piso hosts writers
share a kernel lock next to the hosts file. Unchanged entries are not rewritten.

`piso sync daemon-status` reports both process liveness and readiness, the last
successful reconciliation, and the last error. Restart waits for a successful
reconciliation by the new instance, not just a PID. Errors are also logged in
`~/.piso/sync.log`; detailed status is in `~/.piso/sync-status.json`.

Under healthy local conditions a newly published route should reach the hosts
file within roughly three seconds. This is not a browser DNS-cache guarantee:
if the line is present but the browser still cannot resolve it, compare OS
resolution and HTTP access with `curl --resolve <name>.piso.local:443:127.0.0.1
https://<name>.piso.local/` (substitute the configured web port). No global DNS
cache flush is performed automatically.
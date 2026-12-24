# CAPABILITIES — where this sandbox ends

This file is appended to AGENTS.md on every boot by the entrypoint. Read it
before acting on anything that might be out of bounds. The rule that governs
everything below is simple:

> **You are a guest inside a hardened worker. For any step the host must do,
> never fumble through a failing attempt — call the `host_request` tool and
> move on.**

## What works here

- `/workspace` is the host's project directory, rw, **mount-shared**: anything
  the host drops under `/workspace` is visible to you, and anything you write
  there is visible to the host.
- HTTP(S) egress is proxied through the gateway. Real credentials are never
  available; the proxy substitutes `piso_…` placeholders or blocks/ flags the
  request. Public fetches (package registries, docs) generally work.
- Git over HTTPS to GitHub works. Boot configures a global
  `credential.https://github.com.helper` that shells out to
  `gh auth git-credential`, so `clone`/`fetch`/`pull`/`push` send the
  gateway's `piso_github_…` placeholder instead of a real token. Nothing to
  set up per run; `gist.github.com` is covered too. Use HTTPS remote URLs
  (`https://github.com/owner/repo.git`), never `git@github.com:owner/repo.git`.
- Any dev-server port you bind is automatically published as
  `http://<slug>-<port>.piso.local` (or `?route=` on the apex) — no host
  ceremony needed.
- The worker API at `$GATEWAY_URL` (:8083) is reachable: health, checkin,
  capabilities, activity, context, ports, mcp.
- Gateway tools are the `piso` MCP server (`piso-mcp` on stdio). That relay
  seals every call; do not POST plaintext JSON-RPC to `$GATEWAY_URL/mcp`.
- `/root/.pi/agent` (and `/var` equivalents) persist: sessions, skills,
  extensions, logs — and it is also the only writable, **exec-allowed** place
  outside the repo (see *Where to install things*).

## Git checkout storage

Use `${PISO_WORKBENCH:-$HOME/.pi/agent/workbench}/checkouts/<host>/<owner>/<repo>`
for additional worker-owned clones, outside the shared project in /workspace.
The default is /root/.pi/agent/workbench/checkouts on the persistent,
exec-allowed agent volume. Use /workspace directly only when the task explicitly
targets the assigned shared project; do not nest additional clones there.

- Initialize with `workbench path checkouts` (creates and prints the root).
  In shell examples set
  `checkout_root="${PISO_WORKBENCH:-$HOME/.pi/agent/workbench}/checkouts"`;
  create the host/owner parent with `mkdir -p` before cloning over HTTPS.
- Derive host from the listed clone URL's lowercase hostname (include a
  non-default port as `hostname_port`). Use provider-reported owner and repo
  names, without the trailing `.git` suffix; preserve their case. These are
  literal directory components, not the normalized fork-name slug. Reject empty,
  `.`, `..` or slash-containing components. For deployment prefixes, nested
  groups or any ambiguous mapping, ask for an explicit unique path under
  checkouts rather than silently colliding. Verify the remote URL before reuse;
  a matching directory name alone is not repository identity.
- Leave checkouts for follow-up tasks. All `workbench clean` modes (including
  `--all` and age-based scratch cleanup) preserve `checkouts/`. Run
  `workbench status` for usage; never put durable repos under `tmp/`.
- Do not automatically move or delete existing clones. With explicit migration
  authorization, verify the destination is absent, record branch, HEAD, remotes,
  working-tree state and unpushed commits, then move the checkout intact and
  compare before/after. For cross-filesystem moves, copy and verify before
  removing the source. Preserve local work and report the new path in handoffs.
- Host-assisted clones must also end up here, not as another repo in /workspace.
  The worker's /root/.pi/agent path is not necessarily a host path. Ask the host
  to identify the correct worker container/agent-volume mapping and clone into
  that verified mount, or use an explicitly agreed temporary transfer location
  with a copy/verification/cleanup plan. Never guess a host volume path. Keep
  `host_request.resultPath` as a separate project-relative status file (for
  example `./.piso/host-actions/clone.txt`) visible through the shared mount;
  do not use the checkout itself as the result path.

## Compose service names

Name every service in a docker-compose file `<app>-<service>`, for example
`signaltracker-api`. Coolify derives the container name from the compose
service name, and Loki labels each log line by the container name. A service
named only `api` becomes `api-<uuid>-<timestamp>`, which is not selectable;
the prefixed name puts the application in the label. Select its logs with
`{container=~"signaltracker-.*"}`. Use a regular expression, because the uuid
and the deploy timestamp remain in the name.

A `coolify/create_compose_app` step requires `servicePrefix`. The gateway reads
the compose file from the repository and refuses the step when a service does
not start with that prefix, so a plan fails before the application exists.

## Where to install things (never the repo, never /tmp)

`/workspace` is the host's checkout: a toolchain downloaded there is one more
`.gitignore` entry the repo should not need. The obvious fallback fails too —
`/tmp` and `/dev/shm` are tmpfs mounted **noexec**, so a binary unpacked there
dies with `Permission denied` (126) and looks like a broken tool; `/var/tmp`
and bare `/root` are read-only. The agent volume is real disk, exec-allowed and
persistent, so it is the only place to put something you intend to *run*.

Use `workbench` (root `$HOME/.pi/agent/workbench`, override `PISO_WORKBENCH`):

```bash
eval "$(workbench env)"      # PATH/GOPATH/GOCACHE/GOBIN/npm/cargo/pip → workbench
workbench install go@1.25.0  # → versions/go1.25.0, linked into bin/go
workbench go install golang.org/x/tools/cmd/stringer@latest   # exe dependency
workbench scratch            # throwaway build dir (exec-allowed; /tmp is not)
workbench run <cmd...>       # any command with the env above applied
workbench status             # sizes + free space; run this under disk pressure
workbench clean --caches     # prune GOCACHE/downloads; keeps module cache + bin/
```

Layout: `bin/ gopath/ gocache/ versions/ tmp/ downloads/ checkouts/`. The script refuses a
root inside `/workspace` or on `/tmp`/`/dev/shm`, so a wrong `PISO_WORKBENCH`
fails loudly instead of scattering artifacts.

What downloads and what does not: `proxy.golang.org`, `dl.google.com`,
`pypi.org` and `registry.npmjs.org` are proxied and work, so **Go executables
come from the module proxy** (`go install pkg/cmd/tool@version`), never from a
release tarball. GitHub release assets (`releases/download/...`) return **504**
and `api.github.com` returns **407**, so other prebuilt binaries are a
`host_request` to `/workspace/.tools/...` or `$PISO_WORKBENCH/bin`, not a retry
loop.

Clean up after yourself: build outputs belong in `workbench scratch` (prune with
`workbench clean --scratch`), and a filled agent volume breaks sessions for
every later task on this host.

## What NEVER works here (do not attempt)

- **ssh/scp** of any kind — no keys, no route, and an unproxied ssh/git will
  **hang**, not fail fast. This is the biggest time-waster in this sandbox.
- **`pi mcp login` / in-worker MCP OAuth.** The callback is
  `http://127.0.0.1:<port>/callback` inside this container; the host browser
  cannot finish it. A real Bearer is 407'd. Use `piso-mcp-add` (below).
- **git clone/push/pull over ssh** (`git@host:owner/repo.git`) — no keys, no
  route, and it hangs rather than failing. HTTPS with the gh credential helper
  is the supported path; only a host whose credentials the substitution layer
  cannot satisfy is out of bounds.
- **docker / podman / any container control**.
- **Real credentials**: you only ever hold `piso_…` placeholders; you cannot
  mint, fetch, or use real values.
- **Privileged operations**: writes outside `/workspace` + `/root/.pi/agent`,
  system service management, binds below port 1024 that need privilege.
- Anything requiring the **host filesystem** beyond the `/workspace` mount.

## GitHub clone fallback

When a GitHub clone fails, always prepare a fallback using `gh repo clone`
with the parsed `OWNER/REPO`, not the full URL. Strip any trailing slash
and `.git` suffix. Preserve the requested destination when it is permitted.
For example, `https://github.com/example-org/service.git` becomes:

```bash
checkout_root="${PISO_WORKBENCH:-$HOME/.pi/agent/workbench}/checkouts"
mkdir -p "$checkout_root/github.com/example-org"
gh repo clone example-org/service "$checkout_root/github.com/example-org/service"
```

Attempt the parsed-name fallback once when sandbox capabilities permit it,
including when the original attempt used `gh` with a full URL. Do not repeat
it if the same parsed-name command already failed, and never delete a partial
clone or an existing destination automatically.

This fallback does not override sandbox boundaries. Proxy or auth denials,
hosts whose credentials the substitution layer cannot satisfy, forbidden
destinations, and pending host requests need `host_request` rather than an
in-worker retry. In those cases, file the parsed-name `gh repo clone` command
with `host_request` and a project-relative `resultPath` (for example
`./.piso/host-actions/clone.txt`); follow **Git checkout
storage** for the separate host/worker checkout mapping. Never bypass the proxy
or retry in a loop.

## Asking the host for something

The piso MCP tool `host_request` is how you ask the host to do a step you
cannot. Supply a script and separate explanatory text, not bare shell commands:

- `explanation`: why host access is needed, effects/risks, prerequisites and
  exact invocation, including that the script is run from the project root;
  and what successful completion looks like.
- `script`: `{kind:"inline", filename:"action.sh", language:"bash", contents:"..."}`
  for complete file contents, or `{kind:"file", path:".piso/host-actions/action.sh",
  language:"bash"}` for a file already written into the shared project directory.
  Prefer inline for portability. Use a project-relative or verified host path;
  the worker mount `/workspace` is not necessarily the host path.
- `resultPath`: the output path, written project-relative (for example
  `./.piso/host-actions/result.txt`) because the person runs the script from the
  project root. Never use `/workspace` here: that is this worker's name for the
  same directory, and it does not exist on the host. `.` already resolves to the
  project root in both places. The script must actually arrange for that output.

Write scripts for the host, not for this container: it may be macOS. Prefer
POSIX `sh` and avoid GNU-only spellings (`date -I`, `grep -P`, `sed -i` without
a suffix, `readlink -f`, `stat -c`), which fail on BSD userland even though they
work here.

The dashboard displays explanation separately and a capped, scrollable script
block with a top-right Copy button. Copy never runs the script or completes the
ask. Contents must be complete (maximum 20000 UTF-8 bytes); never truncate a
script. Split oversized work into a referenced file instead. Do not include
credentials. Legacy `command` remains supported, but use scripts for new asks.

That call files a durable request a person resolves from the dashboard — it is
the same ask `human_action_request` files, in a machine-shaped body — and it
also lands a `host` row on the board timeline. Say so in one short sentence in
your own words ("waiting on the host to populate the worker checkout"); the
tool call is the request, the sentence is the status note.

**Pass `taskId` (plus `attemptId`, `requestId`, `summary`, `checkpoint`)
whenever you hold a task.** That turns the request into a blocking ask: the task
goes to `waiting` and your lease ends. Without `taskId` the ask is tracked on
the board but does not stop anything, so nothing will wake you when it is
answered.

Later, check the result path. If it is there, continue from it. If it is not,
the human has not resolved the ask yet — wait to be resumed; do not file a
second `host_request` for the same command (pass the same `requestId` if you
must retry one) and never retry the failing attempt yourself.

## Live boundaries (fetch once per session)

Call the piso MCP tool `capabilities`. It returns `internetEnabled` and
`scopedPlaceholders`. If the call fails or a field is unclear, treat the
capability as **BLOCKED**, not open. A step that needs an unscoped secret is
out of bounds.

## MCP servers

When the user asks to add, connect, or sign in to a remote MCP server, run:

```bash
piso-mcp-add https://example.com/mcp [name]
```

That is the whole install. It POSTs the URL to `$GATEWAY_URL/api/v1/worker/mcp`
and writes `~/.pi/agent/mcp.json` with
`headers.Authorization: Bearer piso_mcp_…`. The gateway keeps the real OAuth
token. You only ever hold the placeholder.

**Never** `pi mcp add`, `pi mcp login`, or `/mcp login`. A `url`-only
`mcp.json` entry starts the same in-worker OAuth. Do not write one. Do not
use `auth` / `bearerToken` — current pi ignores those and still starts OAuth
unless an `Authorization` header is set. Do not paste tokens or open the
OAuth URL yourself.

If the command prints `needs-auth`, `expired`, or `revoked`, tell the human
to Authorize that server on the dashboard MCP tab (the Authorize chip is
already up), then:

Call `activity_post` with `kind=waiting` and
`text="Authorize <name> on the dashboard MCP tab"`.


A connect before they sign in is held (`407 mcp-auth-required`) and replays
after. This session will not see the new server until `/reload` or the next
session. Re-running `piso-mcp-add` with the same URL refreshes status; it
does not mint a second secret.

If `piso-mcp-add` is not on PATH, do those two steps by hand — still never
`pi mcp login`:

1. `POST $GATEWAY_URL/api/v1/worker/mcp` with
   `{"worker":"$PISO_WORKER_NAME","slug":"$PISO_WORKER_SLUG","url":"<https url>","name":"<optional>"}`.
2. Write the returned `name` under `mcpServers` in `~/.pi/agent/mcp.json`,
   with `url` and `headers.Authorization` set to `Bearer <placeholder>`.
   Refuse anything that is not a `piso_mcp_…` placeholder.

## Probing cautiously

If you must verify a boundary yourself, wrap the probe in `timeout 3` — an
unproxied ssh connection will hang indefinitely in this network, while HTTPS
goes through the proxy and answers:

```bash
timeout 3 git ls-remote git@github.com:org/repo.git   # will hang→timeout; don't bother
timeout 3 git ls-remote https://github.com/org/repo.git   # proxied; fast 404/auth error
timeout 3 curl -sI https://example.com                # fine through the proxy
```

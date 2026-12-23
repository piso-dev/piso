# piso worker — the AI agent's home. Runs pi (on Bun) with egress ONLY through
# the gateway (compose sets HTTPS_PROXY; piso_vpc is a Docker internal network).
# The gateway's CA is bind-mounted at /piso-ca.pem. Workers are read-only, so
# update-ca-certificates cannot run; SSL_CERT_FILE / GIT_SSL_CAINFO / etc.
# point at that file. Every HTTPS hop is MITM'd, so the piso CA is sufficient.
#
# WHY BUN: pi's CLI is a node shebang, but Node's fetch (undici) does NOT honor
# HTTPS_PROXY. Bun's native fetch does (verified empirically). Running pi under
# Bun makes ALL of pi's model traffic route through the gateway.
#
# Hardening: read-only rootfs, dropped caps, no-new-privileges, init — applied
# in compose, not here.
#
# The relay is built here so hosts do not need a Go toolchain. The CLI
# stages relay-src (a trimmed go.mod plus internal/mcpchannel,
# internal/technocore, internal/ownfile, and cmd/piso-mcp). GOPROXY is left
# at the image default: this stage runs during `docker build`, which has
# real network. The runtime stage does not.
FROM golang:1.25-bookworm AS relay
WORKDIR /src
COPY relay-src/go.mod relay-src/go.sum ./
RUN go mod download
COPY relay-src/internal ./internal
COPY relay-src/cmd ./cmd
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/piso-mcp ./cmd/piso-mcp

FROM golang:1.25-bookworm AS tea
RUN GOBIN=/out CGO_ENABLED=0 go install code.gitea.io/tea@v0.10.1

FROM node:24-bookworm-slim
COPY --from=tea /out/tea /usr/local/bin/tea
COPY git-access.py /usr/local/bin/piso-git-access
RUN chmod +x /usr/local/bin/piso-git-access

# fd-find is baked in: pi's runtime download uses tar --same-owner, which
# fails under cap_drop ALL. PISO_WORKER_HASH is applied after the install
# layers so a hash-only change does not bust the apt/bun/npm cache.
RUN apt-get update \
  && apt-get install -y --no-install-recommends bash ca-certificates git ripgrep curl unzip fd-find python3 make g++ openssh-client gh \
  && ln -sf /usr/bin/fdfind /usr/local/bin/fd \
  && rm -rf /var/lib/apt/lists/*

# Bake credential helpers into system config, outside the runtime agent volume.
# gh 2.23 requires a token for setup-git even though setup is local-only. This
# dummy is command-scoped, never stored; gh reads the real placeholder at runtime.
# Redirect gh's --global writes to /etc/gitconfig for image-wide defaults.
RUN GIT_CONFIG_GLOBAL=/etc/gitconfig GH_TOKEN=build-only-not-a-credential gh auth setup-git --hostname github.com

# Bun (pi's networking runtime)
RUN curl -fsSL https://bun.sh/install | bash -s "bun-v1.2.11" \
  && ln -s /root/.bun/bin/bun /usr/local/bin/bun

# pi CLI (same install the pi docs use; we invoke it via bun).
# PISO_PI_VERSION is pinned per rollout (`piso update` rewrites the staged
# ARG); default is the last known-good so the baked image never installs a
# silently-newer pi.
ARG PISO_PI_VERSION=0.84.4
RUN npm install -g --ignore-scripts @earendil-works/pi-coding-agent@${PISO_PI_VERSION}

# Host pi extensions. Installed here (Docker build has real network) into
# /opt/piso/npm — NOT /root/.pi/agent, which a volume hides at runtime.
# entrypoint.sh copies this tree into the agent volume when the stamp differs.
# Must run BEFORE HTTPS_PROXY=gateway or `docker build` npm would target
# a proxy that does not exist yet.
COPY package.json /opt/piso/npm/package.json

# Piso-owned extensions are kept separate from host-installed npm packages.
# The entrypoint symlinks these into the persistent global extensions dir so
# pi auto-discovers them and /reload can reload them.
COPY piso-models.ts /opt/piso/extensions/piso-models.ts
COPY activity-state.ts /opt/piso/extensions/activity-state.ts
COPY project-footer.ts /opt/piso/extensions/project-footer.ts

# --ignore-scripts skips postinstall downloads (pi-browser Chromium, etc.)
# that hang `docker build`. node-pty still needs a compile.
# legacy-peer-deps: host extensions independently pin @earendil-works/pi-ai
# (often as peerOptional). npm 7+ ERESOLVE-fails the bake when one package
# (e.g. pi-mcp-adapter@2.36) allows ^0.84–^0.86 while another already
# resolved 0.87. The host already runs this set; the worker must too.
# .npmrc is copied into the agent volume so a runtime reinstall does not
# hit the same conflict.
RUN cd /opt/piso/npm \
  && printf 'legacy-peer-deps=true\n' > .npmrc \
  && npm install --omit=dev --ignore-scripts --no-audit --no-fund \
       --legacy-peer-deps \
       --fetch-retries=5 --fetch-retry-mintimeout=20000 \
  && if [ -d node_modules/node-pty ]; then npm rebuild node-pty; fi \
  && if grep -qE '"dependencies"[[:space:]]*:[[:space:]]*\{[[:space:]]*"' package.json && [ ! -d node_modules ]; then \
       echo "piso: npm install produced no node_modules" >&2; exit 1; \
     fi \
  && sha256sum package.json | awk '{print substr($1,1,16)}' > .piso-pkg-hash

# node-pty ships no linux prebuild. When an extension pulled it in, ship the
# pty.node that `npm rebuild node-pty` just compiled so ANY runtime reinstall
# (pi's extension manager reinstalls into this tree) short-circuits at
# prebuild.js with exit 0 and never calls node-gyp. Inside a hardened worker
# (cap_drop ALL) node-gyp's header-tarball extraction attempts fchown for
# tarball uid/gid, which the kernel denies (EPERM) — this is the
# `TAR_ENTRY_ERROR EPERM: fchown` seen at image runtime.
# A fresh machine with empty host extensions has no node-pty: skip.
RUN if [ -d /opt/piso/npm/node_modules/node-pty ]; then \
      cd /opt/piso/npm \
      && test -f node_modules/node-pty/build/Release/pty.node \
      && PB="node_modules/node-pty/prebuilds/$(node -e 'process.stdout.write(process.platform + "-" + process.arch)')" \
      && mkdir -p "$PB" \
      && cp node_modules/node-pty/build/Release/pty.node "$PB/pty.node"; \
    fi

# Bake node-gyp's dev headers for the image's exact node version so a native
# configure can skip the header-tarball download+extract (whose fchown is
# blocked under cap_drop ALL). `npm rebuild node-pty` above already installed
# them into /root/.cache/node-gyp; keep a fallback install and persist the
# dir under /opt/piso for entrypoint.sh to seed the per-boot tmpfs.
RUN NODEVER="$(node -v | tr -d v)" \
  && CACHE=/root/.cache/node-gyp \
  && { [ -f "$CACHE/$NODEVER/installVersion" ] || node /usr/local/lib/node_modules/npm/node_modules/node-gyp/bin/node-gyp.js install "v${NODEVER}" --ensure; } \
  && mkdir -p /opt/piso/node-gyp \
  && cp -a "$CACHE/." /opt/piso/node-gyp/

# bat/delta/glow: the hosted files-widget extension shells out to these (it
# `which`-checks them at startup, then runs bat/delta/glow to render files).
# Apt cannot cover them on bookworm: `bat` is 0.22.1 there (predates the
# --wrap=auto/--terminal-width flags files-widget passes) and git-delta/glow
# are not packaged at all. Pin the official static releases instead — the
# same versions verified against files-widget's exact invocations. Ship
# both arches since the image builds on arm64 or amd64 hosts.
# Must run BEFORE HTTPS_PROXY=gateway: `docker build` has real network
# (compose build network: host) but no `gateway` hostname, so curl would
# fail with "Could not resolve proxy: gateway".
RUN set -eu; \
  case "$(uname -m)" in \
    aarch64) RUST_ARCH=aarch64-unknown-linux-gnu; GLOW_ARCH=arm64; \
             BAT_SHA=422eb73e11c854fddd99f5ca8461c2f1d6e6dce0a2a8c3d5daade5ffcb6564aa; \
             DELTA_SHA=0bfce159a5cddd5feb3d6db4a616d883ff51253ce08ac7ec11cb1d208cfaab9e; \
             GLOW_SHA=810c39f4691feb75e675a5f5f54b9fa091354e7599d9cf9c9fc9b97e47a99759 ;; \
    x86_64)  RUST_ARCH=x86_64-unknown-linux-gnu; GLOW_ARCH=x86_64; \
             BAT_SHA=726f04c8f576a7fd18b7634f1bbf2f915c43494c1c0f013baa3287edb0d5a2a3; \
             DELTA_SHA=8e695c5f586a8c53d6c3b01be0b4a422ed218bfed2a56191caebe373a1c18ab2; \
             GLOW_SHA=13e05e4b2acc18d2aee44291aefe6325b077ec321b631a0cfa780e8e3bc33f78 ;; \
    *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;; \
  esac; \
  D=/tmp/piso-tools; mkdir -p "$D"; cd "$D"; \
  curl -fsSL -o bat.tgz "https://github.com/sharkdp/bat/releases/download/v0.26.1/bat-v0.26.1-${RUST_ARCH}.tar.gz"; \
  curl -fsSL -o delta.tgz "https://github.com/dandavison/delta/releases/download/0.19.2/delta-0.19.2-${RUST_ARCH}.tar.gz"; \
  curl -fsSL -o glow.tgz "https://github.com/charmbracelet/glow/releases/download/v3.0.0/glow_3.0.0_Linux_${GLOW_ARCH}.tar.gz"; \
  echo "$BAT_SHA  bat.tgz" | sha256sum -c -; \
  echo "$DELTA_SHA  delta.tgz" | sha256sum -c -; \
  echo "$GLOW_SHA  glow.tgz" | sha256sum -c -; \
  tar xzf bat.tgz --no-same-owner;   install -m 0755 "bat-v0.26.1-${RUST_ARCH}/bat" /usr/local/bin/bat; \
  tar xzf delta.tgz --no-same-owner; install -m 0755 "delta-0.19.2-${RUST_ARCH}/delta" /usr/local/bin/delta; \
  tar xzf glow.tgz --no-same-owner;  install -m 0755 "glow_3.0.0_Linux_${GLOW_ARCH}/glow" /usr/local/bin/glow; \
  rm -rf "$D"

# Tinfoil local proxy: verifies a Tinfoil router enclave against the public
# attestation log and seals request/response bodies to it with EHBP, so the
# operator's API key is the only thing an intermediary sees. Static Go binary,
# so no build stage: pin the release asset by digest (same shape as the
# bat/delta/glow block above) and pick the arch from uname.
# The binary is harmless when unused — entrypoint.sh only starts it, and only
# waits on it, when the worker actually holds a tinfoil placeholder (a secret
# bound to *.tinfoil.sh). Bump TINFOIL_PROXY_VERSION to upgrade.
# Must run BEFORE HTTPS_PROXY=gateway, like the other build-time curls.
ARG TINFOIL_PROXY_VERSION=0.2.6
RUN set -eu; \
  case "$(uname -m)" in \
    aarch64) TP_ARCH=arm64; \
             TP_SHA=2464a6350e5e7d92d24ae729aee317cfbb91761596bad05f8e437adadf2be872 ;; \
    x86_64)  TP_ARCH=amd64; \
             TP_SHA=d690f03ec1b6a288b230ea2ae847633283b611b4df58d219e1623685b9d297f8 ;; \
    *) echo "unsupported arch: $(uname -m)" >&2; exit 1 ;; \
  esac; \
  D=/tmp/piso-tinfoil; mkdir -p "$D"; cd "$D"; \
  curl -fsSL -o tinfoil-proxy \
    "https://github.com/tinfoilsh/tinfoil-proxy/releases/download/v${TINFOIL_PROXY_VERSION}/tinfoil-proxy-linux-${TP_ARCH}"; \
  echo "$TP_SHA  tinfoil-proxy" | sha256sum -c -; \
  install -m 0755 tinfoil-proxy /usr/local/bin/tinfoil-proxy; \
  rm -rf "$D"; \
  tinfoil-proxy --help >/dev/null

# Egress: HTTP(S)_PROXY is the local retry forwarder (entrypoint). It dials
# PISO_EGRESS_UPSTREAM (gateway:8080) and does not replay after the gateway
# accepts. NO_PROXY keeps vpc services (worker API) direct. Lowercase +
# ALL_PROXY cover clients that ignore the uppercase pair. CA vars must be
# image/compose ENV (not entrypoint export): docker exec does not inherit the
# entrypoint's shell. Set after all RUN curls so build still uses the public
# trust store.
ENV HTTPS_PROXY=http://127.0.0.1:18080 \
    HTTP_PROXY=http://127.0.0.1:18080 \
    ALL_PROXY=http://127.0.0.1:18080 \
    https_proxy=http://127.0.0.1:18080 \
    http_proxy=http://127.0.0.1:18080 \
    all_proxy=http://127.0.0.1:18080 \
    PISO_EGRESS_UPSTREAM=gateway:8080 \
    NO_PROXY=gateway,localhost,127.0.0.1,*.piso.local \
    no_proxy=gateway,localhost,127.0.0.1,*.piso.local \
    SSL_CERT_FILE=/piso-ca.pem \
    CURL_CA_BUNDLE=/piso-ca.pem \
    GIT_SSL_CAINFO=/piso-ca.pem \
    REQUESTS_CA_BUNDLE=/piso-ca.pem \
    NODE_EXTRA_CA_CERTS=/piso-ca.pem \
    PISO_WORKER_LINK=1 \
    TMPDIR=/root/.pi/agent/tmp \
    NODE_COMPILE_CACHE=/root/.pi/agent/.node-compile-cache

# Git/gh need a writable global config; keep it on the persistent agent
# volume. Image ENV also reaches docker exec sessions, unlike shell exports.
ENV GIT_CONFIG_GLOBAL=/root/.pi/agent/gitconfig
ENV XDG_CONFIG_HOME=/root/.pi/agent/git-access/tea

WORKDIR /workspace

COPY entrypoint.sh /usr/local/bin/piso-entrypoint
COPY planning-watch.sh /usr/local/bin/piso-planning-watch
COPY loopback-forward.py /usr/local/bin/piso-loopback-forward
COPY context-watch.sh /usr/local/bin/piso-context-watch
COPY ports-watch.sh /usr/local/bin/piso-ports-watch
COPY activity-watch.sh /usr/local/bin/piso-activity-watch
COPY activity-state.py /usr/local/lib/piso-activity-state.py
COPY mcp-add.sh /usr/local/bin/piso-mcp-add
COPY workbench.sh /usr/local/bin/piso-workbench
COPY mcp-merge.py /usr/local/lib/piso-mcp-merge.py
COPY --from=relay /out/piso-mcp /usr/local/bin/piso-mcp
COPY checkin-watch.sh /usr/local/bin/piso-checkin-watch
COPY egress-forward.py /usr/local/bin/piso-egress-forward
COPY gateway-post.sh /usr/local/lib/piso-gateway-post.sh
COPY WORKLOOP.md /opt/piso/WORKLOOP.md
COPY INFORMANT.md /opt/piso/INFORMANT.md
COPY CAPABILITIES.md /opt/piso/CAPABILITIES.md
COPY CAPABILITIES.ship.md /opt/piso/CAPABILITIES.ship.md
COPY MONITOR.md /opt/piso/MONITOR.md
COPY TASKLOOP.md /opt/piso/TASKLOOP.md
COPY task-pick.py /usr/local/lib/piso-task-pick.py
COPY piso-task-usage.py /usr/local/lib/piso-task-usage.py
COPY task-watch.sh /usr/local/bin/piso-task-watch
COPY pi-profile-sync.py /usr/local/bin/piso-profile-sync
COPY placeholders-sync.py /usr/local/bin/piso-placeholders-sync
COPY supervisor-session.py /usr/local/bin/piso-supervisor-session
COPY whitenoise-prompt.md /usr/local/bin/whitenoise-prompt.md
COPY telegram_format.py /usr/local/bin/telegram_format.py
COPY piso_link.py /usr/local/bin/piso_link.py
COPY telegram-prompt.md /usr/local/bin/telegram-prompt.md
COPY monitor-loop.sh /usr/local/bin/piso-monitor-loop
RUN chmod +x /usr/local/bin/piso-monitor-loop
# make the monitor loop invocable as a plain name (and pi can call it too)
RUN ln -sf /usr/local/bin/piso-monitor-loop /usr/local/bin/piso-monitor
# `workbench` is the name the prompt tells the model to call (see CAPABILITIES.md)
RUN ln -sf /usr/local/bin/piso-workbench /usr/local/bin/workbench
RUN chmod +x /usr/local/bin/piso-entrypoint /usr/local/bin/piso-workbench /usr/local/bin/piso-planning-watch /usr/local/bin/piso-loopback-forward /usr/local/bin/piso-context-watch /usr/local/bin/piso-ports-watch /usr/local/bin/piso-activity-watch /usr/local/bin/piso-mcp-add /usr/local/bin/piso-mcp /usr/local/bin/piso-checkin-watch /usr/local/bin/piso-egress-forward /usr/local/bin/piso-task-watch /usr/local/bin/piso-profile-sync /usr/local/bin/piso-placeholders-sync /usr/local/bin/piso-supervisor-session /usr/local/lib/piso-gateway-post.sh /usr/local/lib/piso-activity-state.py /usr/local/lib/piso-task-pick.py /usr/local/lib/piso-task-usage.py
ENV PATH=/usr/local/bin:$PATH

# Declared last so changing the hash only rewrites this label layer.
ARG PISO_WORKER_HASH=dev
LABEL piso.worker.hash=$PISO_WORKER_HASH

ENTRYPOINT ["/usr/local/bin/piso-entrypoint"]
CMD ["sleep", "infinity"]
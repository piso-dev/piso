#!/usr/bin/env bash
#
# harden-host.sh - piso host hardening: key-only SSH, a role-shaped ufw policy,
# and automatic security updates. Ubuntu 22.04/24.04, run as root, safe to
# re-run. Keeps the current SSH port.
#
#   piso harden --admin-ips 10.0.0.5
#   sudo make harden ROLE=coordinator ADMIN_IPS=10.0.0.5
#   ssh root@host 'ADMIN_IPS="10.0.0.5" bash -s' < scripts/harden-host.sh
#
# The role decides which TCP ports stay open. Everything else is denied.
#
#   worker               none       workers dial out to the gateway
#   gateway              443        worker TLS mux / web TLS
#   coordinator          80 443     Caddy + ACME
#   gateway+worker       443
#   gateway+coordinator  80 443
#
# SSH is limited to ADMIN_IPS (your admin or WireGuard addresses) on the port
# sshd already listens on. The WireGuard interface is optional: when one is up,
# only its UDP port is opened; the tunnel's own traffic is allowed by the SSH
# rule because the peer addresses are in ADMIN_IPS.
#
# Environment / flags:
#   ADMIN_IPS    required  IPs/CIDRs allowed to SSH (--admin-ips)
#   ROLE         auto      gateway|worker|coordinator|gateway+worker|gateway+coordinator (--role)
#   ALLOW_USERS  root      users allowed to log in over SSH (--allow-users)
#   WG_IF        auto      WireGuard interface; auto-detected when present (--wg-if)
#   SKIP_CLIENT_CHECK=1    run even when not connected from an admin IP
#   DRY_RUN=1              print the resolved policy and exit (--dry-run)
#
# To undo everything: piso-harden-undo (also from the provider console).
#
set -euo pipefail
umask 022

DROPIN=/etc/ssh/sshd_config.d/00-piso-harden.conf
STATE=/var/backups/piso-harden
UNDO=/usr/local/sbin/piso-harden-undo
TAG=piso-harden

log()  { printf '==> %s\n' "$*"; }
warn() { printf 'WARNING: %s\n' "$*" >&2; }
die()  { printf 'ERROR: %s\n' "$*" >&2; exit 1; }

usage() {
  cat <<'EOF'
harden-host.sh - harden a piso host (Ubuntu 22.04/24.04, run as root).

  harden-host.sh --role <role> --admin-ips <CIDR,...> [options]

  --role R        gateway|worker|coordinator|gateway+worker|gateway+coordinator
                  (default: auto-detect from Docker containers)
  --admin-ips L   IPs/CIDRs allowed to SSH; required (env ADMIN_IPS)
  --allow-users L users allowed over SSH (default root)
  --wg-if IF      WireGuard interface; auto-detected when one is up
  --dry-run       print the resolved policy and exit
  -h, --help      this text

  SKIP_CLIENT_CHECK=1  run even when not connected from an admin IP
EOF
}

# These two functions are also copied into piso-harden-undo.
save_state() {
  local dir="$1" f
  mkdir -p "$dir"; chmod 700 "$dir"
  for f in /etc/ssh/sshd_config /etc/ssh/sshd_config.d/00-piso-harden.conf \
           /etc/ufw/user.rules /etc/ufw/user6.rules /etc/ufw/ufw.conf /etc/default/ufw; do
    if [ -e "$f" ]; then cp -a --parents "$f" "$dir/"; fi
  done
}
restore_state() {  # <dir> <reload sshd: 1 or 0>
  local dir="$1" reload="${2:-0}" f
  [ -e "$dir/etc/ssh/sshd_config" ] || { echo "no saved state in $dir" >&2; return 1; }
  if ! grep -qi '^ENABLED=yes' "$dir/etc/ufw/ufw.conf" 2>/dev/null; then ufw --force disable || true; fi
  rm -f /etc/ssh/sshd_config.d/00-piso-harden.conf
  for f in etc/ssh/sshd_config etc/ssh/sshd_config.d/00-piso-harden.conf \
           etc/ufw/user.rules etc/ufw/user6.rules etc/ufw/ufw.conf etc/default/ufw; do
    if [ -e "$dir/$f" ]; then cp -a "$dir/$f" "/$f"; fi
  done
  if grep -qi '^ENABLED=yes' "$dir/etc/ufw/ufw.conf" 2>/dev/null; then ufw reload || true; fi
  if [ "$reload" = 1 ]; then systemctl try-reload-or-restart ssh.service; fi
}

# Prints each address normalised; fails on anything invalid or far too broad.
normalise_ips() {
  python3 -I - "$@" <<'PY'
import ipaddress, sys
for a in sys.argv[1:]:
    try:
        n = ipaddress.ip_network(a, strict=False)
    except ValueError:
        sys.exit(f"ERROR: invalid IP/CIDR: {a}")
    if n.prefixlen < (8 if n.version == 4 else 32):
        sys.exit(f"ERROR: refusing very broad range: {a}")
    print(n.network_address if n.prefixlen == n.max_prefixlen else n)
PY
}
ip_in_list() {
  python3 -I - "$@" <<'PY'
import ipaddress, sys
ip = ipaddress.ip_address(sys.argv[1].split('%')[0])
ip = getattr(ip, 'ipv4_mapped', None) or ip
sys.exit(not any(ip in ipaddress.ip_network(n) for n in sys.argv[2:]))
PY
}

# sudo drops SSH_CONNECTION, so look for it in the parent processes too.
ssh_connection() {
  local pid=$$ v
  if [ -n "${SSH_CONNECTION:-}" ]; then echo "$SSH_CONNECTION"; return; fi
  while [ "${pid:-0}" -gt 1 ]; do
    v="$(tr '\0' '\n' 2>/dev/null < "/proc/$pid/environ" | sed -n 's/^SSH_CONNECTION=//p' || true)"
    if [ -n "$v" ]; then echo "$v"; return; fi
    pid="$(awk '/^PPid:/{print $2}' "/proc/$pid/status" 2>/dev/null || true)"
  done
}

remove_own_rules() {
  local line
  ufw show added | { grep -E " comment '${TAG}'\$" || true; } | while IFS= read -r line; do
    line="${line#ufw }"; line="${line% comment *}"
    # shellcheck disable=SC2086
    case "$line" in
      route\ *) ufw --force route delete ${line#route } ;;
      *)        ufw --force delete $line ;;
    esac >/dev/null </dev/null
  done
}

# ufw silently skips a prepend when the same rule exists elsewhere, even with a
# different action, so remove any such rule first and check the result.
prepend_rule() {
  local action="$1" old; shift
  for old in allow limit deny reject; do
    ufw --force delete "$old" "$@" >/dev/null 2>&1 || true
  done
  ufw prepend "$action" "$@" comment "$TAG" | grep -qE '^Rules? (inserted|updated|added)' ||
    die "ufw did not accept: ${action} $*"
}

# role_ports prints the world-open TCP ports for a role, or fails.
role_ports() {
  case "$1" in
    worker)             echo "" ;;
    gateway)            echo "443" ;;
    coordinator)        echo "80 443" ;;
    gateway+worker)     echo "443" ;;
    gateway+coordinator) echo "80 443" ;;
    *) return 1 ;;
  esac
}

# detect_role reads the running containers; empty means "cannot tell".
detect_role() {
  command -v docker >/dev/null 2>&1 || return 1
  local names gw=0 wk=0 co=0
  names="$(docker ps --format '{{.Names}}' 2>/dev/null || true)"
  [ -n "$names" ] || return 1
  case "$names" in *piso-gateway*) gw=1 ;; esac
  case "$names" in *piso-worker-*) wk=1 ;; esac
  if printf '%s\n' "$names" | grep -qx 'caddy'; then co=1; fi
  if [ "$gw" = 1 ] && [ "$co" = 1 ]; then echo gateway+coordinator; return 0; fi
  if [ "$gw" = 1 ] && [ "$wk" = 1 ]; then echo gateway+worker; return 0; fi
  if [ "$gw" = 1 ]; then echo gateway; return 0; fi
  if [ "$co" = 1 ]; then echo coordinator; return 0; fi
  if [ "$wk" = 1 ]; then echo worker; return 0; fi
  return 1
}

# wg_interface prints the single WireGuard interface, or nothing.
wg_interface() {
  command -v wg >/dev/null 2>&1 || return 1
  local list
  list="$(wg show interfaces 2>/dev/null || true)"
  [ -n "$list" ] || return 1
  case "$list" in *" "*) return 1 ;; esac
  printf '%s' "$list"
}

ROLE=""
ADMIN_IPS="${ADMIN_IPS:-}"
ALLOW_USERS="${ALLOW_USERS:-root}"
WG_IF="${WG_IF:-}"
DRY_RUN="${DRY_RUN:-0}"

while [ $# -gt 0 ]; do
  case "$1" in
    --role)        ROLE="${2:?--role needs a value}"; shift 2 ;;
    --admin-ips)   ADMIN_IPS="${2:?--admin-ips needs a value}"; shift 2 ;;
    --allow-users) ALLOW_USERS="${2:?--allow-users needs a value}"; shift 2 ;;
    --wg-if)       WG_IF="${2:?--wg-if needs a value}"; shift 2 ;;
    --dry-run)     DRY_RUN=1; shift ;;
    -h|--help)     usage; exit 0 ;;
    *)             die "unknown argument: $1 (try --help)" ;;
  esac
done

# Accept comma- or space-separated lists alike.
ADMIN_IPS="$(printf '%s' "$ADMIN_IPS" | tr ',' ' ')"

WORK=""; CHANGED=0; RELOADED=0; FINISHED=0
cleanup() {
  local rc=$?
  trap - EXIT
  if [ "$CHANGED" = 1 ] && [ "$FINISHED" = 0 ]; then
    warn "failed; putting the previous SSH and firewall config back"
    restore_state "$WORK" "$RELOADED" >/dev/null || warn "rollback incomplete; run ${UNDO}"
  fi
  [ -z "$WORK" ] || rm -rf "$WORK"
  exit "$rc"
}

main() {
  # ---- Checks. Nothing is changed until all of these pass. ----
  [ "$(id -u)" -eq 0 ] || die "run as root"
  command -v sshd >/dev/null || die "OpenSSH server is not installed"
  command -v python3 >/dev/null || die "python3 is required"

  local allow_users="$ALLOW_USERS" u home
  for u in $allow_users; do
    home="$(getent passwd "$u" | cut -d: -f6)" || die "no such user: $u"
    ssh-keygen -l -f "$home/.ssh/authorized_keys" >/dev/null 2>&1 ||
      die "$u has no valid key in authorized_keys; refusing to lock you out"
  done

  [ -n "$ADMIN_IPS" ] || die "ADMIN_IPS is required (or --admin-ips)"

  local role="$ROLE"
  if [ -z "$role" ] || [ "$role" = auto ]; then
    role="$(detect_role || true)"
    [ -n "$role" ] || die "cannot tell the host role; pass --role (gateway|worker|coordinator|gateway+worker|gateway+coordinator)"
    log "detected role: $role"
  fi
  local ports
  ports="$(role_ports "$role")" || die "unknown role: $role"

  local wg_if="" wg_port="" wg_ok=0
  if [ -n "$WG_IF" ]; then wg_if="$WG_IF"; else wg_if="$(wg_interface || true)"; fi
  if [ -n "$wg_if" ]; then
    wg_port="$(wg show "$wg_if" listen-port 2>/dev/null || true)"
    if [ -n "$wg_port" ]; then wg_ok=1; else warn "WireGuard interface ${wg_if} has no listen port; its UDP rule is skipped"; wg_if=""; fi
  fi

  local sources
  # shellcheck disable=SC2086
  sources="$(normalise_ips $ADMIN_IPS)" || exit 1
  sources="$(printf '%s\n' "$sources" | awk '!seen[$0]++')"

  if [ "$DRY_RUN" = 1 ]; then
    log "dry run; no changes"
    printf 'role:        %s\n' "$role"
    printf 'open tcp:    %s\n' "${ports:-none}"
    printf 'admin ips:   %s\n' "$sources"
    printf 'allow users: %s\n' "$allow_users"
    if [ "$wg_ok" = 1 ]; then printf 'wireguard:   %s (udp %s)\n' "$wg_if" "$wg_port"; else printf 'wireguard:   none\n'; fi
    return 0
  fi

  local conn client
  conn="$(ssh_connection)"; client="${conn%% *}"
  if [ -z "$client" ]; then
    warn "cannot tell where you are connected from; check ADMIN_IPS carefully"
  elif [ "${SKIP_CLIENT_CHECK:-0}" != 1 ]; then
    # shellcheck disable=SC2046,SC2086
    ip_in_list "$client" $(normalise_ips $ADMIN_IPS) ||
      die "you are connected from ${client}, which is not in ADMIN_IPS. Connect over WireGuard first"
  fi

  # The SSH port set: what sshd listens on now, plus the port this session uses.
  mkdir -p /run/sshd
  local ssh_ports
  ssh_ports="$({ sshd -T | awk '/^listenaddress /{sub(/.*:/,""); print}'; echo "$conn" | awk '{print $4}'; } |
               grep -E '^[0-9]+$' | sort -un)" || die "cannot read the current sshd configuration"
  [ -n "$ssh_ports" ] || die "cannot determine the SSH port"

  export DEBIAN_FRONTEND=noninteractive NEEDRESTART_MODE=a
  if ! command -v ufw >/dev/null || ! dpkg -s unattended-upgrades >/dev/null 2>&1; then
    log "installing ufw and unattended-upgrades"
    apt-get -o DPkg::Lock::Timeout=120 update -qq
    apt-get -o DPkg::Lock::Timeout=120 install -y -qq --no-install-recommends ufw unattended-upgrades >/dev/null
  fi

  # ---- Save state, so a failure rolls back and piso-harden-undo works later. ----
  trap cleanup EXIT
  WORK="$(mktemp -d)"
  save_state "$WORK"
  [ -e "$STATE/etc/ssh/sshd_config" ] || save_state "$STATE"
  {
    echo '#!/usr/bin/env bash'
    echo '# Restores SSH and ufw to how they were before harden-host.sh first ran.'
    declare -f restore_state
    echo "restore_state ${STATE} 1 && echo 'Restored.'"
  } > "$UNDO"
  chmod 755 "$UNDO"
  CHANGED=1

  # ---- SSH ----
  log "configuring sshd (port $(echo $ssh_ports))"
  mkdir -p "${DROPIN%/*}"
  cat > "$DROPIN" <<EOF
# Managed by harden-host.sh
PubkeyAuthentication yes
PasswordAuthentication no
PermitEmptyPasswords no
KbdInteractiveAuthentication no
AuthenticationMethods publickey
PermitRootLogin prohibit-password
AllowUsers ${allow_users}
LoginGraceTime 30
X11Forwarding no
EOF
  # sshd uses the first value it reads, so the drop-ins must come first.
  local first
  first="$(awk '!/^[[:space:]]*(#|$)/ {print; exit}' /etc/ssh/sshd_config)"
  if ! grep -qiE '^[[:space:]]*Include[[:space:]]+/etc/ssh/sshd_config\.d/\*\.conf' <<<"$first"; then
    sed -i '1i Include /etc/ssh/sshd_config.d/*.conf' /etc/ssh/sshd_config
  fi
  sshd -t || die "sshd configuration is invalid"

  local eff want users
  for u in $allow_users; do
    eff="$(sshd -T -C "user=${u},host=check,addr=192.0.2.1")"
    for want in 'passwordauthentication no' 'kbdinteractiveauthentication no' \
                'pubkeyauthentication yes' 'authenticationmethods publickey' \
                'permitrootlogin (without-password|prohibit-password)'; do
      grep -qE "^${want}\$" <<<"$eff" || die "another sshd setting overrides '${want}'"
    done
  done
  users="$(awk '/^allowusers /{for (i = 2; i <= NF; i++) print $i}' <<<"$eff" | sort -u)"
  [ "$users" = "$(tr -s ' ' '\n' <<<"$allow_users" | grep . | sort -u)" ] ||
    die "another sshd file also sets AllowUsers; remove it or add those users to ALLOW_USERS: $(echo $users)"

  # ---- Firewall ----
  log "configuring ufw (role ${role}; open tcp: ${ports:-none})"
  local port src
  remove_own_rules
  sed -i 's/^IPV6=no/IPV6=yes/' /etc/default/ufw
  {
    ufw default deny incoming
    ufw default allow outgoing
    for port in $ports; do
      ufw allow "${port}/tcp" comment "$TAG"
    done
    if [ "$wg_ok" = 1 ]; then
      ufw allow "${wg_port}/udp" comment "$TAG"
    fi
    # Placed on top, so any older, broader SSH rule no longer has an effect.
    for port in $ssh_ports; do
      prepend_rule deny "${port}/tcp"
      for src in $sources; do
        prepend_rule allow proto tcp from "$src" to any port "$port"
      done
    done
    ufw --force enable
  } >/dev/null

  RELOADED=1
  systemctl try-reload-or-restart ssh.service

  # ---- Automatic security updates ----
  cat > /etc/apt/apt.conf.d/20auto-upgrades <<'EOF'
APT::Periodic::Update-Package-Lists "1";
APT::Periodic::Unattended-Upgrade "1";
EOF
  FINISHED=1

  ufw status
  if command -v docker >/dev/null; then
    local published
    published="$(docker ps --format '{{.Names}}  {{.Ports}}' 2>/dev/null |
      awk '{ n = split($0, p, /[ ,]+/)
             for (i = 2; i <= n; i++)
               if (p[i] ~ /^(0\.0\.0\.0|\[::\]|::):/ && p[i] !~ /:(80|443)->/) print "  " p[1] "  " p[i] }' || true)"
    [ -z "$published" ] || warn "Docker exposes these publicly, ufw does NOT block them:
$published"
    [ -z "$published" ] || warn "keep the gateway mux on loopback (PISO_PUBLIC_BIND=127.0.0.1) and let Caddy front 443"
  fi
  if [ "$wg_ok" = 1 ] && [ -e "/etc/wireguard/${wg_if}.conf" ] && ! grep -qiE '^[[:space:]]*ListenPort' "/etc/wireguard/${wg_if}.conf"; then
    warn "${wg_if} has no fixed ListenPort; port ${wg_port} will change on restart"
  fi
  log "done. Keep this session open and test a new login. Undo: piso-harden-undo"
}

main "$@" </dev/null

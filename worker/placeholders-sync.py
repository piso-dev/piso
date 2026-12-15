#!/usr/bin/env python3
"""Keep this worker's placeholders.env in step with the gateway.

The gateway owns that file: one KEY=piso_… line per secret this worker may use,
plus PISO_GIT_CONNECTIONS, the base64 connection list piso-git-access turns into
Git credentials and the tinfoil gate reads for its key. Real values never appear
in it -- the gateway swaps a placeholder for the value on the way out.

On a single host nobody needs to do anything: the gateway rewrites
$PISO_DATA/workers/<slug>/placeholders.env in place and every worker mounts that
directory at /etc/piso, so a grant or a rotation reaches the next shell and the
next credential request.

A cloud ship is a different machine, so nothing there can write the file. It
stays the header-only copy the CLI created at launch and every consumer reads an
empty env: Git authentication fails with "could not read Username", and the
tinfoil proxy never sees its placeholder. This loop pulls the same rendered body
over the worker's own authenticated API and writes it where those consumers
already look.

Details that matter:
- The file is replaced by rename, so a reader never sees a half-written env, and
  only when the bytes changed, so the volume is not churned.
- Nothing is written on a failed fetch: a gateway that is down must leave the
  last good env alone rather than empty it. A fetch that succeeds and renders an
  empty env is a real answer (the grant was revoked) and is written.
- Exit code 3 means "not configured" (no GATEWAY_URL): the entrypoint's respawn
  treats it as a config error and backs off instead of hot-looping.
"""
from __future__ import print_function

import json
import os
import ssl
import sys
import time
import urllib.error
import urllib.parse
import urllib.request

DEFAULT_INTERVAL = 60


def log(msg):
    print("piso-placeholders-sync: " + msg, flush=True)


def env_int(name, default):
    try:
        return int(os.environ.get(name) or default)
    except ValueError:
        return default


def target_path():
    return (os.environ.get("PISO_PLACEHOLDERS_ENV") or "").strip() or "/etc/piso/placeholders.env"


def ssl_context():
    # The entrypoint has already folded the piso CA and the public roots into
    # one bundle and exported it as SSL_CERT_FILE; fall back to openssl's own
    # default paths when it has not.
    cafile = (os.environ.get("SSL_CERT_FILE") or "").strip()
    if cafile and os.path.isfile(cafile):
        return ssl.create_default_context(cafile=cafile)
    return ssl.create_default_context()


def placeholders_url():
    gw = (os.environ.get("GATEWAY_URL") or "").strip().rstrip("/")
    worker = (os.environ.get("PISO_WORKER_NAME") or "").strip()
    if not gw:
        return ""
    if (os.environ.get("PISO_EGRESS_UPSTREAM") or "").strip() and (os.environ.get("PISO_WORKER_TOKEN") or "").strip():
        port = os.environ.get("PISO_EGRESS_LISTEN_PORT") or "18080"
        gw = "http://127.0.0.1:" + port
    url = gw + "/api/v1/worker/placeholders"
    if worker:
        url += "?worker=" + urllib.parse.quote(worker)
    return url


def fetch(url, timeout=15):
    req = urllib.request.Request(url, headers={"Accept": "application/json"})
    token = (os.environ.get("PISO_WORKER_TOKEN") or "").strip()
    if token:
        req.add_header("Authorization", "Bearer " + token)
    # Origin-form HTTP to the local forwarder reaches the gateway control mux
    # directly. CONNECTing to the public gateway instead sends this bearer
    # through external-traffic scanning. Do not proxy the loopback request;
    # the forwarder owns TLS and relay/direct routing for this hop.
    if url.startswith("http://127.0.0.1:"):
        opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
        response = opener.open(req, timeout=timeout)
    else:
        response = urllib.request.urlopen(req, timeout=timeout, context=ssl_context())
    with response as resp:
        return json.loads(resp.read().decode("utf-8"))


def write_atomic(path, data):
    """Write data to path unless it is already there; True when it changed."""
    try:
        with open(path, "rb") as f:
            if f.read() == data:
                return False
    except OSError:
        pass
    tmp = path + ".tmp"
    with open(tmp, "wb") as f:
        f.write(data)
    os.chmod(tmp, 0o600)
    os.replace(tmp, path)
    return True


def sync_once():
    url = placeholders_url()
    if not url:
        log("GATEWAY_URL is not set")
        return 3
    try:
        doc = fetch(url)
    except urllib.error.HTTPError as e:
        if e.code in (404, 501):
            log("gateway has no placeholders endpoint (HTTP %s); it predates cloud-ship "
                "workers -- upgrade it" % e.code)
            return 1
        log("fetch failed: HTTP %s" % e.code)
        return 1
    except Exception as e:
        log("fetch failed: %s" % e)
        return 1
    # A body the gateway did not send is not an instruction to erase a working
    # env. An empty one it did send is: that is what a revoked grant looks like.
    body = doc.get("env")
    if body is None:
        log("gateway sent no env; keeping the current copy")
        return 1
    path = target_path()
    try:
        changed = write_atomic(path, body.encode("utf-8"))
    except OSError as e:
        log("could not write %s: %s" % (path, e))
        return 1
    if changed:
        keys = [line.split("=", 1)[0] for line in body.splitlines() if "=" in line]
        log("%s updated (%d keys)" % (path, len(keys)))
    return 0


def main(argv):
    """--once makes a bounded attempt at boot; the default keeps it fresh."""
    once = "--once" in argv
    interval = max(15, env_int("PISO_PLACEHOLDERS_SYNC_SECS", DEFAULT_INTERVAL))
    while True:
        rc = sync_once()
        if rc == 3:
            return 3
        if once:
            return rc
        time.sleep(interval)


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))

#!/usr/bin/env python3
"""Supervisor session: drain Telegram messages into persistent pi sessions.

The gateway holds the Telegram poller lease and queues authorized messages for
the supervisor. This process is the worker side of that arrangement:

  1. renew the supervisor lease, so the coordinator keeps naming this worker;
  2. long-poll the gateway mailbox for new Telegram messages;
  3. feed each message into a long-lived ``pi --mode rpc`` process.

RPC mode is what makes it interactive rather than one-shot. A message that
arrives while pi is working is a ``steer`` (it joins the running turn), a
``/stop`` is an ``abort`` (the same thing Ctrl-C does), and the session keeps
its context across messages. The gateway never sees pi; it only queues text,
edits one activity line, and posts replies.

Three things make a chat feel like the text box rather than a remote control:

  * every command carries an id and pi's ``response`` is matched against it, so
    a rejected prompt or a failed model call is reported to the chat instead of
    disappearing into the gateway log;
  * tool calls, thinking, retries and compaction become one activity line that
    is edited in place, so a twenty-tool turn reads as progress and not as
    twenty notifications;
  * each chat gets its own pi process started with a stable ``--session-id``,
    so a worker restart resumes the conversation instead of restarting it, and
    two people talking to the bot never share a context.

A gateway event that must continue an agent — a plan that finished, an operator
message — uses the same long-poll machinery but a separate queue. A *nudge*
names one pi session (``tg-<chat>``, ``wn-<hash>``, ``ctl-<name>``) and carries
the text to resume it with. A nudge for a session this process does not hold
spawns pi with that ``--session-id``, so a finished turn, a restarted worker and
a replaced container all continue the same transcript. Nothing is enqueued on
behalf of the plan runner yet; the queue and this receiver are the capability.
"""
import json
import os
import hashlib
import uuid
import shlex
import signal
import ssl
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.parse
import urllib.request
from concurrent.futures import ThreadPoolExecutor

# Installed alongside this script; also supports file-based test loaders.
sys.path.insert(0, os.path.dirname(__file__))
import telegram_format as tg
try:
    import piso_link
except ImportError:  # an older image without the link module
    piso_link = None

STATE_DIR = os.environ.get("PISO_SUPERVISOR_DIR", "/root/.pi/agent/piso")
CHANNEL = os.environ.get("PISO_SUPERVISOR_CHANNEL", "telegram")
if CHANNEL not in ("telegram", "whitenoise"):
    raise ValueError("unsupported supervisor channel")
if CHANNEL == "whitenoise":
    STATE_DIR = os.path.join(STATE_DIR, "whitenoise")
STATE_FILE = os.path.join(STATE_DIR, "supervisor.json")
STATE_PLAIN = os.path.join(STATE_DIR, "supervisor.state")
RENEW_SECS = int(os.environ.get("PISO_SUPERVISOR_RENEW_SECS", "40"))
RETRY_SECS = int(os.environ.get("PISO_SUPERVISOR_RETRY_SECS", "20"))
POLL_WAIT = int(os.environ.get("PISO_SUPERVISOR_WAIT", "25"))
LINK_RETRY_SECS = int(os.environ.get("PISO_SUPERVISOR_LINK_RETRY", "5"))
REPLY_MAX = 4096
# Which session-addressed queues this process serves. The pi session id carries
# its channel prefix, and a session must be served by the process that owns its
# prompt (the Telegram prompt and the White Noise prompt differ). The Telegram
# process also takes `ctl-` sessions, so a worker with a plan or an operator
# message but no chat still has one place to resume it.
NUDGE_CHANNELS = ("telegram", "ctl") if CHANNEL == "telegram" else ("whitenoise",)

# Budget UTF-8 bytes conservatively, including balanced HTML and notices.
CHUNK_MAX = max(256, min(3800, int(os.environ.get("PISO_SUPERVISOR_CHUNK", "3800"))))
FINAL_MAX_CHUNKS = max(1, int(os.environ.get("PISO_SUPERVISOR_FINAL_MAX_CHUNKS", "2")))
TELEGRAM_PROMPT = os.path.join(os.path.dirname(os.path.abspath(__file__)), "telegram-prompt.md")
# One activity line, edited at most this often. Telegram rate-limits edits and
# a chat does not need to see every token.
STATUS_SECS = float(os.environ.get("PISO_SUPERVISOR_STATUS_SECS", "2"))
STATUS_LINES = int(os.environ.get("PISO_SUPERVISOR_STATUS_LINES", "3"))
STATUS_MAX = int(os.environ.get("PISO_SUPERVISOR_STATUS_MAX", "900"))
# How many chats may have a live pi process at once. Idle sessions are evicted
# least-recently-used; a running turn is never killed to stay under the cap.
MAX_SESSIONS = int(os.environ.get("PISO_SUPERVISOR_MAX_SESSIONS", "4"))
HISTORY_LINES = int(os.environ.get("PISO_SUPERVISOR_HISTORY", "12"))
# Inbound attachments are fetched from the gateway on this pool, never on the
# mailbox drain thread, so one file cannot stall the rest of the queue.
FILE_WORKERS = int(os.environ.get("PISO_SUPERVISOR_FILE_WORKERS", "4"))
FILE_MAX = int(os.environ.get("PISO_SUPERVISOR_FILE_MAX", str(20 << 20)))
# Outbound uploads wait while the gateway sends the file to Telegram, and
# Telegram can take much longer to accept and process a video than a small API
# call. Keep this separate from the short control-request timeout.
FILE_SEND_TIMEOUT = float(os.environ.get("PISO_SUPERVISOR_FILE_SEND_TIMEOUT", "120"))

# Control words a chat can send to drive the session the way the TUI does.
INTERRUPT_WORDS = {"/stop", "/interrupt", "/abort", "/cancel"}
NEW_WORDS = {"/new", "/clear"}

HELP_TEXT = """Send text to talk to pi — it goes straight into the session.

/status   model, thinking level, message count
/history  the last messages in this chat's session
/new      start a fresh session
/compact  compact the context now
/stop     interrupt the running turn
/help     this list

Each chat has its own session, and it survives a worker restart."""


def log(msg):
    sys.stderr.write("piso-supervisor-session: %s\n" % msg)
    sys.stderr.flush()


def ssl_context():
    cafile = os.environ.get("SSL_CERT_FILE")
    if cafile and os.path.exists(cafile):
        return ssl.create_default_context(cafile=cafile)
    return ssl.create_default_context()


def one_line(text, limit):
    """Collapse text to a single short line, for a status line or an error."""
    text = " ".join(str(text or "").split())
    if len(text) <= limit:
        return text
    return text[: limit - 1] + "…"


def format_duration(seconds):
    if seconds <= 0:
        return ""
    if seconds < 10:
        return "%.1fs" % seconds
    if seconds < 60:
        return "%ds" % int(seconds)
    return "%dm%02ds" % (int(seconds) // 60, int(seconds) % 60)


def chunk_text(text, limit=CHUNK_MAX):
    """Split a reply into messages Telegram will accept, preferring line
    boundaries and never dropping the tail."""
    text = (text or "").strip()
    if not text:
        return []
    chunks, current = [], ""
    for line in text.splitlines(True):
        while len(line) > limit:
            if current:
                chunks.append(current)
                current = ""
            chunks.append(line[:limit])
            line = line[limit:]
        if len(current) + len(line) > limit:
            chunks.append(current)
            current = ""
        current += line
    if current:
        chunks.append(current)
    return [c.strip("\n") for c in chunks if c.strip()]


ARG_KEYS = ("command", "code", "path", "file_path", "pattern", "query", "url", "description", "prompt")


def tool_summary(args):
    """The most informative one-liner an arbitrary tool's arguments allow."""
    if isinstance(args, dict):
        for key in ARG_KEYS:
            value = args.get(key)
            if isinstance(value, str) and value.strip():
                return tg.preview(value)
        if args:
            return tg.preview(json.dumps(args, sort_keys=True, default=str))
    return ""


def result_text(result):
    if not isinstance(result, dict):
        return ""
    content = result.get("content")
    if isinstance(content, str):
        return content
    parts = []
    for block in content or []:
        if isinstance(block, dict) and block.get("type") == "text":
            parts.append(block.get("text") or "")
    return "\n".join(parts)


def message_text(message):
    content = message.get("content")
    if isinstance(content, str):
        return content
    parts = []
    for block in content or []:
        if isinstance(block, dict) and block.get("type") == "text":
            parts.append(block.get("text") or "")
    return "\n".join(parts)


def history_text(messages, limit=HISTORY_LINES):
    """Render the tail of a pi transcript as chat lines: what /history shows."""
    lines = []
    for message in messages or []:
        role = message.get("role")
        if role not in ("user", "assistant"):
            continue
        text = message_text(message).strip()
        if not text:
            continue
        if len(text) > 1200:
            text = text[:1200] + "…"
        lines.append(("🧑 " if role == "user" else "🤖 ") + text)
    if not lines:
        return "No messages yet."
    return "\n\n".join(lines[-limit:])


def status_text(data):
    """What /status answers: the same facts the TUI footer shows."""
    model = data.get("model") or {}
    bits = [model.get("name") or model.get("id") or "no model"]
    if model.get("provider"):
        bits.append(str(model["provider"]))
    if data.get("thinkingLevel"):
        bits.append("thinking " + str(data["thinkingLevel"]))
    bits.append("%d messages" % (data.get("messageCount") or 0))
    bits.append("working" if data.get("isStreaming") else "idle")
    return "⚙️ " + " · ".join(bits)


INBOX_DIR = os.environ.get("PISO_SUPERVISOR_INBOX", os.path.join(STATE_DIR, "inbox"))
# The agent's `--file` runs in the pi child, which cannot reach the supervisor's
# link. It drops a job here; the supervisor streams it (or POSTs it) and deletes
# the job. This is also what makes `--file` return at once.
OUTBOX_DIR = os.environ.get("PISO_SUPERVISOR_OUTBOX", os.path.join(STATE_DIR, "outbox"))


def attach_files(gateway, text, files):
    """Fetch inbound attachments from the gateway and write them to disk, then
    return the prompt text with their paths appended, so the agent can read them
    like any other local file. The bytes never travel in the mailbox."""
    os.makedirs(INBOX_DIR, exist_ok=True)
    lines = []
    for f in files:
        name = os.path.basename(f.get("name") or "file") or "file"
        # A staged path means the bytes already arrived over the link, so there
        # is nothing to fetch.
        staged = (f.get("path") or "").strip()
        if staged and os.path.exists(staged):
            lines.append("[file: %s (%s)]" % (staged, f.get("kind") or "file"))
            continue
        file_id = (f.get("id") or "").strip()
        if not file_id:
            log("inbound file %s has no id" % name)
            continue
        # A unique prefix keeps two uploads with the same name apart.
        target = os.path.join(INBOX_DIR, uuid.uuid4().hex[:8] + "-" + name)
        try:
            content = gateway.file_bytes(file_id)
            if len(content) > FILE_MAX:
                raise ValueError("file over %d bytes" % FILE_MAX)
            with open(target, "wb") as fh:
                fh.write(content)
        except Exception as exc:
            log("inbound file %s could not be saved: %s" % (name, exc))
            continue
        lines.append("[file: %s (%s)]" % (target, f.get("kind") or "file"))
    if not lines:
        return text
    return (text + "\n\n" if text else "") + "\n".join(lines)


def session_id(chat_id):
    """A stable pi session id per chat.

    `--session-id` opens that session if it exists and creates it if not, which
    is exactly the resume semantics a restart needs: the same chat id comes back
    to the same transcript instead of a blank one. Telegram chat ids are
    positive for the private chats this front door serves; the ``m`` keeps the
    id a legal pi session id whatever the sign.
    """
    if isinstance(chat_id, tuple):
        return "wn-" + hashlib.sha256(json.dumps(chat_id).encode()).hexdigest()
    chat_id = int(chat_id)
    return "tg-m%d" % abs(chat_id) if chat_id < 0 else "tg-%d" % chat_id


def pi_argv(chat_id=None, session=None):
    # PISO_PI_CMD is a full-command override for tests and local harnesses; the
    # default runs the real pi in RPC mode. `session` names the session id
    # directly, for a nudge that addresses a session this process does not (yet)
    # hold; --session-id then resumes that transcript or creates it.
    override = os.environ.get("PISO_PI_CMD", "").strip()
    if override:
        return shlex.split(override)
    sid = session or (session_id(chat_id) if chat_id is not None else "")
    whitenoise = isinstance(chat_id, tuple) or sid.startswith("wn-")
    binary = os.environ.get("PISO_PI_BIN", "pi")
    argv = [binary, "--mode", "rpc", "--name", "piso-supervisor",
            "--append-system-prompt", (os.path.join(os.path.dirname(TELEGRAM_PROMPT), "whitenoise-prompt.md")
                                       if whitenoise else TELEGRAM_PROMPT)]
    if sid:
        argv += ["--session-id", sid]
    extra = os.environ.get("PISO_PI_ARGS", "")
    if extra:
        argv.extend(shlex.split(extra))
    return argv


class NotSupervisor(Exception):
    """The gateway answered that this worker is not the supervisor."""


class Gateway:
    """Worker mailbox API: local source-IP identity or cloud forwarder auth."""

    def __init__(self, base, worker, slug, context=None, timeout=10, upload_timeout=None):
        self.base = base.rstrip("/")
        self.worker = worker
        self.slug = slug
        self.upload_timeout = FILE_SEND_TIMEOUT if upload_timeout is None else upload_timeout
        # Set to a LinkClient when the multiplexed channel is active. Acks then
        # travel over it instead of a short HTTP request.
        self.link = None
        self.opener = None
        if (os.environ.get("PISO_EGRESS_UPSTREAM") or "").strip() and (os.environ.get("PISO_WORKER_TOKEN") or "").strip():
            # Origin-form requests reach the gateway control mux, not its
            # external-traffic scanner. The forwarder supplies worker auth
            # and owns TLS plus relay/direct assignment for this hop.
            port = os.environ.get("PISO_EGRESS_LISTEN_PORT") or "18080"
            self.base = "http://127.0.0.1:" + port
            self.opener = urllib.request.build_opener(urllib.request.ProxyHandler({}))
            self.context = None
        else:
            self.context = context if context is not None else ssl_context()
        self.timeout = timeout

    def _request(self, method, path, body=None, timeout=None):
        data = None
        headers = {}
        if body is not None:
            data = json.dumps(body).encode("utf-8")
            headers["Content-Type"] = "application/json"
        req = urllib.request.Request(self.base + path, data=data, headers=headers, method=method)
        try:
            if self.opener is not None:
                response = self.opener.open(req, timeout=timeout or self.timeout)
            else:
                response = urllib.request.urlopen(req, timeout=timeout or self.timeout, context=self.context)
            with response as resp:
                raw = resp.read()
        except urllib.error.HTTPError as err:
            if err.code == 409:
                raise NotSupervisor(err.read().decode("utf-8", "replace"))
            raise
        if not raw:
            return {}
        return json.loads(raw.decode("utf-8"))

    def lease(self):
        return self._request(
            "POST", "/api/v1/worker/supervisor",
            {"worker": self.worker, "slug": self.slug},
        )

    def messages(self, wait):
        query = urllib.parse.urlencode({"worker": self.worker, "wait": wait})
        return self._request(
            "GET", "/api/v1/worker/messages?" + query, timeout=wait + 10,
        )

    def ack(self, ids):
        if self.link is not None:
            self.link.ack(ids)
            return {}
        return self._request(
            "POST", "/api/v1/worker/messages/ack",
            {"worker": self.worker, "ids": list(ids)},
        )

    def file_bytes(self, file_id):
        """Fetch one inbound attachment's bytes. The worker fetches before it
        acks, so the gateway can delete the file on an ack without losing it on
        a redelivery."""
        query = urllib.parse.urlencode({"worker": self.worker, "id": file_id})
        req = urllib.request.Request(
            self.base + "/api/v1/worker/file?" + query, method="GET",
        )
        try:
            if self.opener is not None:
                response = self.opener.open(req, timeout=self.timeout)
            else:
                response = urllib.request.urlopen(req, timeout=self.timeout, context=self.context)
            with response as resp:
                return resp.read()
        except urllib.error.HTTPError as err:
            if err.code == 409:
                raise NotSupervisor(err.read().decode("utf-8", "replace"))
            raise

    def nudges(self, wait, channels=()):
        """Long-poll the session-addressed queue for the channels this process
        owns. A nudge is not a chat, so this is a separate queue and a separate
        poll; only the ack decides that it was delivered."""
        pairs = [("worker", self.worker), ("wait", wait)]
        pairs += [("channel", c) for c in channels]
        return self._request(
            "GET", "/api/v1/worker/nudges?" + urllib.parse.urlencode(pairs), timeout=wait + 10,
        )

    def ack_nudges(self, ids):
        if self.link is not None:
            self.link.ack(ids)
            return {}
        return self._request(
            "POST", "/api/v1/worker/nudges/ack",
            {"worker": self.worker, "ids": list(ids)},
        )

    def reply(self, chat_id, text):
        if self.link is not None:
            self.link.send_json(piso_link.RESULT, {
                "kind": "reply", "chatId": chat_id, "text": text, "parseMode": "HTML",
            }, piso_link.FLAG_FINAL)
            return {}
        return self._request(
            "POST", "/api/v1/worker/reply",
            {"worker": self.worker, "chatId": chat_id, "text": text, "parseMode": "HTML"},
        )

    def file(self, chat_id, path, caption="", kind=""):
        """Upload one file to the chat. The gateway picks sendVideo, sendPhoto
        or sendDocument from the extension, or from kind when one is given."""
        name = os.path.basename(path)
        with open(path, "rb") as fh:
            content = fh.read()
        boundary = "----piso" + uuid.uuid4().hex
        fields = {"worker": self.worker, "chatId": str(chat_id), "caption": caption or "", "kind": kind or ""}
        parts = []
        for key, value in fields.items():
            parts.append(("--%s\r\nContent-Disposition: form-data; name=\"%s\"\r\n\r\n%s\r\n" % (boundary, key, value)).encode("utf-8"))
        parts.append(("--%s\r\nContent-Disposition: form-data; name=\"file\"; filename=\"%s\"\r\nContent-Type: application/octet-stream\r\n\r\n" % (boundary, name.replace('"', "'"))).encode("utf-8"))
        parts.append(content)
        parts.append(("\r\n--%s--\r\n" % boundary).encode("utf-8"))
        body = b"".join(parts)
        req = urllib.request.Request(
            self.base + "/api/v1/worker/file", data=body, method="POST",
            headers={"Content-Type": "multipart/form-data; boundary=" + boundary},
        )
        opener = self.opener or urllib.request.build_opener(urllib.request.HTTPSHandler(context=self.context))
        with opener.open(req, timeout=self.upload_timeout) as resp:
            raw = resp.read()
        return json.loads(raw.decode("utf-8")) if raw else {}

    def status(self, chat_id, text, message_id=0):
        """Write the chat's one activity line and return the id to edit next
        time. None means the gateway has no status route (an old build), so the
        caller stays quiet; a transient failure raises instead, so the caller
        keeps the pending line and tries again rather than switching activity
        lines off for the rest of the process."""
        if self.link is not None:
            # A failure here is transient: a timeout, a dropped outbound job, a
            # link that just reconnected, or a gateway that is not ready yet.
            # Let it raise so flush restores the pending line. Swallowing it
            # into None would read as "no status route" and disable the line
            # for the life of the process, which is the bug this guards.
            out = self.link.request("status", {
                "chatId": chat_id, "text": text, "parseMode": "HTML",
                "messageId": message_id or 0,
            })
            data = (out or {}).get("data") or {}
            return int(data.get("messageId") or 0)
        try:
            out = self._request("POST", "/api/v1/worker/status", {
                "worker": self.worker,
                "chatId": chat_id,
                "text": text,
                "parseMode": "HTML",
                "messageId": message_id or 0,
            })
        except urllib.error.HTTPError as err:
            if err.code in (404, 405):
                return None
            raise
        return int(out.get("messageId") or 0)


class PiRpc:
    """One long-lived ``pi --mode rpc`` child, driven with JSONL on stdin and
    read with JSONL on stdout. Callbacks run on the reader thread."""

    def __init__(self, argv, on_event=None, on_response=None, env=None):
        self.on_event = on_event or (lambda _r: None)
        self.on_response = on_response or (lambda _r, _handled=False: None)
        self._pending = {}
        self._seq = 0
        self._state_lock = threading.Lock()
        self._write_lock = threading.Lock()
        self.proc = subprocess.Popen(
            argv,
            stdin=subprocess.PIPE,
            stdout=subprocess.PIPE,
            stderr=None,  # the respawner captures it alongside this process
            bufsize=0,
            env=env,
        )
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()

    def send(self, cmd, handler=None):
        """Write one command. Pi echoes the id on its ``response``, so a handler
        is correlated instead of guessed at, and an unclaimed response still
        reaches ``on_response``."""
        command = dict(cmd)
        with self._state_lock:
            self._seq += 1
            cid = command.get("id") or "c%d" % self._seq
            command["id"] = cid
            if handler is not None:
                self._pending[cid] = handler
        line = json.dumps(command).encode("utf-8") + b"\n"
        with self._write_lock:
            if self.proc.poll() is not None:
                with self._state_lock:
                    self._pending.pop(cid, None)
                raise BrokenPipeError("pi rpc process has exited")
            self.proc.stdin.write(line)
            self.proc.stdin.flush()
        return cid

    def _read_loop(self):
        out = self.proc.stdout
        while True:
            raw = out.readline()
            if not raw:
                return
            raw = raw.rstrip(b"\r\n")
            if not raw:
                continue
            try:
                record = json.loads(raw.decode("utf-8"))
            except ValueError:
                log("dropping unparseable pi record: %r" % raw[:200])
                continue
            if record.get("type") == "response":
                self._dispatch_response(record)
                continue
            try:
                self.on_event(record)
            except Exception as exc:  # a handler bug must not kill the reader
                log("event handler failed: %s" % exc)

    def _dispatch_response(self, record):
        with self._state_lock:
            handler = self._pending.pop(record.get("id"), None)
        if handler is not None:
            try:
                handler(record)
            except Exception as exc:
                log("response handler failed: %s" % exc)
        try:
            self.on_response(record, handler is not None)
        except Exception as exc:
            log("response hook failed: %s" % exc)

    def alive(self):
        return self.proc.poll() is None

    def stop(self):
        if self.proc.poll() is None:
            try:
                self.proc.stdin.close()
            except OSError:
                pass
            self.proc.terminate()
            try:
                self.proc.wait(timeout=3)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=3)


class Session:
    """One pi session's process and the state of its current turn.

    The buffer, the activity line and the busy flag are per session because a
    session is a conversation: sharing them would make two people talk over
    each other and would answer in whichever chat spoke last. A nudge-only
    session has no chat (``chat_id`` is None) and so no reply target.
    """

    def __init__(self, chat_id, session=""):
        self.chat_id = chat_id
        # The pi session id. A chat session derives it from the chat; a
        # nudge-only session is named by it and has no chat to answer into.
        self.session = session or (session_id(chat_id) if chat_id is not None else "")
        self.rpc = None
        self.busy = False
        self.started = 0.0
        self.last_used = time.time()
        # Only the current assistant message, never a turn-wide transcript.
        self.text = []
        self.answer = None
        self.answer_notice = ""
        self.message_has_tools = False
        self.thinking = ""
        self.tools = []  # [(toolCallId, line)], newest last
        self.tool_count = 0
        # Activity line state.
        self.status_id = 0
        self.status_at = 0.0
        self.pending = None
        self.lock = threading.RLock()

    def alive(self):
        return self.rpc is not None and self.rpc.alive()

    # ---- activity line ----

    def render(self):
        """The text of the chat's activity line. Caller holds the lock."""
        lines = [line for _tid, line in self.tools[-STATUS_LINES:]]
        if self.busy and self.thinking:
            lines = ["💭 Thinking…"] + lines
        if self.busy and not lines:
            lines = ["…"]
        while len("\n".join(lines).encode()) > 3800 and len(lines) > 1:
            lines.pop(0)
        return "\n".join(lines)

    def note(self, line):
        with self.lock:
            self.tools = (self.tools + [(None, tg.escape(tg.redact(line)))])[-STATUS_LINES:]
            self.pending = self.render()

    def reset_message(self):
        """Caller holds the lock. Retries/steering must not replay older text."""
        self.text = []
        self.answer = None
        self.answer_notice = ""
        self.message_has_tools = False

    def final_text(self, interrupted=False):
        """Only an authoritative answer, or a clearly labelled interrupted draft."""
        if self.message_has_tools:
            return ""
        text = self.answer
        notice = self.answer_notice
        if text is None and interrupted:
            text = "".join(self.text).strip()
            notice = "Partial reply — interrupted."
        if not text:
            return ""
        return (notice + "\n\n" if notice else "") + text

    def reset_turn(self):
        with self.lock:
            self.reset_message()
            self.thinking = ""
            self.tools = []
            self.tool_count = 0
            self.pending = None
            self.status_id = 0
            self.status_at = 0.0


class Supervisor:
    """Owns the lease, the mailbox poll, the nudge poll, and one pi session per
    chat (plus session-addressed ones that have no chat)."""

    def __init__(self, gateway, spawn_pi=None, wait=POLL_WAIT, spawn_session=None):
        self.gateway = gateway
        self.spawn_pi = spawn_pi or default_spawn
        self.spawn_session = spawn_session or default_spawn_session
        self.wait = wait
        self.sessions = {}
        self.status_ok = True
        self._stop = threading.Event()
        self._is_sup = False
        self._sup_lock = threading.Lock()
        self._sessions_lock = threading.Lock()
        # Attachments are written on a pool, so a slow fetch never holds the
        # mailbox drain thread.
        self._file_pool = ThreadPoolExecutor(max_workers=FILE_WORKERS)
        # The multiplexed link replaces the mailbox and nudge long-polls when it
        # is enabled and connected. HTTP remains the fallback.
        #
        # One link per worker: the gateway closes the previous connection when a
        # second one arrives for the same worker name. The entrypoint runs two
        # supervisors on one worker (telegram and whitenoise), so only the
        # telegram process may hold the link; the whitenoise process keeps its
        # HTTP mailbox and nudge polls. Two links would flap every couple of
        # seconds and no Telegram message would ever be delivered.
        self.link_enabled = (CHANNEL == "telegram"
                             and bool(os.environ.get("PISO_WORKER_LINK", "").strip())
                             and piso_link is not None)
        self._link_client = None
        self._link_streams = {}
        self._staged_files = {}
        self._outbox_attempts = {}

    # ---- lease ----

    def is_supervisor(self):
        with self._sup_lock:
            return self._is_sup

    def _set_supervisor(self, granted, reason=""):
        with self._sup_lock:
            self._is_sup = granted
        plain = "supervisor" if granted else "not-supervisor:%s" % (reason or "unknown")
        try:
            os.makedirs(STATE_DIR, exist_ok=True)
            with open(STATE_PLAIN, "w") as fh:
                fh.write(plain + "\n")
            record = {"worker": self.gateway.worker, "slug": self.gateway.slug,
                      "granted": granted, "reason": reason,
                      "ts": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime())}
            with open(STATE_FILE, "w") as fh:
                fh.write(json.dumps(record) + "\n")
        except OSError as exc:
            log("state write failed: %s" % exc)

    def lease_loop(self):
        while not self._stop.is_set():
            granted = self.lease_once()
            self._stop.wait(RENEW_SECS if granted else RETRY_SECS)

    def lease_once(self):
        """One lease ask. Returns whether it was granted."""
        try:
            grant = self.gateway.lease()
            granted = bool(grant.get("granted"))
            self._set_supervisor(granted, grant.get("reason", ""))
            return granted
        except Exception as exc:
            self._set_supervisor(False, "http-error")
            log("lease failed: %s" % exc)
            return False

    # ---- sessions ----

    def session(self, chat_id):
        """The pi session for one chat, started on first use. Every command to
        that chat's pi carries the same `--session-id`, so a restart resumes
        the transcript instead of starting a blank one."""
        with self._sessions_lock:
            sess = self.sessions.get(chat_id)
            if sess is None:
                sess = Session(chat_id)
                self.sessions[chat_id] = sess
                self.start_pi(sess)
                self._evict_locked()
                log("started pi session for chat %s" % (chat_id,))
            sess.last_used = time.time()
            return sess

    def start_pi(self, sess):
        if sess.chat_id is None:
            # A nudge-only session has no chat to address, so it is spawned by
            # its pi session id. --session-id resumes that transcript or
            # creates it, which is what "continue from the result" needs.
            sess.rpc = self.spawn_session(
                sess.session,
                lambda rec, s=sess: self.on_event(s, rec),
                lambda rec, handled=False, s=sess: self.on_response(s, rec, handled),
            )
            return
        sess.rpc = self.spawn_pi(
            sess.chat_id,
            lambda rec, s=sess: self.on_event(s, rec),
            lambda rec, handled=False, s=sess: self.on_response(s, rec, handled),
        )

    def session_for(self, session):
        """The session a nudge names, started on first use.

        A live chat session is matched by its pi session id, so a nudge for
        `tg-<chat>` steers the pi process that chat already owns instead of
        starting a second process on the same transcript. Anything else is a
        chat-less session keyed by the id itself.
        """
        with self._sessions_lock:
            for sess in self.sessions.values():
                if sess.session == session:
                    sess.last_used = time.time()
                    return sess
            sess = Session(None, session)
            self.sessions[("session", session)] = sess
            self.start_pi(sess)
            self._evict_locked()
            log("started pi session %s for a nudge" % session)
            return sess

    def _evict_locked(self):
        while len(self.sessions) > MAX_SESSIONS:
            idle = [(s.last_used, chat) for chat, s in self.sessions.items() if not s.busy]
            if not idle:
                return  # never kill a running turn to stay under a cap
            _stamp, chat = min(idle)
            gone = self.sessions.pop(chat)
            if gone.rpc is not None:
                gone.rpc.stop()
            log("evicted idle pi session for chat %s" % (chat,))

    def revive(self):
        """Restart sessions whose pi process died, keeping their id and any
        answer that finished as it went down."""
        for chat, sess in list(self.sessions.items()):
            if sess.alive():
                continue
            with sess.lock:
                text = sess.final_text(interrupted=True)
                had_status = sess.status_id != 0
                sess.busy = False
                sess.reset_message()
                sess.pending = "♻️ pi restarted" if had_status else None
            log("pi session for chat %s exited; restarting it" % (chat,))
            if had_status:
                # Close out the frozen activity line before the new process
                # takes over, so the chat is not left showing a tool call that
                # will never finish.
                self.flush(sess, force=True)
            if text:
                self.tell(sess, text, final=True)
            sess.reset_turn()
            try:
                self.start_pi(sess)
            except Exception as exc:
                log("restart for chat %s failed: %s" % (chat, exc))

    # ---- activity line ----

    def flush(self, sess, force=False):
        """Push the session's activity line, throttled. Telegram rate-limits
        edits and a chat does not need to see every delta. A nudge-only session
        has no chat, so it has no activity line."""
        if sess.chat_id is None:
            return
        if not self.status_ok:
            return
        with sess.lock:
            text = sess.pending
            if not text:
                return
            now = time.time()
            if not force and now - sess.status_at < STATUS_SECS:
                return
            sess.pending = None
            sess.status_at = now
            message_id = sess.status_id
        try:
            new_id = self.gateway.status(sess.chat_id, text, message_id)
        except Exception as exc:
            log("status to chat %s failed: %s" % (sess.chat_id, exc))
            with sess.lock:
                if sess.pending is None:
                    sess.pending = text
            return
        if new_id is None:
            self.status_ok = False
            log("gateway has no status route; activity lines are off")
            with sess.lock:
                sess.status_id = 0
                sess.pending = None
            return
        with sess.lock:
            sess.status_id = new_id

    def status_loop(self):
        while not self._stop.wait(STATUS_SECS):
            for sess in list(self.sessions.values()):
                self.flush(sess)

    def revive_loop(self):
        """Restart dead pi sessions while the link is up.

        When the link is connected the run loop never calls ``drain_once``, so
        its ``revive`` call is skipped. Without this tick a pi process that
        exits would never resume, and messages to that chat would go unanswered.
        """
        while not self._stop.wait(STATUS_SECS):
            if getattr(self.gateway, "link", None) is None:
                continue  # the mailbox loop revives while it is polling
            try:
                self.revive()
            except Exception as exc:
                log("revive failed: %s" % exc)

    # ---- pi events ----

    def on_event(self, sess, record):
        kind = record.get("type")
        if kind == "message_start" and (record.get("message") or {}).get("role") == "assistant":
            with sess.lock:
                sess.reset_message()
        elif kind == "message_update":
            self.on_update(sess, record.get("assistantMessageEvent") or {})
        elif kind == "tool_execution_start":
            self.tool_started(sess, record)
        elif kind == "tool_execution_end":
            self.tool_finished(sess, record)
        elif kind == "message_end":
            self.on_message_end(sess, record.get("message") or {})
        elif kind == "agent_settled":
            self.settled(sess, record)
        elif kind == "compaction_start":
            sess.note("🗜️ compacting context (%s)" % (record.get("reason") or "auto"))
            self.flush(sess)
        elif kind == "compaction_end":
            if record.get("result"):
                sess.note("🗜️ context compacted")
            elif record.get("errorMessage"):
                sess.note("⚠️ compaction failed: " + one_line(record["errorMessage"], 70))
            self.flush(sess, force=True)
        elif kind == "auto_retry_start":
            sess.note("🔁 retrying (%d/%d)" % (record.get("attempt") or 1, record.get("maxAttempts") or 1))
            self.flush(sess, force=True)
        elif kind == "auto_retry_end" and record.get("success") is False:
            sess.note("⚠️ retries exhausted")
            self.flush(sess, force=True)
        elif kind == "session_info_changed":
            log("session name for chat %s is now %r" % (sess.chat_id, record.get("name")))

    def on_update(self, sess, update):
        kind = update.get("type")
        if kind == "text_delta":
            with sess.lock:
                sess.text.append(update.get("delta") or "")
        elif kind == "toolcall_start":
            with sess.lock:
                sess.message_has_tools = True
                sess.text = []
        elif kind == "thinking_start":
            with sess.lock:
                sess.thinking = ""
                sess.pending = sess.render()
            self.flush(sess)
        elif kind == "thinking_delta":
            with sess.lock:
                sess.thinking += update.get("delta") or ""
                sess.pending = sess.render()
            self.flush(sess)
        elif kind == "thinking_end":
            with sess.lock:
                sess.thinking = ""
                sess.pending = sess.render()
            self.flush(sess)

    def on_message_end(self, sess, message):
        if message.get("role") != "assistant":
            return
        reason = message.get("stopReason")
        content = message.get("content") or []
        with sess.lock:
            sess.text = []
            sess.message_has_tools = reason == "toolUse" or (
                isinstance(content, list) and any(b.get("type") == "toolCall" for b in content))
            sess.answer = message_text(message).strip() if reason in ("stop", "length", "aborted") else ""
            sess.answer_notice = {"aborted": "Partial reply — interrupted.",
                                  "length": "Partial reply — model output limit reached."}.get(reason, "")
        if reason == "error":
            self.tell(sess, "⚠️ " + one_line(message.get("errorMessage") or "the model call failed", 300))

    def tool_started(self, sess, record):
        tool_id = record.get("toolCallId") or ""
        name = record.get("toolName") or "tool"
        summary = tool_summary(record.get("args") or {})
        line = "🔧 " + tg.escape(name)
        if summary:
            line += " <code>" + tg.escape(summary) + "</code>"
        with sess.lock:
            sess.message_has_tools = True
            sess.text = []
            sess.answer = None
            sess.tool_count += 1
            sess.tools = (sess.tools + [(tool_id, line)])[-STATUS_LINES:]
            sess.pending = sess.render()
        self.flush(sess)

    def tool_finished(self, sess, record):
        tool_id = record.get("toolCallId") or ""
        name = record.get("toolName") or "tool"
        failed = bool(record.get("isError"))
        took = format_duration((record.get("durationMs") or 0) / 1000.0)
        summary = "%s %s · %s%s" % ("❌" if failed else "✅", tg.escape(name), "Failed" if failed else "Completed", " · " + took if took else "")
        detail = tg.redact(result_text(record.get("result"))).strip()
        # The panel is a preview, not a transcript. Redact before eliding.
        if len(detail) > 300:
            detail = detail[:299] + "…"
        with sess.lock:
            updated = []
            for tid, old in sess.tools:
                if tid == tool_id:
                    command = old.split(" <code>", 1)[1] if " <code>" in old else None
                    line = summary + ("\n<code>" + command if command else "")
                    if detail:
                        line += "\n<pre>" + tg.escape(detail) + "</pre>"
                    updated.append((tid, line))
                else:
                    updated.append((tid, old))
            sess.tools = updated
            sess.pending = sess.render()
        self.flush(sess)

    def settled(self, sess, record):
        aborted = bool(record.get("aborted"))
        with sess.lock:
            sess.busy = False
            sess.thinking = ""
            text = sess.final_text(interrupted=aborted)
            elapsed = time.time() - sess.started if sess.started else 0.0
            tools = sess.tool_count
            had_status = sess.status_id != 0
            if had_status:
                if aborted:
                    sess.pending = "⏹ aborted · %s" % format_duration(elapsed)
                else:
                    sess.pending = "✅ done · %d tool%s · %s" % (
                        tools, "" if tools == 1 else "s", format_duration(elapsed))
                if sess.tools:
                    sess.pending += "\n\n" + sess.tools[-1][1]
            sess.reset_message()
            sess.tool_count = 0
        if had_status:
            self.flush(sess, force=True)
        with sess.lock:
            sess.status_id = 0
            sess.status_at = 0.0
            sess.pending = None
            sess.tools = []
        if text:
            self.tell(sess, text, final=True)

    # ---- pi responses ----

    def on_response(self, sess, record, handled=False):
        """Catch-all for a response nobody claimed. A rejected prompt must not
        leave the chat looking busy forever."""
        if record.get("success"):
            # A prompt an extension consumed started no run, so no
            # `agent_settled` will ever arrive to clear the busy flag.
            if (record.get("command") == "prompt"
                    and (record.get("data") or {}).get("disposition") == "handled"):
                with sess.lock:
                    sess.busy = False
            return
        if handled:
            return
        command = record.get("command") or "command"
        if command == "prompt":
            with sess.lock:
                sess.busy = False
        self.tell(sess, "⚠️ %s: %s" % (command, one_line(record.get("error") or "rejected", 300)))

    def request(self, sess, cmd, handler=None):
        """Send one command with a correlated handler, reporting a send failure
        to the chat instead of only to the log."""
        rpc = sess.rpc
        if rpc is None:
            self.tell(sess, "⚠️ the pi session is not running; try again in a moment")
            return None
        try:
            return rpc.send(cmd, handler)
        except Exception as exc:
            log("pi command %s failed: %s" % (cmd.get("type"), exc))
            if cmd.get("type") == "prompt":
                with sess.lock:
                    sess.busy = False
            self.tell(sess, "⚠️ %s: %s" % (cmd.get("type"), one_line(exc, 200)))
            return None

    # ---- chat commands ----

    def tell(self, sess, text, final=False):
        if sess.chat_id is None:
            # A chat-less session has no reply target; its answer stays in the
            # transcript, which the session id already addresses.
            log("session %s has no chat to answer into" % sess.session)
            return
        plain = isinstance(sess.chat_id, tuple)
        rendered = text if plain else tg.markdown(text)
        parts = chunk_text(rendered, CHUNK_MAX // 4) if plain else tg.chunks(rendered, limit=CHUNK_MAX)
        if final and len(parts) > FINAL_MAX_CHUNKS:
            # Re-split with room for the notice; never slice markup/entities.
            marker = "\n\n…truncated. Ask for a shorter answer or a specific section."
            parts = (chunk_text(rendered, (CHUNK_MAX - len(marker.encode())) // 4) if plain else
                     tg.chunks(rendered, limit=CHUNK_MAX - len(marker.encode())))[:FINAL_MAX_CHUNKS]
            parts[-1] += marker
        for chunk in parts:
            try:
                self.gateway.reply(sess.chat_id, chunk)
            except Exception as exc:
                log("reply to chat %s failed: %s" % (sess.chat_id, exc))
                return

    def feed(self, message):
        """Route one Telegram message into the chat's session, or run it as one
        of the control words a real session understands."""
        chat = message.get("chatId")
        if message.get("channel") == "whitenoise":
            connection, conversation = message.get("connectionId"), message.get("conversationId")
            if not connection or not conversation:
                return
            chat = ("whitenoise", connection, conversation)
        text = (message.get("text") or "").strip()
        files = message.get("files") or []
        if chat is None or (not text and not files):
            return
        sess = self.session(chat if isinstance(chat, tuple) else int(chat))
        if files:
            text = attach_files(self.gateway, text, files)
        word = text.lower()
        if word in INTERRUPT_WORDS:
            self.interrupt(sess)
        elif word in NEW_WORDS:
            self.new_session(sess)
        elif word in ("/help", "/commands"):
            self.tell(sess, HELP_TEXT)
        elif word == "/status":
            self.request(sess, {"type": "get_state"}, self.respond_with(sess, self.show_status))
        elif word == "/history" or word.startswith("/history "):
            self.request(sess, {"type": "get_messages"}, self.respond_with(sess, self.show_history))
        elif word == "/compact":
            self.request(sess, {"type": "compact"}, self.respond_with(sess, self.compacted))
        else:
            self.prompt(sess, text)

    def prompt(self, sess, text, handler=None):
        """While a turn runs a message steers it (delivered after the current
        tool calls); when idle it starts a turn."""
        with sess.lock:
            busy = sess.busy
            if not busy:
                sess.busy = True
                sess.started = time.time()
                sess.reset_message()
                sess.thinking = ""
                sess.tools = []
                sess.tool_count = 0
                sess.status_id = 0
                sess.status_at = 0.0
                sess.pending = None
        cmd = {"type": "steer", "message": text} if busy else {"type": "prompt", "message": text}
        return self.request(sess, cmd, handler)

    def interrupt(self, sess):
        with sess.lock:
            busy = sess.busy
        if not busy:
            self.tell(sess, "Nothing is running.")
            return
        self.request(sess, {"type": "abort"})

    def new_session(self, sess):
        sess.reset_turn()
        self.request(sess, {"type": "new_session"}, self.respond_with(sess, self.started_new))

    def respond_with(self, sess, handler):
        """Bind a per-chat handler to one command's response. Pi answers on a
        shared stdout stream, so the chat has to travel with the request."""
        return lambda record: handler(sess, record)

    def failed(self, sess, record, what):
        """Report a refused command to the chat. A correlated handler answers
        for its own command, so the catch-all leaves `handled` ones alone."""
        if record.get("success"):
            return False
        self.tell(sess, "⚠️ %s: %s" % (what, one_line(record.get("error") or "failed", 300)))
        return True

    def started_new(self, sess, record):
        if self.failed(sess, record, "new session"):
            return
        data = record.get("data") or {}
        if data.get("cancelled"):
            self.tell(sess, "⚠️ new session was cancelled by an extension")
            return
        self.tell(sess, "🆕 new session")

    def show_status(self, sess, record):
        if self.failed(sess, record, "status"):
            return
        self.tell(sess, status_text(record.get("data") or {}))

    def show_history(self, sess, record):
        if self.failed(sess, record, "history"):
            return
        self.tell(sess, history_text((record.get("data") or {}).get("messages")))

    def compacted(self, sess, record):
        if self.failed(sess, record, "compact"):
            return
        data = record.get("data") or {}
        before = data.get("tokensBefore") or 0
        after = data.get("estimatedTokensAfter") or 0
        if before and after:
            self.tell(sess, "🗜️ compacted %s → %s tokens" % (before, after))
        else:
            self.tell(sess, "🗜️ compacted")

    # ---- mailbox ----

    def feed_and_ack(self, message):
        """Feed one message and ack it. A failed feed is not acked, so the
        gateway redelivers it instead of dropping it."""
        message_id = message.get("id")
        try:
            self.feed(message)
        except Exception as exc:
            log("feed failed for %s: %s" % (message_id, exc))
            return
        try:
            self.gateway.ack([message_id])
        except Exception as exc:
            # A failed ack means redelivery, which is safe; never drop the
            # message locally on the strength of an unconfirmed ack.
            log("ack failed for %s: %s" % (message_id, exc))

    def drain_once(self):
        """One mailbox poll. Returns the number of messages fed. The link, when
        connected, pushes work instead."""
        if getattr(self.gateway, "link", None) is not None:
            return 0
        self.revive()
        result = self.gateway.messages(self.wait)
        messages = result.get("messages") or []
        for message in messages:
            self._submit_message(message)
        return len(messages)

    def _submit_message(self, message):
        # A message with an attachment writes on the pool, so one file cannot
        # stall the rest of the queue.
        if message.get("files"):
            self._file_pool.submit(self.feed_and_ack, message)
        else:
            self.feed_and_ack(message)

    # ---- multiplexed link ----

    def _link_target(self):
        """Return (host, port, token) for the link, or None when there is no
        gateway address to reach. A cloud ship goes through the local forwarder;
        the local hull dials GATEWAY_URL directly."""
        base = (os.environ.get("GATEWAY_URL") or "").strip()
        if not base:
            return None
        token = (os.environ.get("PISO_WORKER_TOKEN") or "").strip()
        if (os.environ.get("PISO_EGRESS_UPSTREAM") or "").strip() and token:
            return ("127.0.0.1", int(os.environ.get("PISO_EGRESS_LISTEN_PORT") or "18080"), token)
        parsed = urllib.parse.urlparse(base)
        if not parsed.hostname:
            return None
        port = parsed.port or (443 if parsed.scheme == "https" else 80)
        return (parsed.hostname, port, token)

    def connect_link(self):
        target = self._link_target()
        if target is None:
            return False
        host, port, token = target
        try:
            sock = piso_link.upgrade(host, port, "/api/v1/worker/link", token)
            piso_link.handshake(sock, {
                "worker": self.gateway.worker, "slug": self.gateway.slug,
                "token": token, "version": piso_link.VERSION,
                "channels": list(NUDGE_CHANNELS),
            })
            client = piso_link.LinkClient(
                sock,
                on_work=self.on_link_work,
                on_stream_begin=self.on_link_stream_begin,
                on_stream_data=self.on_link_stream_data,
                on_stream_end=self.on_link_stream_end,
            )
            client.start()
            self._link_client = client
            self.gateway.link = client
            log("link connected to %s:%d" % (host, port))
            return True
        except Exception as exc:
            log("link connect failed: %s" % exc)
            return False

    def link_loop(self):
        while not self._stop.is_set():
            if self.gateway.link is not None and not self.gateway.link.alive():
                log("link disconnected")
                self.gateway.link = None
                self._link_client = None
            if self.gateway.link is None:
                self.connect_link()
            self._stop.wait(2 if self.gateway.link is not None else LINK_RETRY_SECS)

    def on_link_work(self, item):
        item = item or {}
        if item.get("kind") == "nudge":
            self.deliver_nudge({
                "id": item.get("id"), "session": item.get("session"),
                "kind": item.get("command"), "text": item.get("text"),
            })
            return
        files = item.get("files") or []
        for f in files:
            staged = self._staged_files.pop(f.get("id"), None)
            if staged:
                f["path"] = staged
        self._submit_message({
            "id": item.get("id"), "chatId": item.get("chatId"),
            "text": item.get("text"), "files": files,
        })

    def on_link_stream_begin(self, frame):
        self._link_streams[frame.stream] = {"ref": frame.decode() or {}, "buf": bytearray()}

    def on_link_stream_data(self, frame):
        entry = self._link_streams.get(frame.stream)
        if entry is None:
            return
        if len(entry["buf"]) + len(frame.payload) > FILE_MAX:
            entry["over"] = True
            return
        entry["buf"].extend(frame.payload)

    def on_link_stream_end(self, frame):
        entry = self._link_streams.pop(frame.stream, None)
        if entry is None or entry.get("over"):
            return
        ref = entry["ref"]
        name = os.path.basename(ref.get("name") or "file") or "file"
        os.makedirs(INBOX_DIR, exist_ok=True)
        target = os.path.join(INBOX_DIR, uuid.uuid4().hex[:8] + "-" + name)
        try:
            with open(target, "wb") as fh:
                fh.write(bytes(entry["buf"]))
        except OSError as exc:
            log("link file %s could not be saved: %s" % (name, exc))
            return
        self._staged_files[ref.get("id")] = target

    # ---- outbound file outbox ----

    def outbox_loop(self):
        while not self._stop.is_set():
            self.drain_outbox()
            self._stop.wait(1)

    def drain_outbox(self):
        try:
            names = sorted(os.listdir(OUTBOX_DIR))
        except OSError:
            return
        for name in names:
            if not name.endswith(".json"):
                continue
            full = os.path.join(OUTBOX_DIR, name)
            try:
                with open(full) as fh:
                    job = json.load(fh)
            except (OSError, ValueError) as exc:
                log("outbox job %s unreadable: %s" % (name, exc))
                self._outbox_done(full, True)
                continue
            self._outbox_done(full, self.send_outbox_file(job))

    def _outbox_done(self, path, ok):
        if ok:
            try:
                os.remove(path)
            except OSError:
                pass
            self._outbox_attempts.pop(path, None)
            return
        attempts = self._outbox_attempts.get(path, 0) + 1
        self._outbox_attempts[path] = attempts
        if attempts >= 3:
            try:
                os.replace(path, path + ".failed")
            except OSError:
                pass
            log("outbox job %s failed after %d attempts" % (path, attempts))

    def send_outbox_file(self, job):
        path = job.get("path") or ""
        try:
            chat = int(job.get("chatId"))
        except (TypeError, ValueError):
            return True
        if not path or not os.path.exists(path):
            log("outbox file %s is gone" % path)
            return True
        if getattr(self.gateway, "link", None) is not None:
            try:
                with open(path, "rb") as fh:
                    content = fh.read()
                if len(content) > FILE_MAX:
                    log("outbox file %s over %d bytes" % (path, FILE_MAX))
                    return True
                self.gateway.link.send_file({
                    "id": uuid.uuid4().hex, "name": os.path.basename(path),
                    "kind": job.get("kind") or "", "size": len(content), "chatId": chat,
                }, content)
                return True
            except Exception as exc:
                log("link file send failed: %s" % exc)
                return False
        try:
            self.gateway.file(chat, path, job.get("caption") or "", job.get("kind") or "")
            return True
        except Exception as exc:
            log("file send failed: %s" % exc)
            return False

    # ---- session-addressed nudges ----

    def ack_nudge(self, nudge_id):
        try:
            self.gateway.ack_nudges([nudge_id])
        except Exception as exc:
            log("nudge ack failed for %s: %s" % (nudge_id, exc))

    def deliver_nudge(self, item):
        """Feed one nudge into the session it names.

        The ack is what ends a delivery. A prompt is acked when pi answers its
        id, so a write that never reached pi is redelivered instead of lost; an
        abort or a new session has no answer to wait for and is acked on send.
        """
        nudge_id = item.get("id")
        session = (item.get("session") or "").strip()
        kind = (item.get("kind") or "prompt").strip()
        text = (item.get("text") or "").strip()
        if not session or (kind not in ("abort", "new") and not text):
            log("dropping unusable nudge %s" % nudge_id)
            self.ack_nudge(nudge_id)
            return False
        sess = self.session_for(session)
        if kind == "abort":
            self.interrupt(sess)
            self.ack_nudge(nudge_id)
            return True
        if kind == "new":
            self.new_session(sess)
            self.ack_nudge(nudge_id)
            return True
        # "steer" and "prompt" share one path: the session decides, because only
        # it knows whether a turn is running. A steer on an idle session is a
        # prompt, which is the useful reading of both.
        if self.prompt(sess, text, lambda _rec: self.ack_nudge(nudge_id)) is None:
            return False
        return True

    def drain_nudges(self):
        """One nudge poll. Returns the number handed out.

        Restarting a dead session is the mailbox loop's job (`revive`), which
        runs on every poll of this process. Doing it here as well would let two
        threads spawn pi for the same session at once, and a nudge that lands on
        a just-dead session is redelivered by the visibility window anyway.
        """
        if getattr(self.gateway, "link", None) is not None:
            return 0
        result = self.gateway.nudges(self.wait, NUDGE_CHANNELS)
        items = result.get("nudges") or []
        for item in items:
            try:
                self.deliver_nudge(item)
            except Exception as exc:
                log("nudge %s failed: %s" % (item.get("id"), exc))
        return len(items)

    def nudge_loop(self):
        """Serve session-addressed nudges. Deliberately not gated on the
        supervisor lease: a plan completion is not a chat, and a worker that
        serves no bot must still be able to continue its own session."""
        while not self._stop.is_set():
            try:
                self.drain_nudges()
            except Exception as exc:
                log("nudge poll failed: %s" % exc)
                self._stop.wait(RETRY_SECS)

    def run(self):
        # Take the lease once before polling, so the very first mailbox poll is
        # not refused just because the background renewal has not run yet.
        self.lease_once()
        threading.Thread(target=self.lease_loop, daemon=True).start()
        threading.Thread(target=self.status_loop, daemon=True).start()
        threading.Thread(target=self.revive_loop, daemon=True).start()
        threading.Thread(target=self.nudge_loop, daemon=True).start()
        if self.link_enabled:
            threading.Thread(target=self.link_loop, daemon=True).start()
        threading.Thread(target=self.outbox_loop, daemon=True).start()
        while not self._stop.is_set():
            if getattr(self.gateway, "link", None) is not None:
                # Work arrives on the link reader thread; nothing to poll.
                self._stop.wait(1)
                continue
            try:
                self.drain_once()
            except NotSupervisor:
                # The lease moved (or has not landed yet); retry soon, the
                # renewal thread is what actually decides.
                self._set_supervisor(False, "supervisor_taken")
                self._stop.wait(2)
            except Exception as exc:
                log("mailbox poll failed: %s" % exc)
                self._stop.wait(RETRY_SECS)

    def stop(self):
        self._stop.set()
        self._file_pool.shutdown(wait=False)
        for sess in list(self.sessions.values()):
            if sess.rpc is not None:
                sess.rpc.stop()


class WhiteNoiseGateway(Gateway):
    """Separate routes and plaintext replies; no Telegram HTML or live previews."""

    def _request(self, method, path, *args, **kwargs):
        if "/nudges" not in path:
            # The nudge queue is one route for every channel; only the
            # chat-shaped routes have a per-channel twin.
            path = path.replace("/api/v1/worker/", "/api/v1/worker/whitenoise/", 1)
        return super()._request(method, path, *args, **kwargs)

    def reply(self, chat_id, text):
        return self._request("POST", "/api/v1/worker/reply", {
            "worker": self.worker, "connectionId": chat_id[1],
            "conversationId": chat_id[2], "text": text,
            "idempotencyKey": uuid.uuid4().hex,
        })

    def status(self, chat_id, text, message_id=0):
        return None


def default_spawn(chat_id, on_event, on_response):
    """One `pi --mode rpc` process for one chat, resumed by its session id."""
    env = dict(os.environ)
    if chat_id is not None and not isinstance(chat_id, tuple):
        # The agent can send files back with `piso-supervisor-session --file`;
        # the chat id is the only thing it cannot know on its own.
        env["PISO_SUPERVISOR_CHAT_ID"] = str(chat_id)
    return PiRpc(pi_argv(chat_id), on_event, on_response, env=env)


def default_spawn_session(session, on_event, on_response):
    """One `pi --mode rpc` process for a chat-less nudge session, named by its
    pi session id. --session-id resumes that transcript or creates it."""
    return PiRpc(pi_argv(session=session), on_event, on_response)


def send_file_cli(argv):
    """Send one file to the Telegram chat that asked for it.

    Called by the agent inside a turn: the agent does not know its chat id, so
    the supervisor writes it to PISO_SUPERVISOR_CHAT_ID for the pi child. Usage:
    piso-supervisor-session --file <path> [--caption <text>] [--kind video|photo|document].
    """
    path = argv[0] if argv else ""
    caption = ""
    kind = ""
    if "--caption" in argv:
        i = argv.index("--caption")
        caption = argv[i + 1] if i + 1 < len(argv) else ""
    if "--kind" in argv:
        i = argv.index("--kind")
        kind = argv[i + 1] if i + 1 < len(argv) else ""
    chat = os.environ.get("PISO_SUPERVISOR_CHAT_ID", "").strip()
    if not path or not chat:
        log("file send needs a path and PISO_SUPERVISOR_CHAT_ID")
        return 2
    try:
        job = {"id": uuid.uuid4().hex, "path": os.path.abspath(path), "chatId": int(chat),
               "caption": caption, "kind": kind}
        os.makedirs(OUTBOX_DIR, exist_ok=True)
        tmp = os.path.join(OUTBOX_DIR, "." + job["id"] + ".tmp")
        with open(tmp, "w") as fh:
            json.dump(job, fh)
        os.replace(tmp, os.path.join(OUTBOX_DIR, job["id"] + ".json"))
    except (OSError, ValueError) as exc:
        log("file send enqueue failed: %s" % exc)
        return 1
    return 0


def main():
    if len(sys.argv) > 1 and sys.argv[1] == "--file":
        return send_file_cli(sys.argv[2:])
    base = os.environ.get("GATEWAY_URL", "").strip()
    worker = os.environ.get("PISO_WORKER_NAME", "").strip()
    slug = os.environ.get("PISO_WORKER_SLUG", "").strip()
    if not base or not worker or not slug:
        log("GATEWAY_URL/PISO_WORKER_NAME/PISO_WORKER_SLUG must be set")
        return 3
    gateway = (WhiteNoiseGateway if CHANNEL == "whitenoise" else Gateway)(base, worker, slug)
    supervisor = Supervisor(gateway)

    def shutdown(_signum, _frame):
        supervisor.stop()
    signal.signal(signal.SIGTERM, shutdown)
    signal.signal(signal.SIGINT, shutdown)
    supervisor.run()
    return 0


if __name__ == "__main__":
    sys.exit(main())

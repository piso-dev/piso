#!/usr/bin/env python3
# The worker side of the Piso link: one long-lived, multiplexed connection to
# the gateway. It replaces the connection-per-request relay hop and the fixed
# tunnel pool.
#
# The frame format matches gateway/internal/link/frame.go exactly:
#
#   magic(2) | version:type(1) | flags(1) | stream(4) | length(4) | payload
#
# Control frames carry JSON. File bytes travel as STREAM_* frames on a stream
# id, in either direction. Every multi-byte field is big-endian.
from __future__ import print_function

import json
import socket
import struct
import threading
import time

MAGIC = b"PL"
VERSION = 1
HEADER_SIZE = 12
MAX_FRAME = 1 << 20
STREAM_CHUNK = 64 << 10

# Frame types. The low nibble of the version:type byte.
HELLO = 0x1
WELCOME = 0x2
WORK = 0x3
ACK = 0x4
RESULT = 0x5
STREAM_BEGIN = 0x6
STREAM_DATA = 0x7
STREAM_END = 0x8
STREAM_RESET = 0x9
PING = 0xA
PONG = 0xB
GOAWAY = 0xC
ERROR = 0xD

# Flags.
FLAG_FROM_GATEWAY = 1 << 0
FLAG_FINAL = 1 << 1

TYPE_NAMES = {
    HELLO: "HELLO", WELCOME: "WELCOME", WORK: "WORK", ACK: "ACK", RESULT: "RESULT",
    STREAM_BEGIN: "STREAM_BEGIN", STREAM_DATA: "STREAM_DATA", STREAM_END: "STREAM_END",
    STREAM_RESET: "STREAM_RESET", PING: "PING", PONG: "PONG", GOAWAY: "GOAWAY", ERROR: "ERROR",
}


class LinkError(Exception):
    pass


class Frame(object):
    __slots__ = ("type", "flags", "stream", "payload")

    def __init__(self, type_, flags=0, stream=0, payload=b""):
        self.type = type_
        self.flags = flags
        self.stream = stream
        self.payload = payload or b""

    def decode(self):
        if not self.payload:
            return None
        return json.loads(self.payload.decode("utf-8"))

    def __repr__(self):
        return "Frame(%s, flags=%#x, stream=%d, %d bytes)" % (
            TYPE_NAMES.get(self.type, hex(self.type)), self.flags, self.stream, len(self.payload))


def _recv_exact(sock, n):
    buf = b""
    while len(buf) < n:
        chunk = sock.recv(n - len(buf))
        if not chunk:
            raise LinkError("link closed")
        buf += chunk
    return buf


def read_frame(sock):
    head = _recv_exact(sock, HEADER_SIZE)
    if head[:2] != MAGIC:
        raise LinkError("bad magic")
    version = head[2] >> 4
    if version != VERSION:
        raise LinkError("unsupported version %d" % version)
    type_ = head[2] & 0x0F
    flags = head[3]
    stream = struct.unpack(">I", head[4:8])[0]
    length = struct.unpack(">I", head[8:12])[0]
    if length > MAX_FRAME:
        raise LinkError("frame too large: %d" % length)
    payload = _recv_exact(sock, length) if length else b""
    return Frame(type_, flags, stream, payload)


def encode_frame(type_, flags=0, stream=0, payload=b""):
    if len(payload) > MAX_FRAME:
        raise LinkError("frame too large: %d" % len(payload))
    head = MAGIC + bytes([(VERSION << 4) | (type_ & 0x0F), flags & 0xFF]) + \
        struct.pack(">II", stream, len(payload))
    return head + payload


def json_frame(type_, flags=0, stream=0, obj=None):
    return encode_frame(type_, flags, stream, json.dumps(obj).encode("utf-8") if obj is not None else b"")


class LinkClient(object):
    """Hold one link to the gateway and run its read loop.

    Callbacks run on the reader thread:
      on_work(item)         a work item (message, file ref, or nudge)
      on_stream_begin(f)    a file stream started
      on_stream_data(f)     a chunk of a file stream
      on_stream_end(f)      a file stream finished
      on_frame(f)           any frame, after the built-in handling
    Replies and status are sent with send_result(); file bytes with
    open_stream()/send_stream_data()/close_stream().
    """

    def __init__(self, sock, on_work=None, on_stream_begin=None, on_stream_data=None,
                 on_stream_end=None, on_frame=None, idle_ping=20.0):
        self.sock = sock
        self.on_work = on_work or (lambda item: None)
        self.on_stream_begin = on_stream_begin or (lambda f: None)
        self.on_stream_data = on_stream_data or (lambda f: None)
        self.on_stream_end = on_stream_end or (lambda f: None)
        self.on_frame = on_frame or (lambda f: None)
        self.idle_ping = idle_ping
        self._write_lock = threading.Lock()
        self._stop = threading.Event()
        self._reader = None
        self._stream_id = 0
        self._req_lock = threading.Lock()
        self._req_id = 0
        self._pending = {}

    def send(self, frame):
        with self._write_lock:
            self.sock.sendall(encode_frame(frame.type, frame.flags, frame.stream, frame.payload))

    def send_json(self, type_, obj, flags=0, stream=0):
        self.send(Frame(type_, flags, stream, json.dumps(obj).encode("utf-8")))

    def send_result(self, obj, stream=0):
        self.send_json(RESULT, obj, FLAG_FINAL, stream)

    def ack(self, ids):
        self.send_json(ACK, {"ids": list(ids)})

    def request(self, kind, payload=None, timeout=10.0):
        """Send a control request and wait for the gateway's answer. Returns
        the answer object, or raises LinkError on timeout or gateway error."""
        with self._req_lock:
            self._req_id += 1
            rid = str(self._req_id)
            entry = [threading.Event(), None]
            self._pending[rid] = entry
        obj = dict(payload or {})
        obj["kind"] = kind
        obj["id"] = rid
        self.send_json(RESULT, obj, FLAG_FINAL)
        if not entry[0].wait(timeout):
            with self._req_lock:
                self._pending.pop(rid, None)
            raise LinkError("request %s timed out" % kind)
        with self._req_lock:
            answer = self._pending.pop(rid, [None, None])[1]
        if answer is None:
            raise LinkError("request %s closed" % kind)
        if answer.get("error"):
            raise LinkError(str(answer["error"]))
        return answer

    def alive(self):
        return not self._stop.is_set()

    def send_file(self, ref, content):
        """Upload one file: STREAM_BEGIN, DATA chunks, STREAM_END."""
        self._stream_id += 1
        stream = self._stream_id
        self.send_json(STREAM_BEGIN, ref, stream=stream)
        self.send_stream_data(stream, content)
        self.send(Frame(STREAM_END, FLAG_FINAL, stream, b""))

    def open_stream(self, stream, meta=None):
        self.send_json(STREAM_BEGIN, meta or {}, stream=stream)

    def send_stream_data(self, stream, data):
        for off in range(0, len(data), STREAM_CHUNK):
            self.send(Frame(STREAM_DATA, 0, stream, data[off:off + STREAM_CHUNK]))

    def close_stream(self, stream):
        self.send(Frame(STREAM_END, FLAG_FINAL, stream, b""))

    def reset_stream(self, stream, reason=""):
        self.send(Frame(STREAM_RESET, 0, stream, reason.encode("utf-8")))

    def start(self):
        self._reader = threading.Thread(target=self._read_loop, daemon=True)
        self._reader.start()
        self._keep = threading.Thread(target=self._keepalive, daemon=True)
        self._keep.start()

    def _keepalive(self):
        # A ping every idle_ping keeps the gateway's read deadline alive, and
        # its PONG resets this side's read timeout.
        while not self._stop.wait(self.idle_ping):
            try:
                self.send(Frame(PING))
            except OSError:
                break

    def stop(self):
        self._stop.set()
        try:
            self.sock.shutdown(socket.SHUT_RDWR)
        except OSError:
            pass
        try:
            self.sock.close()
        except OSError:
            pass

    def _resolve(self, frame):
        try:
            obj = frame.decode() or {}
        except ValueError:
            return
        rid = obj.get("id")
        with self._req_lock:
            entry = self._pending.get(rid)
        if entry is not None:
            entry[1] = obj
            entry[0].set()

    def _read_loop(self):
        try:
            # A silent peer is a dead link: no frame for three ping windows.
            self.sock.settimeout(max(self.idle_ping * 3, 30))
            while not self._stop.is_set():
                frame = read_frame(self.sock)
                if frame.type == PING:
                    self.send(Frame(PONG, 0, frame.stream, b""))
                elif frame.type == PONG:
                    pass
                elif frame.type == WORK:
                    self.on_work(frame.decode())
                elif frame.type == RESULT:
                    self._resolve(frame)
                elif frame.type == STREAM_BEGIN:
                    self.on_stream_begin(frame)
                elif frame.type == STREAM_DATA:
                    self.on_stream_data(frame)
                elif frame.type == STREAM_END:
                    self.on_stream_end(frame)
                elif frame.type == GOAWAY:
                    break
                self.on_frame(frame)
        except (OSError, LinkError):
            pass
        finally:
            self._stop.set()


def dial(host, port, timeout=10.0):
    """Open a plain TCP link. The caller sends HELLO next."""
    sock = socket.create_connection((host, port), timeout=timeout)
    sock.settimeout(None)
    return sock


def handshake(sock, hello, timeout=10.0):
    """Send HELLO and wait for WELCOME on an open socket."""
    sock.sendall(json_frame(HELLO, obj=hello))
    sock.settimeout(timeout)
    try:
        frame = read_frame(sock)
    except Exception:
        sock.close()
        raise
    if frame.type != WELCOME:
        sock.close()
        raise LinkError("expected WELCOME, got %r" % frame)
    sock.settimeout(None)
    return sock


def upgrade(host, port, path, token="", timeout=10.0):
    """Open a raw link through an HTTP upgrade.

    The forwarder needs an HTTP request head so it can dial, inject the worker
    token and pick relay-vs-direct. After the 101 the same socket carries the
    frames. The token travels in the upgrade request so the gateway's remote
    worker allowlist admits it before the link authenticates again in HELLO.
    """
    sock = dial(host, port, timeout)
    req = "POST %s HTTP/1.1\r\nHost: %s:%d\r\nConnection: Upgrade\r\nUpgrade: piso-link\r\n" % (path, host, port)
    if token:
        req += "Authorization: Bearer %s\r\n" % token
    req += "\r\n"
    sock.sendall(req.encode("ascii"))
    sock.settimeout(timeout)
    head = b""
    try:
        while b"\r\n\r\n" not in head:
            chunk = sock.recv(4096)
            if not chunk:
                raise LinkError("link closed during upgrade")
            head += chunk
    except Exception:
        sock.close()
        raise
    status = head.split(b"\r\n", 1)[0]
    if b" 101 " not in status:
        sock.close()
        raise LinkError("upgrade refused: %s" % status.decode("latin1", "replace"))
    sock.settimeout(None)
    return sock


def connect(host, port, hello, timeout=10.0):
    """Dial, send HELLO, and wait for WELCOME. Returns the socket."""
    return handshake(dial(host, port, timeout), hello, timeout)

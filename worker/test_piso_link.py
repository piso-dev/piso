"""The worker link codec and client. The layout must match
gateway/internal/link/frame.go byte for byte."""
import importlib.util
import pathlib
import socket
import struct
import threading
import time

spec = importlib.util.spec_from_file_location(
    "piso_link", pathlib.Path(__file__).with_name("piso_link.py")
)
link = importlib.util.module_from_spec(spec)
spec.loader.exec_module(link)


def test_header_layout_matches_gateway():
    raw = link.encode_frame(link.WORK, 0x01, 7, b'{"a":1}')
    assert raw[:2] == b"PL", raw[:2]
    assert raw[2] == (link.VERSION << 4) | link.WORK, raw[2]
    assert raw[3] == 0x01, raw[3]
    assert struct.unpack(">I", raw[4:8])[0] == 7
    assert struct.unpack(">I", raw[8:12])[0] == 7
    assert raw[12:] == b'{"a":1}'


def test_frame_round_trip_over_socketpair():
    a, b = socket.socketpair()
    try:
        a.sendall(link.encode_frame(link.WORK, 0x01, 9, b"payload"))
        f = link.read_frame(b)
        assert (f.type, f.flags, f.stream, f.payload) == (link.WORK, 0x01, 9, b"payload")
    finally:
        a.close()
        b.close()


def test_read_frame_rejects_bad_magic():
    a, b = socket.socketpair()
    try:
        a.sendall(b"XX" + b"\x00" * 10)
        try:
            link.read_frame(b)
        except link.LinkError as exc:
            assert "magic" in str(exc)
            return
        raise AssertionError("expected a bad-magic error")
    finally:
        a.close()
        b.close()


def test_link_client_dispatches_work_and_answers_ping():
    a, b = socket.socketpair()
    got = {}
    client = link.LinkClient(b, on_work=lambda item: got.update(item))
    client.start()
    try:
        a.sendall(link.json_frame(link.WORK, obj={"id": "m1", "text": "hi"}))
        a.sendall(link.encode_frame(link.PING, 0, 3, b""))
        deadline = time.time() + 2
        while time.time() < deadline and not got:
            time.sleep(0.01)
        assert got.get("id") == "m1", got
        a.settimeout(2)
        pong = link.read_frame(a)
        assert pong.type == link.PONG and pong.stream == 3, pong
    finally:
        client.stop()
        a.close()
        b.close()


def test_connect_sends_hello_and_waits_for_welcome():
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    port = srv.getsockname()[1]
    srv.listen(1)
    seen = {}

    def server():
        c, _ = srv.accept()
        frame = link.read_frame(c)
        seen["hello"] = frame.decode()
        c.sendall(link.json_frame(link.WELCOME, obj={"ok": True}))
        time.sleep(0.5)
        c.close()

    threading.Thread(target=server, daemon=True).start()
    try:
        sock = link.connect("127.0.0.1", port, {"worker": "w", "token": "t"}, timeout=2)
        assert seen["hello"] == {"worker": "w", "token": "t"}, seen
        sock.close()
    finally:
        srv.close()


def test_upgrade_reads_101_and_completes_handshake():
    srv = socket.socket()
    srv.setsockopt(socket.SOL_SOCKET, socket.SO_REUSEADDR, 1)
    srv.bind(("127.0.0.1", 0))
    port = srv.getsockname()[1]
    srv.listen(1)
    seen = {}

    def server():
        c, _ = srv.accept()
        head = b""
        while b"\r\n\r\n" not in head:
            head += c.recv(4096)
        seen["head"] = head.decode("latin1")
        c.sendall(b"HTTP/1.1 101 Switching Protocols\r\nUpgrade: piso-link\r\n\r\n")
        frame = link.read_frame(c)
        seen["hello"] = frame.decode()
        c.sendall(link.json_frame(link.WELCOME, obj={"ok": True}))
        time.sleep(0.3)
        c.close()

    threading.Thread(target=server, daemon=True).start()
    try:
        sock = link.upgrade("127.0.0.1", port, "/api/v1/worker/link", "tok")
        link.handshake(sock, {"worker": "w"})
        sock.close()
        assert "POST /api/v1/worker/link" in seen["head"], seen["head"]
        assert "Authorization: Bearer tok" in seen["head"], seen["head"]
        assert seen["hello"] == {"worker": "w"}, seen["hello"]
    finally:
        srv.close()


if __name__ == "__main__":
    test_header_layout_matches_gateway()
    test_frame_round_trip_over_socketpair()
    test_read_frame_rejects_bad_magic()
    test_link_client_dispatches_work_and_answers_ping()
    test_connect_sends_hello_and_waits_for_welcome()
    test_upgrade_reads_101_and_completes_handshake()
    print("ok")

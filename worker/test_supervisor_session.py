import importlib.util
import json
import os
import sys
import tempfile
import threading
import time
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path
from unittest.mock import patch
from xml.etree import ElementTree

spec = importlib.util.spec_from_file_location(
    "supervisor_session", Path(__file__).with_name("supervisor-session.py")
)
session = importlib.util.module_from_spec(spec)
spec.loader.exec_module(session)

# A stand-in for `pi --mode rpc`: it echoes every command id on its response the
# way the real thing does, and reports one tool call so the activity line has
# something to show.
FAKE_PI = """#!/usr/bin/env python3
import json, sys

def emit(rec):
    sys.stdout.write(json.dumps(rec) + "\\n")
    sys.stdout.flush()

while True:
    line = sys.stdin.readline()
    if not line:
        break
    try:
        cmd = json.loads(line)
    except ValueError:
        continue
    kind = cmd.get("type")
    cid = cmd.get("id")
    if kind == "prompt":
        emit({"id": cid, "type": "response", "command": "prompt", "success": True,
              "data": {"disposition": "started"}})
        emit({"type": "tool_execution_start", "toolCallId": "t1", "toolName": "bash",
              "args": {"command": "echo hi"}})
        emit({"type": "tool_execution_end", "toolCallId": "t1", "toolName": "bash",
              "result": {"content": [{"type": "text", "text": "hi"}]}, "isError": False})
        emit({"type": "message_update",
              "assistantMessageEvent": {"type": "text_delta", "delta": "echo: " + cmd.get("message", "")}})
        emit({"type": "message_end", "message": {"role": "assistant", "stopReason": "stop",
              "content": [{"type": "text", "text": "echo: " + cmd.get("message", "")}]}})
        emit({"type": "agent_settled"})
    elif kind == "steer":
        emit({"id": cid, "type": "response", "command": "steer", "success": True,
              "data": {"disposition": "queued"}})
        emit({"type": "message_update", "assistantMessageEvent": {"type": "text_delta", "delta": "steered"}})
        emit({"type": "message_end", "message": {"role": "assistant", "stopReason": "stop",
              "content": [{"type": "text", "text": "steered"}]}})
        emit({"type": "agent_settled"})
    elif kind == "get_state":
        emit({"id": cid, "type": "response", "command": "get_state", "success": True,
              "data": {"model": {"id": "fake/model", "provider": "fake"}, "messageCount": 3}})
    elif kind == "new_session":
        emit({"id": cid, "type": "response", "command": "new_session", "success": True,
              "data": {"cancelled": False}})
    else:
        emit({"id": cid, "type": "response", "command": kind, "success": True})
"""


class FakeGateway:
    def __init__(self):
        self.worker = "piso-worker-ship"
        self.slug = "ship"
        self.replies = []
        self.acked = []
        self.leases = 0
        self.statuses = []
        self.status_supported = True
        self._next_status = 100
        self.nudges_pending = []
        self.acked_nudges = []
        self.nudge_polls = []

    def lease(self):
        self.leases += 1
        return {"granted": True}

    def messages(self, wait):
        return {"messages": []}

    def ack(self, ids):
        self.acked.extend(ids)

    def nudges(self, wait, channels=()):
        self.nudge_polls.append((wait, tuple(channels)))
        pending, self.nudges_pending = self.nudges_pending, []
        return {"nudges": pending}

    def ack_nudges(self, ids):
        self.acked_nudges.extend(ids)

    def reply(self, chat_id, text):
        self.replies.append((chat_id, text))

    def status(self, chat_id, text, message_id=0):
        if not self.status_supported:
            return None
        self.statuses.append((chat_id, text, message_id))
        if message_id:
            return message_id
        self._next_status += 1
        return self._next_status


class FakePi:
    """Records commands and lets a test answer one the way pi would."""

    def __init__(self, on_event=None, on_response=None):
        self.on_event = on_event or (lambda _r: None)
        self.on_response = on_response or (lambda _r, _h=False: None)
        self.sent = []
        self.handlers = {}
        self.alive_flag = True
        self.stopped = False

    def send(self, cmd, handler=None):
        command = dict(cmd)
        cid = command.get("id") or "c%d" % (len(self.sent) + 1)
        command["id"] = cid
        self.sent.append(command)
        if handler is not None:
            self.handlers[cid] = handler
        return cid

    def respond(self, cid, command, success=True, data=None, error=None):
        record = {"type": "response", "id": cid, "command": command, "success": success}
        if data is not None:
            record["data"] = data
        if error is not None:
            record["error"] = error
        handler = self.handlers.pop(cid, None)
        if handler is not None:
            handler(record)
        self.on_response(record, handler is not None)

    def alive(self):
        return self.alive_flag

    def stop(self):
        self.stopped = True


def last_sent(sup, chat_id):
    return sup.sessions[chat_id].rpc.sent[-1]


class SupervisorLogicTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        session.STATE_DIR = self.temp.name
        session.STATE_FILE = os.path.join(self.temp.name, "supervisor.json")
        session.STATE_PLAIN = os.path.join(self.temp.name, "supervisor.state")
        self.spawned = []

    def make(self):
        gw = FakeGateway()

        def spawn(chat_id, on_event, on_response):
            self.spawned.append(chat_id)
            return FakePi(on_event, on_response)

        return gw, session.Supervisor(gw, spawn)

    def test_text_deltas_become_one_reply_per_turn(self):
        gw, sup = self.make()
        sup.feed({"chatId": 9, "text": "hi"})
        sup.on_event(sup.sessions[9], {"type": "message_update",
                                       "assistantMessageEvent": {"type": "text_delta", "delta": "Hel"}})
        sup.on_event(sup.sessions[9], {"type": "message_update",
                                       "assistantMessageEvent": {"type": "text_delta", "delta": "lo"}})
        # Nothing is posted until the turn settles.
        self.assertEqual(gw.replies, [])
        sup.on_message_end(sup.sessions[9], {"role": "assistant", "stopReason": "stop", "content": "Hello"})
        sup.on_event(sup.sessions[9], {"type": "agent_settled"})
        self.assertEqual(gw.replies, [(9, "Hello")])
        # The buffer does not leak into the next turn.
        sup.on_event(sup.sessions[9], {"type": "message_update",
                                       "assistantMessageEvent": {"type": "text_delta", "delta": "x"}})
        self.assertEqual(gw.replies, [(9, "Hello")])

    def test_idle_message_is_a_prompt_and_busy_message_steers(self):
        _gw, sup = self.make()
        sup.feed({"chatId": 1, "text": "first"})
        self.assertEqual(last_sent(sup, 1)["type"], "prompt")
        self.assertEqual(last_sent(sup, 1)["message"], "first")
        self.assertTrue(sup.sessions[1].busy)
        sup.feed({"chatId": 1, "text": "second"})
        self.assertEqual(last_sent(sup, 1)["type"], "steer")
        self.assertEqual(last_sent(sup, 1)["message"], "second")

    def test_whitenoise_sessions_are_namespaced_and_plaintext(self):
        gw, sup = self.make()
        chat = ("whitenoise", "connection", "opaque-conversation")
        sup.feed({"id": "wn1", "channel": "whitenoise", "connectionId": chat[1], "conversationId": chat[2], "senderId": "person", "text": "hello"})
        self.assertEqual(last_sent(sup, chat)["message"], "hello")
        sup.tell(sup.sessions[chat], "**plain** <not HTML>")
        self.assertEqual(gw.replies[-1], (chat, "**plain** <not HTML>"))
        self.assertNotEqual(session.session_id(chat), session.session_id(9))
        self.assertNotEqual(session.session_id(chat), session.session_id(("whitenoise", "other", chat[2])))
        self.assertIn("whitenoise-prompt.md", " ".join(session.pi_argv(chat)))

    def test_control_words_drive_the_session(self):
        gw, sup = self.make()
        sup.feed({"chatId": 1, "text": "/stop"})
        self.assertEqual(gw.replies[-1], (1, "Nothing is running."))
        sup.sessions[1].busy = True
        sup.feed({"chatId": 1, "text": "/interrupt"})
        self.assertEqual(last_sent(sup, 1)["type"], "abort")
        self.assertTrue(sup.sessions[1].busy, "an abort must not mark the session idle by itself")
        sup.feed({"chatId": 1, "text": "/new"})
        self.assertEqual(last_sent(sup, 1)["type"], "new_session")

    def test_lease_state_is_written(self):
        _gw, sup = self.make()
        sup._set_supervisor(True)
        self.assertTrue(sup.is_supervisor())
        with open(session.STATE_PLAIN) as fh:
            self.assertEqual(fh.read().strip(), "supervisor")
        sup._set_supervisor(False, "supervisor_taken")
        with open(session.STATE_PLAIN) as fh:
            self.assertEqual(fh.read().strip(), "not-supervisor:supervisor_taken")

    def test_drain_acks_every_message(self):
        gw, sup = self.make()
        gw.messages = lambda wait: {"messages": [
            {"id": "m1", "chatId": 9, "text": "one"},
            {"id": "m2", "chatId": 9, "text": "two"},
        ]}
        count = sup.drain_once()
        self.assertEqual(count, 2)
        self.assertEqual(gw.acked, ["m1", "m2"])
        self.assertEqual(last_sent(sup, 9)["message"], "two")

    # ---- one session per chat ----

    def test_each_chat_gets_its_own_pi_process(self):
        _gw, sup = self.make()
        sup.feed({"chatId": 1, "text": "hello from one"})
        sup.feed({"chatId": 2, "text": "hello from two"})
        self.assertEqual(self.spawned, [1, 2])
        self.assertEqual(last_sent(sup, 1)["message"], "hello from one")
        self.assertEqual(last_sent(sup, 2)["message"], "hello from two")
        # A turn on one chat does not make the other one busy.
        self.assertTrue(sup.sessions[1].busy)
        self.assertTrue(sup.sessions[2].busy)
        sup.on_event(sup.sessions[1], {"type": "agent_settled"})
        self.assertFalse(sup.sessions[1].busy)
        self.assertTrue(sup.sessions[2].busy)

    def test_session_ids_are_stable_and_argv_carries_one(self):
        self.assertEqual(session.session_id(9), "tg-9")
        self.assertEqual(session.session_id(9), session.session_id(9))
        self.assertEqual(session.session_id(-1001), "tg-m1001")
        argv = session.pi_argv(9)
        self.assertIn("--session-id", argv)
        self.assertEqual(argv[argv.index("--session-id") + 1], "tg-9")

    def test_idle_sessions_are_evicted_but_busy_ones_survive(self):
        _gw, sup = self.make()
        old_cap = session.MAX_SESSIONS
        session.MAX_SESSIONS = 2
        self.addCleanup(setattr, session, "MAX_SESSIONS", old_cap)
        sup.feed({"chatId": 1, "text": "a"})
        sup.on_event(sup.sessions[1], {"type": "agent_settled"})  # chat 1 idle
        sup.feed({"chatId": 2, "text": "b"})
        sup.feed({"chatId": 3, "text": "c"})  # chat 1 is the LRU idle one
        self.assertNotIn(1, sup.sessions)
        self.assertIn(2, sup.sessions)
        self.assertIn(3, sup.sessions)

    # ---- correlated commands ----

    def test_rejected_prompt_is_reported_and_clears_busy(self):
        gw, sup = self.make()
        sup.feed({"chatId": 5, "text": "hi"})
        cid = last_sent(sup, 5)["id"]
        sup.sessions[5].rpc.respond(cid, "prompt", success=False, error="cannot prompt while streaming")
        self.assertFalse(sup.sessions[5].busy)
        self.assertEqual(len(gw.replies), 1)
        self.assertIn("⚠️ prompt", gw.replies[0][1])
        self.assertIn("cannot prompt while streaming", gw.replies[0][1])

    def test_handled_disposition_leaves_the_session_idle(self):
        _gw, sup = self.make()
        sup.feed({"chatId": 5, "text": "/some-extension-command"})
        cid = last_sent(sup, 5)["id"]
        sup.sessions[5].rpc.respond(cid, "prompt", data={"disposition": "handled"})
        self.assertFalse(sup.sessions[5].busy)

    def test_model_error_is_reported(self):
        gw, sup = self.make()
        sup.feed({"chatId": 5, "text": "hi"})
        sup.on_event(sup.sessions[5], {"type": "message_end",
                                       "message": {"role": "assistant", "stopReason": "error",
                                                   "errorMessage": "529 overloaded"}})
        self.assertEqual(gw.replies[-1], (5, "⚠️ 529 overloaded"))

    # ---- the activity line ----

    def test_tool_activity_is_one_edited_status_line(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "run it"})
        sess = sup.sessions[7]
        sup.on_event(sess, {"type": "tool_execution_start", "toolCallId": "t1",
                            "toolName": "bash", "args": {"command": "go test ./..."}})
        self.assertEqual(len(gw.statuses), 1)
        chat, text, message_id = gw.statuses[0]
        self.assertEqual(chat, 7)
        self.assertEqual(message_id, 0, "the first line is a new message")
        self.assertIn("bash", text)
        self.assertIn("go test", text)
        sup.on_event(sess, {"type": "tool_execution_end", "toolCallId": "t1",
                            "toolName": "bash", "isError": False, "durationMs": 1200})
        # Completion is throttled, then edits the same message on the next flush.
        self.assertEqual(len(gw.statuses), 1)
        sess.status_at = 0
        sup.flush(sess)
        self.assertEqual(len(gw.statuses), 2)
        self.assertEqual(gw.statuses[1][2], gw._next_status)
        self.assertIn("✅ bash", gw.statuses[1][1])
        self.assertIn("1.2s", gw.statuses[1][1])
        self.assertEqual(sess.status_id, gw._next_status)

    def test_transient_status_failure_is_retried_without_new_message(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "run"})
        sess = sup.sessions[7]
        sup.tool_started(sess, {"toolCallId": "t1", "toolName": "bash", "args": {"command": "ls"}})
        original = gw.status
        def failed(*args):
            raise OSError("temporary outage")
        gw.status = failed
        sess.note("retry me")
        sup.flush(sess, force=True)
        self.assertIsNotNone(sess.pending)
        gw.status = original
        sup.flush(sess, force=True)
        self.assertIsNone(sess.pending)
        self.assertEqual(gw.statuses[-1][2], gw._next_status)

    def test_result_panel_keeps_command_escapes_output_and_redacts(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "run"})
        sess = sup.sessions[7]
        sup.tool_started(sess, {"toolCallId": "t1", "toolName": "bash",
                                "args": {"command": "TOKEN=hidden curl https://example.test " + "x" * 200}})
        self.assertNotIn("hidden", gw.statuses[-1][1])
        self.assertIn("…</code>", gw.statuses[-1][1])
        sup.tool_finished(sess, {"toolCallId": "t1", "toolName": "bash", "isError": True,
                                 "result": {"content": [{"type": "text", "text": "<bad>& PASSWORD=hidden"}]}})
        sess.status_at = 0
        sup.flush(sess)
        panel = gw.statuses[-1][1]
        self.assertIn("Failed", panel)
        self.assertIn("<code>TOKEN=[redacted]", panel)
        self.assertIn("<pre>&lt;bad&gt;&amp; PASSWORD=[redacted]</pre>", panel)
        self.assertNotIn("hidden", panel)

    def test_settle_writes_the_summary_then_starts_a_new_line(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "run it"})
        sess = sup.sessions[7]
        sup.on_event(sess, {"type": "tool_execution_start", "toolCallId": "t1",
                            "toolName": "bash", "args": {"command": "ls"}})
        sup.on_event(sess, {"type": "agent_settled"})
        self.assertTrue(gw.statuses[-1][1].startswith("✅ done"))
        self.assertIn("1 tool ·", gw.statuses[-1][1])
        self.assertEqual(sess.status_id, 0, "the next turn opens a fresh line")

    def test_aborted_turn_says_so(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "run it"})
        sess = sup.sessions[7]
        sup.on_event(sess, {"type": "tool_execution_start", "toolCallId": "t1",
                            "toolName": "bash", "args": {"command": "sleep 100"}})
        sup.on_event(sess, {"type": "agent_settled", "aborted": True})
        self.assertTrue(gw.statuses[-1][1].startswith("⏹ aborted"))

    def test_a_chat_that_only_talks_shows_no_status_line(self):
        gw, sup = self.make()
        sup.feed({"chatId": 7, "text": "hi"})
        sup.on_event(sup.sessions[7], {"type": "message_update",
                                       "assistantMessageEvent": {"type": "text_delta", "delta": "Hello"}})
        sup.on_message_end(sup.sessions[7], {"role": "assistant", "stopReason": "stop", "content": "Hello"})
        sup.on_event(sup.sessions[7], {"type": "agent_settled"})
        self.assertEqual(gw.statuses, [])
        self.assertEqual(gw.replies, [(7, "Hello")])

    def test_old_gateway_switches_activity_lines_off(self):
        gw, sup = self.make()
        gw.status_supported = False
        sup.feed({"chatId": 7, "text": "run it"})
        sess = sup.sessions[7]
        sup.on_event(sess, {"type": "tool_execution_start", "toolCallId": "t1",
                            "toolName": "bash", "args": {"command": "ls"}})
        self.assertFalse(sup.status_ok)
        sup.on_event(sess, {"type": "agent_settled"})
        self.assertEqual(gw.replies, [], "no status line is never an error in the chat")

    # ---- replies ----

    def test_only_the_latest_authoritative_answer_is_sent(self):
        gw, sup = self.make()
        sup.feed({"chatId": 3, "text": "fix it"})
        sess = sup.sessions[3]
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "toolUse", "content": [
            {"type": "text", "text": "Let me check."}, {"type": "toolCall", "id": "t1"}]})
        sup.on_event(sess, {"type": "message_start", "message": {"role": "assistant"}})
        sup.on_update(sess, {"type": "text_delta", "delta": "incorrect draft"})
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "stop", "content": [
            {"type": "thinking", "thinking": "private"}, {"type": "text", "text": "Fixed. Tests passed."}]})
        sup.on_message_end(sess, {"role": "toolResult", "content": "irrelevant"})
        sup.settled(sess, {})
        self.assertEqual(gw.replies, [(3, "Fixed. Tests passed.")])
        sup.feed({"chatId": 3, "text": "next"})
        sup.settled(sess, {})
        self.assertEqual(len(gw.replies), 1, "no answer leaks across turns")

    def test_abort_fallback_is_current_message_only_and_labelled(self):
        gw, sup = self.make()
        sess = sup.session(3)
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "toolUse", "content": "Narration"})
        sup.on_event(sess, {"type": "message_start", "message": {"role": "assistant"}})
        sup.on_update(sess, {"type": "text_delta", "delta": "Partial answer"})
        sup.settled(sess, {"aborted": True})
        self.assertEqual(gw.replies, [(3, "Partial reply — interrupted.\n\nPartial answer")])

    def test_tool_only_error_empty_and_retry_do_not_replay_narration(self):
        for reason in ("toolUse", "error", "stop"):
            with self.subTest(reason=reason):
                gw, sup = self.make()
                sess = sup.session(3)
                sup.on_update(sess, {"type": "text_delta", "delta": "Stale narration"})
                sup.on_message_end(sess, {"role": "assistant", "stopReason": reason, "content": []})
                sup.settled(sess, {"aborted": True})
                self.assertEqual(len(gw.replies), 1 if reason == "error" else 0)
                self.assertFalse(any("Stale" in text for _, text in gw.replies))
        gw, sup = self.make()
        sess = sup.session(3)
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "stop", "content": "Old answer"})
        sup.on_event(sess, {"type": "message_start", "message": {"role": "assistant"}})
        sup.on_update(sess, {"type": "text_delta", "delta": "Failed attempt"})
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "error"})
        sup.on_event(sess, {"type": "message_start", "message": {"role": "assistant"}})
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "stop", "content": "Recovered"})
        sup.settled(sess, {})
        self.assertEqual(gw.replies[-1], (3, "Recovered"))

    def test_stream_only_reply_is_not_a_successful_final_answer(self):
        gw, sup = self.make()
        sess = sup.session(3)
        sup.on_update(sess, {"type": "text_delta", "delta": "Draft"})
        sup.settled(sess, {})
        self.assertEqual(gw.replies, [])

    def test_final_reply_cap_preserves_html_unicode_and_marks_truncation(self):
        gw, sup = self.make()
        sess = sup.session(3)
        text = "**" + "🤖&<>" * 3000 + "**\n```\n" + "x" * 5000 + "\n```"
        for cap in (1, 2, 3):
            with self.subTest(cap=cap), patch.object(session, "FINAL_MAX_CHUNKS", cap):
                gw.replies.clear()
                sup.tell(sess, text, final=True)
                self.assertEqual(len(gw.replies), cap)
                self.assertIn("…truncated", gw.replies[-1][1])
                for _, piece in gw.replies:
                    self.assertLessEqual(len(piece.encode()), session.CHUNK_MAX)
                    ElementTree.fromstring("<root>" + piece + "</root>")
        gw.replies.clear()
        sup.tell(sess, "Short **answer**.", final=True)
        self.assertEqual(gw.replies, [(3, "Short <b>answer</b>.")])
        gw.replies.clear()
        sup.tell(sess, text)  # Explicit /history and control responses are uncapped.
        self.assertGreater(len(gw.replies), session.FINAL_MAX_CHUNKS)
        self.assertNotIn("truncated", gw.replies[-1][1])

    def test_model_output_limit_and_authoritative_abort_are_labelled(self):
        for reason, notice in (("length", "model output limit"), ("aborted", "interrupted")):
            gw, sup = self.make()
            sess = sup.session(3)
            sup.on_message_end(sess, {"role": "assistant", "stopReason": reason, "content": "Partial"})
            sup.settled(sess, {"aborted": reason == "aborted"})
            self.assertIn(notice, gw.replies[-1][1])
            self.assertTrue(gw.replies[-1][1].endswith("Partial"))

    def test_chat_prompt_is_absolute_shipped_and_does_not_replace_other_options(self):
        with patch.dict(os.environ, {"PISO_PI_CMD": "", "PISO_PI_ARGS": "--thinking low"}):
            argv = session.pi_argv(3)
        path = Path(argv[argv.index("--append-system-prompt") + 1])
        self.assertTrue(path.is_absolute())
        self.assertIn("1–4 short sentences", path.read_text())
        self.assertEqual(argv[-2:], ["--thinking", "low"])
        self.assertIn("COPY telegram-prompt.md", Path("worker/Dockerfile").read_text())
        self.assertIn('"telegram-prompt.md"', Path("cli/internal/workerhash/workerhash.go").read_text())
        with patch.dict(os.environ, {"PISO_PI_CMD": "custom --rpc"}):
            self.assertEqual(session.pi_argv(3), ["custom", "--rpc"])

    def test_history_command_renders_the_transcript(self):
        gw, sup = self.make()
        sup.feed({"chatId": 4, "text": "/history"})
        cid = last_sent(sup, 4)["id"]
        self.assertEqual(last_sent(sup, 4)["type"], "get_messages")
        sup.sessions[4].rpc.respond(cid, "get_messages", data={"messages": [
            {"role": "user", "content": "what changed?"},
            {"role": "assistant", "content": [{"type": "text", "text": "two files"}]},
            {"role": "toolResult", "content": [{"type": "text", "text": "ignored"}]},
        ]})
        self.assertEqual(gw.replies[-1], (4, "🧑 what changed?\n\n🤖 two files"))

    def test_status_command_renders_the_model(self):
        gw, sup = self.make()
        sup.feed({"chatId": 4, "text": "/status"})
        cid = last_sent(sup, 4)["id"]
        sup.sessions[4].rpc.respond(cid, "get_state", data={
            "model": {"id": "fake/model", "provider": "fake"},
            "thinkingLevel": "medium", "messageCount": 7, "isStreaming": False,
        })
        text = gw.replies[-1][1]
        self.assertIn("fake/model", text)
        self.assertIn("thinking medium", text)
        self.assertIn("7 messages", text)
        self.assertIn("idle", text)

    def test_failed_control_command_is_reported(self):
        gw, sup = self.make()
        sup.feed({"chatId": 4, "text": "/status"})
        cid = last_sent(sup, 4)["id"]
        sup.sessions[4].rpc.respond(cid, "get_state", success=False, error="session not ready")
        self.assertEqual(gw.replies[-1], (4, "⚠️ status: session not ready"))

    def test_a_dead_session_is_restarted_with_its_own_id(self):
        gw, sup = self.make()
        sup.feed({"chatId": 8, "text": "hi"})
        sup.sessions[8].rpc.alive_flag = False
        sup.sessions[8].rpc.on_event({"type": "message_update",
                                      "assistantMessageEvent": {"type": "text_delta", "delta": "done"}})
        sup.on_message_end(sup.sessions[8], {"role": "assistant", "stopReason": "stop", "content": "done"})
        gw.messages = lambda wait: {"messages": []}
        sup.drain_once()
        self.assertEqual(self.spawned, [8, 8], "the same chat is restarted")
        self.assertEqual(gw.replies, [(8, "done")], "an answer that finished as it died still arrives")

    def test_a_restart_closes_the_frozen_activity_line(self):
        gw, sup = self.make()
        sup.feed({"chatId": 8, "text": "hi"})
        sess = sup.sessions[8]
        sup.tool_started(sess, {"toolCallId": "t9", "toolName": "bash",
                                "args": {"command": "sleep 90"}})
        sup.flush(sess, force=True)
        self.assertEqual(gw.statuses[-1][1], "🔧 bash <code>sleep 90</code>")
        sess.rpc.alive_flag = False
        gw.messages = lambda wait: {"messages": []}
        sup.drain_once()
        self.assertEqual(gw.statuses[-1][1], "♻️ pi restarted",
                         "the dead turn's line is closed out, not left hanging")


class PiRpcTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        self.script = Path(self.temp.name) / "fake_pi.py"
        self.script.write_text(FAKE_PI)

    def spawn(self, on_event):
        return session.PiRpc([sys.executable, str(self.script)], on_event)

    def test_rpc_prompt_streams_text_and_settles(self):
        events = []
        done = threading.Event()

        def on_event(rec):
            events.append(rec)
            if rec.get("type") == "agent_settled":
                done.set()

        rpc = self.spawn(on_event)
        self.addCleanup(rpc.stop)
        rpc.send({"type": "prompt", "message": "hello"})
        self.assertTrue(done.wait(5), "fake pi did not settle")
        deltas = []
        for rec in events:
            if rec.get("type") == "message_update":
                deltas.append(rec["assistantMessageEvent"].get("delta", ""))
        self.assertEqual("".join(deltas), "echo: hello")

    def test_every_command_carries_an_id_and_its_response_is_matched(self):
        rpc = self.spawn(lambda _r: None)
        self.addCleanup(rpc.stop)
        seen = []
        rpc.send({"type": "get_state"}, lambda rec: seen.append(rec))
        deadline = time.time() + 5
        while time.time() < deadline and not seen:
            time.sleep(0.02)
        self.assertEqual(len(seen), 1)
        self.assertEqual(seen[0]["command"], "get_state")
        self.assertTrue(seen[0]["id"].startswith("c"))

    def test_unclaimed_failure_reaches_the_hook(self):
        rpc = self.spawn(lambda _r: None)
        self.addCleanup(rpc.stop)
        failures = []
        rpc.on_response = lambda rec, handled: failures.append((rec.get("command"), handled))
        # `compact` is answered success by the fake; a malformed command is
        # answered with success false by the real pi, so drive the hook directly.
        rpc._dispatch_response({"type": "response", "command": "prompt", "success": False,
                                "error": "nope", "id": "nobody"})
        self.assertEqual(failures, [("prompt", False)])

    def test_handler_runs_before_the_hook_and_is_flagged(self):
        rpc = self.spawn(lambda _r: None)
        self.addCleanup(rpc.stop)
        order = []
        rpc.on_response = lambda rec, handled: order.append(("hook", handled))
        rpc._pending["c9"] = lambda rec: order.append(("handler", rec["success"]))
        rpc._dispatch_response({"type": "response", "id": "c9", "success": True})
        self.assertEqual(order, [("handler", True), ("hook", True)])


class GatewayClientTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        session.STATE_DIR = self.temp.name
        session.STATE_FILE = os.path.join(self.temp.name, "supervisor.json")
        session.STATE_PLAIN = os.path.join(self.temp.name, "supervisor.state")
        self.state = {"messages": [{"id": "m1", "chatId": 9, "text": "hi"}],
                      "replies": [], "acked": [], "statuses": [], "not_supervisor": False}
        state = self.state

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _json(self, code, body):
                raw = json.dumps(body).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", 0))
                body = json.loads(self.rfile.read(length) or b"{}")
                if self.path == "/api/v1/worker/supervisor":
                    self._json(200, {"granted": True})
                elif self.path == "/api/v1/worker/messages/ack":
                    state["acked"].extend(body.get("ids", []))
                    self._json(200, {"ok": True})
                elif self.path == "/api/v1/worker/nudges/ack":
                    state.setdefault("acked_nudges", []).extend(body.get("ids", []))
                    self._json(200, {"ok": True})
                elif self.path == "/api/v1/worker/reply":
                    state["replies"].append((body.get("chatId"), body.get("text")))
                    self._json(200, {"ok": True})
                elif self.path == "/api/v1/worker/status":
                    state["statuses"].append((body.get("chatId"), body.get("text"),
                                              body.get("messageId")))
                    self._json(200, {"ok": True, "messageId": body.get("messageId") or 41})
                else:
                    self._json(404, {"error": "not found"})

            def do_GET(self):
                if self.path.startswith("/api/v1/worker/file"):
                    raw = b"file body"
                    self.send_response(200)
                    self.send_header("Content-Type", "application/octet-stream")
                    self.send_header("Content-Length", str(len(raw)))
                    self.end_headers()
                    self.wfile.write(raw)
                    return
                if self.path.startswith("/api/v1/worker/nudges"):
                    state.setdefault("nudge_polls", []).append(self.path)
                    self._json(200, {"nudges": state.get("nudges", [])})
                    return
                if state["not_supervisor"]:
                    self._json(409, {"error": "not the supervisor"})
                    return
                if self.path.startswith("/api/v1/worker/messages"):
                    pending, state["messages"] = state["messages"], []
                    self._json(200, {"messages": pending})
                else:
                    self._json(404, {"error": "not found"})

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]

    def test_client_round_trip(self):
        gw = session.Gateway(self.base, "w", "s")
        self.assertTrue(gw.lease()["granted"])
        result = gw.messages(1)
        self.assertEqual(result["messages"][0]["id"], "m1")
        gw.ack(["m1"])
        gw.reply(9, "answer")
        self.assertEqual(self.state["acked"], ["m1"])
        self.assertEqual(self.state["replies"], [(9, "answer")])
        # The mailbox is empty on the next poll.
        self.assertEqual(gw.messages(1)["messages"], [])

    def test_status_returns_the_message_id_to_edit_next_time(self):
        gw = session.Gateway(self.base, "w", "s")
        self.assertEqual(gw.status(9, "working"), 41)
        self.assertEqual(gw.status(9, "still working", 41), 41)
        self.assertEqual(self.state["statuses"], [(9, "working", 0), (9, "still working", 41)])

    def test_conflict_raises_not_supervisor(self):
        self.state["not_supervisor"] = True
        gw = session.Gateway(self.base, "w", "s")
        with self.assertRaises(session.NotSupervisor):
            gw.messages(1)

    def test_file_bytes_returns_raw_bytes(self):
        gw = session.Gateway(self.base, "w", "s")
        self.assertEqual(gw.file_bytes("abcd1234abcd1234"), b"file body")

    def test_attach_files_writes_the_fetched_bytes(self):
        session.INBOX_DIR = os.path.join(self.temp.name, "inbox")
        gw = session.Gateway(self.base, "w", "s")
        text = session.attach_files(gw, "cap", [
            {"id": "abcd1234abcd1234", "name": "a.txt", "kind": "document"},
        ])
        written = os.listdir(session.INBOX_DIR)
        self.assertEqual(len(written), 1)
        with open(os.path.join(session.INBOX_DIR, written[0]), "rb") as fh:
            self.assertEqual(fh.read(), b"file body")
        self.assertEqual(text, "cap\n\n[file: %s (document)]" %
                         os.path.join(session.INBOX_DIR, written[0]))

    def test_attach_files_skips_a_missing_id(self):
        session.INBOX_DIR = os.path.join(self.temp.name, "inbox")
        gw = session.Gateway(self.base, "w", "s")
        self.assertEqual(session.attach_files(gw, "cap", [{"name": "a.txt"}]), "cap")


class FileSendTest(unittest.TestCase):
    def test_upload_uses_the_file_send_timeout(self):
        received = {}

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def do_POST(self):
                length = int(self.headers.get("Content-Length", 0))
                received["path"] = self.path
                received["type"] = self.headers.get("Content-Type", "")
                received["body"] = self.rfile.read(length)
                # Longer than the control-request timeout, shorter than the
                # upload timeout: a small-request timeout would abort here.
                time.sleep(0.2)
                raw = json.dumps({"ok": True}).encode()
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

        server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(server.shutdown)
        self.addCleanup(server.server_close)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        base = "http://127.0.0.1:%d" % server.server_address[1]

        with tempfile.NamedTemporaryFile(dir=Path(__file__).parent, delete=False) as fh:
            fh.write(b"video bytes")
            path = fh.name
        self.addCleanup(os.unlink, path)

        with patch.object(session, "FILE_SEND_TIMEOUT", 1.0):
            gw = session.Gateway(base, "w", "s", timeout=0.05)
            result = gw.file(9, path, caption="clip", kind="video")

        self.assertEqual(result, {"ok": True})
        self.assertEqual(received["path"], "/api/v1/worker/file")
        self.assertIn("multipart/form-data", received["type"])
        self.assertIn(b"video bytes", received["body"])
        self.assertIn(b'name="chatId"\r\n\r\n9', received["body"])
        self.assertIn(b'name="kind"\r\n\r\nvideo', received["body"])


class EndToEndTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        session.STATE_DIR = self.temp.name
        session.STATE_FILE = os.path.join(self.temp.name, "supervisor.json")
        session.STATE_PLAIN = os.path.join(self.temp.name, "supervisor.state")
        self.script = Path(self.temp.name) / "fake_pi.py"
        self.script.write_text(FAKE_PI)
        self.state = {"messages": [{"id": "m1", "chatId": 9, "text": "ping"}],
                      "replies": [], "statuses": [], "modes": []}
        state = self.state

        class Handler(BaseHTTPRequestHandler):
            def log_message(self, *a):
                pass

            def _json(self, code, body):
                raw = json.dumps(body).encode()
                self.send_response(code)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(raw)))
                self.end_headers()
                self.wfile.write(raw)

            def do_POST(self):
                length = int(self.headers.get("Content-Length", 0))
                body = json.loads(self.rfile.read(length) or b"{}")
                if self.path == "/api/v1/worker/whitenoise/supervisor":
                    self._json(200, {"granted": True})
                elif self.path == "/api/v1/worker/whitenoise/reply":
                    state["replies"].append(body)
                    self._json(200, {"ok": True})
                elif self.path == "/api/v1/worker/supervisor":
                    self._json(200, {"granted": True})
                elif self.path == "/api/v1/worker/reply":
                    state["replies"].append((body.get("chatId"), body.get("text")))
                    self._json(200, {"ok": True})
                elif self.path == "/api/v1/worker/status":
                    state["modes"].append(body.get("parseMode"))
                    state["statuses"].append((body.get("chatId"), body.get("text")))
                    self._json(200, {"ok": True, "messageId": 7})
                else:
                    self._json(200, {"ok": True})

            def do_GET(self):
                if self.path.startswith("/api/v1/worker/nudges"):
                    # The nudge poll must never consume the chat mailbox.
                    state.setdefault("nudge_polls", []).append(self.path)
                    self._json(200, {"nudges": state.get("nudges", [])})
                    return
                if self.path.startswith("/api/v1/worker/whitenoise/messages"):
                    pending, state["messages"] = state["messages"], []
                    self._json(200, {"messages": pending})
                    return
                pending, state["messages"] = state["messages"], []
                self._json(200, {"messages": pending})

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.addCleanup(self.server.shutdown)
        self.addCleanup(self.server.server_close)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.base = "http://127.0.0.1:%d" % self.server.server_address[1]

    def test_whitenoise_message_reaches_pi_and_reply_returns(self):
        self.state["messages"] = [{"id": "wn1", "channel": "whitenoise", "connectionId": "c1", "conversationId": "opaque-group", "senderId": "person", "text": "ping"}]
        gw = session.WhiteNoiseGateway(self.base, "w", "s")
        sup = session.Supervisor(gw, lambda chat, event, response: session.PiRpc([sys.executable, str(self.script)], event, response), wait=1)
        thread = threading.Thread(target=sup.run, daemon=True)
        thread.start()
        deadline = time.time() + 5
        while time.time() < deadline and not self.state["replies"]:
            time.sleep(0.05)
        sup.stop()
        thread.join(timeout=3)
        self.assertEqual(len(self.state["replies"]), 1)
        reply = self.state["replies"][0]
        self.assertEqual(reply["text"], "echo: ping")
        self.assertEqual(reply["connectionId"], "c1")
        self.assertEqual(reply["conversationId"], "opaque-group")
        self.assertTrue(reply["idempotencyKey"])
        self.assertNotIn("chatId", reply)
        self.assertNotIn("parseMode", reply)
        self.assertEqual(self.state["statuses"], [])

    def test_message_reaches_pi_and_reply_returns(self):
        gw = session.Gateway(self.base, "w", "s")
        sup = session.Supervisor(
            gw,
            lambda chat_id, on_event, on_response: session.PiRpc(
                [sys.executable, str(self.script)], on_event, on_response),
            wait=1,
        )
        thread = threading.Thread(target=sup.run, daemon=True)
        thread.start()
        deadline = time.time() + 5
        while time.time() < deadline and not self.state["replies"]:
            time.sleep(0.05)
        sup.stop()
        thread.join(timeout=3)
        self.assertEqual(self.state["replies"], [(9, "echo: ping")])
        # The tool call the fake pi reported became one activity line.
        self.assertEqual(len(self.state["statuses"]), 2)
        self.assertIn("<code>echo hi</code>", self.state["statuses"][0][1])
        self.assertTrue(self.state["statuses"][1][1].startswith("✅ done"))
        self.assertIn("<pre>hi</pre>", self.state["statuses"][1][1])
        self.assertEqual(self.state["modes"], ["HTML", "HTML"])


class NudgeTest(unittest.TestCase):
    """The session-addressed queue: a gateway event must continue the session
    that produced it, not a chat and not a lease owner."""

    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        session.STATE_DIR = self.temp.name
        session.STATE_FILE = os.path.join(self.temp.name, "supervisor.json")
        session.STATE_PLAIN = os.path.join(self.temp.name, "supervisor.state")
        self.spawned = []
        self.spawned_sessions = []

    def make(self):
        gw = FakeGateway()

        def spawn(chat_id, on_event, on_response):
            self.spawned.append(chat_id)
            return FakePi(on_event, on_response)

        def spawn_session(session_id, on_event, on_response):
            self.spawned_sessions.append(session_id)
            return FakePi(on_event, on_response)

        return gw, session.Supervisor(gw, spawn, spawn_session=spawn_session)

    def test_a_live_chat_session_is_reused_and_steered(self):
        _gw, sup = self.make()
        sup.feed({"chatId": 9, "text": "proposing the plan"})
        self.assertEqual(self.spawned, [9])
        sup.sessions[9].rpc.sent.clear()
        sup.deliver_nudge({"id": "n1", "session": "tg-9", "kind": "prompt", "text": "plan complete"})
        # No second process on the same transcript, and the running turn is
        # steered rather than restarted.
        self.assertEqual(self.spawned, [9])
        self.assertEqual(self.spawned_sessions, [])
        self.assertEqual(sup.sessions[9].rpc.sent[-1]["type"], "steer")
        self.assertEqual(sup.sessions[9].rpc.sent[-1]["message"], "plan complete")

    def test_an_unknown_session_is_spawned_by_its_id(self):
        _gw, sup = self.make()
        sup.deliver_nudge({"id": "n1", "session": "ctl-planner", "text": "plan complete"})
        self.assertEqual(self.spawned_sessions, ["ctl-planner"])
        sess = sup.sessions[("session", "ctl-planner")]
        self.assertIsNone(sess.chat_id)
        self.assertEqual(sess.session, "ctl-planner")
        self.assertEqual(sess.rpc.sent[-1]["type"], "prompt")
        self.assertEqual(sess.rpc.sent[-1]["message"], "plan complete")

    def test_a_nudge_session_never_tries_to_reply(self):
        gw, sup = self.make()
        sup.deliver_nudge({"id": "n1", "session": "ctl-op", "text": "go"})
        sess = sup.sessions[("session", "ctl-op")]
        sup.on_message_end(sess, {"role": "assistant", "stopReason": "stop", "content": "done"})
        sup.on_event(sess, {"type": "agent_settled"})
        self.assertEqual(gw.replies, [])
        self.assertEqual(gw.statuses, [])

    def test_the_ack_follows_pis_answer_not_the_write(self):
        gw, sup = self.make()
        sup.deliver_nudge({"id": "n1", "session": "ctl-op", "text": "go"})
        sess = sup.sessions[("session", "ctl-op")]
        self.assertEqual(gw.acked_nudges, [], "a write is not an acknowledgement")
        sess.rpc.respond(sess.rpc.sent[-1]["id"], "prompt")
        self.assertEqual(gw.acked_nudges, ["n1"])

    def test_a_failed_write_is_left_unacked_for_redelivery(self):
        gw, sup = self.make()
        sup.deliver_nudge({"id": "n1", "session": "ctl-op", "text": "go"})
        sess = sup.sessions[("session", "ctl-op")]

        def dead(_cmd, _handler=None):
            raise BrokenPipeError("pi rpc process has exited")

        sess.rpc.send = dead
        self.assertFalse(sup.deliver_nudge({"id": "n2", "session": "ctl-op", "text": "again"}))
        # Neither n1 (still awaiting pi's answer) nor the failed n2 is acked.
        self.assertEqual(gw.acked_nudges, [])

    def test_abort_and_new_are_sent_and_acked(self):
        gw, sup = self.make()
        sup.deliver_nudge({"id": "n1", "session": "ctl-op", "text": "go"})
        sess = sup.sessions[("session", "ctl-op")]
        sess.busy = True
        sup.deliver_nudge({"id": "n2", "session": "ctl-op", "kind": "abort"})
        self.assertEqual(sess.rpc.sent[-1]["type"], "abort")
        sup.deliver_nudge({"id": "n3", "session": "ctl-op", "kind": "new"})
        self.assertEqual(sess.rpc.sent[-1]["type"], "new_session")
        self.assertEqual(gw.acked_nudges, ["n2", "n3"])

    def test_poll_names_the_channels_this_process_owns(self):
        gw, sup = self.make()
        sup.drain_nudges()
        self.assertEqual(gw.nudge_polls, [(sup.wait, session.NUDGE_CHANNELS)])

    def test_pi_argv_names_a_nudge_session_and_picks_its_prompt(self):
        argv = session.pi_argv(session="ctl-op")
        self.assertEqual(argv[argv.index("--session-id") + 1], "ctl-op")
        self.assertIn("telegram-prompt.md", " ".join(argv))
        known = session.pi_argv(9)
        self.assertEqual(known[known.index("--session-id") + 1], "tg-9")
        wn = session.pi_argv(session="wn-0123abcd")
        self.assertIn("whitenoise-prompt.md", " ".join(wn))

    def test_a_whitenoise_chat_session_is_matched_by_its_nudge_id(self):
        _gw, sup = self.make()
        chat = ("whitenoise", "connection", "conversation")
        sup.feed({"channel": "whitenoise", "connectionId": chat[1], "conversationId": chat[2],
                  "senderId": "person", "text": "hello"})
        sid = session.session_id(chat)
        sup.deliver_nudge({"id": "n1", "session": sid, "text": "plan complete"})
        self.assertEqual(self.spawned_sessions, [])
        self.assertEqual(sup.sessions[chat].rpc.sent[-1]["message"], "plan complete")


class LinkIntegrationTest(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory(dir=Path(__file__).parent)
        self.addCleanup(self.temp.cleanup)
        session.STATE_DIR = self.temp.name
        session.STATE_FILE = os.path.join(self.temp.name, "supervisor.json")
        session.STATE_PLAIN = os.path.join(self.temp.name, "supervisor.state")
        session.INBOX_DIR = os.path.join(self.temp.name, "inbox")

    def make(self):
        gw = FakeGateway()

        def spawn(chat_id, on_event, on_response):
            return FakePi(on_event, on_response)

        return gw, session.Supervisor(gw, spawn)

    def test_ack_routes_over_the_link(self):
        class FakeLink:
            def __init__(self):
                self.ids = []

            def ack(self, ids):
                self.ids.extend(ids)

        gw = session.Gateway("http://127.0.0.1:1", "w", "s")
        gw.link = FakeLink()
        gw.ack(["m1"])
        gw.ack_nudges(["n1"])
        self.assertEqual(gw.link.ids, ["m1", "n1"])

    def test_link_work_feeds_a_message(self):
        _gw, sup = self.make()
        sup.on_link_work({"id": "m1", "kind": "message", "chatId": 9, "text": "hi", "files": []})
        sent = last_sent(sup, 9)
        self.assertEqual(sent["type"], "prompt")
        self.assertEqual(sent["message"], "hi")

    def test_link_stream_stages_a_file(self):
        _gw, sup = self.make()
        link = session.piso_link
        sup.on_link_stream_begin(link.Frame(link.STREAM_BEGIN, 0, 1, b'{"id":"f1","name":"a.txt"}'))
        sup.on_link_stream_data(link.Frame(link.STREAM_DATA, 0, 1, b"hello"))
        sup.on_link_stream_end(link.Frame(link.STREAM_END, 0, 1, b""))
        self.assertIn("f1", sup._staged_files)
        with open(sup._staged_files["f1"], "rb") as fh:
            self.assertEqual(fh.read(), b"hello")

    def test_reply_and_status_route_over_the_link(self):
        class FakeLink:
            def __init__(self):
                self.frames = []
                self.requests = []

            def send_json(self, type_, obj, flags=0, stream=0):
                self.frames.append((type_, obj))

            def request(self, kind, payload=None, timeout=10.0):
                self.requests.append((kind, payload))
                return {"data": {"messageId": 55}}

        gw = session.Gateway("http://127.0.0.1:1", "w", "s")
        gw.link = FakeLink()
        gw.reply(9, "hi")
        self.assertEqual(gw.link.frames[-1][0], session.piso_link.RESULT)
        self.assertEqual(gw.link.frames[-1][1]["kind"], "reply")
        self.assertEqual(gw.status(9, "working"), 55)
        self.assertEqual(gw.link.requests[-1][0], "status")

    def test_link_status_failure_raises_instead_of_looking_unsupported(self):
        # A failing link request is transient. It must raise so flush retries;
        # returning None would look like "this gateway has no status route" and
        # switch activity lines off for the life of the process.
        class FailingLink:
            def request(self, kind, payload=None, timeout=10.0):
                raise session.piso_link.LinkError("temporary outage")

        gw = session.Gateway("http://127.0.0.1:1", "w", "s")
        gw.link = FailingLink()
        with self.assertRaises(session.piso_link.LinkError):
            gw.status(9, "working")

    def test_link_status_transient_failure_keeps_activity_lines_on(self):
        class FlakyLink:
            def __init__(self):
                self.calls = 0

            def request(self, kind, payload=None, timeout=10.0):
                self.calls += 1
                if self.calls == 1:
                    raise session.piso_link.LinkError("temporary outage")
                return {"data": {"messageId": 55}}

        link = FlakyLink()
        gw = session.Gateway("http://127.0.0.1:1", "w", "s")
        gw.link = link
        sup = session.Supervisor(gw, lambda chat_id, on_event, on_response: FakePi(on_event, on_response))
        sup.feed({"chatId": 7, "text": "run"})
        sess = sup.sessions[7]
        sup.tool_started(sess, {"toolCallId": "t1", "toolName": "bash", "args": {"command": "ls"}})
        # The first flush fails transiently: the pending line is restored and
        # activity lines stay on, so the next tick retries.
        self.assertTrue(sup.status_ok)
        self.assertIsNotNone(sess.pending)
        sup.flush(sess, force=True)
        self.assertTrue(sup.status_ok)
        self.assertIsNone(sess.pending)
        self.assertEqual(sess.status_id, 55)

    def test_send_file_cli_writes_an_outbox_job(self):
        session.OUTBOX_DIR = os.path.join(self.temp.name, "outbox")
        path = os.path.join(self.temp.name, "report.txt")
        with open(path, "w") as fh:
            fh.write("data")
        os.environ["PISO_SUPERVISOR_CHAT_ID"] = "9"
        self.addCleanup(os.environ.pop, "PISO_SUPERVISOR_CHAT_ID", None)
        self.assertEqual(session.send_file_cli([path, "--caption", "cap", "--kind", "document"]), 0)
        names = [n for n in os.listdir(session.OUTBOX_DIR) if n.endswith(".json")]
        self.assertEqual(len(names), 1)
        with open(os.path.join(session.OUTBOX_DIR, names[0])) as fh:
            job = json.load(fh)
        self.assertEqual(job["path"], os.path.abspath(path))
        self.assertEqual(job["chatId"], 9)
        self.assertEqual(job["caption"], "cap")

    def test_outbox_file_streams_over_the_link(self):
        _gw, sup = self.make()

        class FakeLink:
            def __init__(self):
                self.sent = []

            def send_file(self, ref, content):
                self.sent.append((ref, content))

        sup.gateway.link = FakeLink()
        path = os.path.join(self.temp.name, "clip.mp4")
        with open(path, "wb") as fh:
            fh.write(b"video")
        self.assertTrue(sup.send_outbox_file({"path": path, "chatId": 9, "kind": "video"}))
        ref, content = sup.gateway.link.sent[-1]
        self.assertEqual(ref["chatId"], 9)
        self.assertEqual(ref["kind"], "video")
        self.assertEqual(content, b"video")


class LinkEnableTest(unittest.TestCase):
    """One link per worker: only the telegram supervisor may hold it."""

    def test_only_telegram_holds_the_link(self):
        old = os.environ.get("PISO_WORKER_LINK")
        os.environ["PISO_WORKER_LINK"] = "1"
        self.addCleanup(
            lambda: os.environ.pop("PISO_WORKER_LINK", None) if old is None else os.environ.__setitem__("PISO_WORKER_LINK", old)
        )
        old_channel = session.CHANNEL
        self.addCleanup(lambda: setattr(session, "CHANNEL", old_channel))

        session.CHANNEL = "telegram"
        self.assertTrue(session.Supervisor(FakeGateway()).link_enabled)
        session.CHANNEL = "whitenoise"
        self.assertFalse(session.Supervisor(FakeGateway()).link_enabled)


if __name__ == "__main__":
    unittest.main()

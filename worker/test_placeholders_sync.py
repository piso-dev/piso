"""The ship's only writer for /etc/piso/placeholders.env.

A cloud ship has no gateway on its host, so the header-only copy the CLI wrote
at launch is all that ever exists unless this loop pulls the rendered env. The
tests below pin the three ways that can go wrong: writing a stale or partial
file, erasing a good env because the gateway was down, and failing to notice a
gateway too old to serve the endpoint.
"""
import importlib.util
import json
import os
from pathlib import Path
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from unittest.mock import patch

WORKER = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location('placeholders_sync', WORKER / 'placeholders-sync.py')
sync = importlib.util.module_from_spec(spec)
spec.loader.exec_module(sync)

BODY = '# piso placeholders only — never real secrets.\nTEA_TOKEN=piso_git_one\nPISO_GIT_CONNECTIONS=W10=\n'


class PlaceholdersSyncTests(unittest.TestCase):
    def setUp(self):
        self.requests = []
        self.state = {'status': 200, 'body': {'env': BODY}}
        requests, state = self.requests, self.state

        class Handler(BaseHTTPRequestHandler):
            def do_GET(self):
                requests.append((self.command, self.path, self.headers.get('Authorization')))
                if state['status'] != 200:
                    self.send_response(state['status'])
                    self.send_header('Content-Length', '0')
                    self.end_headers()
                    return
                payload = json.dumps(state['body']).encode()
                self.send_response(200)
                self.send_header('Content-Length', str(len(payload)))
                self.end_headers()
                self.wfile.write(payload)

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(('127.0.0.1', 0), Handler)
        threading.Thread(target=self.server.serve_forever, daemon=True).start()
        self.addCleanup(self.server.server_close)
        self.addCleanup(self.server.shutdown)
        self.tmp = tempfile.TemporaryDirectory(dir=WORKER)
        self.addCleanup(self.tmp.cleanup)
        self.target = Path(self.tmp.name) / 'placeholders.env'
        self.env = dict(os.environ, GATEWAY_URL='https://gateway.example.test/gw/assignment/',
                        PISO_EGRESS_UPSTREAM='https://gateway.example.test/gw/assignment',
                        PISO_WORKER_TOKEN='test-worker-token', PISO_WORKER_NAME='worker-1',
                        PISO_EGRESS_LISTEN_PORT=str(self.server.server_port),
                        PISO_PLACEHOLDERS_ENV=str(self.target),
                        HTTP_PROXY='http://127.0.0.1:1', HTTPS_PROXY='http://127.0.0.1:1',
                        http_proxy='http://127.0.0.1:1', https_proxy='http://127.0.0.1:1',
                        ALL_PROXY='http://127.0.0.1:1', all_proxy='http://127.0.0.1:1',
                        NO_PROXY='', no_proxy='')

    def sync_once(self, **overrides):
        with patch.dict(os.environ, dict(self.env, **overrides), clear=True):
            return sync.sync_once()

    def test_writes_the_gateway_env_and_only_on_change(self):
        # The local hop carries no TLS: reaching for a CA bundle here would mean
        # the request went out through the egress proxy instead of the forwarder.
        with patch.object(sync, 'ssl_context', side_effect=AssertionError('local hop needs no TLS')):
            self.assertEqual(self.sync_once(), 0)
        self.assertEqual(self.requests[-1],
                         ('GET', '/api/v1/worker/placeholders?worker=worker-1', 'Bearer test-worker-token'))
        self.assertEqual(self.target.read_text(), BODY)
        self.assertEqual(os.stat(self.target).st_mode & 0o777, 0o600)
        # Identical bytes are left alone: rename-per-minute would churn the
        # volume and, worse, swap the inode under a reader for no reason.
        inode = os.stat(self.target).st_ino
        self.assertEqual(self.sync_once(), 0)
        self.assertEqual(os.stat(self.target).st_ino, inode)
        # A real change is written, including a revocation, which renders as an
        # env with no keys in it at all.
        self.state['body'] = {'env': '# piso placeholders only — never real secrets.\n'}
        self.assertEqual(self.sync_once(), 0)
        self.assertEqual(self.target.read_text(), self.state['body']['env'])

    def test_failures_leave_the_last_good_env_alone(self):
        self.assertEqual(self.sync_once(), 0)
        for status in (500, 404):
            self.state['status'] = status
            self.assertEqual(self.sync_once(), 1, 'HTTP %d must not be a success' % status)
            self.assertEqual(self.target.read_text(), BODY)
        self.state['status'] = 200
        # A body with no env field is a gateway that did not answer, not an
        # instruction to empty the file.
        self.state['body'] = {'error': 'nope'}
        self.assertEqual(self.sync_once(), 1)
        self.assertEqual(self.target.read_text(), BODY)

    def test_unconfigured_gateway_is_a_config_error(self):
        self.assertEqual(self.sync_once(GATEWAY_URL=''), 3)
        self.assertFalse(self.target.exists())
        # A missing file is not a crash: the first successful fetch creates it.
        with patch.dict(os.environ, self.env, clear=True):
            os.remove(self.target) if self.target.exists() else None
            self.assertEqual(sync.sync_once(), 0)
        self.assertTrue(self.target.exists())

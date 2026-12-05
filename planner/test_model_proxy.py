import importlib.util
import json
import os
from pathlib import Path
import threading
import unittest
from unittest.mock import patch
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


path = Path(__file__).parents[1] / "charts/shturval-alert-wall/files/model_proxy.py"
spec = importlib.util.spec_from_file_location("model_proxy", path)
proxy = importlib.util.module_from_spec(spec)
spec.loader.exec_module(proxy)


class ProxyTests(unittest.TestCase):
    def test_authentication_and_upstream_status(self):
        requests = []

        class FakeMLflow(BaseHTTPRequestHandler):
            def do_POST(self):
                payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                requests.append((self.headers["Authorization"], self.path, payload["max_tokens"]))
                self.send_response(429)
                self.send_header("Retry-After", "3")
                self.end_headers()

            def log_message(self, *_):
                pass

        with ThreadingHTTPServer(("127.0.0.1", 0), FakeMLflow) as upstream, ThreadingHTTPServer(
            ("127.0.0.1", 0), proxy.Handler
        ) as server, patch.dict(os.environ, {"PROXY_BEARER_TOKEN": "wall", "MLFLOW_BASIC_AUTH": "scoped"}), patch.object(
            proxy, "UPSTREAM", f"http://127.0.0.1:{upstream.server_port}/gateway/mlflow/v1/chat/completions"
        ):
            for listener in (upstream, server):
                threading.Thread(target=listener.serve_forever, daemon=True).start()
                self.addCleanup(listener.shutdown)
            for token, model, options, expected in (
                ("bad", proxy.MODEL, {}, 401), ("wall", "other", {}, 400),
                ("wall", proxy.MODEL, {"max_tokens": 900}, 429),
                ("wall", proxy.MODEL, {"max_tokens": 1400, "response_format": {"type": "json_object"}}, 429),
            ):
                conn = HTTPConnection("127.0.0.1", server.server_port, timeout=2)
                try:
                    conn.request("POST", "/v1/chat/completions", json.dumps({"model": model, **options}),
                                 {"Authorization": f"Bearer {token}"})
                    response = conn.getresponse()
                    self.assertEqual(response.status, expected)
                    if expected == 429:
                        self.assertEqual(response.headers["Retry-After"], "3")
                    response.read()
                finally:
                    conn.close()
            self.assertEqual(requests, [
                ("Basic scoped", "/gateway/mlflow/v1/chat/completions", 900),
                ("Basic scoped", "/gateway/mlflow/v1/chat/completions", 2400),
            ])

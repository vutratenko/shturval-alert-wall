import hmac
import json
import os
import urllib.error
import urllib.request
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer


MODEL = "shturval-alert-wall-ernie-free"
UPSTREAM = "http://mlflow.mlflow.svc:5000/gateway/mlflow/v1/chat/completions"
MAX_BYTES = 256 * 1024
MIN_JSON_TOKENS = 2400


class NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):
        return None


class Handler(BaseHTTPRequestHandler):
    def setup(self):
        self.request.settimeout(16)
        super().setup()

    def log_message(self, *_):
        pass

    def reply(self, status, body=b"", retry_after=None):
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        if retry_after and retry_after.isascii() and retry_after.isdigit():
            self.send_header("Retry-After", retry_after)
        self.end_headers()
        if body:
            self.wfile.write(body)

    def do_GET(self):
        self.reply(204 if self.path == "/healthz" else 404)

    def do_POST(self):
        if self.path != "/v1/chat/completions":
            self.reply(404)
            return
        token = self.headers.get("Authorization", "").encode()
        if not hmac.compare_digest(token, ("Bearer " + os.environ["PROXY_BEARER_TOKEN"]).encode()):
            self.reply(401)
            return
        try:
            length = int(self.headers.get("Content-Length", "0"))
            if not 0 < length <= MAX_BYTES:
                self.reply(413)
                return
            body = self.rfile.read(length)
            payload = json.loads(body)
            if not isinstance(payload, dict) or payload.get("model") != MODEL or payload.get("stream"):
                self.reply(400)
                return
            response_format = payload.get("response_format")
            max_tokens = payload.get("max_tokens")
            if (isinstance(response_format, dict) and response_format.get("type") == "json_object"
                    and type(max_tokens) is int and 0 < max_tokens < MIN_JSON_TOKENS):
                # Reasoning tokens count against the budget for the final JSON.
                payload["max_tokens"] = MIN_JSON_TOKENS
                body = json.dumps(payload).encode()
        except (ValueError, UnicodeError):
            self.reply(400)
            return
        request = urllib.request.Request(UPSTREAM, body, {
            "Authorization": "Basic " + os.environ["MLFLOW_BASIC_AUTH"],
            "Content-Type": "application/json",
        })
        try:
            with urllib.request.build_opener(NoRedirect()).open(request, timeout=14) as upstream:
                result = upstream.read(MAX_BYTES + 1)
                status = upstream.status
        except urllib.error.HTTPError as error:
            with error:
                self.reply(error.code if 400 <= error.code < 600 else 502, retry_after=error.headers.get("Retry-After"))
            return
        except (OSError, urllib.error.URLError):
            self.reply(502)
            return
        if len(result) > MAX_BYTES:
            self.reply(502)
            return
        self.reply(status, result)


if __name__ == "__main__":
    for credential in ("PROXY_BEARER_TOKEN", "MLFLOW_BASIC_AUTH"):
        if not os.environ.get(credential):
            raise SystemExit(f"missing {credential}")
    ThreadingHTTPServer(("0.0.0.0", 8080), Handler).serve_forever()

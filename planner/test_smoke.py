"""Exercise the pinned Ouroboros adapter against an in-process model gateway."""
import json
import os
import threading
from http.client import HTTPConnection
from http.server import BaseHTTPRequestHandler, HTTPServer
from server import Handler


class ModelGateway(BaseHTTPRequestHandler):
    def do_POST(self):
        assert self.path == "/v1/chat/completions"
        request = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        assert request["model"] == "test"
        assert "evidence-1" in request["messages"][-1]["content"]
        report = {"summary": "Test diagnosis", "findings": [], "limitations": []}
        body = json.dumps({
            "id": "test", "object": "chat.completion", "created": 1, "model": "test",
            "choices": [{"index": 0, "finish_reason": "stop",
                         "message": {"role": "assistant", "content": json.dumps(report)}}],
            "usage": {"prompt_tokens": 10, "completion_tokens": 10, "total_tokens": 20},
        }).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)


if __name__ == "__main__":
    with (
        HTTPServer(("127.0.0.1", 0), ModelGateway) as gateway,
        HTTPServer(("127.0.0.1", 0), Handler) as planner,
    ):
        os.environ.update({
            "MODEL_GATEWAY_URL": f"http://127.0.0.1:{gateway.server_port}/v1",
            "MODEL_GATEWAY_TOKEN": "test-token",
            "MODEL_GATEWAY_MODEL": "openai/test",
            "PLANNER_TOKEN": "test-wall-token",
        })
        threads = [threading.Thread(target=service.serve_forever) for service in (gateway, planner)]
        for thread in threads:
            thread.start()
        try:
            client = HTTPConnection("127.0.0.1", planner.server_port, timeout=42)
            body = json.dumps([{"id": "evidence-1", "kind": "alert", "title": "test", "detail": ""}])
            client.request("POST", "/analyze", body)
            response = client.getresponse()
            assert response.status == 401
            response.read()
            client.request("POST", "/analyze", body, {"Authorization": "Bearer test-wall-token"})
            response = client.getresponse()
            assert response.status == 200
            assert json.loads(response.read())["summary"] == "Test diagnosis"
            client.close()
        finally:
            planner.shutdown()
            gateway.shutdown()
            for thread in threads:
                thread.join()

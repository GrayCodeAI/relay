"""Tests against a stub gateway — no provider credentials needed."""

import json
import sys
from pathlib import Path
from http.server import BaseHTTPRequestHandler, HTTPServer
import threading

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from relay_sdk import Relay, RelayError


class Stub(BaseHTTPRequestHandler):
    last = None

    def _send(self, status, payload):
        body = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

    def do_GET(self):
        if self.path == "/ready":
            return self._send(200, {"status": "ready"})
        if self.path.startswith("/v1/models"):
            return self._send(200, {"object": "list", "data": [{"id": "gpt-x", "object": "model", "owned_by": "openai"}]})
        return self._send(404, {"error": {"message": "not found", "type": "not_found"}})

    def do_POST(self):
        if not self.path.startswith("/v1/chat/completions"):
            return self._send(404, {"error": {"message": "not found", "type": "not_found"}})
        length = int(self.headers.get("Content-Length", "0"))
        Stub.last = json.loads(self.rfile.read(length))
        if Stub.last.get("stream"):
            self.send_response(200)
            self.send_header("Content-Type", "text/event-stream")
            self.end_headers()
            for delta in ("he", "llo"):
                chunk = {"choices": [{"index": 0, "delta": {"content": delta}}]}
                self.wfile.write(f"data: {json.dumps(chunk)}\n\n".encode())
            self.wfile.write(b"data: [DONE]\n\n")
            return
        return self._send(200, {
            "id": "chatcmpl-1", "object": "chat.completion", "created": 1, "model": "gpt-x",
            "choices": [{"index": 0, "message": {"role": "assistant", "content": "hello"}, "finish_reason": "stop"}],
            "usage": {"prompt_tokens": 3, "completion_tokens": 2, "total_tokens": 5},
        })

    def log_message(self, *args):
        pass


def _server():
    srv = HTTPServer(("127.0.0.1", 0), Stub)
    threading.Thread(target=srv.serve_forever, daemon=True).start()
    return srv, f"http://127.0.0.1:{srv.server_port}"


def test_chat_and_models():
    srv, base = _server()
    try:
        r = Relay(base)
        assert r.ready() is True
        models = r.list_models()
        assert models[0]["id"] == "gpt-x"
        resp = r.chat("gpt-x", [{"role": "user", "content": "hi"}], temperature=0.5, max_tokens=42)
        assert resp.content == "hello"
        assert resp.model == "gpt-x"
        assert resp.finish_reason == "stop"
        assert resp.usage["total_tokens"] == 5
        assert Stub.last["model"] == "gpt-x"
        assert Stub.last["temperature"] == 0.5
        assert Stub.last["max_tokens"] == 42
    finally:
        srv.shutdown()


def test_chat_stream():
    srv, base = _server()
    try:
        assert "".join(Relay(base).chat_stream("gpt-x", [{"role": "user", "content": "hi"}])) == "hello"
    finally:
        srv.shutdown()


def test_error_raises():
    srv, base = _server()
    try:
        # Unknown path hits the stub's 404 branch; ready() swallows it, chat() must raise.
        try:
            Relay(base + "/nope").chat("gpt-x", [{"role": "user", "content": "hi"}])
            assert False, "expected RelayError"
        except RelayError as exc:
            assert exc.status == 404
        assert Relay(base + "/nope").ready() is False
    finally:
        srv.shutdown()

def test_embeddings_and_api_key_headers():
    """embeddings() posts /v1/embeddings and api_key becomes a bearer header."""
    class EmbeddingStub(Stub):
        seen_headers = None

        def do_POST(self):
            if self.path == "/v1/embeddings":
                EmbeddingStub.seen_headers = dict(self.headers)
                return self._send(200, {
                    "object": "list", "model": "embed-x",
                    "data": [{"object": "embedding", "index": 0, "embedding": [0.1, 0.2]}],
                    "usage": {"prompt_tokens": 1, "total_tokens": 1},
                })
            return super().do_POST()

    from http.server import HTTPServer
    import threading

    server = HTTPServer(("127.0.0.1", 0), EmbeddingStub)
    thread = threading.Thread(target=server.serve_forever, daemon=True)
    thread.start()
    try:
        client = Relay(f"http://127.0.0.1:{server.server_port}", api_key="k-1")
        out = client.embeddings("embed-x", ["hello"])
        assert out["model"] == "embed-x"
        assert out["data"][0]["embedding"] == [0.1, 0.2]
        assert EmbeddingStub.seen_headers["Authorization"] == "Bearer k-1"
    finally:
        server.shutdown()

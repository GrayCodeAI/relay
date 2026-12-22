"""Streaming behavior shared with the TypeScript client.

The cases live in sdk/testdata/stream_cases.json; both clients must agree on
every one of them.
"""

import json
import socket
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer
from pathlib import Path

import pytest

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from relay_sdk import Relay, RelayConnectionError, RelayError, RelayStreamError

CASES = json.loads((Path(__file__).resolve().parents[2] / "testdata" / "stream_cases.json").read_text(encoding="utf-8"))
MESSAGES = [{"role": "user", "content": "hi"}]


class Gateway:
    """Serves one scripted response and records what it was asked."""

    def __init__(self, status=200, body=b"", piece=0, hang=False):
        gateway = self
        self.headers, self.payload = {}, {}
        self.disconnected = threading.Event()
        self.release = threading.Event()

        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                gateway.headers = dict(self.headers)
                gateway.payload = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                self.send_response(status)
                self.end_headers()
                size = piece or max(len(body), 1)
                for at in range(0, len(body), size):
                    self.wfile.write(body[at : at + size])
                    self.wfile.flush()
                if hang:
                    self.connection.settimeout(0.05)
                    while not gateway.release.is_set():
                        try:
                            if self.connection.recv(1) == b"":
                                gateway.disconnected.set()
                                return
                        except socket.timeout:
                            pass
                        except OSError:
                            gateway.disconnected.set()
                            return

            def log_message(self, *args):
                pass

        self.server = ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.url = f"http://127.0.0.1:{self.server.server_port}"

    def __enter__(self):
        threading.Thread(target=self.server.serve_forever, args=(0.01,), daemon=True).start()
        return self

    def __exit__(self, *exc):
        self.release.set()
        self.server.shutdown()
        self.server.server_close()


@pytest.mark.parametrize("piece", [0, 1, 7])
@pytest.mark.parametrize("case", CASES, ids=lambda c: c["name"])
def test_shared_cases(case, piece):
    with Gateway(case.get("status", 200), case["body"].encode(), piece) as gateway:
        text, last, error = "", None, None
        try:
            for last in Relay(gateway.url, api_key="k-1").chat_stream_events("m", MESSAGES):
                text += last.text
        except RelayError as exc:
            error = exc
        assert gateway.headers["Authorization"] == "Bearer k-1"
    assert text == case["text"]
    if "error" not in case:
        assert error is None
        assert last.type == "done"
        assert last.response.content == case["text"]
        assert last.response.finish_reason == case["finish"]
        assert last.response.model == case["model"]
        assert last.response.usage == case["usage"]
        assert last.response.tool_calls == case.get("tool_calls", [])
        return
    want = case["error"]
    assert error is not None, "the failure was reported as a complete answer"
    assert want["message"] in error.message
    assert error.code == want["code"]
    if want["kind"] == "stream":
        assert isinstance(error, RelayStreamError)
        assert error.partial == case["text"]
    else:
        assert type(error) is RelayError
        assert error.status == case["status"]


@pytest.mark.parametrize("case", [c for c in CASES if "error" in c], ids=lambda c: c["name"])
def test_text_helper_raises_too(case):
    with Gateway(case.get("status", 200), case["body"].encode()) as gateway:
        with pytest.raises(RelayError):
            list(Relay(gateway.url).chat_stream("m", MESSAGES))
        assert "Authorization" not in gateway.headers


def test_options_reach_the_gateway():
    with Gateway(body=b"data: [DONE]\n\n") as gateway:
        list(Relay(gateway.url).chat_stream("m", MESSAGES, temperature=0.0, tool_choice="required", reasoning_effort="low"))
        sent = gateway.payload
    assert sent["temperature"] == 0.0
    assert sent["tool_choice"] == "required"
    assert sent["reasoning_effort"] == "low"
    assert sent["stream"] is True
    assert "max_tokens" not in sent


def test_closing_the_iterator_cancels_the_request():
    body = b'data: {"choices":[{"delta":{"content":"a"}}]}\n\n'
    with Gateway(body=body, hang=True) as gateway:
        stream = Relay(gateway.url).chat_stream("m", MESSAGES)
        assert next(stream) == "a"
        stream.close()
        assert gateway.disconnected.wait(5), "the connection stayed open"


def test_silence_times_out():
    body = b'data: {"choices":[{"delta":{"content":"a"}}]}\n\n'
    with Gateway(body=body, hang=True) as gateway:
        started = time.monotonic()
        with pytest.raises(RelayStreamError) as info:
            list(Relay(gateway.url, timeout=0.3).chat_stream("m", MESSAGES))
        assert info.value.partial == "a"
        assert time.monotonic() - started < 5


def test_unreachable_gateway():
    with socket.socket() as probe:
        probe.bind(("127.0.0.1", 0))
        port = probe.getsockname()[1]
    client = Relay(f"http://127.0.0.1:{port}", timeout=2)
    with pytest.raises(RelayConnectionError):
        client.chat("m", MESSAGES)
    assert client.ready() is False

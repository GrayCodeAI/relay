"""Run by httpapi/sdk_test.go against two live gateways: one whose stream
completes and requires the key k-1, and one whose stream fails part-way."""

import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parents[1]))

from relay_sdk import Relay, RelayError, RelayStreamError

good, bad = sys.argv[1:]
messages = [{"role": "user", "content": "hi"}]

*_, last = Relay(good, api_key="k-1").chat_stream_events("m", messages)
answer = last.response
assert last.type == "done", last
assert (answer.content, answer.model, answer.finish_reason) == ("héllo", "served", "tool_calls"), answer
assert answer.usage["total_tokens"] == 9, answer
read, now = answer.tool_calls
assert read == {"id": "a", "type": "function", "function": {"name": "read", "arguments": '{"path":"x"}'}}, read
assert now["id"] and now["function"] == {"name": "now", "arguments": "{}"}, now

try:
    list(Relay(good).chat_stream("m", messages))
    raise SystemExit("a request without the key was answered")
except RelayError as exc:
    assert (exc.status, exc.code) == (401, "invalid_api_key"), exc

try:
    list(Relay(bad).chat_stream("m", messages))
    raise SystemExit("a failed stream was reported as complete")
except RelayStreamError as exc:
    assert (exc.message, exc.code, exc.partial) == ("upstream reset", "provider_unavailable", "par"), exc

"""Client for the Relay HTTP gateway.

Relay owns provider credentials, routing, retries, caching and cost
tracking. This client only speaks OpenAI-compatible HTTP to a running
`relay serve` (or any host embedding relay/httpapi).
"""

import http.client
import json
import urllib.error
import urllib.parse
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Iterator


class RelayError(Exception):
    """A request the gateway refused or could not complete.

    ``status`` is the HTTP status. ``type`` and ``code`` are the gateway's
    error classification, empty when it sent none.
    """

    def __init__(self, status: int, message: str, type: str = "", code: str = ""):
        super().__init__(f"relay HTTP {status}: {message}")
        self.status = status
        self.message = message
        self.type = type
        self.code = code


class RelayConnectionError(RelayError):
    """The gateway could not be reached, or did not answer in time.

    ``status`` is 0.
    """

    def __init__(self, message: str):
        super().__init__(0, message)
        self.args = (f"relay connection failed: {message}",)


class RelayStreamError(RelayError):
    """A stream that failed after it had started.

    ``partial`` holds the text received before the failure. It is not a
    complete answer.
    """

    def __init__(self, message: str, type: str = "", code: str = "", partial: str = ""):
        super().__init__(200, message, type, code)
        self.args = (f"relay stream failed: {message}",)
        self.partial = partial


@dataclass
class ChatResponse:
    content: str = ""
    model: str = ""
    finish_reason: str = ""
    usage: dict[str, Any] = field(default_factory=dict)
    tool_calls: list[dict[str, Any]] = field(default_factory=list)
    raw: dict[str, Any] = field(default_factory=dict)


@dataclass
class StreamEvent:
    """One step of a streamed answer.

    ``type`` is one of:

    - ``"text"``: ``text`` is the next piece of the answer.
    - ``"tool_call"``: ``tool_call`` is a raw delta; join the
      ``function.arguments`` of deltas with the same ``index``.
    - ``"done"``: the answer is complete. ``response`` is the whole of it, with
      assembled tool calls, and usage when the provider reported any.
    """

    type: str
    text: str = ""
    tool_call: dict[str, Any] | None = None
    response: ChatResponse | None = None


def _error_fields(body: str) -> tuple[str, str, str]:
    """The message, type and code of an error body."""
    try:
        error = json.loads(body)["error"]
    except (ValueError, KeyError, TypeError):
        return body, "", ""
    if isinstance(error, dict):
        return str(error.get("message") or body), str(error.get("type") or ""), str(error.get("code") or "")
    return str(error), "", ""


def _valid_tool_delta(part: Any) -> bool:
    if not isinstance(part, dict) or not isinstance(part.get("id"), (str, type(None))):
        return False
    index = part.get("index", 0)
    if type(index) is not int or not 0 <= index <= 2**53 - 1:
        return False
    fn = part.get("function")
    return fn is None or (
        isinstance(fn, dict)
        and all(isinstance(fn.get(key), (str, type(None))) for key in ("name", "arguments"))
    )


def _valid_stream_chunk(chunk: Any) -> bool:
    """Check fields we consume before yielding any part of this event."""
    if not isinstance(chunk, dict) or not isinstance(chunk.get("model"), (str, type(None))):
        return False
    if chunk.get("usage") is not None and not isinstance(chunk["usage"], dict):
        return False
    choices = chunk.get("choices")
    if choices is None:
        return True
    if not isinstance(choices, list):
        return False
    for choice in choices:
        if not isinstance(choice, dict) or not isinstance(choice.get("finish_reason"), (str, type(None))):
            return False
        delta = choice.get("delta")
        if delta is None:
            continue
        if not isinstance(delta, dict) or not isinstance(delta.get("content"), (str, type(None))):
            return False
        tools = delta.get("tool_calls")
        if tools is not None and (not isinstance(tools, list) or not all(map(_valid_tool_delta, tools))):
            return False
    return True


def _sse_events(resp: Any) -> Iterator[tuple[str, str]]:
    """Yields (event name, data) for every complete server-sent event."""
    name, data = "", []
    for raw in resp:
        # Lines arrive whole, so no UTF-8 sequence is split here.
        line = raw.decode("utf-8", errors="replace").rstrip("\r\n")
        if not line:
            if data:
                yield name, "\n".join(data)
            name, data = "", []
            continue
        key, _, value = line.partition(":")
        value = value.removeprefix(" ")
        if key == "event":
            name = value
        elif key == "data":
            data.append(value)


class Relay:
    def __init__(
        self,
        base_url: str = "http://127.0.0.1:8787",
        timeout: float = 120.0,
        api_key: str = "",
    ):
        """``timeout`` bounds connecting and every wait for data, in seconds."""
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.api_key = api_key

    def _headers(self) -> dict[str, str]:
        headers = {"Content-Type": "application/json"}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        return headers

    def _open(self, method: str, path: str, payload: dict[str, Any] | None = None) -> Any:
        req = urllib.request.Request(
            self.base_url + path,
            data=json.dumps(payload).encode() if payload is not None else None,
            method=method,
            headers=self._headers(),
        )
        try:
            return urllib.request.urlopen(req, timeout=self.timeout)
        except urllib.error.HTTPError as exc:
            with exc:
                body = exc.read().decode(errors="replace")
            raise RelayError(exc.code, *_error_fields(body)) from exc
        except (OSError, http.client.HTTPException) as exc:
            raise RelayConnectionError(str(getattr(exc, "reason", exc)) or type(exc).__name__) from exc

    def _request(self, method: str, path: str, payload: dict[str, Any] | None = None) -> dict[str, Any]:
        with self._open(method, path, payload) as resp:
            try:
                body = resp.read()
            except (OSError, http.client.HTTPException) as exc:
                raise RelayConnectionError(str(exc) or type(exc).__name__) from exc
        try:
            return json.loads(body)
        except ValueError as exc:
            raise RelayError(resp.status, "the gateway sent invalid JSON") from exc

    def ready(self) -> bool:
        try:
            return self._request("GET", "/ready")["status"] == "ready"
        except RelayError:
            return False

    def embeddings(self, model: str, input: list[str] | str) -> dict[str, Any]:
        """Embed inputs; returns the raw OpenAI-shaped response."""
        return self._request(
            "POST", "/v1/embeddings", {"model": model, "input": input}
        )

    def list_models(self, provider: str = "") -> list[dict[str, Any]]:
        path = "/v1/models"
        if provider:
            path += "?" + urllib.parse.urlencode({"provider": provider})
        return self._request("GET", path)["data"]

    @staticmethod
    def _chat_payload(model: str, messages: list[dict[str, Any]], **options: Any) -> dict[str, Any]:
        payload = {"model": model, "messages": messages}
        payload.update({k: v for k, v in options.items() if v is not None and v != ""})
        return payload

    def chat(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        temperature: float | None = None,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        tool_choice: dict[str, Any] | str | None = None,
        reasoning_effort: str = "",
        response_format: dict[str, Any] | None = None,
    ) -> ChatResponse:
        payload = self._chat_payload(
            model, messages, temperature=temperature, max_tokens=max_tokens, tools=tools,
            tool_choice=tool_choice, reasoning_effort=reasoning_effort, response_format=response_format,
        )
        body = self._request("POST", "/v1/chat/completions", payload)
        choice = (body.get("choices") or [{}])[0]
        msg = choice.get("message", {}) or {}
        return ChatResponse(
            content=msg.get("content", "") or "",
            model=body.get("model", model),
            finish_reason=choice.get("finish_reason", ""),
            usage=body.get("usage", {}) or {},
            tool_calls=msg.get("tool_calls", []) or [],
            raw=body,
        )

    def chat_stream(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        temperature: float | None = None,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        tool_choice: dict[str, Any] | str | None = None,
        reasoning_effort: str = "",
        response_format: dict[str, Any] | None = None,
    ) -> Iterator[str]:
        """Yields the answer's text as it arrives.

        Ends normally only when the answer is complete. Raises
        RelayStreamError when the stream fails part-way.
        """
        events = self.chat_stream_events(
            model, messages, temperature=temperature, max_tokens=max_tokens, tools=tools,
            tool_choice=tool_choice, reasoning_effort=reasoning_effort, response_format=response_format,
        )
        try:
            for event in events:
                if event.type == "text":
                    yield event.text
        finally:
            events.close()

    def chat_stream_events(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        temperature: float | None = None,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        tool_choice: dict[str, Any] | str | None = None,
        reasoning_effort: str = "",
        response_format: dict[str, Any] | None = None,
    ) -> Iterator[StreamEvent]:
        """Yields typed events; the last is always ``"done"``.

        Closing the iterator closes the connection, which cancels the request.
        Raises RelayError when the gateway refuses the request, and
        RelayStreamError when the stream fails or ends early.
        """
        payload = self._chat_payload(
            model, messages, temperature=temperature, max_tokens=max_tokens, tools=tools,
            tool_choice=tool_choice, reasoning_effort=reasoning_effort, response_format=response_format,
        )
        payload["stream"] = True
        payload["stream_options"] = {"include_usage": True}

        answer = ChatResponse(model=model)
        calls: dict[int, dict[str, Any]] = {}

        def failure(message: str, type: str = "", code: str = "") -> RelayStreamError:
            return RelayStreamError(message, type, code, partial=answer.content)

        with self._open("POST", "/v1/chat/completions", payload) as resp:
            try:
                for name, data in _sse_events(resp):
                    if name == "error":
                        raise failure(*_error_fields(data))
                    if data == "[DONE]":
                        answer.tool_calls = [calls[i] for i in sorted(calls)]
                        yield StreamEvent("done", response=answer)
                        return
                    try:
                        chunk = json.loads(data)
                    except ValueError as exc:
                        raise failure("the gateway sent a malformed event") from exc
                    if isinstance(chunk, dict) and chunk.get("error"):
                        raise failure(*_error_fields(data))
                    if not _valid_stream_chunk(chunk):
                        raise failure("the gateway sent a malformed event")
                    answer.model = chunk.get("model") or answer.model
                    answer.usage = chunk.get("usage") or answer.usage
                    for choice in chunk.get("choices") or []:
                        answer.finish_reason = choice.get("finish_reason") or answer.finish_reason
                        delta = choice.get("delta") or {}
                        if delta.get("content"):
                            answer.content += delta["content"]
                            yield StreamEvent("text", text=delta["content"])
                        for part in delta.get("tool_calls") or []:
                            _add_tool_delta(calls, part)
                            yield StreamEvent("tool_call", tool_call=part)
            except (OSError, http.client.HTTPException) as exc:
                raise failure(f"connection lost: {str(exc) or type(exc).__name__}") from exc
        raise failure("the connection closed before the answer was complete")


def _add_tool_delta(calls: dict[int, dict[str, Any]], part: dict[str, Any]) -> None:
    call = calls.setdefault(
        part.get("index", 0), {"id": "", "type": "function", "function": {"name": "", "arguments": ""}}
    )
    function = part.get("function") or {}
    call["id"] = part.get("id") or call["id"]
    call["function"]["name"] = function.get("name") or call["function"]["name"]
    call["function"]["arguments"] += function.get("arguments") or ""

"""Client for the Relay HTTP gateway.

Relay owns provider credentials, routing, retries, caching and cost
tracking. This client only speaks OpenAI-compatible HTTP to a running
`relay serve` (or any host embedding relay/httpapi).
"""

import json
import urllib.error
import urllib.request
from dataclasses import dataclass, field
from typing import Any, Iterator


class RelayError(Exception):
    """Raised on non-2xx responses from the gateway."""

    def __init__(self, status: int, message: str):
        super().__init__(f"relay HTTP {status}: {message}")
        self.status = status
        self.message = message


@dataclass
class ChatResponse:
    content: str = ""
    model: str = ""
    finish_reason: str = ""
    usage: dict[str, Any] = field(default_factory=dict)
    tool_calls: list[dict[str, Any]] = field(default_factory=list)
    raw: dict[str, Any] = field(default_factory=dict)


class Relay:
    def __init__(
        self,
        base_url: str = "http://127.0.0.1:8787",
        timeout: float = 120.0,
        api_key: str = "",
    ):
        self.base_url = base_url.rstrip("/")
        self.timeout = timeout
        self.api_key = api_key

    def _headers(self) -> dict[str, str]:
        headers = {"Content-Type": "application/json"}
        if self.api_key:
            headers["Authorization"] = f"Bearer {self.api_key}"
        return headers

    def _request(self, method: str, path: str, payload: dict[str, Any] | None = None) -> dict[str, Any]:
        data = json.dumps(payload).encode() if payload is not None else None
        req = urllib.request.Request(
            self.base_url + path,
            data=data,
            method=method,
            headers=self._headers(),
        )
        try:
            with urllib.request.urlopen(req, timeout=self.timeout) as resp:
                return json.loads(resp.read().decode())
        except urllib.error.HTTPError as exc:
            body = exc.read().decode(errors="replace")
            try:
                msg = json.loads(body)["error"]["message"]
            except Exception:
                msg = body
            raise RelayError(exc.code, msg) from exc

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
            path += f"?provider={provider}"
        return self._request("GET", path)["data"]

    def chat(
        self,
        model: str,
        messages: list[dict[str, Any]],
        *,
        temperature: float | None = None,
        max_tokens: int | None = None,
        tools: list[dict[str, Any]] | None = None,
        tool_choice: dict[str, Any] | None = None,
        reasoning_effort: str = "",
    ) -> ChatResponse:
        payload: dict[str, Any] = {"model": model, "messages": messages}
        if temperature is not None:
            payload["temperature"] = temperature
        if max_tokens is not None:
            payload["max_tokens"] = max_tokens
        if tools is not None:
            payload["tools"] = tools
        if tool_choice is not None:
            payload["tool_choice"] = tool_choice
        if reasoning_effort:
            payload["reasoning_effort"] = reasoning_effort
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
        tool_choice: dict[str, Any] | None = None,
    ) -> Iterator[str]:
        payload: dict[str, Any] = {
            "model": model,
            "messages": messages,
            "stream": True,
        }
        if temperature is not None:
            payload["temperature"] = temperature
        if max_tokens is not None:
            payload["max_tokens"] = max_tokens
        if tools is not None:
            payload["tools"] = tools
        if tool_choice is not None:
            payload["tool_choice"] = tool_choice
        req = urllib.request.Request(
            self.base_url + "/v1/chat/completions",
            data=json.dumps(payload).encode(),
            method="POST",
            headers={"Content-Type": "application/json"},
        )
        with urllib.request.urlopen(req, timeout=self.timeout) as resp:
            for raw in resp:
                line = raw.decode(errors="replace").strip()
                if not line.startswith("data:"):
                    continue
                data = line[5:].strip()
                if data == "[DONE]":
                    return
                try:
                    chunk = json.loads(data)
                except json.JSONDecodeError:
                    continue
                for choice in chunk.get("choices", []):
                    delta = (choice.get("delta") or {}).get("content") or ""
                    if delta:
                        yield delta

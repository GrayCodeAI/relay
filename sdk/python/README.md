# graycode-relay

Python client for the [Relay](https://github.com/GrayCodeAI/relay) HTTP
gateway. The gateway is `relay serve` (or any host embedding
`relay/httpapi`); it owns provider credentials, routing, retries, caching
and cost tracking. This client only speaks OpenAI-compatible HTTP.

## Use

```python
from relay_sdk import Relay

relay = Relay("http://127.0.0.1:8787")
resp = relay.chat("gpt-4o", [{"role": "user", "content": "hi"}])
print(resp.content)
```

Streaming yields delta strings:

```python
for delta in relay.chat_stream("gpt-4o", [{"role": "user", "content": "hi"}]):
    print(delta, end="")
```

The loop ends normally only when the answer is complete. A stream that fails
part-way raises `RelayStreamError`; its `partial` holds the text so far.
Closing the iterator cancels the request.

`chat_stream_events` yields typed events, ending with the assembled answer:

```python
for event in relay.chat_stream_events("gpt-4o", messages, tools=tools):
    if event.type == "text":
        print(event.text, end="")
    elif event.type == "done":
        print(event.response.tool_calls, event.response.usage)
```

For a gateway with a key, pass `Relay(url, api_key=...)`. `timeout` bounds
connecting and every wait for data.

The client is a thin wrapper: `Relay` takes a base URL, and every method
returns parsed JSON (`ChatResponse`) or raises: `RelayError` on
non-2xx (`status`, `type`, `code`), `RelayConnectionError` when the gateway
cannot be reached.

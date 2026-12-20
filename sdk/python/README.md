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

The client is a thin wrapper: `Relay` takes a base URL, and every method
returns parsed JSON (`ChatResponse`) or raises `RelayError` on non-2xx.

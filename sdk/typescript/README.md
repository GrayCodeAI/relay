# @graycodeai/relay

TypeScript client for the [Relay](https://github.com/GrayCodeAI/relay) HTTP
gateway. The gateway is `relay serve` (or any host embedding
`relay/httpapi`); it owns provider credentials, routing, retries, caching
and cost tracking. This client only speaks OpenAI-compatible HTTP.

## Use

```ts
import { Relay } from "@graycodeai/relay";

const relay = new Relay("http://127.0.0.1:8787");
const resp = await relay.chat("gpt-4o", [{ role: "user", content: "hi" }]);
console.log(resp.content);

for await (const delta of relay.chatStream("gpt-4o", [{ role: "user", content: "hi" }])) {
  process.stdout.write(delta);
}
```

The loop ends normally only when the answer is complete. A stream that fails
part-way throws `RelayStreamError`; its `partial` holds the text so far.
Leaving the loop, or aborting `opts.signal`, cancels the request.

`chatStreamEvents` yields typed events, ending with the assembled answer:

```ts
for await (const event of relay.chatStreamEvents("gpt-4o", messages, { tools })) {
  if (event.type === "text") process.stdout.write(event.text);
  else if (event.type === "done") console.log(event.response.toolCalls, event.response.usage);
}
```

For a gateway with a key, pass `new Relay(url, { apiKey })`. `timeout`
(milliseconds) bounds connecting and every wait for data. Failures throw
`RelayError` (`status`, `type`, `code`), or `RelayConnectionError` when the
gateway cannot be reached.

Node 20+ only; no runtime dependencies (uses global `fetch`).

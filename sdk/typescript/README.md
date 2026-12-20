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

Node 20+ only; no runtime dependencies (uses global `fetch`).

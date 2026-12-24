// Run by httpapi/sdk_test.go against two live gateways: one whose stream
// completes and requires the key k-1, and one whose stream fails part-way.
import assert from "node:assert/strict";
import { Relay, RelayError, RelayStreamError } from "./index.mjs";

const [good, bad] = process.argv.slice(2);
const messages = [{ role: "user", content: "hi" }];
const drain = async (relay) => {
  for await (const _ of relay.chatStream("m", messages));
};

let last;
for await (last of new Relay(good, { apiKey: "k-1" }).chatStreamEvents("m", messages));
assert.equal(last.type, "done");
const { content, model, finishReason, usage, toolCalls } = last.response;
assert.deepEqual([content, model, finishReason, usage.total_tokens], ["héllo", "served", "tool_calls", 9]);
assert.deepEqual(toolCalls[0], { id: "a", type: "function", function: { name: "read", arguments: '{"path":"x"}' } });
assert.ok(toolCalls[1].id);
assert.deepEqual(toolCalls[1].function, { name: "now", arguments: "{}" });

await assert.rejects(drain(new Relay(good)), (err) => err instanceof RelayError && err.status === 401 && err.code === "invalid_api_key");
await assert.rejects(
  drain(new Relay(bad)),
  (err) => err instanceof RelayStreamError && err.message === "upstream reset" && err.partial === "par",
);

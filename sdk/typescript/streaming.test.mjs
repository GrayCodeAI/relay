// Streaming behavior shared with the Python client. The cases live in
// sdk/testdata/stream_cases.json; both clients must agree on every one of them.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { once } from "node:events";
import { test } from "node:test";
import { setTimeout as sleep } from "node:timers/promises";
import { Relay, RelayConnectionError, RelayError, RelayStreamError } from "./index.mjs";

const cases = JSON.parse(readFileSync(new URL("../testdata/stream_cases.json", import.meta.url), "utf8"));
const messages = [{ role: "user", content: "hi" }];
const oneChunk = 'data: {"choices":[{"delta":{"content":"a"}}]}\n\n';

/** Serves one scripted response and records what it was asked. */
async function gateway(t, { status = 200, body = "", piece = 0, hang = false }) {
  const seen = { headers: {}, payload: {}, closed: null };
  const server = createServer(async (req, res) => {
    seen.headers = req.headers;
    seen.closed = once(res, "close");
    let raw = "";
    for await (const part of req) raw += part;
    seen.payload = JSON.parse(raw);
    res.writeHead(status);
    const bytes = Buffer.from(body);
    for (let at = 0; at < bytes.length; at += piece || bytes.length) {
      res.write(bytes.subarray(at, at + (piece || bytes.length)));
      if (piece) await new Promise(setImmediate);
    }
    if (!hang) res.end();
  });
  server.listen(0, "127.0.0.1");
  await once(server, "listening");
  t.after(() => {
    server.closeAllConnections();
    server.close();
  });
  return { url: `http://127.0.0.1:${server.address().port}`, seen };
}

for (const c of cases) {
  for (const piece of [0, 1, 7]) {
    test(`${c.name} (${piece || "whole"})`, async (t) => {
      const { url, seen } = await gateway(t, { status: c.status, body: c.body, piece });
      let text = "";
      let last;
      let error;
      try {
        for await (last of new Relay(url, { apiKey: "k-1" }).chatStreamEvents("m", messages)) text += last.text ?? "";
      } catch (err) {
        error = err;
      }
      assert.equal(seen.headers.authorization, "Bearer k-1");
      assert.equal(text, c.text);
      if (!c.error) {
        assert.equal(error, undefined);
        assert.equal(last.type, "done");
        assert.deepEqual(last.response, {
          content: c.text, model: c.model, finishReason: c.finish, usage: c.usage, toolCalls: c.tool_calls ?? [],
        });
        return;
      }
      assert.ok(error instanceof RelayError, "the failure was reported as a complete answer");
      assert.ok(error.message.includes(c.error.message), error.message);
      assert.equal(error.code, c.error.code);
      if (c.error.kind === "stream") {
        assert.ok(error instanceof RelayStreamError);
        assert.equal(error.partial, c.text);
      } else {
        assert.ok(!(error instanceof RelayStreamError));
        assert.equal(error.status, c.status);
      }
    });
  }
}

test("the text helper throws too", async (t) => {
  const { url, seen } = await gateway(t, { body: oneChunk });
  await assert.rejects(async () => {
    for await (const _ of new Relay(url).chatStream("m", messages));
  }, RelayStreamError);
  assert.equal(seen.headers.authorization, undefined);
});

test("options reach the gateway", async (t) => {
  const { url, seen } = await gateway(t, { body: "data: [DONE]\n\n" });
  for await (const _ of new Relay(url).chatStream("m", messages, { temperature: 0, tool_choice: "required", reasoning_effort: "low" }));
  assert.equal(seen.payload.temperature, 0);
  assert.equal(seen.payload.tool_choice, "required");
  assert.equal(seen.payload.reasoning_effort, "low");
  assert.equal(seen.payload.stream, true);
});

test("leaving the loop cancels the request", { timeout: 5000 }, async (t) => {
  const { url, seen } = await gateway(t, { body: oneChunk, hang: true });
  for await (const _ of new Relay(url).chatStream("m", messages)) break;
  await seen.closed;
});

test("an aborted signal cancels the request and keeps its reason", { timeout: 5000 }, async (t) => {
  const { url, seen } = await gateway(t, { body: oneChunk, hang: true });
  const controller = new AbortController();
  const reason = new Error("user pressed stop");
  await assert.rejects(async () => {
    for await (const _ of new Relay(url).chatStream("m", messages, { signal: controller.signal })) controller.abort(reason);
  }, reason);
  await seen.closed;
});

test("silence times out, a slow consumer does not", { timeout: 5000 }, async (t) => {
  const silent = await gateway(t, { body: oneChunk, hang: true });
  await assert.rejects(async () => {
    for await (const _ of new Relay(silent.url, { timeout: 100 }).chatStream("m", messages));
  }, (err) => err instanceof RelayStreamError && err.partial === "a" && /no data/.test(err.message));

  const { url } = await gateway(t, { body: oneChunk + oneChunk + "data: [DONE]\n\n" });
  let text = "";
  for await (const delta of new Relay(url, { timeout: 100 }).chatStream("m", messages)) {
    text += delta;
    await sleep(150);
  }
  assert.equal(text, "aa");
});

test("an unreachable gateway is a connection error", async () => {
  const relay = new Relay("http://127.0.0.1:1", { timeout: 2000 });
  await assert.rejects(() => relay.chat("m", messages), RelayConnectionError);
  assert.equal(await relay.ready(), false);
});

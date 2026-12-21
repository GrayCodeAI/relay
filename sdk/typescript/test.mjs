import assert from "node:assert/strict";
import { test } from "node:test";
import { Relay, RelayError } from "./index.mjs";

// Stub gateway: no provider credentials needed.
function stubFetch() {
  const calls = [];
  const fetchFn = async (url, init = {}) => {
    const path = new URL(url).pathname;
    if (path === "/ready") return new Response(JSON.stringify({ status: "ready" }), { status: 200 });
    if (path === "/v1/models") {
      return new Response(JSON.stringify({
        object: "list",
        data: [{ id: "gpt-x", object: "model", owned_by: "openai" }],
      }), { status: 200 });
    }
    if (path === "/v1/chat/completions") {
      const body = JSON.parse(init.body);
      calls.push(body);
      if (body.stream) {
        const enc = new TextEncoder();
        return new Response(new ReadableStream({
          start(c) {
            for (const d of ["he", "llo"])
              c.enqueue(enc.encode(`data: ${JSON.stringify({ choices: [{ index: 0, delta: { content: d } }] })}\n\n`));
            c.enqueue(enc.encode("data: [DONE]\n\n"));
            c.close();
          },
        }), { status: 200, headers: { "Content-Type": "text/event-stream" } });
      }
      return new Response(JSON.stringify({
        id: "chatcmpl-1", object: "chat.completion", created: 1, model: "gpt-x",
        choices: [{ index: 0, message: { role: "assistant", content: "hello" }, finish_reason: "stop" }],
        usage: { prompt_tokens: 3, completion_tokens: 2, total_tokens: 5 },
      }), { status: 200 });
    }
    return new Response(JSON.stringify({ error: { message: "not found", type: "not_found" } }), { status: 404 });
  };
  return { fetchFn, calls };
}

test("chat, models, ready", async () => {
  const { fetchFn, calls } = stubFetch();
  const r = new Relay("http://test", { fetch: fetchFn });
  assert.equal(await r.ready(), true);
  assert.equal((await r.listModels())[0].id, "gpt-x");
  const resp = await r.chat("gpt-x", [{ role: "user", content: "hi" }], { temperature: 0.5, max_tokens: 42 });
  assert.equal(resp.content, "hello");
  assert.equal(resp.finishReason, "stop");
  assert.equal(resp.usage.total_tokens, 5);
  assert.equal(calls[0].temperature, 0.5);
  assert.equal(calls[0].max_tokens, 42);
});

test("chatStream yields deltas", async () => {
  const { fetchFn } = stubFetch();
  let out = "";
  for await (const d of new Relay("http://test", { fetch: fetchFn }).chatStream("gpt-x", [{ role: "user", content: "hi" }]))
    out += d;
  assert.equal(out, "hello");
});

test("non-2xx throws RelayError", async () => {
  const errFetch = async () => new Response(JSON.stringify({ error: { message: "nope", type: "x" } }), { status: 404 });
  const r = new Relay("http://test", { fetch: errFetch });
  await assert.rejects(() => r.chat("m", [{ role: "user", content: "hi" }]), (e) => e instanceof RelayError && e.status === 404 && e.message.includes("nope"));
  assert.equal(await r.ready(), false); // ready() swallows transport errors by design
});

test("apiKey sends Authorization and embeddings posts", async () => {
  const seen = [];
  const fetchFn = async (url, init = {}) => {
    seen.push({ url, headers: init.headers ?? {} });
    const path = new URL(url).pathname;
    if (path === "/v1/embeddings") {
      return new Response(JSON.stringify({
        object: "list", model: "embed-x",
        data: [{ object: "embedding", index: 0, embedding: [0.1, 0.2] }],
        usage: { prompt_tokens: 1, total_tokens: 1 },
      }), { status: 200 });
    }
    return new Response(JSON.stringify({ error: { message: "not found", type: "not_found" } }), { status: 404 });
  };
  const client = new Relay("http://127.0.0.1:8787", { fetch: fetchFn, apiKey: "k-1" });
  const out = await client.embeddings("embed-x", ["hello"]);
  assert.equal(out.model, "embed-x");
  assert.equal(out.data[0].embedding[1], 0.2);
  assert.equal(seen[0].headers.Authorization, "Bearer k-1");
});

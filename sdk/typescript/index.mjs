// Client for the Relay HTTP gateway (OpenAI-compatible).
// Relay owns provider credentials, routing, retries, caching and cost
// tracking; this client only speaks HTTP to a running `relay serve`
// (or any host embedding relay/httpapi).

/**
 * A request the gateway refused or could not complete. `status` is the HTTP
 * status; `type` and `code` are the gateway's error classification, empty when
 * it sent none.
 */
export class RelayError extends Error {
  constructor(status, message, { type = "", code = "", cause } = {}) {
    super(`relay HTTP ${status}: ${message}`, cause === undefined ? undefined : { cause });
    this.name = "RelayError";
    this.status = status;
    this.message = message;
    this.type = type;
    this.code = code;
  }
}

/** The gateway could not be reached, or did not answer in time. `status` is 0. */
export class RelayConnectionError extends RelayError {
  constructor(message, opts) {
    super(0, message, opts);
    this.name = "RelayConnectionError";
  }
}

/**
 * A stream that failed after it had started. `partial` holds the text received
 * before the failure; it is not a complete answer.
 */
export class RelayStreamError extends RelayError {
  constructor(message, { partial = "", ...opts } = {}) {
    super(200, message, opts);
    this.name = "RelayStreamError";
    this.partial = partial;
  }
}

const CHAT_OPTIONS = ["temperature", "max_tokens", "tools", "tool_choice", "reasoning_effort", "response_format"];

/** The message, type and code of an error body. */
function errorFields(body) {
  let error;
  try {
    error = JSON.parse(body)?.error;
  } catch {}
  if (!error) return { message: body };
  if (typeof error !== "object") return { message: String(error) };
  return { message: String(error.message ?? body), type: String(error.type ?? ""), code: String(error.code ?? "") };
}

/** Yields { name, data } for every complete server-sent event in `body`. */
async function* sseEvents(body, deadline) {
  const reader = body.getReader();
  const decoder = new TextDecoder();
  let buf = "";
  let name = "";
  let data = [];
  try {
    for (;;) {
      deadline.start();
      const { done, value } = await reader.read();
      deadline.stop(); // The consumer may take as long as it likes.
      if (done) return;
      buf += decoder.decode(value, { stream: true });
      let end;
      while ((end = buf.indexOf("\n")) >= 0) {
        const line = buf.slice(0, end).replace(/\r$/, "");
        buf = buf.slice(end + 1);
        if (line === "") {
          if (data.length) yield { name, data: data.join("\n") };
          name = "";
          data = [];
          continue;
        }
        const colon = line.indexOf(":");
        const key = colon < 0 ? line : line.slice(0, colon);
        const val = colon < 0 ? "" : line.slice(colon + 1).replace(/^ /, "");
        if (key === "event") name = val;
        else if (key === "data") data.push(val);
      }
    }
  } finally {
    // Also runs when the consumer stops early: cancelling closes the
    // connection, which cancels the request.
    await reader.cancel().catch(() => {});
  }
}

const isObject = (value) => value !== null && typeof value === "object" && !Array.isArray(value);
const optionalString = (value) => value == null || typeof value === "string";

function validToolDelta(part) {
  if (!isObject(part) || !optionalString(part.id)) return false;
  if (part.index !== undefined && (!Number.isSafeInteger(part.index) || part.index < 0)) return false;
  const fn = part.function;
  return fn == null || (isObject(fn) && optionalString(fn.name) && optionalString(fn.arguments));
}

// Check the fields we consume before yielding any part of this event.
function validStreamChunk(chunk) {
  if (!isObject(chunk) || !optionalString(chunk.model)) return false;
  if (chunk.usage != null && !isObject(chunk.usage)) return false;
  if (chunk.choices == null) return true;
  if (!Array.isArray(chunk.choices)) return false;
  return chunk.choices.every((choice) => {
    if (!isObject(choice) || !optionalString(choice.finish_reason)) return false;
    const delta = choice.delta;
    if (delta == null) return true;
    if (!isObject(delta) || !optionalString(delta.content)) return false;
    const tools = delta.tool_calls;
    return tools == null || (Array.isArray(tools) && tools.every(validToolDelta));
  });
}

function addToolDelta(calls, part) {
  const index = part.index ?? 0;
  if (!calls.has(index)) calls.set(index, { id: "", type: "function", function: { name: "", arguments: "" } });
  const call = calls.get(index);
  if (part.id) call.id = part.id;
  if (part.function?.name) call.function.name = part.function.name;
  call.function.arguments += part.function?.arguments ?? "";
}

export class Relay {
  /** `timeout` bounds connecting and every wait for data, in milliseconds; 0 disables it. */
  constructor(baseUrl = "http://127.0.0.1:8787", { fetch: fetchFn = globalThis.fetch, apiKey = "", timeout = 120_000 } = {}) {
    this.baseUrl = baseUrl.replace(/\/$/, "");
    this.fetch = fetchFn;
    this.apiKey = apiKey;
    this.timeout = timeout;
  }

  #headers(hasBody) {
    const headers = hasBody ? { "Content-Type": "application/json" } : {};
    if (this.apiKey) headers.Authorization = `Bearer ${this.apiKey}`;
    return headers;
  }

  /** An abort signal that fires `timeout` after start() unless stopped, or with `signal`. */
  #deadline(signal) {
    const controller = new AbortController();
    const abort = () => controller.abort(signal.reason);
    if (signal?.aborted) abort();
    else signal?.addEventListener("abort", abort, { once: true });
    let timer;
    const stop = () => clearTimeout(timer);
    const start = () => {
      stop();
      if (this.timeout > 0) {
        timer = setTimeout(
          () => controller.abort(new RelayConnectionError(`no data for ${this.timeout} ms`)),
          this.timeout,
        );
      }
    };
    start();
    const clear = () => {
      stop();
      signal?.removeEventListener("abort", abort);
    };
    return { signal: controller.signal, start, stop, clear };
  }

  async #open(method, path, payload, deadline) {
    let res;
    try {
      res = await this.fetch(this.baseUrl + path, {
        method,
        headers: this.#headers(payload !== undefined),
        body: payload === undefined ? undefined : JSON.stringify(payload),
        signal: deadline.signal,
      });
    } catch (err) {
      throw this.#connectionError(err, deadline);
    }
    if (!res.ok) {
      const { message, ...fields } = errorFields(await res.text().catch(() => ""));
      throw new RelayError(res.status, message, fields);
    }
    return res;
  }

  /** The caller's own abort reason, or the transport failure as a RelayError. */
  #connectionError(err, deadline) {
    if (deadline.signal.aborted) return deadline.signal.reason;
    return new RelayConnectionError(err?.cause?.message ?? err?.message ?? String(err), { cause: err });
  }

  async #request(method, path, payload, signal) {
    const deadline = this.#deadline(signal);
    try {
      const res = await this.#open(method, path, payload, deadline);
      let text;
      try {
        text = await res.text();
      } catch (err) {
        throw this.#connectionError(err, deadline);
      }
      try {
        return JSON.parse(text);
      } catch (err) {
        throw new RelayError(res.status, "the gateway sent invalid JSON", { cause: err });
      }
    } finally {
      deadline.clear();
    }
  }

  async ready() {
    try {
      return (await this.#request("GET", "/ready"))?.status === "ready";
    } catch {
      return false;
    }
  }

  async listModels(provider) {
    return (await this.#request("GET", "/v1/models" + (provider ? `?provider=${encodeURIComponent(provider)}` : "")))?.data ?? [];
  }

  /** Embed inputs; returns the raw OpenAI-shaped response. */
  async embeddings(model, input) {
    return this.#request("POST", "/v1/embeddings", { model, input });
  }

  #chatPayload(model, messages, opts) {
    const payload = { model, messages };
    for (const k of CHAT_OPTIONS) {
      if (opts[k] !== undefined) payload[k] = opts[k];
    }
    return payload;
  }

  async chat(model, messages, opts = {}) {
    const body = await this.#request("POST", "/v1/chat/completions", this.#chatPayload(model, messages, opts), opts.signal);
    const choice = body?.choices?.[0] ?? {};
    const msg = choice.message ?? {};
    return {
      content: msg.content ?? "",
      model: body.model ?? model,
      finishReason: choice.finish_reason ?? "",
      usage: body.usage ?? {},
      toolCalls: msg.tool_calls ?? [],
      raw: body,
    };
  }

  /**
   * Yields the answer's text as it arrives. Ends normally only when the answer
   * is complete; throws RelayStreamError when the stream fails part-way.
   */
  async *chatStream(model, messages, opts = {}) {
    for await (const event of this.chatStreamEvents(model, messages, opts)) {
      if (event.type === "text") yield event.text;
    }
  }

  /**
   * Yields typed events; the last is always { type: "done", response }.
   * Leaving the loop early, or aborting opts.signal, cancels the request.
   */
  async *chatStreamEvents(model, messages, opts = {}) {
    const payload = { ...this.#chatPayload(model, messages, opts), stream: true, stream_options: { include_usage: true } };
    const answer = { content: "", model, finishReason: "", usage: {}, toolCalls: [] };
    const calls = new Map();
    const failure = (message, fields) => new RelayStreamError(message, { ...fields, partial: answer.content });
    const deadline = this.#deadline(opts.signal);
    try {
      const res = await this.#open("POST", "/v1/chat/completions", payload, deadline);
      deadline.stop();
      const events = sseEvents(res.body, deadline);
      try {
        for (;;) {
          let next;
          try {
            next = await events.next();
          } catch (err) {
            // The caller's own abort keeps its reason.
            if (opts.signal?.aborted) throw opts.signal.reason;
            const cause = this.#connectionError(err, deadline);
            throw failure(`connection lost: ${cause.message}`, { cause });
          }
          if (next.done) throw failure("the connection closed before the answer was complete");
          const { name, data } = next.value;
          if (name !== "error" && data === "[DONE]") {
            answer.toolCalls = [...calls.entries()].sort(([a], [b]) => a - b).map(([, call]) => call);
            yield { type: "done", response: answer };
            return;
          }
          let chunk;
          try {
            chunk = JSON.parse(data);
          } catch (cause) {
            if (name !== "error") throw failure("the gateway sent a malformed event", { cause });
          }
          if (name === "error" || chunk?.error) {
            const { message, ...fields } = errorFields(data);
            throw failure(message, fields);
          }
          if (!validStreamChunk(chunk)) throw failure("the gateway sent a malformed event");
          if (chunk.model) answer.model = chunk.model;
          if (chunk.usage) answer.usage = chunk.usage;
          for (const choice of chunk.choices ?? []) {
            if (choice.finish_reason) answer.finishReason = choice.finish_reason;
            if (choice.delta?.content) {
              answer.content += choice.delta.content;
              yield { type: "text", text: choice.delta.content };
            }
            for (const toolCall of choice.delta?.tool_calls ?? []) {
              addToolDelta(calls, toolCall);
              yield { type: "tool_call", toolCall };
            }
          }
        }
      } finally {
        await events.return();
      }
    } finally {
      deadline.clear();
    }
  }
}

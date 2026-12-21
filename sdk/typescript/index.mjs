// Client for the Relay HTTP gateway (OpenAI-compatible).
// Relay owns provider credentials, routing, retries, caching and cost
// tracking; this client only speaks HTTP to a running `relay serve`
// (or any host embedding relay/httpapi).

export class RelayError extends Error {
  constructor(status, message) {
    super(`relay HTTP ${status}: ${message}`);
    this.status = status;
    this.message = message;
  }
}

export class Relay {
  constructor(baseUrl = "http://127.0.0.1:8787", { fetch: fetchFn = globalThis.fetch, apiKey = "" } = {}) {
    this.baseUrl = baseUrl.replace(/\/$/, "");
    this.fetch = fetchFn;
    this.apiKey = apiKey;
  }

  #headers(hasBody) {
    const headers = hasBody ? { "Content-Type": "application/json" } : {};
    if (this.apiKey) headers.Authorization = `Bearer ${this.apiKey}`;
    return headers;
  }

  async #request(method, path, payload) {
    const res = await this.fetch(this.baseUrl + path, {
      method,
      headers: this.#headers(payload !== undefined),
      body: payload ? JSON.stringify(payload) : undefined,
    });
    const text = await res.text();
    if (!res.ok) {
      let msg = text;
      try {
        msg = JSON.parse(text)?.error?.message ?? text;
      } catch {}
      throw new RelayError(res.status, msg);
    }
    return JSON.parse(text);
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

  async chat(model, messages, opts = {}) {
    const payload = { model, messages };
    for (const k of ["temperature", "max_tokens", "tools", "tool_choice", "reasoning_effort"]) {
      if (opts[k] !== undefined) payload[k] = opts[k];
    }
    const body = await this.#request("POST", "/v1/chat/completions", payload);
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

  async *chatStream(model, messages, opts = {}) {
    const payload = { model, messages, stream: true };
    for (const k of ["temperature", "max_tokens", "tools", "tool_choice"]) {
      if (opts[k] !== undefined) payload[k] = opts[k];
    }
    const res = await this.fetch(this.baseUrl + "/v1/chat/completions", {
      method: "POST",
      headers: this.#headers(true),
      body: JSON.stringify(payload),
    });
    if (!res.ok) throw new RelayError(res.status, await res.text());
    const reader = res.body.getReader();
    const decoder = new TextDecoder();
    let buf = "";
    for (;;) {
      const { done, value } = await reader.read();
      if (done) break;
      buf += decoder.decode(value, { stream: true });
      const lines = buf.split("\n");
      buf = lines.pop() ?? "";
      for (const line of lines) {
        const t = line.trim();
        if (!t.startsWith("data:")) continue;
        const data = t.slice(5).trim();
        if (data === "[DONE]") return;
        try {
          for (const c of JSON.parse(data)?.choices ?? []) {
            const delta = c?.delta?.content;
            if (delta) yield delta;
          }
        } catch {}
      }
    }
  }
}

export declare class RelayError extends Error {
  status: number;
  message: string;
}

export interface ChatMessage {
  role: "system" | "user" | "assistant" | "tool";
  content: string | Array<{ type: string; text?: string; image_url?: { url: string } }>;
  tool_call_id?: string;
  name?: string;
  tool_calls?: Array<{
    id: string;
    type: "function";
    function: { name: string; arguments: string };
  }>;
}

export interface ChatOptions {
  temperature?: number;
  max_tokens?: number;
  tools?: Array<{
    type: "function";
    function: { name: string; description?: string; parameters?: Record<string, unknown> };
  }>;
  tool_choice?: { type: "function"; function: { name: string } } | "auto" | "none";
  reasoning_effort?: string;
}

export interface ChatResponse {
  content: string;
  model: string;
  finishReason: string;
  usage: Record<string, number>;
  toolCalls: unknown[];
  raw: Record<string, unknown>;
}

export interface ModelObject {
  id: string;
  object: string;
  owned_by: string;
}

export declare class Relay {
  constructor(baseUrl?: string, opts?: { fetch?: typeof fetch; apiKey?: string });
  ready(): Promise<boolean>;
  listModels(provider?: string): Promise<ModelObject[]>;
  embeddings(model: string, input: string | string[]): Promise<Record<string, unknown>>;
  chat(model: string, messages: ChatMessage[], opts?: ChatOptions): Promise<ChatResponse>;
  chatStream(model: string, messages: ChatMessage[], opts?: Omit<ChatOptions, "reasoning_effort">): AsyncGenerator<string>;
}

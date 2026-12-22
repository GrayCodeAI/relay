export interface RelayErrorFields {
  type?: string;
  code?: string;
  cause?: unknown;
}

/** A request the gateway refused or could not complete. */
export declare class RelayError extends Error {
  constructor(status: number, message: string, opts?: RelayErrorFields);
  status: number;
  message: string;
  /** The gateway's error classification; empty when it sent none. */
  type: string;
  code: string;
}

/** The gateway could not be reached, or did not answer in time. `status` is 0. */
export declare class RelayConnectionError extends RelayError {
  constructor(message: string, opts?: RelayErrorFields);
}

/** A stream that failed after it had started. */
export declare class RelayStreamError extends RelayError {
  constructor(message: string, opts?: RelayErrorFields & { partial?: string });
  /** Text received before the failure; not a complete answer. */
  partial: string;
}

export interface ToolCall {
  id: string;
  type: "function";
  function: { name: string; arguments: string };
}

export interface ChatMessage {
  role: "system" | "user" | "assistant" | "tool";
  content: string | null | Array<{ type: string; text?: string; image_url?: { url: string } }>;
  tool_call_id?: string;
  name?: string;
  tool_calls?: ToolCall[];
}

export interface ChatOptions {
  temperature?: number;
  max_tokens?: number;
  tools?: Array<{
    type: "function";
    function: { name: string; description?: string; parameters?: Record<string, unknown> };
  }>;
  tool_choice?: { type: "function"; function: { name: string } } | "auto" | "none" | "required";
  reasoning_effort?: string;
  response_format?: Record<string, unknown>;
  /** Aborting it cancels the request. */
  signal?: AbortSignal;
}

export interface ChatResponse {
  content: string;
  model: string;
  finishReason: string;
  /** Empty when the provider reported no usage. */
  usage: Record<string, any>;
  toolCalls: ToolCall[];
  raw: Record<string, unknown>;
}

export interface ToolCallDelta {
  index: number;
  id?: string;
  type?: "function";
  function?: { name?: string; arguments?: string };
}

/** The last event of a stream is always "done"; a stream without it throws. */
export type StreamEvent =
  | { type: "text"; text: string }
  | { type: "tool_call"; toolCall: ToolCallDelta }
  | { type: "done"; response: Omit<ChatResponse, "raw"> };

export interface ModelObject {
  id: string;
  object: string;
  owned_by: string;
}

export declare class Relay {
  constructor(baseUrl?: string, opts?: { fetch?: typeof fetch; apiKey?: string; timeout?: number });
  ready(): Promise<boolean>;
  listModels(provider?: string): Promise<ModelObject[]>;
  embeddings(model: string, input: string | string[]): Promise<Record<string, unknown>>;
  chat(model: string, messages: ChatMessage[], opts?: ChatOptions): Promise<ChatResponse>;
  chatStream(model: string, messages: ChatMessage[], opts?: ChatOptions): AsyncGenerator<string>;
  chatStreamEvents(model: string, messages: ChatMessage[], opts?: ChatOptions): AsyncGenerator<StreamEvent>;
}

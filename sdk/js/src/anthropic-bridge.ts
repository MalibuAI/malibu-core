/**
 * Anthropic Messages <-> OpenAI Chat Completions conversion for the local
 * proxy (malibu-core#295).
 *
 * A TEE route serves /v1/chat/completions. The gateway converts Anthropic
 * /v1/messages itself for plaintext requests, but it cannot read an EHBP
 * body, so the proxy converts locally before sealing and converts the
 * decrypted reply back. The rules follow the gateway's converter
 * (gateway/internal/router/anthropic_messages.go) where they overlap.
 */

export class BridgeError extends Error {
  constructor(
    readonly status: number,
    readonly code: string,
    message: string,
  ) {
    super(message);
  }
}

type Json = null | boolean | number | string | Json[] | { [k: string]: Json };
type Obj = Record<string, unknown>;

const isObj = (v: unknown): v is Obj => v !== null && typeof v === "object" && !Array.isArray(v);

function bad(message: string): BridgeError {
  return new BridgeError(400, "unsupported_content_shape", message);
}

export interface ConvertedRequest {
  /** Chat Completions body to seal. */
  readonly chat: Obj;
  readonly model: string;
  readonly stream: boolean;
  readonly thinkingRequested: boolean;
  readonly maxTokens: number;
  /** Rough prompt size in tokens (bytes / 4), reported in message_start. */
  readonly promptEstimate: number;
}

function textOf(content: unknown, where: string, skipToolAdditions = false): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) throw bad(`${where} must be a string or content block array`);
  const parts: string[] = [];
  content.forEach((b, i) => {
    if (!isObj(b)) throw bad(`${where}[${i}] must be an object`);
    // A tool_addition block names a tool already listed in `tools`, which
    // the chat request carries in full, so it needs no message of its own.
    if (skipToolAdditions && b.type === "tool_addition") return;
    if (b.type !== "text") throw bad(`${where}[${i}].type ${JSON.stringify(b.type)} is not supported`);
    if (typeof b.text !== "string") throw bad(`${where}[${i}].text must be a string`);
    parts.push(b.text);
  });
  return parts.join("");
}

function imagePart(block: Obj, where: string): Obj {
  const src = isObj(block.source) ? block.source : {};
  if (src.type === "base64") {
    const mt = typeof src.media_type === "string" ? src.media_type.trim() : "";
    const data = typeof src.data === "string" ? src.data.trim() : "";
    if (!mt || !data) throw bad(`${where}: image source base64 media_type and data are required`);
    return { type: "image_url", image_url: { url: `data:${mt};base64,${data}` } };
  }
  if (src.type === "url") {
    const url = typeof src.url === "string" ? src.url.trim() : "";
    if (!url) throw bad(`${where}: image source url is required`);
    return { type: "image_url", image_url: { url } };
  }
  throw bad(`${where}: image source type ${JSON.stringify(src.type)} is not supported`);
}

function toolResultContent(content: unknown, isError: boolean, where: string): { text: string; images: Obj[] } {
  const prefix = isError ? "Tool error: " : "";
  if (content === undefined || content === null) return { text: prefix, images: [] };
  if (typeof content === "string") return { text: prefix + content, images: [] };
  if (!Array.isArray(content)) throw bad(`${where}.content must be a string or content block array`);
  let text = "";
  const images: Obj[] = [];
  content.forEach((p, i) => {
    if (!isObj(p)) throw bad(`${where}.content[${i}] must be an object`);
    if (p.type === "text") {
      if (typeof p.text !== "string") throw bad(`${where}.content[${i}].text must be a string`);
      text += p.text;
    } else if (p.type === "image") {
      images.push(imagePart(p, `${where}.content[${i}]`));
    } else {
      throw bad(`${where}.content[${i}].type ${JSON.stringify(p.type)} is not supported`);
    }
  });
  if (images.length > 0 && text === "") {
    text = `[Tool returned ${images.length} image${images.length === 1 ? "" : "s"}; attached in the following user message]`;
  }
  return { text: prefix + text, images };
}

function userBlocks(blocks: unknown[], where: string): Obj[] {
  const toolMsgs: Obj[] = [];
  const parts: Obj[] = [];
  const toolImages: Obj[] = [];
  let hasImage = false;
  let text = "";
  blocks.forEach((b, i) => {
    const at = `${where}[${i}]`;
    if (!isObj(b)) throw bad(`${at} must be an object`);
    switch (b.type) {
      case "text":
        if (typeof b.text !== "string") throw bad(`${at}.text must be a string`);
        if (b.text !== "") {
          text += b.text;
          parts.push({ type: "text", text: b.text });
        }
        break;
      case "image":
        hasImage = true;
        parts.push(imagePart(b, at));
        break;
      case "tool_result": {
        const id = typeof b.tool_use_id === "string" ? b.tool_use_id.trim() : "";
        if (!id) throw bad(`${at}.tool_use_id is required`);
        const r = toolResultContent(b.content, b.is_error === true, at);
        toolMsgs.push({ role: "tool", tool_call_id: id, content: r.text });
        toolImages.push(...r.images);
        break;
      }
      default:
        throw bad(`${at}.type ${JSON.stringify(b.type)} is not supported`);
    }
  });
  // Tool replies first, so assistant tool_calls stay next to their results.
  const out = [...toolMsgs];
  if (hasImage || toolImages.length > 0) {
    out.push({ role: "user", content: [...toolImages, ...parts] });
  } else if (text !== "") {
    out.push({ role: "user", content: text });
  }
  if (out.length === 0) throw bad(`${where}: user content produced no chat messages`);
  return out;
}

function assistantBlocks(blocks: unknown[], where: string): Obj[] {
  let text = "";
  const thinking: string[] = [];
  const toolCalls: Obj[] = [];
  blocks.forEach((b, i) => {
    const at = `${where}[${i}]`;
    if (!isObj(b)) throw bad(`${at} must be an object`);
    switch (b.type) {
      case "text":
        if (typeof b.text !== "string") throw bad(`${at}.text must be a string`);
        text += b.text;
        break;
      case "tool_use": {
        const id = typeof b.id === "string" ? b.id.trim() : "";
        const name = typeof b.name === "string" ? b.name.trim() : "";
        if (!id || !name) throw bad(`${at} tool_use id and name are required`);
        const input = b.input === undefined || b.input === null ? {} : b.input;
        if (!isObj(input)) throw bad(`${at}.input must be an object`);
        toolCalls.push({ id, type: "function", function: { name, arguments: JSON.stringify(input) } });
        break;
      }
      case "thinking":
        if (typeof b.thinking === "string" && b.thinking !== "") thinking.push(b.thinking);
        break;
      case "redacted_thinking":
        break;
      default:
        throw bad(`${at}.type ${JSON.stringify(b.type)} is not supported`);
    }
  });
  const msg: Obj = { role: "assistant", content: text };
  if (thinking.length > 0) msg.reasoning_content = thinking.join("\n");
  if (toolCalls.length > 0) {
    if (text === "") msg.content = null;
    msg.tool_calls = toolCalls;
  }
  return [msg];
}

function thinkingToEffort(raw: unknown): { requested: boolean; effort?: string } {
  if (raw === undefined || raw === null) return { requested: false };
  if (!isObj(raw)) throw bad("thinking must be an object");
  const budget = typeof raw.budget_tokens === "number" ? raw.budget_tokens : undefined;
  switch (raw.type) {
    case "enabled":
      return { requested: true, effort: budget !== undefined && budget >= 16384 ? "high" : "medium" };
    case "adaptive":
      return { requested: true, effort: "medium" };
    case "disabled":
      return { requested: false, effort: "none" };
    default:
      throw bad("thinking.type must be enabled, disabled or adaptive");
  }
}

function formatToResponseFormat(format: unknown, field: string): Obj | undefined {
  if (!isObj(format)) throw bad(`${field} must be an object`);
  switch (format.type) {
    case "text":
      return undefined;
    case "json_object":
      return { type: "json_object" };
    case "json_schema": {
      if (!isObj(format.schema)) throw bad(`${field}.schema must be an object`);
      const name = format.name === undefined || format.name === null ? "anthropic_output" : format.name;
      if (typeof name !== "string" || name.trim() === "") throw bad(`${field}.name must be a non-empty string`);
      const js: Obj = { name, schema: format.schema };
      if (typeof format.description === "string" && format.description !== "") js.description = format.description;
      if (typeof format.strict === "boolean") js.strict = format.strict;
      return { type: "json_schema", json_schema: js };
    }
    default:
      throw bad(`${field}.type ${JSON.stringify(format.type)} is not supported`);
  }
}

/** output_config.effort / .format and legacy output_format, as the gateway converts them. */
function applyOutputConfig(body: Obj, chat: Obj, existingEffort: string | undefined, thinkingType: unknown): void {
  const cfg = body.output_config;
  let format: Obj | undefined;
  if (cfg !== undefined && cfg !== null) {
    if (!isObj(cfg)) throw bad("output_config must be an object");
    if (cfg.effort !== undefined && cfg.effort !== null) {
      if (typeof cfg.effort !== "string") throw bad("output_config.effort must be a string");
      const effort = cfg.effort.trim().toLowerCase();
      if (!["low", "medium", "high", "xhigh", "max"].includes(effort)) {
        throw bad(`output_config.effort ${JSON.stringify(effort)} is not supported`);
      }
      if (existingEffort === "none") throw bad("output_config.effort cannot be set when thinking is disabled");
      if (thinkingType === "enabled" && effort !== existingEffort) {
        throw bad("output_config.effort conflicts with explicit thinking.type=enabled effort");
      }
      if (existingEffort === undefined || thinkingType === "adaptive") chat.reasoning_effort = effort;
    }
    if (cfg.format !== undefined && cfg.format !== null) format = formatToResponseFormat(cfg.format, "output_config.format");
  }
  if (body.output_format !== undefined && body.output_format !== null) {
    const legacy = formatToResponseFormat(body.output_format, "output_format");
    if (format !== undefined && JSON.stringify(format) !== JSON.stringify(legacy)) {
      throw bad("output_config.format and output_format must match when both are provided");
    }
    format = legacy;
  }
  if (format !== undefined) chat.response_format = format;
}

/** Rough token estimate: bytes / 4 for text, a fixed cost per image. */
function estimateTokens(value: unknown): number {
  let images = 0;
  const text = JSON.stringify(value, function (this: unknown, key: string, v: unknown) {
    if (key === "image_url" && isObj(v) && isObj(this) && this.type === "image_url") {
      images++;
      return undefined;
    }
    return v;
  });
  return Math.max(1, Math.ceil(Buffer.byteLength(text, "utf8") / 4) + images * 1600);
}

/**
 * Converts an Anthropic /v1/messages body to a /v1/chat/completions body.
 * Server-side (hosted) tools such as web_search are dropped: a
 * zero-data-retention TEE route refuses them, and the client runs every
 * other tool itself.
 */
export function anthropicToChat(body: unknown): ConvertedRequest {
  if (!isObj(body)) throw new BridgeError(400, "invalid_json", "request body must be a JSON object");
  const model = body.model;
  if (typeof model !== "string" || model.trim() === "") throw new BridgeError(400, "invalid_model", "model is required");
  const maxTokens = body.max_tokens;
  if (typeof maxTokens !== "number" || !Number.isInteger(maxTokens) || maxTokens < 1) {
    throw new BridgeError(400, "invalid_request", "max_tokens is required");
  }
  if (!Array.isArray(body.messages) || body.messages.length === 0) {
    throw new BridgeError(400, "invalid_request", "messages is required");
  }
  if (body.top_k !== undefined) throw bad("top_k is not supported");

  const messages: Obj[] = [];
  if (body.system !== undefined && body.system !== null) {
    const sys = textOf(body.system, "system");
    if (sys.trim() !== "") messages.push({ role: "system", content: sys });
  }
  // In-conversation system messages (Claude Code's reminders) are held back
  // until the next message that is not a tool reply, so they never separate
  // an assistant's tool_calls from the role:tool replies that must follow it.
  let pendingSystem: Obj[] = [];
  const emit = (msgs: Obj[]) => {
    for (const msg of msgs) {
      if (msg.role !== "tool" && pendingSystem.length > 0) {
        messages.push(...pendingSystem);
        pendingSystem = [];
      }
      messages.push(msg);
    }
  };
  body.messages.forEach((m, i) => {
    if (!isObj(m)) throw bad(`messages[${i}] must be an object`);
    const role = m.role;
    if (role === "system") {
      const text = textOf(m.content, `messages[${i}].content`, true);
      if (text.trim() !== "") pendingSystem.push({ role: "system", content: text });
      return;
    }
    if (role !== "user" && role !== "assistant") throw bad(`messages[${i}].role must be user, assistant or system`);
    if (typeof m.content === "string") {
      if (role === "user" && m.content === "") throw bad(`messages[${i}].content: user content produced no chat messages`);
      emit([{ role, content: m.content }]);
      return;
    }
    if (!Array.isArray(m.content)) throw bad(`messages[${i}].content must be a string or content block array`);
    const where = `messages[${i}].content`;
    emit(role === "assistant" ? assistantBlocks(m.content, where) : userBlocks(m.content, where));
  });
  messages.push(...pendingSystem);

  const stream = body.stream === true;
  const chat: Obj = { model, max_tokens: maxTokens, messages, stream };
  if (stream) chat.stream_options = { include_usage: true };
  if (body.temperature !== undefined) chat.temperature = body.temperature;
  if (body.top_p !== undefined) chat.top_p = body.top_p;
  if (Array.isArray(body.stop_sequences) && body.stop_sequences.length > 0) chat.stop = body.stop_sequences;
  const thinking = thinkingToEffort(body.thinking);
  if (thinking.effort) chat.reasoning_effort = thinking.effort;
  applyOutputConfig(body, chat, thinking.effort, isObj(body.thinking) ? body.thinking.type : undefined);

  const toolNames = new Set<string>();
  if (Array.isArray(body.tools) && body.tools.length > 0) {
    const tools: Obj[] = [];
    body.tools.forEach((t, i) => {
      if (!isObj(t)) throw bad(`tools[${i}] must be an object`);
      if (t.type !== undefined && t.type !== "custom") return; // hosted tool: dropped
      const name = typeof t.name === "string" ? t.name.trim() : "";
      if (!name) throw bad(`tools[${i}].name is required`);
      const fn: Obj = { name, parameters: isObj(t.input_schema) ? t.input_schema : { type: "object" } };
      if (typeof t.description === "string") fn.description = t.description;
      tools.push({ type: "function", function: fn });
      toolNames.add(name);
    });
    if (tools.length > 0) chat.tools = tools;
  }
  if (body.tool_choice !== undefined && body.tool_choice !== null) {
    const tc = body.tool_choice;
    if (!isObj(tc)) throw bad("tool_choice must be an object");
    if (typeof tc.disable_parallel_tool_use === "boolean") chat.parallel_tool_calls = !tc.disable_parallel_tool_use;
    switch (tc.type) {
      case undefined:
      case "auto":
        if (toolNames.size > 0) chat.tool_choice = "auto";
        break;
      case "any":
        if (toolNames.size === 0) throw new BridgeError(400, "invalid_tools", "tool_choice requires at least one function tool");
        chat.tool_choice = "required";
        break;
      case "none":
        chat.tool_choice = "none";
        break;
      case "tool": {
        const name = typeof tc.name === "string" ? tc.name.trim() : "";
        if (!toolNames.has(name)) throw new BridgeError(400, "invalid_tools", "tool_choice references an unavailable function");
        chat.tool_choice = { type: "function", function: { name } };
        break;
      }
      default:
        throw bad(`tool_choice.type ${JSON.stringify(tc.type)} is not supported`);
    }
  }
  const promptEstimate = estimateTokens([messages, chat.tools ?? null]);
  return { chat, model, stream, thinkingRequested: thinking.requested, maxTokens, promptEstimate };
}

/** Rough local token estimate for /v1/messages/count_tokens (nothing is sent). */
export function estimateInputTokens(body: unknown): number {
  return anthropicToChat(isObj(body) ? { ...body, max_tokens: 1 } : body).promptEstimate;
}

function stopReason(finish: unknown, hasToolCalls: boolean): string {
  switch (finish) {
    case "length":
      return "max_tokens";
    case "tool_calls":
    case "function_call":
      return "tool_use";
    case "content_filter":
      return "refusal";
    case "stop_sequence":
      return "stop_sequence";
    default:
      return hasToolCalls ? "tool_use" : "end_turn";
  }
}

function usageOf(u: unknown): { input_tokens: number; output_tokens: number; cache_read_input_tokens: number; cache_creation_input_tokens: number } {
  const o = isObj(u) ? u : {};
  const n = (v: unknown) => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? Math.floor(v) : 0);
  const details = isObj(o.prompt_tokens_details) ? o.prompt_tokens_details : {};
  const cached = n(details.cached_tokens);
  const prompt = n(o.prompt_tokens);
  return {
    input_tokens: Math.max(0, prompt - cached),
    output_tokens: n(o.completion_tokens),
    cache_read_input_tokens: cached,
    cache_creation_input_tokens: 0,
  };
}

function messageId(chatId: unknown): string {
  const raw = typeof chatId === "string" && /^[A-Za-z0-9_-]{1,96}$/.test(chatId) ? chatId : crypto.randomUUID().replace(/-/g, "");
  return `msg_${raw.replace(/^chatcmpl[-_]/, "")}`;
}

function reasoningText(msg: Obj): string {
  for (const k of ["reasoning_content", "reasoning"]) {
    if (typeof msg[k] === "string" && msg[k] !== "") return msg[k] as string;
  }
  return "";
}

/** Converts a decrypted Chat Completions reply to an Anthropic Messages reply. */
export function chatToAnthropic(chatBody: unknown, req: ConvertedRequest): Obj {
  if (!isObj(chatBody) || !Array.isArray(chatBody.choices) || chatBody.choices.length !== 1) {
    throw new BridgeError(502, "invalid_upstream_response", "upstream reply must contain exactly one choice");
  }
  const choice = chatBody.choices[0];
  const msg = isObj(choice) && isObj(choice.message) ? choice.message : {};
  const content: Obj[] = [];
  if (req.thinkingRequested) {
    const r = reasoningText(msg);
    if (r) content.push({ type: "thinking", thinking: r, signature: "" });
  }
  if (typeof msg.content === "string" && msg.content !== "") content.push({ type: "text", text: msg.content });
  if (typeof msg.refusal === "string" && msg.refusal.trim() !== "" && content.length === 0) {
    content.push({ type: "text", text: msg.refusal });
  }
  const calls = Array.isArray(msg.tool_calls) ? msg.tool_calls : [];
  const finish = isObj(choice) ? choice.finish_reason : undefined;
  if ((finish === "tool_calls" || finish === "function_call") && calls.length === 0) {
    throw new BridgeError(502, "invalid_upstream_response", "finish_reason tool_calls without a tool call");
  }
  const seenIds = new Set<string>();
  for (const [n, tc] of calls.entries()) {
    if (!isObj(tc) || !isObj(tc.function)) continue;
    const rawArgs = typeof tc.function.arguments === "string" ? tc.function.arguments : "";
    if (truncatedLastCall(rawArgs, n === calls.length - 1, finish)) continue;
    const id = typeof tc.id === "string" && tc.id.trim() !== "" ? tc.id.trim() : `toolu_${crypto.randomUUID().replace(/-/g, "")}`;
    const name = typeof tc.function.name === "string" ? tc.function.name : "";
    if (name.trim() === "") throw new BridgeError(502, "invalid_upstream_response", "upstream tool call has no name");
    const input = toolInput(rawArgs, "upstream tool call");
    if (seenIds.has(id)) throw new BridgeError(502, "invalid_upstream_response", "upstream tool call id is duplicated");
    seenIds.add(id);
    content.push({ type: "tool_use", id, name, input });
  }
  const refused = typeof msg.refusal === "string" && msg.refusal.trim() !== "" && calls.length === 0;
  return {
    id: messageId(chatBody.id),
    type: "message",
    role: "assistant",
    content,
    model: req.model,
    stop_reason: refused ? "refusal" : stopReason(finish, content.some((b) => b.type === "tool_use")),
    stop_sequence: null,
    usage: usageOf(chatBody.usage),
  };
}

/** Converts an OpenAI-shaped error body to the Anthropic error shape. */
export function chatErrorToAnthropic(status: number, raw: string): string {
  let message = `upstream returned HTTP ${status}`;
  let code = "";
  try {
    const parsed = JSON.parse(raw) as unknown;
    const err = isObj(parsed) && isObj(parsed.error) ? parsed.error : undefined;
    if (err && typeof err.message === "string") message = err.message;
    if (err && typeof err.code === "string") code = err.code;
  } catch {
    // not JSON: keep the generic message
  }
  const type =
    status === 401
      ? "authentication_error"
      : status === 402
        ? "billing_error"
        : status === 403
          ? "permission_error"
          : status === 404
            ? "not_found_error"
            : status === 413
              ? "request_too_large"
              : status === 429
                ? "rate_limit_error"
                : status === 529 || status === 503
                  ? "overloaded_error"
                  : status >= 500
                    ? "api_error"
                    : "invalid_request_error";
  return JSON.stringify({ type: "error", error: { type, message: code ? `${message} (${code})` : message } });
}

interface ToolState {
  id: string;
  name: string;
  args: string;
}

/** Largest SSE line or buffered tool-argument string the stream converter holds. */
const MAX_STREAM_BUFFER = 8 * 1024 * 1024;

/**
 * On finish_reason "length" the model may stop inside the last call's
 * arguments; that call is dropped and the reply ends with max_tokens, as the
 * gateway does. Any other unparsable arguments are refused.
 */
function truncatedLastCall(args: string, isLast: boolean, finish: unknown): boolean {
  if (!isLast || finish !== "length") return false;
  const t = args.trim();
  if (t === "") return false;
  try {
    JSON.parse(t);
    return false;
  } catch {
    return t.startsWith("{");
  }
}

function toolInput(args: string, what: string): Obj {
  const trimmed = args.trim();
  if (trimmed === "") return {};
  let parsed: unknown;
  try {
    parsed = JSON.parse(trimmed);
  } catch {
    throw new BridgeError(502, "invalid_upstream_response", `${what} arguments are not valid JSON`);
  }
  if (!isObj(parsed)) throw new BridgeError(502, "invalid_upstream_response", `${what} arguments are not a JSON object`);
  return parsed;
}

/**
 * Incremental converter from Chat Completions SSE to Anthropic Messages SSE.
 * Feed it decrypted bytes; it returns Anthropic event text to write.
 */
export class ChatStreamToAnthropic {
  private buf = "";
  private started = false;
  private finished = false;
  private nextIndex = 0;
  private openBlock: { kind: "text" | "thinking"; index: number } | null = null;
  /**
   * Tool calls are buffered by index and emitted whole at the end, so
   * interleaved parallel calls, a name that arrives late and malformed
   * arguments are all handled (or refused) before the client sees them.
   */
  private readonly tools = new Map<number, ToolState>();
  private lastToolIndex: number | null = null;
  private lastPing = Date.now();
  private toolBytes = 0;
  private finishReason: unknown = undefined;
  private usage: Obj | undefined;
  private id = messageId(undefined);

  constructor(private readonly req: ConvertedRequest) {}

  private ev(name: string, data: Json): string {
    return `event: ${name}\ndata: ${JSON.stringify(data)}\n\n`;
  }

  private start(chatId?: unknown): string {
    if (this.started) return "";
    this.started = true;
    if (chatId !== undefined) this.id = messageId(chatId);
    return this.ev("message_start", {
      type: "message_start",
      message: {
        id: this.id,
        type: "message",
        role: "assistant",
        content: [],
        model: this.req.model,
        stop_reason: null,
        stop_sequence: null,
        usage: {
          input_tokens: this.req.promptEstimate,
          output_tokens: 0,
          cache_read_input_tokens: 0,
          cache_creation_input_tokens: 0,
        },
      },
    });
  }

  private closeOpen(): string {
    let out = "";
    if (this.openBlock) {
      out += this.ev("content_block_stop", { type: "content_block_stop", index: this.openBlock.index });
      this.openBlock = null;
    }
    return out;
  }

  private textDelta(kind: "text" | "thinking", text: string): string {
    if (text === "") return "";
    let out = "";
    if (!this.openBlock || this.openBlock.kind !== kind) {
      out += this.closeOpen();
      const index = this.nextIndex++;
      this.openBlock = { kind, index };
      out += this.ev("content_block_start", {
        type: "content_block_start",
        index,
        content_block: kind === "text" ? { type: "text", text: "" } : { type: "thinking", thinking: "", signature: "" },
      });
    }
    out += this.ev("content_block_delta", {
      type: "content_block_delta",
      index: this.openBlock!.index,
      delta: kind === "text" ? { type: "text_delta", text } : { type: "thinking_delta", thinking: text },
    });
    return out;
  }

  private toolDelta(tc: Obj): void {
    const fn = isObj(tc.function) ? tc.function : {};
    const id = typeof tc.id === "string" && tc.id !== "" ? tc.id : undefined;
    let idx: number;
    if (typeof tc.index === "number" && Number.isInteger(tc.index) && tc.index >= 0) {
      idx = tc.index;
    } else if (id !== undefined && [...this.tools.entries()].some(([, t]) => t.id === id)) {
      idx = [...this.tools.entries()].find(([, t]) => t.id === id)![0];
    } else if (this.lastToolIndex !== null && id === undefined) {
      idx = this.lastToolIndex; // a continuation without an index
    } else {
      idx = this.tools.size === 0 ? 0 : Math.max(...this.tools.keys()) + 1;
    }
    let state = this.tools.get(idx);
    if (!state) {
      if (this.tools.size >= 128) throw new BridgeError(502, "invalid_upstream_response", "too many tool calls");
      state = { id: id ?? "", name: "", args: "" };
      this.tools.set(idx, state);
    } else if (id !== undefined && state.id !== "" && id !== state.id) {
      throw new BridgeError(502, "invalid_upstream_response", "tool call id changed within one call");
    }
    if (id !== undefined && state.id === "") state.id = id;
    if (typeof fn.name === "string" && fn.name !== "") state.name = fn.name;
    if (typeof fn.arguments === "string") {
      state.args += fn.arguments;
      this.toolBytes += fn.arguments.length;
      if (this.toolBytes > MAX_STREAM_BUFFER) throw new BridgeError(502, "invalid_upstream_response", "tool call arguments too large");
    }
    this.lastToolIndex = idx;
  }

  private emitTools(): string {
    let out = "";
    const indices = [...this.tools.keys()].sort((x, y) => x - y);
    const seen = new Set<string>();
    for (const [n, i] of indices.entries()) {
      const t = this.tools.get(i)!;
      if (truncatedLastCall(t.args, n === indices.length - 1, this.finishReason)) continue;
      if (t.name.trim() === "") throw new BridgeError(502, "invalid_upstream_response", "upstream tool call has no name");
      const input = toolInput(t.args, "upstream tool call");
      if (t.id !== "") {
        if (seen.has(t.id)) throw new BridgeError(502, "invalid_upstream_response", "upstream tool call id is duplicated");
        seen.add(t.id);
      }
      const id = t.id !== "" ? t.id : `toolu_${crypto.randomUUID().replace(/-/g, "")}`;
      const index = this.nextIndex++;
      out += this.ev("content_block_start", {
        type: "content_block_start",
        index,
        content_block: { type: "tool_use", id, name: t.name, input: {} },
      });
      out += this.ev("content_block_delta", {
        type: "content_block_delta",
        index,
        delta: { type: "input_json_delta", partial_json: JSON.stringify(input) },
      });
      out += this.ev("content_block_stop", { type: "content_block_stop", index });
    }
    return out;
  }

  private handleChunk(chunk: Obj): string {
    let out = this.start(chunk.id);
    if (isObj(chunk.usage)) this.usage = chunk.usage;
    const choices = Array.isArray(chunk.choices) ? chunk.choices : [];
    for (const c of choices) {
      if (!isObj(c)) continue;
      const delta = isObj(c.delta) ? c.delta : {};
      if (this.req.thinkingRequested) {
        const r = reasoningText(delta);
        if (r) out += this.textDelta("thinking", r);
      }
      if (typeof delta.content === "string") out += this.textDelta("text", delta.content);
      if (Array.isArray(delta.tool_calls)) {
        for (const tc of delta.tool_calls) if (isObj(tc)) this.toolDelta(tc);
        // Tool calls are emitted at the end; keep idle-timeout clients alive meanwhile.
        if (Date.now() - this.lastPing >= 5_000) {
          this.lastPing = Date.now();
          out += this.ev("ping", { type: "ping" });
        }
      }
      if (c.finish_reason !== undefined && c.finish_reason !== null) this.finishReason = c.finish_reason;
    }
    return out;
  }

  /** Feed decrypted upstream bytes; returns Anthropic SSE text (may be ""). */
  push(text: string): string {
    this.buf += text;
    let out = "";
    let nl: number;
    if (this.buf.length > MAX_STREAM_BUFFER && this.buf.indexOf("\n") < 0) {
      throw new BridgeError(502, "invalid_upstream_response", "upstream stream line too long");
    }
    while ((nl = this.buf.indexOf("\n")) >= 0) {
      const line = this.buf.slice(0, nl).replace(/\r$/, "");
      this.buf = this.buf.slice(nl + 1);
      if (!line.startsWith("data:")) continue;
      const data = line.slice(5).trim();
      if (data === "" || data === "[DONE]") continue;
      let parsed: unknown;
      try {
        parsed = JSON.parse(data);
      } catch {
        throw new BridgeError(502, "invalid_upstream_response", "upstream stream sent malformed JSON");
      }
      if (isObj(parsed) && parsed.error !== undefined) {
        throw new BridgeError(502, "upstream_stream_error", "upstream stream reported an error");
      }
      if (isObj(parsed)) out += this.handleChunk(parsed);
    }
    return out;
  }

  /** Call once the upstream stream ended cleanly. */
  end(): string {
    if (this.finished) return "";
    // A final line without a trailing newline still counts.
    let out = this.buf.trim() !== "" ? this.push("\n") : "";
    if (this.finishReason === undefined) {
      throw new BridgeError(502, "upstream_stream_truncated", "upstream stream ended without a finish reason");
    }
    const hasTools = this.tools.size > 0;
    if ((this.finishReason === "tool_calls" || this.finishReason === "function_call") && !hasTools) {
      throw new BridgeError(502, "invalid_upstream_response", "finish_reason tool_calls without a tool call");
    }
    this.finished = true;
    out += this.start();
    out += this.closeOpen();
    const before = this.nextIndex;
    out += this.emitTools();
    const emittedTools = this.nextIndex > before;
    const usage = usageOf(this.usage);
    out += this.ev("message_delta", {
      type: "message_delta",
      delta: { stop_reason: stopReason(this.finishReason, emittedTools), stop_sequence: null },
      usage: { output_tokens: usage.output_tokens, input_tokens: usage.input_tokens, cache_read_input_tokens: usage.cache_read_input_tokens },
    });
    out += this.ev("message_stop", { type: "message_stop" });
    return out;
  }
}

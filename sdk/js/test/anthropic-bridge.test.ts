import assert from "node:assert/strict";
import { describe, it } from "node:test";

import {
  anthropicToChat,
  BridgeError,
  ChatStreamToAnthropic,
  chatErrorToAnthropic,
  chatToAnthropic,
  estimateInputTokens,
} from "../src/anthropic-bridge.js";

const base = { model: "m", max_tokens: 100 };

describe("anthropic bridge: requests", () => {
  it("converts images, thinking, stop sequences and tool choice", () => {
    const { chat, thinkingRequested } = anthropicToChat({
      ...base,
      thinking: { type: "enabled", budget_tokens: 20000 },
      stop_sequences: ["END"],
      temperature: 0.2,
      tools: [{ name: "t", input_schema: { type: "object" } }],
      tool_choice: { type: "tool", name: "t", disable_parallel_tool_use: true },
      messages: [
        {
          role: "user",
          content: [
            { type: "image", source: { type: "base64", media_type: "image/png", data: "AAAA" } },
            { type: "text", text: "what is this?" },
          ],
        },
        { role: "assistant", content: [{ type: "thinking", thinking: "hmm", signature: "s" }, { type: "text", text: "a dot" }] },
      ],
    });
    assert.equal(thinkingRequested, true);
    assert.equal(chat.reasoning_effort, "high");
    assert.deepEqual(chat.stop, ["END"]);
    assert.equal(chat.temperature, 0.2);
    assert.deepEqual(chat.tool_choice, { type: "function", function: { name: "t" } });
    assert.equal(chat.parallel_tool_calls, false);
    assert.deepEqual(chat.messages, [
      {
        role: "user",
        content: [
          { type: "image_url", image_url: { url: "data:image/png;base64,AAAA" } },
          { type: "text", text: "what is this?" },
        ],
      },
      { role: "assistant", content: "a dot", reasoning_content: "hmm" },
    ]);
  });

  it("keeps Claude Code's in-conversation system messages and output_config", () => {
    const { chat } = anthropicToChat({
      ...base,
      thinking: { type: "adaptive", display: "omitted" },
      output_config: { effort: "low", format: { type: "json_schema", schema: { type: "object" } } },
      context_management: { edits: [] },
      metadata: { user_id: "u" },
      messages: [
        { role: "user", content: [{ type: "text", text: "hi" }] },
        { role: "system", content: [{ type: "text", text: "reminder", cache_control: { type: "ephemeral" } }] },
        { role: "system", content: [{ type: "tool_addition", tool: { type: "custom", name: "t" } }] },
      ],
    });
    assert.deepEqual(chat.messages, [
      { role: "user", content: "hi" },
      { role: "system", content: "reminder" },
    ]);
    assert.equal(chat.reasoning_effort, "low");
    assert.deepEqual(chat.response_format, { type: "json_schema", json_schema: { name: "anthropic_output", schema: { type: "object" } } });
    assert.equal(chat.context_management, undefined);
    assert.equal(chat.metadata, undefined);
  });

  it("puts tool results before user text and marks errors", () => {
    const { chat } = anthropicToChat({
      ...base,
      messages: [
        {
          role: "user",
          content: [
            { type: "text", text: "next" },
            { type: "tool_result", tool_use_id: "a", is_error: true, content: [{ type: "text", text: "boom" }] },
          ],
        },
      ],
    });
    assert.deepEqual(chat.messages, [
      { role: "tool", tool_call_id: "a", content: "Tool error: boom" },
      { role: "user", content: "next" },
    ]);
  });

  it("refuses shapes it cannot convert", () => {
    for (const body of [
      { ...base, messages: [] },
      { model: "m", messages: [{ role: "user", content: "x" }] },
      { ...base, top_k: 3, messages: [{ role: "user", content: "x" }] },
      { ...base, messages: [{ role: "tool", content: "x" }] },
      { ...base, output_config: { effort: "huge" }, messages: [{ role: "user", content: "x" }] },
      { ...base, messages: [{ role: "user", content: [{ type: "document" }] }] },
      { ...base, tool_choice: { type: "any" }, messages: [{ role: "user", content: "x" }] },
      { ...base, tool_choice: { type: "tool", name: "missing" }, tools: [{ name: "t" }], messages: [{ role: "user", content: "x" }] },
    ]) {
      assert.throws(() => anthropicToChat(body), BridgeError, JSON.stringify(body));
    }
  });

  it("estimates tokens without max_tokens", () => {
    assert.ok(estimateInputTokens({ model: "m", messages: [{ role: "user", content: "x".repeat(400) }] }) >= 100);
  });
});

describe("anthropic bridge: replies", () => {
  const req = anthropicToChat({ ...base, thinking: { type: "adaptive" }, messages: [{ role: "user", content: "x" }] });

  it("converts reasoning, text and stop reasons", () => {
    const msg = chatToAnthropic(
      {
        id: "chatcmpl-1",
        choices: [{ message: { content: "hi", reasoning_content: "thought" }, finish_reason: "length" }],
        usage: { prompt_tokens: 10, completion_tokens: 3, prompt_tokens_details: { cached_tokens: 4 } },
      },
      req,
    );
    assert.equal(msg.id, "msg_1");
    assert.deepEqual(msg.content, [
      { type: "thinking", thinking: "thought", signature: "" },
      { type: "text", text: "hi" },
    ]);
    assert.equal(msg.stop_reason, "max_tokens");
    assert.deepEqual(msg.usage, { input_tokens: 6, output_tokens: 3, cache_read_input_tokens: 4, cache_creation_input_tokens: 0 });
  });

  it("refuses malformed replies and tool arguments", () => {
    assert.throws(() => chatToAnthropic({ choices: [] }, req), BridgeError);
    assert.throws(
      () => chatToAnthropic({ choices: [{ message: { tool_calls: [{ id: "a", function: { name: "t", arguments: "{bad" } }] } }] }, req),
      BridgeError,
    );
  });

  it("maps OpenAI error bodies to Anthropic error types", () => {
    assert.deepEqual(JSON.parse(chatErrorToAnthropic(429, '{"error":{"message":"slow down"}}')), {
      type: "error",
      error: { type: "rate_limit_error", message: "slow down" },
    });
    assert.equal(JSON.parse(chatErrorToAnthropic(503, "<html>")).error.type, "overloaded_error");
  });

  it("streams reasoning as a thinking block and refuses a stream with no finish reason", () => {
    const t = new ChatStreamToAnthropic(req);
    let out = t.push('data: {"id":"chatcmpl-9","choices":[{"delta":{"reasoning_content":"a"}}]}\n');
    out += t.push('\ndata: {"choices":[{"delta":{"content":"b"},"finish_reason":"stop"}]}\n\n');
    out += t.end();
    const kinds = [...out.matchAll(/^event: (.*)$/gm)].map((m) => m[1]);
    assert.deepEqual(kinds, [
      "message_start",
      "content_block_start",
      "content_block_delta",
      "content_block_stop",
      "content_block_start",
      "content_block_delta",
      "content_block_stop",
      "message_delta",
      "message_stop",
    ]);
    assert.match(out, /"id":"msg_9"/);
    assert.match(out, /"stop_reason":"end_turn"/);

    const cut = new ChatStreamToAnthropic(req);
    cut.push('data: {"choices":[{"delta":{"content":"b"}}]}\n\n');
    assert.throws(() => cut.end(), BridgeError);
    assert.throws(() => new ChatStreamToAnthropic(req).push('data: {"error":{"message":"x"}}\n\n'), BridgeError);
  });
});

describe("anthropic bridge: review edge cases", () => {
  const req = anthropicToChat({ ...base, messages: [{ role: "user", content: "x" }] });
  const events = (out: string) => [...out.matchAll(/^event: (.*)\ndata: (.*)$/gm)].map((m) => ({ event: m[1], data: JSON.parse(m[2]!) }));
  const line = (o: unknown) => `data: ${JSON.stringify(o)}\n\n`;
  const tc = (calls: unknown[], finish: string | null = null) => line({ choices: [{ delta: { tool_calls: calls }, finish_reason: finish }] });

  it("keeps interleaved parallel tool calls apart", () => {
    const t = new ChatStreamToAnthropic(req);
    let out = t.push(tc([{ index: 0, id: "a", function: { name: "f", arguments: "" } }]));
    out += t.push(tc([{ index: 1, id: "b", function: { name: "g", arguments: "" } }]));
    out += t.push(tc([{ index: 0, function: { arguments: '{"x":1}' } }]));
    out += t.push(tc([{ index: 1, function: { arguments: '{"y":2}' } }], "tool_calls"));
    out += t.end();
    const starts = events(out).filter((e) => e.event === "content_block_start").map((e) => e.data.content_block);
    const inputs = events(out)
      .filter((e) => e.data.delta?.type === "input_json_delta")
      .map((e) => JSON.parse(e.data.delta.partial_json));
    assert.deepEqual(starts.map((b: { id: string; name: string }) => [b.id, b.name]), [["a", "f"], ["b", "g"]]);
    assert.deepEqual(inputs, [{ x: 1 }, { y: 2 }]);
    assert.match(out, /"stop_reason":"tool_use"/);
  });

  it("waits for a tool name that arrives late, and continues calls without an index", () => {
    const t = new ChatStreamToAnthropic(req);
    t.push(tc([{ index: 0, id: "a", function: { arguments: '{"q":' } }]));
    t.push(tc([{ index: 0, function: { name: "late", arguments: "1}" } }]));
    t.push(tc([{ id: "b", function: { name: "second", arguments: "{}" } }], "tool_calls"));
    const starts = events(t.end()).filter((e) => e.event === "content_block_start").map((e) => e.data.content_block.name);
    assert.deepEqual(starts, ["late", "second"]);
  });

  it("refuses an id change within a call, bad arguments, a nameless call and tool_calls without calls", () => {
    const changed = new ChatStreamToAnthropic(req);
    changed.push(tc([{ index: 0, id: "a", function: { name: "f" } }]));
    assert.throws(() => changed.push(tc([{ index: 0, id: "z", function: { arguments: "{}" } }])), BridgeError);

    for (const args of ["{bad", "[1]"]) {
      const t = new ChatStreamToAnthropic(req);
      t.push(tc([{ index: 0, id: "a", function: { name: "f", arguments: args } }], "tool_calls"));
      assert.throws(() => t.end(), BridgeError, args);
    }
    const nameless = new ChatStreamToAnthropic(req);
    nameless.push(tc([{ index: 0, id: "a", function: { arguments: "{}" } }], "tool_calls"));
    assert.throws(() => nameless.end(), BridgeError);

    const empty = new ChatStreamToAnthropic(req);
    empty.push(line({ choices: [{ delta: {}, finish_reason: "tool_calls" }] }));
    assert.throws(() => empty.end(), BridgeError);
    assert.throws(() => chatToAnthropic({ choices: [{ message: { content: "x" }, finish_reason: "tool_calls" }] }, req), BridgeError);
    assert.throws(
      () => chatToAnthropic({ choices: [{ message: { tool_calls: [{ id: "a", function: { name: "t", arguments: "[1]" } }] } }] }, req),
      BridgeError,
    );
  });

  it("parses a final line that has no trailing newline", () => {
    const t = new ChatStreamToAnthropic(req);
    t.push('data: {"choices":[{"delta":{"content":"hi"}}]}\n\n');
    t.push('data: {"choices":[{"delta":{},"finish_reason":"stop"}]}');
    assert.match(t.end(), /"stop_reason":"end_turn"/);
  });

  it("reports a prompt estimate in message_start", () => {
    const out = new ChatStreamToAnthropic(req).push(line({ choices: [{ delta: { content: "a" } }] }));
    assert.ok(events(out)[0]!.data.message.usage.input_tokens >= 1);
  });

  it("keeps tool_use blocks when a refusal accompanies them", () => {
    const msg = chatToAnthropic(
      { choices: [{ message: { refusal: "no", tool_calls: [{ id: "a", function: { name: "t", arguments: "{}" } }] }, finish_reason: "tool_calls" }] },
      req,
    );
    assert.equal(msg.stop_reason, "tool_use");
  });

  it("holds system reminders until after tool replies, and refuses empty content and max_tokens 0", () => {
    const { chat } = anthropicToChat({
      ...base,
      messages: [
        { role: "user", content: "go" },
        { role: "assistant", content: [{ type: "tool_use", id: "t1", name: "f", input: {} }] },
        { role: "system", content: "reminder" },
        { role: "user", content: [{ type: "tool_result", tool_use_id: "t1", content: "ok" }, { type: "text", text: "next" }] },
        { role: "system", content: "trailing" },
      ],
    });
    assert.deepEqual(
      (chat.messages as Array<{ role: string }>).map((m) => m.role),
      ["user", "assistant", "tool", "system", "user", "system"],
    );
    assert.throws(() => anthropicToChat({ ...base, messages: [{ role: "user", content: [] }] }), BridgeError);
    assert.throws(() => anthropicToChat({ ...base, max_tokens: 0, messages: [{ role: "user", content: "x" }] }), BridgeError);
  });

  it("drops a tool call cut off by max_tokens and keeps the complete ones, like the gateway", () => {
    const t = new ChatStreamToAnthropic(req);
    t.push(tc([{ index: 0, id: "a", function: { name: "f", arguments: "{}" } }]));
    t.push(tc([{ index: 1, id: "b", function: { name: "g", arguments: '{"x":' } }], "length"));
    const out = t.end();
    const starts = events(out).filter((e) => e.event === "content_block_start").map((e) => e.data.content_block.id);
    assert.deepEqual(starts, ["a"]);
    assert.match(out, /"stop_reason":"max_tokens"/);

    const msg = chatToAnthropic(
      {
        choices: [
          {
            message: { tool_calls: [{ id: "a", function: { name: "f", arguments: "{}" } }, { id: "b", function: { name: "g", arguments: '{"x":' } }] },
            finish_reason: "length",
          },
        ],
      },
      req,
    );
    assert.deepEqual((msg.content as Array<{ id: string }>).map((b) => b.id), ["a"]);
    assert.equal(msg.stop_reason, "max_tokens");
  });

  it("refuses duplicate tool call ids", () => {
    const t = new ChatStreamToAnthropic(req);
    t.push(tc([{ index: 0, id: "a", function: { name: "f", arguments: "{}" } }]));
    t.push(tc([{ index: 1, id: "a", function: { name: "g", arguments: "{}" } }], "tool_calls"));
    assert.throws(() => t.end(), BridgeError);
    assert.throws(
      () =>
        chatToAnthropic(
          { choices: [{ message: { tool_calls: [{ id: "a", function: { name: "f" } }, { id: "a", function: { name: "g" } }] }, finish_reason: "tool_calls" }] },
          req,
        ),
      BridgeError,
    );
  });

  it("counts images at a fixed cost, refuses an empty user string, and ignores max_tokens in count_tokens", () => {
    const img = { type: "image", source: { type: "base64", media_type: "image/png", data: "A".repeat(1_000_000) } };
    const n = estimateInputTokens({ model: "m", messages: [{ role: "user", content: [img] }] });
    assert.ok(n >= 1600 && n < 2000, String(n));
    const schemaOnly = estimateInputTokens({
      model: "m",
      tools: [{ name: "t", input_schema: { type: "object", properties: { image_url: { type: "string" } } } }],
      messages: [{ role: "user", content: "hi" }],
    });
    assert.ok(schemaOnly < 200, `a schema property named image_url is not an image: ${schemaOnly}`);
    assert.throws(() => anthropicToChat({ ...base, messages: [{ role: "user", content: "" }] }), BridgeError);
    assert.ok(estimateInputTokens({ model: "m", max_tokens: 0, messages: [{ role: "user", content: "hi" }] }) >= 1);
  });
});

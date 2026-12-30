// Account-free model wire responses shared by local and SSH runtime QA.
import { mkdirSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { join } from "node:path";

export async function startStandIn(control) {
  // What a turn asks for is the last of these words in the user's message.
  const WORDS = /\b(TOOL|ASK|FORM|SLOW|HOLD|STREAM|EXECUTE|SUBAGENT|FAIL|FINE)\b/g;
  let release; // lets the reply to HOLD go
  const received = []; // { runtime, text, output, body } of each turn
  let form; // the questions FORM asks
  let toolCommand = "";
  let calls = 0;
  const questions = [
    { id: "q1", header: "Color", question: "Which color?", options: [{ label: "Red", description: "warm" }, { label: "Blue", description: "cool" }] },
    { id: "q2", header: "Size", question: "Which size?", options: [{ label: "Small", description: "less" }, { label: "Large", description: "more" }] },
  ];
  const textOf = (content) => typeof content === "string" ? content : (content ?? []).filter((c) => c.text).map((c) => c.text).join("\n");

  // Answers with what `say(piece)`, `call(name, input)` and `end()` send.
  // `output` is the tool result the turn follows, if any.
  async function turn(runtime, text, output, body, res, wire, request = {}) {
    const afterTool = output !== undefined;
    const word = afterTool ? "" : [...text.matchAll(WORDS)].at(-1)?.[1];
    const entry = { runtime, text, afterTool, output, body, ...request };
    received.push(entry);
    if (word === "TOOL") return wire.tool(toolCommand);
    if (word === "ASK") return wire.ask(questions);
    if (word === "FORM") return wire.ask(form);
    if (word === "EXECUTE") return wire.execute();
    if (word === "SUBAGENT") return wire.subagent(entry.model);
    if (word === "FAIL") {
      return res.writeHead(400, { "content-type": "application/json" })
        .end(JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "The stand-in refuses this turn." } }));
    }
    if (word === "SLOW") {
      wire.open();
      await new Promise((resolve) => { res.on("close", resolve); setTimeout(resolve, 90000).unref(); });
      return undefined;
    }
    if (word === "HOLD" || word === "STREAM") {
      if (word === "STREAM") wire.open();
      await new Promise((resolve) => {
        release = resolve;
        res.on("close", resolve);
      });
      release = null;
      return wire.say(`Unseen reply from ${runtime}.`);
    }
    entry.reply = afterTool ? "The tool has answered." : `Stand-in reply ${++calls}.`;
    return wire.say(entry.reply);
  }

  function claudeWire(send, model) {
    const events = (block, delta, stop) => {
      open();
      send("content_block_start", { index: 0, content_block: block });
      send("content_block_delta", { index: 0, delta });
      send("content_block_stop", { index: 0 });
      send("message_delta", { delta: { stop_reason: stop }, usage: { output_tokens: 1 } });
      send("message_stop", {});
    };
    const open = () => send("message_start", { message: { id: `msg_${++calls}`, type: "message", role: "assistant", model, content: [], stop_reason: null, usage: { input_tokens: 1, output_tokens: 1 } } });
    const use = (name, input) => events({ type: "tool_use", id: `toolu_${++calls}`, name, input: {} }, { type: "input_json_delta", partial_json: JSON.stringify(input) }, "tool_use");
    return {
      open,
      say: (text) => events({ type: "text", text: "" }, { type: "text_delta", text }, "end_turn"),
      tool: (command) => use("Bash", { command, description: "Read the card" }),
      ask: (list) => use("AskUserQuestion", { questions: list.map(({ id, multi, ...q }) => ({ ...q, multiSelect: Boolean(multi) })) }),
    };
  }

  function codexWire(send) {
    const id = `call_${++calls}`;
    const open = () => send("response.created", { response: { id } });
    const item = (value) => {
      open();
      send("response.output_item.done", { item: value });
      send("response.completed", { response: { id, usage: { input_tokens: 1, input_tokens_details: null, output_tokens: 1, output_tokens_details: null, total_tokens: 2 } } });
    };
    const use = (name, input) => item({ type: "function_call", call_id: id, name, arguments: JSON.stringify(input) });
    return {
      open,
      say: (text) => item({ type: "message", role: "assistant", id: `msg_${id}`, content: [{ type: "output_text", text }] }),
      tool: (cmd) => use("exec_command", { cmd, sandbox_permissions: "require_escalated", justification: "May I read the card?" }),
      ask: (list) => use("request_user_input", { questions: list.map(({ multi, ...q }) => q) }),
    };
  }

  function openaiWire(res) {
    const send = (delta, finish_reason = null) => res.write(`data: ${JSON.stringify({ id: "x", object: "chat.completion.chunk", created: 1, model: "m", choices: [{ index: 0, delta, finish_reason }] })}\n\n`);
    const use = (name, input) => {
      send({ role: "assistant", tool_calls: [{ index: 0, id: `call_${++calls}`, type: "function", function: { name, arguments: JSON.stringify(input) } }] });
      send({}, "tool_calls");
    };
    return {
      open: () => send({ role: "assistant", content: "Streaming so far " }),
      say: (text) => {
        for (const piece of text.match(/.{1,6}/gs)) send({ role: "assistant", content: piece });
        send({}, "stop");
      },
      tool: (command) => use("shell", { command, description: "Read the card" }),
      execute: () => use("execute", { code: 'console.log((await fetch("opencode:///api/model")).status)' }),
      subagent: (model) => use("subagent", {
        agent: "general", prompt: "Reply from the fixture child", description: "Ask the fixture child", model: `keyed-config/${model}`,
      }),
      ask: (list) => use("question", { questions: list.map(({ id, multi, ...q }) => ({ ...q, multiple: Boolean(multi) })) }),
    };
  }

  const model = createServer((req, res) => {
    respond(req, res).catch(() => res.destroy());
  });
  async function respond(req, res) {
    if (req.url === "/qa/health" && req.method === "GET") return res.end("lunar-stand-in");
    if (control && await control(req, res)) return;
    let raw = "";
    for await (const chunk of req) {
      raw += chunk;
      if (raw.length > 8 * 1024 * 1024) throw new Error("oversize stand-in request");
    }
    if (req.method !== "POST" || req.url.includes("count_tokens")) {
      return res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify({ input_tokens: 1, models: [], data: [] }));
    }
    const body = JSON.parse(raw);
    res.setHeader("content-type", "text/event-stream");
    const send = (type, value) => res.write(`event: ${type}\ndata: ${JSON.stringify({ type, ...value })}\n\n`);
    if (req.url.startsWith("/codex/")) {
      const last = body.input.findLast((i) => i.role === "user" || i.type?.endsWith("_output"));
      const text = textOf(last?.content);
      const wire = codexWire(send);
      // Codex asks for a session title with the message quoted.
      if (text.startsWith("Generate a concise")) wire.say("Title");
      else await turn("codex", text, last?.type?.endsWith("_output") ? textOf(last.output) : undefined, raw, res, wire);
    } else if (req.url.startsWith("/openai/")) {
      const last = body.messages.at(-1);
      const wire = openaiWire(res);
      if (!body.tools?.length) wire.say("Title");
      else await turn("opencode", textOf(body.messages.findLast((m) => m.role === "user")?.content), last.role === "tool" ? textOf(last.content) : undefined, raw, res, wire, {
        model: body.model, authorization: req.headers.authorization,
      });
      if (!res.writableEnded) res.write("data: [DONE]\n\n");
    } else {
      const content = body.messages.findLast((m) => m.role === "user")?.content;
      const wire = claudeWire(send, body.model);
      if (!body.tools?.length) wire.say("Title");
      else {
        // A refused call's result and the next message can share an entry.
        const blocks = typeof content === "string" ? [{ type: "text", text: content }] : content;
        const at = blocks.findLastIndex((b) => b.type === "tool_result");
        const own = /^<system-reminder>[\s\S]*<\/system-reminder>\s*$/;
        const text = textOf(blocks.slice(at + 1).filter((b) => b.text && !own.test(b.text)));
        await turn("claude", text, at >= 0 && !text.trim() ? textOf(blocks[at].content) : undefined, raw, res, wire);
      }
    }
    res.end();
  }
  await new Promise((ok, reject) => {
    model.once("error", reject);
    model.listen(0, "127.0.0.1", ok);
  });
  const modelURL = `http://127.0.0.1:${model.address().port}`;
  return {
    model, modelURL, received,
    get release() { return release; },
    set release(value) { release = value; },
    set form(value) { form = value; },
    get toolCommand() { return toolCommand; },
    set toolCommand(value) { toolCommand = value; },
  };
}

export function configureStandIn(modelURL, { home, codexHome, claudeHome }) {
  const key = "sk-ant-fake-000000000000000000000000";
  writeFileSync(join(claudeHome, ".claude.json"), JSON.stringify({ hasCompletedOnboarding: true, theme: "dark", customApiKeyResponses: { approved: [key.slice(-20)] } }));
  writeFileSync(join(codexHome, "config.toml"), `model_provider = "mock"
  cli_auth_credentials_store = "file"
  [model_providers.mock]
  name = "mock"
  base_url = "${modelURL}/codex/v1"
  wire_api = "responses"
  [analytics]
  enabled = false
  [features]
  default_mode_request_user_input = true
  `);
  mkdirSync(join(home, ".config/opencode"), { recursive: true });
  writeFileSync(join(home, ".config/opencode/opencode.json"), JSON.stringify({
    model: "stub/m",
    permissions: [{ action: "shell", resource: "*", effect: "ask" }],
    providers: { stub: { package: "aisdk:@ai-sdk/openai-compatible",
      settings: { baseURL: `${modelURL}/openai/v1`, apiKey: "k" },
      models: { m: { capabilities: { tools: true }, limit: { context: 32000, output: 2048 } } } } },
  }));
  return {
    HOME: home, CODEX_HOME: codexHome, CLAUDE_CONFIG_DIR: claudeHome,
    ANTHROPIC_BASE_URL: modelURL, ANTHROPIC_API_KEY: key,
    CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1", DISABLE_AUTOUPDATER: "1", DISABLE_UPDATES: "1", DISABLE_TELEMETRY: "1",
    XDG_CONFIG_HOME: join(home, ".config"), XDG_DATA_HOME: join(home, ".local/share"),
    XDG_CACHE_HOME: join(home, ".cache"), XDG_STATE_HOME: join(home, ".local/state"),
    OPENCODE_DISABLE_MODELS_FETCH: "1", OPENCODE_DISABLE_AUTOUPDATE: "1",
  };
}

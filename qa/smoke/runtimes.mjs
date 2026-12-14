// The packaged app in a browser, driving the installed claude, codex and
// opencode through whole conversations. A loopback server stands in for every
// model, and the CLIs get disposable profiles and an environment built from
// nothing, so no account, quota or provider is involved. `make integration` runs
// it under offline.sh. Runtime detection and the folder chooser are stubbed:
// onboarding.mjs, real.mjs and folders.mjs cover those.
import { execFileSync } from "node:child_process";
import { accessSync, chmodSync, constants, mkdirSync, mkdtempSync, readFileSync, realpathSync, renameSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { delimiter, isAbsolute, join } from "node:path";
import { DatabaseSync } from "node:sqlite";
import { chromium } from "playwright-core";
import { fill, formsOf, isBlank, recorded, wanted, wrongIn } from "./forms.mjs";
import { chooseOption, findChrome, processesNaming, reporter, startLunar, settle, stopTmux, tmuxSocket, until } from "./harness.mjs";

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const NAMES = { claude: "Claude Code", codex: "Codex", opencode: "OpenCode" };
// `--only codex` runs one of them.
const only = process.argv.includes("--only") ? process.argv[process.argv.indexOf("--only") + 1] : null;
const ids = Object.keys(NAMES).filter((id) => !only || id === only);

const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-runtimes-")));
const [bin, home, data, tmp, codexHome, claudeHome] = ["bin", "home", "data", "tmp", "codex", "claude"].map((d) => {
  mkdirSync(join(work, d));
  return join(work, d);
});

// ---- The stand-in model

// What a turn asks for is the last of these words in the user's message.
const WORDS = /\b(TOOL|ASK|FORM|SLOW|HOLD|FAIL|FINE)\b/g;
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
async function turn(runtime, text, output, body, res, wire) {
  const afterTool = output !== undefined;
  const word = afterTool ? "" : [...text.matchAll(WORDS)].at(-1)?.[1];
  received.push({ runtime, text, afterTool, output, body });
  if (word === "TOOL") return wire.tool(toolCommand);
  if (word === "ASK") return wire.ask(questions);
  if (word === "FORM") return wire.ask(form);
  if (word === "FAIL") {
    return res.writeHead(400, { "content-type": "application/json" })
      .end(JSON.stringify({ type: "error", error: { type: "invalid_request_error", message: "The stand-in refuses this turn." } }));
  }
  if (word === "SLOW") {
    wire.open();
    await new Promise((resolve) => { res.on("close", resolve); setTimeout(resolve, 90000).unref(); });
    return undefined;
  }
  if (word === "HOLD") {
    await new Promise((resolve) => { release = resolve; res.on("close", resolve); });
    return wire.say(`Unseen reply from ${runtime}.`);
  }
  return wire.say(afterTool ? "The tool has answered." : `Stand-in reply ${++calls}.`);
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
    open: () => send({ role: "assistant", content: "Streaming so far" }),
    say: (text) => {
      for (const piece of text.match(/.{1,6}/gs)) send({ role: "assistant", content: piece });
      send({}, "stop");
    },
    tool: (command) => use("bash", { command, description: "Read the card" }),
    ask: (list) => use("question", { questions: list.map(({ id, multi, ...q }) => ({ ...q, multiple: Boolean(multi) })) }),
  };
}

const model = createServer(async (req, res) => {
  let raw = "";
  for await (const chunk of req) raw += chunk;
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
    else await turn("opencode", textOf(body.messages.findLast((m) => m.role === "user")?.content), last.role === "tool" ? textOf(last.content) : undefined, raw, res, wire);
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
});
await new Promise((ok) => model.listen(0, "127.0.0.1", ok));
const modelURL = `http://127.0.0.1:${model.address().port}`;

// ---- Profiles and environment

const which = (name) => (process.env.PATH ?? "").split(delimiter).filter(isAbsolute).map((d) => join(d, name))
  .find((p) => { try { accessSync(p, constants.X_OK); return true; } catch { return false; } });
for (const name of [...ids, "node", "tmux", "bdd", "git"]) {
  const found = which(name);
  if (!found) throw new Error(`${name} is not on PATH`);
  symlinkSync(found, join(bin, name));
}
const answer = join(work, "answer"); // what the folder chooser returns
writeFileSync(join(bin, "osascript"), `#!/bin/sh\nprintf '%s/\\n' "$(/bin/cat '${answer}')"\n`);
chmodSync(join(bin, "osascript"), 0o755);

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
  model: "stub/m", small_model: "stub/m", permission: { bash: "ask" },
  provider: { stub: { npm: "@ai-sdk/openai-compatible", options: { baseURL: `${modelURL}/openai/v1`, apiKey: "k" }, models: { m: {} } } },
}));
const dead = "http://127.0.0.1:9";
const env = {
  PATH: [bin, "/usr/bin", "/bin", "/usr/sbin", "/sbin"].join(delimiter), HOME: home, TMPDIR: tmp, SHELL: "/bin/sh", TERM: "xterm-256color", LANG: "en_US.UTF-8",
  CODEX_HOME: codexHome, CLAUDE_CONFIG_DIR: claudeHome,
  ANTHROPIC_BASE_URL: modelURL, ANTHROPIC_API_KEY: key,
  CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC: "1", DISABLE_AUTOUPDATER: "1", DISABLE_TELEMETRY: "1",
  XDG_CONFIG_HOME: join(home, ".config"), XDG_DATA_HOME: join(home, ".local/share"),
  XDG_CACHE_HOME: join(home, ".cache"), XDG_STATE_HOME: join(home, ".local/state"),
  HTTP_PROXY: dead, HTTPS_PROXY: dead, http_proxy: dead, https_proxy: dead,
  NO_PROXY: "127.0.0.1,localhost", no_proxy: "127.0.0.1,localhost",
};

// The folders agents work in are repositories with trackers of their own.
const repo = (name) => {
  const dir = join(work, name);
  mkdirSync(dir);
  execFileSync("git", ["init", "-q", dir], { env });
  execFileSync(join(bin, "bdd"), ["init", "--prefix", "other", dir], { env });
  return dir;
};
const socket = tmuxSocket(data);
const tmux = (...args) => execFileSync(join(bin, "tmux"), ["-S", socket, ...args], { env, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"] });
const pane = (run) => { try { return tmux("capture-pane", "-p", "-t", `=lunar-${run}:`).trimEnd(); } catch { return "(no pane)"; } };

let lunar, browser, page;
let focus; // the run a failure is about
try {
  lunar = await startLunar(data, env);
  const base = lunar.url;
  const restart = async (meanwhile, changed) => {
    await lunar.stop();
    await meanwhile?.();
    lunar = await startLunar(data, { ...env, ...changed }, new URL(base).host);
  };
  const api = async (path, body, method = body ? "POST" : "GET") => {
    const { token } = await (await fetch(`${base}/api/session`)).json();
    const response = await fetch(base + path, { method, headers: { "X-Lunar-Session": token, "Content-Type": "application/json" }, body: body && JSON.stringify(body) });
    return response.status === 204 ? null : response.json();
  };
  const { slug: project } = await api("/api/projects", { name: "Atlas" });
  const card = async (prompt, column) => {
    const { id } = await api("/api/cards", { project, prompt });
    if (column !== "draft") await fetch(`${base}/api/cards/${id}/move`, { method: "POST", body: JSON.stringify({ project, column }) });
    return id;
  };
  const column = async (id) => (await api(`/api/cards/${id}`)).column;
  const runOf = (id) => api(`/api/cards/${id}/run`);
  const viewOf = (run) => api(`/api/runs/${run}/interaction`);
  // All of them: a long conversation has more than one page.
  const eventsOf = async (run) => {
    const all = [];
    for (let page = null; !page || page.length; all.push(...page)) page = (await api(`/api/runs/${run}/events?after=${all.at(-1)?.seq ?? 0}`)).events;
    return all;
  };

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const row = (id, models) => ({ id, name: NAMES[id], install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models });
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [
    row("claude", { state: "listed", items: [{ value: "sonnet", displayName: "Sonnet", supportedEffortLevels: ["low", "high"] }] }),
    row("codex"), row("opencode"),
  ] } }));
  await context.route("**/api/onboarding/runtimes/codex/models", (route) => route.fulfill({ json: { models: [{ id: "stand-in", name: "Stand-in", efforts: ["low"], defaultEffort: "low" }] } }));
  await context.route("**/api/runtimes/opencode/signin", (route) => route.fulfill({ json: { signedIn: true, free: false, providers: [{ id: "stub", name: "Stub" }],
    models: { groups: [{ provider: "stub", name: "Stub", models: [{ key: "stub/m", name: "M" }] }], more: [] } } }));
  page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(base);

  const settings = page.locator("dialog.settings[open]");
  const launcher = page.locator("dialog.launcher");
  const prompt = launcher.locator("#launch-prompt");
  const conversation = page.locator(".conversation");
  const banner = conversation.locator(".launch-banner");
  const reading = conversation.locator(".reading");
  const decision = conversation.locator(".decision");
  const box = conversation.locator(".composer textarea");
  const stop = conversation.locator(".stop-turn");
  const state = conversation.locator(".state").first();
  const railItem = (run) => page.locator(`.rail-item[data-run="${run}"]`);
  const shows = (locator, ms = 45000) => locator.first().waitFor({ timeout: ms }).then(() => true, () => false);
  // Also gives the composer time to read that nothing is pending any more: it
  // names the request it last saw, and Lunar refuses one that has gone.
  const idle = async () => {
    const reached = await until(async () => (await state.getAttribute("data-state")) === "idle", 45000);
    await page.waitForTimeout(1500);
    return reached;
  };
  // Whether `test` holds for as long as Lunar takes to look at a run twice.
  const stays = async (test) => !(await until(async () => !(await test()), 2500));
  const overview = () => page.getByRole("link", { name: "Overview" }).click();

  const addFolder = async (path) => {
    writeFileSync(answer, path);
    await page.getByRole("button", { name: "Settings" }).click();
    await settings.getByRole("link", { name: "Folders" }).click();
    await settings.getByRole("button", { name: "Add repo…" }).click();
    const added = await shows(settings.getByText(path, { exact: true }));
    await page.keyboard.press("Escape");
    return added;
  };
  const chooseMode = async (name) => {
    await page.getByRole("button", { name: "Settings" }).click();
    await settings.getByRole("link", { name: "Folders" }).click();
    await settings.getByRole("button", { name, exact: true }).click();
    const chosen = await shows(settings.locator(`[data-focus='mode:${name.toLowerCase()}'][aria-pressed='true']`));
    await page.keyboard.press("Escape");
    return chosen;
  };
  // Whether `test` goes on holding for a card's run while the mode is YOLO.
  const heldUnderYOLO = async (id, test) => {
    await overview();
    const held = await chooseMode("YOLO") && await stays(test);
    const back = await chooseMode("Auto");
    await page.goto(`${base}/#conversation=${id}`);
    return held && back;
  };
  // Fills in the launcher from the board, and returns whether it was blank.
  // `first` is done before the prompt.
  const openLauncher = async (id, runtime, folder, text, first) => {
    await overview();
    await page.locator(`.card-open[data-id="${id}"]`).click();
    await page.locator("dialog.card-detail").getByRole("button", { name: (await column(id)) === "draft" ? "Refine" : "Start conversation", exact: true }).click();
    await until(() => prompt.isEditable());
    const blank = (await prompt.inputValue()) === "";
    await until(async () => Boolean(await launcher.locator("#launch-runtime").getAttribute("data-value")));
    await chooseOption(launcher, "#launch-runtime", runtime);
    await launcher.locator("#launch-folder").click();
    await launcher.locator("#launch-folder-menu [role=option]").filter({ hasText: folder }).click();
    if (first) await first();
    await prompt.fill(text);
    await until(() => launcher.getByRole("button", { name: "Start conversation", exact: true }).isEnabled());
    return blank;
  };
  // Starts a conversation that way and returns its run.
  const launch = async (...args) => {
    const blank = await openLauncher(...args);
    await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
    await conversation.waitFor();
    const run = (await runOf(args[0])).id;
    focus = run;
    return { run, blank };
  };
  const say = async (text) => {
    await box.fill(text);
    await until(() => conversation.locator(".composer .send").isEnabled());
    await box.press("Enter");
  };
  const turns = (runtime, text) => received.filter((t) => t.runtime === runtime && !t.afterTool && t.text.includes(text)).length;
  // How often the model got exactly this text. Claude Code puts a folded paste
  // in an envelope, and Codex gets Lunar's context ahead of the first message.
  const exactly = (runtime, text, kickoff = false) => received.filter((t) => {
    if (t.runtime !== runtime || t.afterTool) return false;
    const got = t.text.match(/^\n\n<pasted_content id="\w+">\n([\s\S]*)\n<\/pasted_content id="\w+">\n$/)?.[1] ?? t.text;
    return got === text || (kickoff && runtime === "codex" && got.endsWith(`\n${text}`));
  }).length;
  // Asks the runtime, not Lunar, whether a reply is complete.
  const hasFinished = async (id, run, text) => {
    if (id !== "opencode") {
      // The TUI shows a reply a moment before its session file has it.
      if (!pane(run).includes(text)) return false;
      await page.waitForTimeout(1500);
      return true;
    }
    const dir = join(data, "runs/opencode", run);
    const { port, session } = JSON.parse(readFileSync(join(dir, "state.json"), "utf8"));
    const auth = Buffer.from(`lunar:${readFileSync(join(dir, "password"), "utf8")}`).toString("base64");
    const messages = await (await fetch(`http://127.0.0.1:${port}/session/${session}/message`, { headers: { Authorization: `Basic ${auth}` } })).json();
    return messages.some((m) => m.info.time.completed && m.parts.some((p) => p.text === text));
  };
  const end = async (run) => {
    await conversation.getByRole("button", { name: "End session" }).click();
    return until(async () => (await viewOf(run)).run.state === "ended", 15000);
  };

  step("Folder and mode");
  const main = repo("my repo");
  check("a folder is added in Settings", await addFolder(main));
  check("the mode is chosen there", await chooseMode("YOLO") && await chooseMode("Auto"));

  // Where the runtimes would keep their sessions had they been started anew. The
  // sessions already there stay where they were.
  const moved = { XDG_DATA_HOME: join(home, "moved/share"), OPENCODE_DB: "moved.db", CODEX_HOME: join(home, "moved/codex"), CLAUDE_CONFIG_DIR: join(home, "moved/claude") };

  if (ids.includes("codex")) {
    step("Codex: crash before its first observation");
    const earlyFolder = repo("early repo");
    check("the crash probe has its own folder", await addFolder(earlyFolder));
    const originalTmux = realpathSync(join(bin, "tmux"));
    rmSync(join(bin, "tmux"));
    writeFileSync(join(bin, "tmux"), `#!/bin/sh\nfor arg do\n  if [ "$arg" = source-file ]; then exit 1; fi\ndone\nexec '${originalTmux}' "$@"\n`);
    chmodSync(join(bin, "tmux"), 0o755);
    const earlyCard = await card("Codex early crash", "draft");
    toolCommand = `bdd prime >/dev/null && bdd show ${earlyCard}`;
    const first = "Crash before observation TOOL";
    const early = await launch(earlyCard, "codex", earlyFolder, first);
    const waitingInPane = await until(() => pane(early.run).includes("Trust this folder"), 15000);
    await lunar.crash();
    // That tmux hides a pane's screen. Lunar also looks at a run whose pane is
    // not there yet, and if its poll falls in that moment it saves the Codex
    // home and nothing else. Taking that back leaves every crash the same one.
    const db = new DatabaseSync(join(data, "runs/db.sqlite"));
    const cursor = db.prepare("SELECT cursor FROM interactions WHERE run_id = ?").get(early.run)?.cursor;
    const unseen = cursor === "" || cursor === JSON.stringify({ home: codexHome });
    if (unseen) db.prepare("UPDATE interactions SET cursor = '' WHERE run_id = ?").run(early.run);
    db.close();
    check("the worker pane reaches trust with its screen never observed", waitingInPane && unseen, JSON.stringify({ cursor }));
    rmSync(join(bin, "tmux"));
    symlinkSync(originalTmux, join(bin, "tmux"));
    lunar = await startLunar(data, { ...env, ...moved }, new URL(base).host);
    await page.reload();
    check("the same run asks for trust after restart", await shows(banner.getByRole("button", { name: "Trust", exact: true })) && (await runOf(earlyCard)).id === early.run);
    await banner.getByRole("button", { name: "Trust", exact: true }).click();
    check("its original kickoff reaches the model once", await until(() => exactly("codex", first, true) === 1, 45000) && exactly("codex", first, true) === 1);
    check("the worker's permission is recovered", await shows(decision.getByText(`bdd show ${earlyCard}`)) && await decision.locator(".decision-choices button").count() > 0);
    await decision.locator(".decision-choices button").first().click();
    check("the recovered permission is answered and the run returns idle", await shows(reading.getByText("The tool has answered.")) && await idle() && (await runOf(earlyCard)).id === early.run);
    await api(`/api/runs/${early.run}/end`, {});
    await restart();
  }

  const columns = { claude: "draft", codex: "in_progress", opencode: "in_review" };
  for (const id of ids) {
    const name = NAMES[id];
    const title = `Card for ${name}`;
    const work = await card(title, columns[id]);
    toolCommand = `bdd prime >/dev/null && bdd show ${work}`;

    step(`${name}: launch`);
    const first = `Look at ${id} -- "$HOME" \`x\`\n${id === "claude" ? "    " : "\t"}indented é漢\nTOOL`;
    const { run, blank } = await launch(work, id, main, first, id === "claude" && (async () => {
      const before = (await api("/api/runs")).runs.length;
      for (const [text, why] of [["exit", "command to quit"], ["/foo", "its own commands"], [`${"x".repeat(1001)} \u05d0\u200c\u05d1`, "invisible"]]) {
        const what = text.length > 9 ? "long Hebrew with a joiner" : text;
        await prompt.fill(text);
        await until(() => launcher.getByRole("button", { name: "Start conversation", exact: true }).isEnabled());
        await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
        check(`a first message of ${what} is refused, saying why`, await shows(launcher.getByText(why), 10000));
        check("  with no run started and the text kept", !(await runOf(work))?.id && (await api("/api/runs")).runs.length === before && (await prompt.inputValue()) === text);
      }
    }));
    check("the launcher starts blank", blank);
    if (id !== "opencode") {
      const trust = banner.getByRole("button", { name: "Trust", exact: true });
      check("folder trust is asked, naming the folder", await shows(trust) && (await banner.textContent()).includes(`${name} needs your permission to open ${main}`));
      check("nothing has been sent", turns(id, "Look at") === 0 && (await viewOf(run)).kickoff.state === "queued");
      await restart(null, moved);
      await page.reload();
      check("a restart with other data directories keeps the launch waiting", await shows(trust) && (await runOf(work)).id === run && turns(id, "Look at") === 0);
      check("nor does choosing YOLO answer it", await heldUnderYOLO(work, async () => Boolean((await viewOf(run)).trust)) && turns(id, "Look at") === 0);
      await trust.click();
    }
    check("a tool permission is asked", await shows(decision.getByText(`bdd show ${work}`)), await banner.textContent());
    check("the prompt arrived once, as typed", exactly(id, first, true) === 1, JSON.stringify(received.filter((t) => t.runtime === id).map((t) => t.text)));
    check("with Lunar's context for the card", received.some((t) => t.runtime === id && t.body.includes(`You were started from Lunar on card ${work}`)));
    check("an Auto run has no permission warning", await conversation.locator(".card-link").textContent() === work && await conversation.locator(".run-mode").isHidden());
    check("the rail asks for input", await until(async () => (await railItem(run).textContent()).includes("Needs input")));
    const choices = decision.locator(".decision-choices button");
    console.log(`       offered: ${(await choices.allTextContents()).join(" | ")}`);
    await choices.first().click();
    check("allowing it runs the tool and the turn goes on", await shows(reading.getByText("The tool has answered.")) && await idle());
    const result = (await eventsOf(run)).filter((e) => e.kind === "tool_result").map((e) => JSON.stringify(e.payload)).join("\n");
    check("bdd in the worker finds the product card", result.includes(title), result);

    step(`${name}: deny, then a question across a restart`);
    await say("Once more TOOL");
    check("a second permission is asked", await shows(choices));
    const second = (await viewOf(run)).request.id;
    const results = received.filter((t) => t.afterTool).length;
    check("which choosing YOLO does not answer", await heldUnderYOLO(work, async () => (await viewOf(run)).request?.id === second)
      && received.filter((t) => t.afterTool).length === results);
    await choices.filter({ hasText: /^(No|Reject)\b/ }).click();
    check("denying it is recorded", await until(async () => !(await viewOf(run)).request, 20000) && (await eventsOf(run)).filter((e) => e.kind === "tool_result" && JSON.stringify(e.payload).includes(title)).length === 1);
    await idle();
    await say("Now ASK");
    check("the question shows", await shows(decision.getByText("Which color?")));
    await decision.getByRole("radio", { name: "Blue" }).check();
    const asked = (await viewOf(run)).request.id;
    const answered = async () => (await eventsOf(run)).filter((e) => e.kind === "resolved" && e.payload.answers);
    const answeredBefore = (await answered()).length;
    await restart(null, moved);
    await page.reload();
    check("a restart with other data directories keeps the run, its question and the draft answer", await shows(decision.getByText("Which color?"))
      && (await runOf(work)).id === run && (await viewOf(run)).request?.id === asked && await decision.getByRole("radio", { name: "Blue" }).isChecked());
    await decision.getByRole("radio", { name: "Large" }).check();
    await decision.locator(".submit").click();
    check("the answers are confirmed", await shows(reading.getByText("Answered question")) && await idle());
    const resolved = (await answered()).at(-1)?.payload ?? {};
    check("once, in the same run", (await answered()).length === answeredBefore + 1 && (await runOf(work)).id === run && (await viewOf(run)).run.state === "ready");
    check("as chosen", JSON.stringify(resolved.answers?.map((a) => a.selected)) === '[["Blue"],["Large"]]', JSON.stringify(resolved));

    for (const { name: what, questions: list, entries } of formsOf(id)) {
      step(`${name}: ${what}`);
      form = list;
      const [earlier, before] = [(await answered()).length, received.length];
      await say("Next FORM");
      check("the form shows, with nothing filled in", await shows(decision.getByText(list[0].question)) && await isBlank(decision));
      await fill(decision, list, entries);
      await decision.locator(".submit").click();
      const over = await until(async () => (await answered()).length > earlier, 45000) && await idle();
      const all = (await answered()).slice(earlier);
      check("the answers are confirmed once, as given", over && all.length === 1 && recorded(all[0].payload.answers) === wanted(entries),
        `${JSON.stringify(all.map((e) => e.payload))}\n${await decision.allTextContents()}\n${pane(run)}`);
      // One turn to ask and one with the result: no key went on to the composer.
      const since = received.slice(before);
      check("the model gets those answers and nothing else", since.length === 2 && since[1].afterTool && !wrongIn(since[1].output, list, entries),
        since[1]?.output === undefined ? `${since.length} turns` : `${since.length} turns; ${wrongIn(since[1].output, list, entries)}: ${since[1].output}`);
      const recap = reading.locator("article.request").last();
      await page.reload();
      check("the recap shows them after a reload", await shows(recap.getByText("Answered question"))
        && (await recap.locator(".chosen").count()) === entries.flatMap((e) => e.want.selected).length
        && (await Promise.all(entries.filter((e) => e.want.text).map((e) => recap.getByText(`Answer: ${e.want.text}`).count()))).every((n) => n === 1), await recap.textContent());
    }

    step(`${name}: a tool that takes a while`);
    const shown = toolCommand;
    // Each CLI asks about bdd. Claude Code lets sleep, echo and touch pass.
    toolCommand = "sleep 8 && bdd --version && echo waited-for";
    await say("Slow TOOL");
    check("it is asked about", await shows(choices), pane(run));
    await choices.first().click();
    // Allowed, it is no longer waiting for the user, though it prints nothing yet.
    const allowed = await until(async () => (await state.getAttribute("data-state")) === "working" && (await choices.count()) === 0, 4000);
    const states = [];
    for (const end = Date.now() + 2000; Date.now() < end; await page.waitForTimeout(200)) states.push(await state.getAttribute("data-state"));
    check("a silent tool keeps it Working", allowed && states.every((s) => s === "working"), `${states} ${await decision.allTextContents()}`);
    let doubted = false;
    check("until its result", await until(async () => {
      doubted ||= await decision.getByText("Couldn’t confirm this answer").isVisible();
      return received.at(-1).output?.includes("waited-for");
    }, 20000) && await idle());
    check("and the answer is not called unconfirmed", !doubted);

    step(`${name}: a broader grant`);
    // One command: Codex grants the parts of a longer one separately.
    toolCommand = "bdd --version";
    const version = execFileSync(join(bin, "bdd"), ["--version"], { env, encoding: "utf8" }).trim();
    await say("Grant TOOL");
    check("it is offered besides allowing once and denying", await shows(choices) && (await choices.count()) >= 3, `${await choices.allTextContents()}`);
    console.log(`       offered: ${(await choices.allTextContents()).join(" | ")}`);
    // Lunar puts Codex's own after Yes and No.
    await choices.nth(id === "codex" ? 2 : 1).click();
    check("it runs the tool", await until(() => received.at(-1).output?.includes(version), 20000) && await idle(), pane(run));
    const asks = (await eventsOf(run)).filter((e) => e.kind === "request").length;
    const turnsBefore = received.length;
    const resultsBefore = (await eventsOf(run)).filter((e) => e.kind === "tool_result").length;
    // The page can still show the Idle from before so short a turn.
    const turnOver = async () => {
      const events = await eventsOf(run);
      const results = events.filter((e) => e.kind === "tool_result");
      const status = events.findLast((e) => e.kind === "status");
      return results.length > resultsBefore && status.payload.state === "idle" && status.seq > results.at(-1).seq;
    };
    await say("Again TOOL");
    check("and the same command is not asked about again", await until(() => received.length === turnsBefore + 2 && received.at(-1).output?.includes(version), 20000)
      && await until(turnOver, 20000) && await idle()
      && (await eventsOf(run)).filter((e) => e.kind === "request").length === asks, pane(run));
    toolCommand = shown;

    step(`${name}: messages to the letter`);
    const samples = {
      // First, so that what follows shows the session still takes messages.
      exit: ["exit", { claude: "command to quit" }],
      "a quit command": [" /quit", { claude: "command to quit" }],
      "a final :word": ["see :smile", {}],
      // As long as a paste can be before Claude Code folds it.
      "a final :word at 800 characters": [`${"x".repeat(793)} :smile`, {}],
      "an ordinary message after it": ["ordinary follow-up", {}],
      "an unknown command": ["/foo", { claude: "its own commands" }],
      "a command after a space": [" /clear", { claude: "its own commands" }],
      "an ordinary message after those": ["ordinary after commands", {}],
      "a joiner in long Hebrew": [`${"x".repeat(1001)} \u05d0\u200c\u05d1`, { claude: "invisible" }],
      "a joiner in long Persian": [`${"x".repeat(1001)} \u0645\u06cc\u200c\u062e\u0648\u0627\u0647\u0645`, {}],
      "a leading !": ["! literal bang probe", { claude: "shell command" }],
      "trailing spaces": ["trailing spaces probe   ", { claude: "how it ends" }],
      // One more character than that: folded, which keeps the space.
      "a trailing space at 801 characters": [`${"y".repeat(800)} `, {}],
      "leading spaces": ["  leading spaces probe\n    indented", {}],
      tabs: ["all:\n\tgo build\tnow", { claude: "tabs into spaces" }],
      "shell characters": ["-dash \"$HOME\" `x` $(y) \\ ; é漢\n\n  two  spaces", {}],
      "a long paste": [`${"  long line é漢\n".repeat(60)}end`.trimStart(), {}],
    };
    for (const [what, [text, refusals]] of Object.entries(samples)) {
      if (!refusals[id]) {
        // Codex trims both ends, and the transcript has only what it recorded.
        const want = id === "codex" ? text.trim() : text;
        const sent = (await eventsOf(run)).at(-1).seq;
        // The model having the message does not end its turn, and until the page
        // shows that turn it still shows the Idle from before it.
        const over = async () => {
          const events = (await eventsOf(run)).filter((e) => e.seq > sent);
          const asked = events.find((e) => e.kind === "message" && e.payload.role === "user");
          const status = events.findLast((e) => e.kind === "status");
          return asked !== undefined && status?.payload.state === "idle" && status.seq > asked.seq;
        };
        await say(text);
        const arrived = await until(() => exactly(id, want) === 1, 45000) && await until(over, 45000) && await idle();
        check(`${what}: ${want === text ? "unchanged" : "trimmed"} at the model, once`, arrived && exactly(id, want) === 1, JSON.stringify(received.at(-1).text));
        check("  and confirmed", (await viewOf(run)).queue.state === "delivered");
        if (want !== text) {
          const added = (await eventsOf(run)).filter((e) => e.seq > sent);
          check("  in the conversation once, with no notice", added.filter((e) => e.kind === "message" && e.payload.role === "user").length === 1
            && !added.some((e) => e.kind === "notice"), JSON.stringify(added));
        }
        continue;
      }
      const [before, queue] = [received.length, (await viewOf(run)).queue?.id];
      await say(text);
      check(`${what}: refused, saying why`, await shows(conversation.locator(".composer").getByText(refusals[id]), 10000));
      check("  with nothing sent and the text kept", received.length === before && (await viewOf(run)).queue?.id === queue && (await box.inputValue()) === text);
      check("  and the same session live and idle", (await runOf(work)).id === run && (await viewOf(run)).run.state === "ready" && (await state.getAttribute("data-state")) === "idle", await state.getAttribute("data-state"));
      await box.fill("");
    }

    step(`${name}: a message to an idle agent`);
    // Each way it shows, as messages in the transcript and boxes over the composer.
    const direct = "Straight to an idle agent";
    await conversation.evaluate((root, text) => {
      window.shown = [];
      window.watching = new MutationObserver(() => {
        const count = (selector) => [...root.querySelectorAll(selector)].filter((node) => node.checkVisibility() && node.textContent.includes(text)).length;
        const now = `${count(".turns .message.user")} ${count(".composer .input-slot")}`;
        if (window.shown.at(-1) !== now) window.shown.push(now);
      });
      window.watching.observe(root, { subtree: true, childList: true, attributes: true });
    }, direct);
    await say(direct);
    const directRound = conversation.locator(".turns .message.user:not([data-sent])").filter({ hasText: direct });
    const took = await until(async () => (await directRound.count()) === 1, 45000);
    const ways = await page.evaluate(() => { window.watching.disconnect(); return window.shown; });
    check("it is in the conversation once from start to record, and never in a box", took && ways.filter((way) => way !== "0 0").join() === "1 0" && ways.at(-1) === "1 0", ways.join(", "));
    await until(() => turns(id, direct) === 1, 45000);
    await until(async () => (await eventsOf(run)).findLast((e) => e.kind === "status")?.payload.state === "idle", 45000);
    await idle();

    step(`${name}: queue and interrupt`);
    await say("Go SLOW");
    check("it works", await shows(stop) && await until(() => turns(id, "Go SLOW") === 1));
    await say("Queued first");
    await conversation.locator(".queued").getByText("Queued first").waitFor();
    check("a message to a busy agent is only in the queued box", (await conversation.locator(".turns .message.user").filter({ hasText: "Queued first" }).count()) === 0);
    await box.press("Escape");
    check("Escape takes the queued message back", await until(async () => (await box.inputValue()) === "Queued first") && (await viewOf(run)).queue.state === "cancelled" && await stop.isVisible());
    await say("Queued after all");
    await conversation.locator(".queued").getByText("Queued after all").waitFor();
    await restart();
    check("a restart keeps the queued message", (await viewOf(run)).queue.text === "Queued after all" && turns(id, "Queued after all") === 0);
    await until(() => stop.isEnabled(), 15000);
    await stop.click();
    check("stopping the turn delivers it, once", await until(() => turns(id, "Queued after all") === 1, 45000) && await idle() && turns(id, "Queued after all") === 1, (await conversation.locator(".composer").textContent()));
    if (id === "codex") {
      // Declining a tool also interrupts a turn, so look only after the stopped message.
      const after = () => conversation.locator(".turns").evaluate((root) => {
        const all = [...root.querySelectorAll(".message.user, .task-notice")].map((node) => node.textContent.trim());
        const at = all.findLastIndex((text) => text.includes("Go SLOW"));
        return at < 0 ? [] : all.slice(at + 1);
      });
      const once = async () => (await after()).filter((text) => text === "Interrupted").length === 1;
      check("and the conversation says Interrupted after it, once", await until(once, 45000) && (await after())[0] === "Interrupted" && await stays(once), JSON.stringify(await after()));
    }
    check("in the same session", (await runOf(work)).id === run && (await viewOf(run)).run.state === "ready");

    release = null;
    await say("Meanwhile HOLD");
    await until(() => release, 45000);
    await say("Sent with no page open");
    await conversation.locator(".queued").getByText("Sent with no page open").waitFor();
    await page.goto("about:blank");
    release();
    check("a queued message is delivered once with no page open", await until(() => turns(id, "Sent with no page open") === 1, 45000)
      && await stays(() => turns(id, "Sent with no page open") === 1));
    await page.goto(`${base}/#conversation=${work}`);
    check("and shows when it is opened again", await shows(reading.getByText("Sent with no page open")) && await idle());

    step(`${name}: end`);
    check("the session ends", await end(run));
    check("its pane and rail entry go", await until(async () => pane(run) === "(no pane)" && (await railItem(run).count()) === 0));
    await overview();
    await page.evaluate((card) => { location.hash = `conversation=${card}`; }, work);
    check("the transcript reads back", await shows(reading.getByText("The tool has answered.")) && await shows(reading.getByText("Queued after all")) && await shows(reading.getByText("Answered question")));
    check("read-only", (await box.count()) === 0 && await decision.count() === 0 && (await state.getAttribute("data-state")) === "ended");
    check("the card has not moved", (await column(work)) === columns[id]);
  }

  for (const [id, changed] of ids.flatMap((id) => [[id], [id, moved]])) {
    step(`${NAMES[id]}: a session killed outside Lunar, beside another${changed ? ", and Lunar restarted with other data directories" : ""}`);
    const [gone, kept] = [await card("Killed card", "done"), await card("Kept card", "done")];
    const other = await launch(kept, id, main, "Stay");
    await until(async () => (await viewOf(other.run)).kickoff.state === "delivered", 45000);
    const { run } = await launch(gone, id, main, "Last words here");
    check("both are live", await shows(reading.getByText("Stand-in reply")) && (await api("/api/runs")).runs.length === 2);
    const unseen = `Unseen reply from ${id}.`;
    release = null;
    await say("Finish on your own HOLD");
    check("a turn is under way", await until(() => release, 45000) && await shows(stop));
    let finished = false;
    await restart(async () => {
      release();
      finished = await until(() => hasFinished(id, run, unseen), 20000);
      tmux("kill-session", "-t", `=lunar-${run}`);
    }, changed);
    check("its reply is complete, with Lunar stopped, before the kill", finished);
    await page.reload();
    check("the conversation becomes read-only", await until(async () => (await state.getAttribute("data-state")) === "ended", 15000) && await until(async () => (await box.count()) === 0));
    check("with its transcript", await shows(reading.getByText("Last words here")));
    check("and the reply Lunar had not read, once", await shows(reading.getByText(unseen), 20000)
      && (await reading.getByText(unseen).count()) === 1, await reading.textContent());
    check("only its rail entry goes", (await railItem(run).count()) === 0 && (await railItem(other.run).count()) === 1);
    check("the other session is live", pane(other.run) !== "(no pane)" && (await viewOf(other.run)).run.state === "ready");
    if (changed) await restart();
    const again = await launch(gone, id, main, "A fresh start");
    check("a fresh start is blank and new", again.blank && again.run !== run && await shows(reading.getByText("A fresh start"))
      && (await reading.getByText("Last words here").count()) === 0);
    check("neither card has moved", (await column(gone)) === "done" && (await column(kept)) === "done");
    for (const r of [again.run, other.run]) await api(`/api/runs/${r}/end`, {});
  }

  for (const id of ids) {
    step(`${NAMES[id]}: model errors`);
    const failing = await card("Model error card", "in_progress");
    const { run } = await launch(failing, id, main, "Begin");
    await until(async () => (await viewOf(run)).kickoff.state === "delivered", 45000);
    await idle();
    // Several times, as what a failed turn leaves behind depends on its timing.
    const rounds = 8;
    let [shown, taken] = [0, 0];
    while (taken < rounds) {
      const [bad, good] = [`Round ${taken} FAIL`, `Round ${taken} FINE`];
      await say(bad);
      await until(() => turns(id, bad) === 1, 20000);
      if (await until(async () => (await reading.getByText("The stand-in refuses this turn.").count()) > taken, 5000)) shown++;
      await idle();
      await say(good);
      if (!(await until(() => turns(id, good) === 1, 20000))) break;
      await idle();
      taken++;
    }
    const left = await viewOf(run);
    check("each error shows", shown >= Math.max(taken, 1), `${shown} shown`);
    check("and the next message is delivered, once the session is idle", taken === rounds, `${taken} of ${rounds}, then ${JSON.stringify(left.queue)}`);
    check("in a session that stays live", left.run.state === "ready");
    await api(`/api/runs/${run}/end`, {});
  }

  for (const id of ids) {
    step(`${NAMES[id]}: its command goes missing as it is started`);
    const lost = await card("Missing runtime card", "draft");
    const text = `Keep me for ${id}`;
    const [command, away] = [join(bin, id), join(work, `${id}-away`)];
    // After the launcher has checked the runtime, as the request goes out.
    const path = `**/api/cards/${lost}/run`;
    const remove = async (route) => {
      if (route.request().method() === "POST") renameSync(command, away);
      await route.fallback();
    };
    await page.route(path, remove);
    await openLauncher(lost, id, main, text);
    await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
    const notice = launcher.locator(".notice");
    check("the launcher says the command is missing", await until(async () => (await notice.textContent()).includes("can’t find this runtime on its PATH"), 45000), await notice.textContent());
    await page.unroute(path, remove);
    const failed = await runOf(lost);
    const { events } = await api(`/api/runs/${failed.id}/events`);
    check("so does the failed run's transcript", failed.endReason === "spawn_failed" && events.length === 1
      && events[0].payload.text.includes(`could not find a working “${id}” command`), JSON.stringify(events));
    check("the prompt is kept, unsent", (await prompt.inputValue()) === text && turns(id, text) === 0);
    renameSync(away, command);
    await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
    await conversation.waitFor();
    const next = await runOf(lost);
    focus = next.id;
    const sent = await until(() => turns(id, text) > 0, 45000) && await shows(reading.getByText("Stand-in reply")) && await idle();
    check("with the command back, Start delivers it once, in a new run", sent && turns(id, text) === 1 && next.id !== failed.id, pane(next.id));
    await api(`/api/runs/${next.id}/end`, {});
    check("the card has not moved", (await column(lost)) === "draft");
  }

  if (ids.includes("codex")) {
    step("A runtime that fails to start");
    const id = await card("Failing card", "in_progress");
    // With the folder trust Codex has saved there by now.
    const config = readFileSync(join(codexHome, "config.toml"));
    writeFileSync(join(codexHome, "config.toml"), "this is not toml\n");
    const { run } = await launch(id, "codex", main, "Do not lose me");
    const retry = banner.getByRole("button", { name: "Try again" });
    check("the failure shows", await shows(retry));
    check("with what Codex said", await shows(reading.getByText("It last printed:")) && /config\.toml/.test(await reading.textContent()), await reading.textContent());
    writeFileSync(join(codexHome, "config.toml"), config);
    await retry.click();
    await until(() => prompt.isEditable());
    check("the prompt is kept, unsent", (await prompt.inputValue()) === "Do not lose me" && turns("codex", "Do not lose me") === 0);
    await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
    const sent = await until(() => turns("codex", "Do not lose me") === 1, 45000);
    const next = await runOf(id);
    focus = next.id;
    check("trying again delivers it once, in a new run", sent && next.id !== run);
    await api(`/api/runs/${next.id}/end`, {});
    check("the card has not moved", (await column(id)) === "in_progress");
  }

  if (ids.includes("claude")) {
    step("YOLO in a new folder");
    const fresh = repo("fresh repo");
    await overview();
    await addFolder(fresh);
    await chooseMode("YOLO");
    const id = await card("YOLO card", "in_progress");
    const { run } = await launch(id, "claude", fresh, "Only after consent");
    const trust = banner.getByRole("button", { name: "Trust", exact: true });
    const warning = banner.getByText("Bypass Permissions warning");
    check("Lunar waits for the user", await shows(trust.or(warning)), pane(run));
    if (await trust.isVisible()) {
      check("folder trust still needs consent", (await banner.textContent()).includes(fresh));
      await trust.click();
    }
    check("the bypass warning is left to the user", await shows(warning), pane(run));
    check("and shows as needing attention", await until(async () => (await railItem(run).textContent()).includes("Needs input")));
    check("the header warns that the run is YOLO", await shows(conversation.getByRole("img", { name: /^Permission mode: YOLO\./ }), 5000));
    check("nothing is sent", turns("claude", "Only after consent") === 0 && (await viewOf(run)).kickoff.state === "queued");
    check("the session can be ended", await end(run));
    await banner.getByRole("button", { name: "Try again" }).click();
    await until(() => prompt.isEditable());
    check("the prompt is kept", (await prompt.inputValue()) === "Only after consent");
  }

  check("no page errors", errors.length === 0, errors.join("; "));
} catch (error) {
  check("harness", false, error.stack ?? String(error));
  if (focus) console.log(pane(focus));
  if (page && process.env.SMOKE_SHOTS) await page.screenshot({ path: join(process.env.SMOKE_SHOTS, "runtimes-failure.png") }).catch(() => {});
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => lunar?.stop()],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  model.closeAllConnections();
  model.close();
  await until(() => processesNaming(work).length === 0, 5000);
  for (const pid of processesNaming(work)) { try { process.kill(pid, "SIGKILL"); } catch { /* gone */ } }
  rmSync(work, { recursive: true, force: true, maxRetries: 5 });
}
finish();

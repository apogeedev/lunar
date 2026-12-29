// Stand-ins for the Claude Code and Codex TUIs, with no model behind them. They
// draw the screens Lunar's adapters read, take the keys those press, and keep a
// transcript or rollout as the CLIs do. The word after "scen:" in the first
// message picks what is asked; every key and result is logged under that word.
//
//   fake-tui.mjs <claude|codex> <dir> [the CLI's own arguments]
import { appendFileSync, existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { execFile, execFileSync } from "node:child_process";
import { join } from "node:path";
import { randomUUID } from "node:crypto";
import { createInterface } from "node:readline";

const [runtime, dir, ...args] = process.argv.slice(2);
const claudeRelay = runtime === "claude" && process.env.LUNAR_TEST_CLAUDE_RELAY === "1";
const codexRelay = runtime === "codex" && process.env.LUNAR_TEST_CODEX_RELAY === "1";
const option = (name) => args.includes(name) ? args[args.indexOf(name) + 1] : "";
if (args.includes("--version")) {
  if (claudeRelay) console.log("2.1.400 (Claude Code)");
  if (codexRelay) console.log("codex-cli 0.180.0");
  process.exit(0);
}
if (claudeRelay && args[0] === "auth" && args[1] === "status") {
  console.log('{"loggedIn":true}');
  process.exit(0);
}
if (claudeRelay && args[0] === "-p") process.exit(1);
if (codexRelay && args[0] === "login" && args[1] === "status") {
  console.log("Logged in using ChatGPT");
  process.exit(0);
}
if (codexRelay && args[0] === "app-server") {
  const input = createInterface({ input: process.stdin });
  for await (const line of input) {
    const { id, method } = JSON.parse(line);
    if (method === "initialize") {
      console.log(JSON.stringify({ id, result: { codexHome: process.env.CODEX_HOME } }));
    } else if (method === "model/list") {
      console.log(JSON.stringify({ id, result: { data: [{ id: "fixture-model", displayName: "Fixture Model",
        supportedReasoningEfforts: [{ reasoningEffort: "high" }], defaultReasoningEffort: "high" }] } }));
    }
  }
  process.exit(0);
}
if (codexRelay) {
  appendFileSync(join(dir, "launch.log"), JSON.stringify({ args, home: process.env.CODEX_HOME, bdd: process.env.LUNAR_BDD }) + "\n");
  if (args.includes("--model=fixture-failure")) {
    console.log("Fixture Codex stopped before its first response.");
    process.exit(17);
  }
}

const claude = runtime === "claude";
const claudeSettings = claudeRelay ? JSON.parse(option("--settings")) : null;
const session = claude ? option("--session-id") : randomUUID();
const record = claude
  ? join(claudeRelay ? process.env.CLAUDE_CONFIG_DIR : join(dir, ".claude"), "projects", "fake", `${session}.jsonl`)
  : join(process.env.CODEX_HOME, "sessions", ...new Date().toLocaleDateString("sv").split("-"), `rollout-${session}.jsonl`);
if (claudeRelay) {
  writeFileSync(join(dir, `${session}.launch`), JSON.stringify({
    args: args.filter((arg, i) => i !== args.indexOf("--settings") + 1),
    skipDangerousModePermissionPrompt: claudeSettings.skipDangerousModePermissionPrompt,
    hooks: Object.keys(claudeSettings.hooks).sort(),
    tui: claudeSettings.tui,
    cwd: process.cwd(), bdd: process.env.LUNAR_BDD,
    path: process.env.PATH,
  }));
  if (option("--model") === "fixture-fail") {
    process.stderr.write("fixture startup failed before the composer\n");
    process.exit(1);
  }
}
mkdirSync(join(record, ".."), { recursive: true });

const forkSource = claudeRelay ? option("--resume") : codexRelay && args[0] === "fork" ? args.at(-1) : "";
if (forkSource) {
  const original = readFileSync(record.replace(session, forkSource), "utf8");
  if (claude) {
    writeFileSync(record, original);
  } else {
    const meta = { type: "session_meta", payload: { id: session, cwd: process.cwd(), thread_source: "user",
      forked_from_id: forkSource, timestamp: new Date().toISOString() } };
    writeFileSync(record, JSON.stringify(meta) + "\n" + original.slice(original.indexOf("\n") + 1));
  }
}

let name = "none";
const write = (entry) => appendFileSync(record, `${JSON.stringify(entry)}\n`);
const log = (entry) => appendFileSync(join(dir, `${name}.log`), `${JSON.stringify(entry)}\n`);

const rule = "─".repeat(60);
const faint = (text) => `\x1b[2m${text}\x1b[0m`;
const draw = (rows) => process.stdout.write(`\x1b[H\x1b[2J${rows.join("\r\n")}`);

let input = "";
let onKey;
function composer() {
  // Match the installed Codex composer, whose rules reach the right edge.
  const edge = codexRelay ? "─".repeat(process.stdout.columns || 60) : rule;
  // Exercise tmux's dollar-sign escaping even when its copy mode omits the right-edge marker.
  const status = codexRelay ? "  model · $HOME/folder" : "  model · folder";
  const rows = claude
    ? [rule, `❯ ${input}`, rule, "  ? for shortcuts"]
    : [edge, `› ${input || faint("Ask Codex to do anything")}`, edge, status, "  ← for agents · ? for shortcuts"];
  draw(["Ready.", "", ...asyncSummary(), ...rows]);
  onKey = (key, text) => {
    if (key === "S-Left" && asyncQueue.length) return showAsync(0);
    if (text !== undefined) {
      // Codex folds a long paste into a placeholder.
      composer.sent = text;
      input = claude ? text : `[Pasted Content ${[...text].length} chars]`;
      composer();
    } else if (key === "Enter" && input) {
      input = "";
      start(composer.sent);
    }
  };
}

const move = (cursor, key, count) => key === "Up" ? Math.max(cursor - 1, 0) : key === "Down" ? Math.min(cursor + 1, count - 1) : cursor;
const numbered = (labels, cursor, mark, indent) => labels.map((label, i) => `${i === cursor ? `${indent}${mark} ` : `${indent}  `}${i + 1}. ${label}`);

// ---- Claude Code

let calls = 0;
const say = (content, extra) => write({ type: "assistant", uuid: randomUUID(), message: { content }, ...extra });
function toolUse(tool, toolInput) {
  const id = `toolu_${++calls}`;
  say([{ type: "tool_use", id, name: tool, input: toolInput }]);
  return (result, failed = false, last = true) => {
    log({ result, failed });
    write({ type: "user", uuid: randomUUID(), toolUseResult: result,
      message: { content: [{ type: "tool_result", tool_use_id: id, content: failed ? String(result) : "ok", is_error: failed }] } });
    if (last) {
      write({ type: "system", subtype: "turn_duration", uuid: randomUUID() });
      composer();
    }
  };
}

function claudeQuestion() {
  const options = ["Alpha", "Beta"];
  const question = "Which store?";
  const end = toolUse("AskUserQuestion", { questions: [{ question, header: "Store", options: options.map((label) => ({ label, description: "" })) }] });
  let cursor = 0;
  const show = () => draw([rule, " ☐ Store", "", question, "", ...numbered([...options, "Type something."], cursor, "❯", ""), "",
    "Enter to select · ↑/↓ to navigate · Esc to cancel"]);
  onKey = (key) => {
    if (key === "Enter") return end({ answers: { [question]: options[cursor] } });
    cursor = move(cursor, key, options.length + 1);
    show();
  };
  show();
}

function hook(event, data = {}) {
  if (!claudeRelay) return;
  const command = claudeSettings.hooks[event][0].hooks[0].command;
  execFileSync("/bin/sh", ["-c", command], {
    input: JSON.stringify({ session_id: session, hook_event_name: event, transcript_path: record, ...data }),
  });
}

function claudeRelayTrust() {
  let cursor = 0;
  const labels = ["No, exit", "Yes, I trust this folder"];
  // Fill and wrap the divider as the native screen does in tmux.
  const divider = "─".repeat(process.stdout.columns + 1);
  const show = () => draw(["", divider, " Accessing workspace:", "", ` ${process.cwd()}`, "",
    " Quick safety check: Is this a project you created or one you trust? (Like your own code, a well-known open source",
    " project, or work from your team). If not, take a moment to review what's in this folder first.", "",
    " Claude Code'll be able to read, edit, and execute files here.", "", " Security guide", "",
    ...labels.map((label, i) => ` ${i === cursor ? "❯" : " "} ${label}`), "", " Enter to confirm · Esc to cancel"]);
  onKey = (key) => {
    if (key === "Enter") {
      if (cursor !== 1) return process.exit(1);
      return existsSync(join(dir, "fullscreen-offer")) ? claudeFullscreenOffer() : composer();
    }
    cursor = move(cursor, key, labels.length);
    show();
  };
  show();
}

function claudeFullscreenOffer() {
  name = "fullscreen-offer";
  let cursor = 0;
  const labels = ["Yes, try it", "Not now"];
  const show = () => draw([rule, "  Try the new fullscreen renderer?", "", "  · Smoother scrolling", "",
    ...numbered(labels, cursor, "❯", "  "), "", "  enter to confirm · esc to cancel"]);
  onKey = (key) => {
    if (key === "Enter" && cursor === 1) return composer();
    cursor = move(cursor, key, labels.length);
    show();
  };
  show();
}

function claudeRelayTurn() {
  say([{ type: "text", text: "First streamed message" }]);
  const timer = setInterval(() => {
    if (!existsSync(join(dir, "continue"))) return;
    clearInterval(timer);
    say([{ type: "text", text: "Second streamed message" }]);
    const finish = toolUse("Edit", { file_path: "fixture.txt", old_string: "old line", new_string: "new line" });
    finish({ ok: true }, false, false);
    relayPermission();
  }, 30);
}

function relayPermission() {
  const command = "printf fixture";
  const input = { command };
  const finish = toolUse("Bash", input);
  hook("PermissionRequest", { tool_name: "Bash", tool_input: input, tool_use_id: `toolu_${calls}` });
  const labels = ["Yes", "No"];
  let cursor = 0;
  const dashes = "╌".repeat(60);
  const show = () => draw([rule, " Bash command", "", dashes, ` ${command}`, dashes, "",
    " Do you want to proceed?", "", ...numbered(labels, cursor, "❯", " "), "", " Esc to cancel · Tab to amend"]);
  onKey = (key) => {
    if (key === "Enter") return cursor === 0 ? finish("fixture output") : finish("User rejected tool use", true);
    cursor = move(cursor, key, labels.length);
    show();
  };
  show();
}

// Keep emitting real transcript records while the same approval is pending.
// The disposable SSH lab controls the board probe and end of the stream.
function claudeUpgradeTurn() {
  relayPermission();
  let tick = 0;
  const board = new Set();
  const timer = setInterval(() => {
    if (existsSync(join(dir, "upgrade-stop"))) {
      clearInterval(timer);
      writeFileSync(join(dir, "upgrade-count"), String(tick));
      return;
    }
    say([{ type: "text", text: `upgrade tick ${++tick}` }]);
    for (const stage of ["during", "after"]) {
      const probe = join(dir, `upgrade-board-${stage}`);
      if (board.has(stage) || !existsSync(probe)) continue;
      board.add(stage);
      const card = readFileSync(probe, "utf8").trim();
      if (!/^[a-z0-9]+-[a-z0-9]+$/.test(card)) throw new Error("invalid fixture card");
      execFile(process.env.LUNAR_BDD, ["note", card, `live upgrade fixture note ${stage}`],
        { timeout: 15000 }, (error, stdout, stderr) => {
          writeFileSync(probe + "-result", JSON.stringify({
            ok: !error, pending: /pending/i.test(stdout + stderr),
          }));
        });
      writeFileSync(probe + "-started", "");
    }
  }, 75);
}

function claudeRelayInterrupt() {
  draw([rule, "❯ ", rule, " esc to interrupt"]);
  onKey = (key) => {
    if (key !== "Escape") return;
    write({ type: "user", uuid: randomUUID(), message: { content: "[Request interrupted by user]" } });
    composer();
  };
}

// The real-SSH journey controls the link from outside this pane. The fixture
// executes a fixed QA script with the actual delegated bdd environment.
function delegatedBoard() {
  const timer = setInterval(() => {
    const script = join(dir, "board-control");
    if (!existsSync(script)) return;
    clearInterval(timer);
    execFileSync("/bin/sh", [script], { cwd: process.cwd() });
    writeFileSync(join(dir, "board-done"), String(process.pid));
    process.exit(0);
  }, 50);
}

// `options` are the dialog's rows; `records` overrides what Enter records.
function claudePlan(options = ["Yes, and auto-accept edits", "Yes, and manually approve edits", "Tell Claude what to change"], records) {
  const end = toolUse("ExitPlanMode", { plan: "## Steps\n\n1. Build" });
  let cursor = 0;
  const show = () => draw([rule, " Would you like to proceed?", "", ...numbered(options, cursor, "❯", " "), "", " Esc to cancel"]);
  onKey = (key) => {
    if (key === "Escape") return end("User rejected tool use", true);
    if (key === "Enter") return records ? end(records, true) : end({ approved: options[cursor] });
    cursor = move(cursor, key, options.length);
    show();
  };
  show();
}

// ---- Codex

const item = (payload) => write({ type: "response_item", payload });
const event = (payload) => write({ type: "event_msg", payload });
const done = () => {
  event({ type: "task_complete" });
  composer();
};

const asked = [
  { id: "q1", header: "Color", question: "Which color?", options: [{ label: "Red", description: "warm" }, { label: "Blue", description: "cool" }] },
  { id: "q2", header: "Size", question: "Which size?", options: [{ label: "Small", description: "less" }, { label: "Large", description: "more" }] },
];

// `none` says whether the form has the row that takes notes alone. `records`
// gives what the rollout says was answered, or null if it never says.
function codexQuestions(none, records = (answers) => answers) {
  item({ type: "function_call", name: "request_user_input", call_id: "call_q", arguments: JSON.stringify({ questions: asked }) });
  const answers = {};
  let page = 0;
  let cursor = 0;
  let notes = null;
  const rows = () => [...asked[page].options.map((o) => `${o.label.padEnd(19)}${o.description}`),
    ...(none ? [`${"None of the above".padEnd(19)}Optionally, add details in notes (tab)`] : [])];
  const show = () => draw([`  Question ${page + 1}/${asked.length} (${asked.length - page} unanswered)`, `  ${asked[page].question}`, "",
    ...numbered(rows(), cursor, "›", "  "), "",
    ...(notes === null
      ? [`  tab to add notes | enter to submit ${page + 1 === asked.length ? "all" : "answer"} | esc to interrupt`]
      : [rule, `› ${notes || faint("Add notes")}`, rule, "  tab or esc to clear notes | enter to submit"])]);
  onKey = (key, text) => {
    if (text !== undefined) notes = text;
    else if (key === "Tab") notes = "";
    else if (key === "Enter") {
      const label = asked[page].options[cursor]?.label ?? "None of the above";
      answers[asked[page].id] = { answers: [label, ...(notes ? [`user_note: ${notes}`] : [])] };
      [page, cursor, notes] = [page + 1, 0, null];
      if (page === asked.length) {
        log({ result: answers });
        const recorded = records(answers);
        if (!recorded) return composer();
        item({ type: "function_call_output", call_id: "call_q", output: JSON.stringify({ answers: recorded }) });
        return done();
      }
    } else cursor = move(cursor, key, rows().length);
    show();
  };
  show();
}

function codexSelection() {
  const options = ["Fast", "Careful"];
  let cursor = 0;
  const show = () => draw(["  Pick a speed", "", ...numbered(options, cursor, "›", ""), "", "  Press enter to confirm or esc to go back"]);
  onKey = (key) => {
    if (key === "Enter") {
      log({ result: options[cursor] });
      return done();
    }
    cursor = move(cursor, key, options.length);
    show();
  };
  show();
}

// Asks to run `touch /x`. `broader` adds the row that grants more than that.
function codexApproval(broader, duringAsync = false) {
  if (duringAsync) asyncFrame = false;
  const command = "touch /x";
  const options = ["Yes, proceed", ...(broader ? [`Yes, and don't ask again for commands that start with \`${command}\``] : []),
    "No, and tell Codex what to do differently"];
  const keys = ["y", ...(broader ? ["p"] : []), "esc"];
  item({ type: "function_call", name: "exec_command", call_id: "call_a", arguments: JSON.stringify({ cmd: command, justification: "It marks the spot" }) });
  let cursor = 0;
  const show = () => draw(["  Would you like to run the following command?", "", "  Reason: It marks the spot", "", `  $ ${command}`, "",
    ...numbered(options.map((label, i) => `${label} (${keys[i]})`), cursor, "›", ""), "", "  Press enter to confirm or esc to cancel"]);
  onKey = (key, text) => {
    if (duringAsync) log({ approvalInput: text === undefined ? { key } : { paste: text } });
    if (key === "Enter") {
      log({ result: options[cursor] });
      const denied = cursor === options.length - 1;
      item({ type: "function_call_output", call_id: "call_a", output: denied ? "rejected by user" : "ok" });
      if (!denied) return done();
      // A denial ends the turn.
      event({ type: "turn_aborted", reason: "interrupted" });
      return composer();
    }
    cursor = move(cursor, key, options.length);
    show();
  };
  show();
}

const asyncTool = "request_user_input_async";
const asyncQueue = [];
let asyncFrame = false;
const asyncQuestion = (title, ...options) => ({ title, options });
const format = asyncQuestion("Format?", "PDF", "HTML");
const detail = asyncQuestion("Detail?", "Brief", "Full");
const color = asyncQuestion("Accent?", "Amber", "Teal");

function asyncSummary() {
  asyncFrame = false;
  if (!asyncQueue.length) return [];
  const count = asyncQueue.length;
  return [`  ? ${count} ${count === 1 ? "question" : "questions"}`, "    ⇧← to answer", ""];
}

function showAsync(page) {
  asyncFrame = true;
  const q = asyncQueue[page];
  const { title, options } = q;
  const other = q.draft ? q.draft.replaceAll("\n", "\n       ") : faint("Other");
  const rows = options.length
    ? numbered([...options, other], q.cursor, "›", "  ")
    : [`  ${q.draft ? q.draft.replaceAll("\n", "\n  ") : faint("Type your answer")}`];
  const position = asyncQueue.length > 1 ? [`  ${page + 1} of ${asyncQueue.length}`, ""] : [];
  draw([...position, `  ${title}`, "", ...rows, "",
    `  enter submit   ⌃] skip   ⇧→ ${page ? "prev question" : "main prompt"}${page + 1 < asyncQueue.length ? "   ⇧← next question" : ""}`]);
  onKey = (key, text) => {
    if (key === "S-Right") return page ? showAsync(page - 1) : composer();
    if (key === "S-Left" && page + 1 < asyncQueue.length) return showAsync(page + 1);
    if (key === "Enter" || key === "C-]") {
      if (key === "Enter") {
        const answer = options[q.cursor] ?? q.draft;
        if (!answer) return;
        q.replies.push({ answer, question: title, questionItemId: JSON.stringify([asyncTool, q.id, q.index]) });
      }
      asyncQueue.splice(page, 1);
      return asyncQueue.length ? showAsync(page % asyncQueue.length) : composer();
    }
    if (key === null && text !== undefined) {
      q.cursor = options.length;
      q.draft = text;
    } else if (options.length) {
      q.cursor = move(q.cursor, key, options.length + 1);
    }
    if (name === "asyncapproval" && key === "Down") return codexApproval(false, true);
    showAsync(page);
  };
}

function codexAsync(calls) {
  const replies = [];
  log({ rollout: record, pane: process.env.TMUX_PANE });
  calls.forEach((questions, call) => {
    const id = `async-${call + 1}`;
    item({ type: "function_call", name: asyncTool, call_id: id, arguments: JSON.stringify({ questions }) });
    event({ type: "item_completed", item: { type: "AgentMessage", id, delivery: "async", questions,
      content: [{ type: "Text", text: questions.map(({ title }) => title).join("\n") }] } });
    item({ type: "function_call_output", call_id: id, output: '{"accepted":true}' });
    asyncQueue.push(...questions.map((q, index) => ({ ...q, id, index, cursor: 0, draft: "", replies })));
  });
  composer();
  event({ type: "item_completed", item: { type: "AgentMessage", id: "working",
    content: [{ type: "Text", text: "Still preparing the report." }] } });
  const control = (action) => join(dir, `${name}.${action}`);
  const timer = setInterval(() => {
    const ending = existsSync(control("finish"));
    if (ending || !["asyncbatch", "asyncremote"].includes(name) || existsSync(control("confirm"))) {
      for (const reply of replies.splice(0)) {
        const text = `<send_user_message_question_reply>\n${JSON.stringify([reply])}\n</send_user_message_question_reply>`;
        event({ type: "item_completed", item: { type: "UserMessage", id: randomUUID(), content: [{ type: "text", text }] } });
        item({ type: "message", role: "user", content: [{ type: "input_text", text }] });
      }
    }
    if (!ending) return;
    clearInterval(timer);
    asyncQueue.length = 0;
    done();
  }, 40);
}

function codexRelayTrust() {
  let cursor = 1;
  const options = ["Trust this folder", "Do not trust this folder"];
  const show = () => draw(["Folder access", process.cwd(), "", "Trust this folder?", "",
    ...numbered(options, cursor, "›", ""), "", "enter continue"]);
  onKey = (key) => {
    if (key === "Enter" && cursor === 0) return composer();
    cursor = move(cursor, key, options.length);
    show();
  };
  show();
}

function codexRelayTurn() {
  const assistant = (id, text) => event({ type: "item_completed", item: {
    type: "AgentMessage", id, content: [{ type: "text", text }],
  } });
  assistant("early", "Codex started its reply.");
  // Wait for an explicit fixture signal so the test can take the link down
  // between rollout writes without depending on scheduler timing.
  const timer = setInterval(() => {
    if (!existsSync(join(dir, "continue"))) return;
    clearInterval(timer);
    event({ type: "item_completed", item: { type: "CommandExecution", id: "cmd", command: ["echo", "fixture"], status: "completed",
      aggregated_output: "fixture output", exit_code: 0 } });
    event({ type: "item_completed", item: { type: "FileChange", id: "patch", status: "completed",
      changes: { "fixture.txt": { type: "add", content: "fixture edit" } } } });
    assistant("late", "Codex continued while disconnected.");
    codexQuestions(true);
    log({ waiting: "questions" });
  }, 50);
}

function codexRelayInterrupt() {
  composer();
  onKey = (key) => {
    if (key !== "Escape") return;
    event({ type: "turn_aborted", reason: "interrupted" });
    composer();
  };
}

// ----

const scenarios = {
  question: claudeQuestion, plan: () => claudePlan(),
  narrow: () => claudePlan(["Yes, and auto-accept edits", "Tell Claude what to change"]),
  refused: () => claudePlan(undefined, "User rejected tool use"),
  other: () => codexQuestions(true), plain: () => codexQuestions(false), selection: codexSelection,
  approval: () => codexApproval(true), denial: () => codexApproval(false),
  conflict: () => codexQuestions(false, (answers) => ({ ...answers, q1: { answers: ["Red"] } })),
  extra: () => codexQuestions(false, (answers) => ({ ...answers, unasked: { answers: ["Unknown"] } })),
  silent: () => codexQuestions(false, () => null),
  asyncbatch: () => codexAsync([[format, detail]]),
  asynctext: () => codexAsync([[format, asyncQuestion("What footer?")]]),
  asynctwo: () => codexAsync([[format], [detail]]),
  asyncwithdraw: () => codexAsync([[color]]),
  asyncskip: () => codexAsync([[color]]),
  asyncapproval: () => codexAsync([[color]]),
  asyncremote: () => codexAsync([[format], [detail]]),
  ...(codexRelay ? { relayturn: codexRelayTurn, relayinterrupt: codexRelayInterrupt } : {}),
};
if (claudeRelay) Object.assign(scenarios, {
  stream: claudeRelayTurn, interrupt: claudeRelayInterrupt, delegated: delegatedBoard, upgrade: claudeUpgradeTurn,
});

let turns = 0;
function start(text) {
  name = text.match(/scen:(\w+)/)?.[1] ?? "none";
  if (claude) {
    write({ type: "user", uuid: randomUUID(), promptSource: "typed", message: { content: text } });
    hook("UserPromptSubmit");
  }
  else {
    if (turns === 0 && !forkSource) {
      write({ type: "session_meta", payload: { id: session, cwd: process.cwd(), thread_source: "user", timestamp: new Date().toISOString() } });
    }
    event({ type: "task_started" });
    const id = forkSource ? randomUUID() : `u${++turns}`;
    event({ type: "item_completed", item: { type: "UserMessage", id, content: [{ type: "text", text }] } });
  }
  (scenarios[name] ?? composer)();
}

const KEYS = {
  "\x1b[1;2D": "S-Left", "\x1b[1;2C": "S-Right", "\x1d": "C-]",
  "\r": "Enter", "\t": "Tab", "\x1b": "Escape",
  "\x1b[A": "Up", "\x1bOA": "Up", "\x1b[B": "Down", "\x1bOB": "Down",
};
const sequences = Object.keys(KEYS).sort((a, b) => b.length - a.length);
let buffer = "";
process.stdin.setRawMode(true);
process.stdin.setEncoding("utf8");
process.stdout.write("\x1b[?2004h");
process.stdin.on("data", (chunk) => {
  buffer += chunk;
  while (buffer) {
    if (buffer.startsWith("\x1b[200~")) {
      const end = buffer.indexOf("\x1b[201~");
      if (end < 0) return;
      const text = buffer.slice(6, end).replaceAll("\r", "\n");
      buffer = buffer.slice(end + 6);
      log({ paste: text, ...(asyncFrame && { async: true }) });
      onKey(null, text);
      continue;
    }
    const sequence = sequences.find((s) => buffer.startsWith(s));
    const raw = buffer[0];
    buffer = buffer.slice(sequence?.length ?? 1);
    if (sequence) {
      log({ key: KEYS[sequence], ...(asyncFrame && { async: true }) });
      onKey(KEYS[sequence]);
    } else if (name.startsWith("async")) {
      log({ raw });
      onKey("raw", raw);
    }
  }
});
if (claudeRelay && args.includes("--dangerously-skip-permissions")
    && claudeSettings.skipDangerousModePermissionPrompt !== true && existsSync(join(dir, "upgrade-bypass"))) {
  draw([rule, " WARNING: Claude Code running in Bypass Permissions mode", "", " ❯ No, exit",
    "   Yes, I accept", "", " Enter to confirm · Esc to cancel"]);
  onKey = () => {};
} else if (claudeRelay) claudeRelayTrust();
else if (codexRelay) codexRelayTrust();
else composer();

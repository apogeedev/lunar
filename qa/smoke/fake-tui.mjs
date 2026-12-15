// Stand-ins for the Claude Code and Codex TUIs, with no model behind them. They
// draw the screens Lunar's adapters read, take the keys those press, and keep a
// transcript or rollout as the CLIs do. The word after "scen:" in the first
// message picks what is asked; every key and result is logged under that word.
//
//   fake-tui.mjs <claude|codex> <dir> [the CLI's own arguments]
import { appendFileSync, mkdirSync } from "node:fs";
import { join } from "node:path";
import { randomUUID } from "node:crypto";

const [runtime, dir, ...args] = process.argv.slice(2);
if (args.includes("--version")) process.exit(0);

const claude = runtime === "claude";
const session = claude ? args[args.indexOf("--session-id") + 1] : randomUUID();
const record = claude
  ? join(dir, ".claude", "projects", "fake", `${session}.jsonl`)
  : join(process.env.CODEX_HOME, "sessions", ...new Date().toLocaleDateString("sv").split("-"), `rollout-${session}.jsonl`);
mkdirSync(join(record, ".."), { recursive: true });

let name = "none";
const write = (entry) => appendFileSync(record, `${JSON.stringify(entry)}\n`);
const log = (entry) => appendFileSync(join(dir, `${name}.log`), `${JSON.stringify(entry)}\n`);

const rule = "─".repeat(60);
const faint = (text) => `\x1b[2m${text}\x1b[0m`;
const draw = (rows) => process.stdout.write(`\x1b[H\x1b[2J${rows.join("\r\n")}`);

let input = "";
let onKey;
function composer() {
  const rows = claude
    ? [rule, `❯ ${input}`, rule, "  ? for shortcuts"]
    : [rule, `› ${input || faint("Ask Codex to do anything")}`, rule, "  model · folder", "  ← for agents · ? for shortcuts"];
  draw(["Ready.", "", ...rows]);
  onKey = (key, text) => {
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
  return (result, failed = false) => {
    log({ result, failed });
    write({ type: "user", uuid: randomUUID(), toolUseResult: result,
      message: { content: [{ type: "tool_result", tool_use_id: id, content: failed ? String(result) : "ok", is_error: failed }] } });
    write({ type: "system", subtype: "turn_duration", uuid: randomUUID() });
    composer();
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
function codexApproval(broader) {
  const command = "touch /x";
  const options = ["Yes, proceed", ...(broader ? [`Yes, and don't ask again for commands that start with \`${command}\``] : []),
    "No, and tell Codex what to do differently"];
  const keys = ["y", ...(broader ? ["p"] : []), "esc"];
  item({ type: "function_call", name: "exec_command", call_id: "call_a", arguments: JSON.stringify({ cmd: command, justification: "It marks the spot" }) });
  let cursor = 0;
  const show = () => draw(["  Would you like to run the following command?", "", "  Reason: It marks the spot", "", `  $ ${command}`, "",
    ...numbered(options.map((label, i) => `${label} (${keys[i]})`), cursor, "›", ""), "", "  Press enter to confirm or esc to cancel"]);
  onKey = (key) => {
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
};

function start(text) {
  name = text.match(/scen:(\w+)/)?.[1] ?? "none";
  if (claude) write({ type: "user", uuid: randomUUID(), promptSource: "typed", message: { content: text } });
  else {
    write({ type: "session_meta", payload: { id: session, cwd: process.cwd(), thread_source: "user", timestamp: new Date().toISOString() } });
    event({ type: "task_started" });
    event({ type: "item_completed", item: { type: "UserMessage", id: "u1", content: [{ type: "text", text }] } });
  }
  (scenarios[name] ?? composer)();
}

const KEYS = { "\r": "Enter", "\t": "Tab", "\x1b": "Escape", "\x1b[A": "Up", "\x1bOA": "Up", "\x1b[B": "Down", "\x1bOB": "Down" };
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
      log({ paste: text });
      onKey(null, text);
      continue;
    }
    const sequence = Object.keys(KEYS).sort((a, b) => b.length - a.length).find((s) => buffer.startsWith(s));
    buffer = buffer.slice(sequence?.length ?? 1);
    if (sequence) {
      log({ key: KEYS[sequence] });
      onKey(KEYS[sequence]);
    }
  }
});
composer();

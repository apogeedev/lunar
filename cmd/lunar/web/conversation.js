// The live agents of the rail, their state on board cards, and the conversation
// that replaces the board. The same reader shows a live run and an ended one.
// All recorded text goes through textContent.
import { decideTrust, loadCard, loadCardRun, loadEvents, loadInteraction, loadLatestRun, loadAgentRuns, liveRemote, openFile, resumeRun } from "./adapter.js";
import { composer } from "./composer.js";
import { HEADINGS, recapAnswers, recapChoices, resolvedHeading, unconfirmed, withdrawnQuestion } from "./decision-model.js";
import { decisionPanel } from "./decisions.js";
import { ARROW, button, clickSequence, icon, linkFocus } from "./dom.js";
import { UNSUPPORTED } from "./followup.js";
import { FOLDER, MODES, ROUND } from "./launcher.js";
import { showRemoteFile } from "./remote-file.js";
import { agentRows, fallbackNotice, isInterrupted, keepRecoveryKey } from "./recovery-model.js";
import { RESUME_ERRORS } from "./resume-model.js";
import { blocks, countChanges, diffLines, elapsed, looksLikeDiff, markdown, previewCall, shortDate, toolInput, transcript, withoutInstructions } from "./transcript.js";

const RUNS_MS = 2000;
const EVENTS_MS = 1000;
const ENDED_MS = 5000;
const DOWN = "M8 3v10M3.5 8.5L8 13l4.5-4.5";
const PAGE = 200;
export const RUNTIMES = { claude: "Claude Code", codex: "Codex", opencode: "OpenCode" };
export const STATES = {
  starting: "Starting",
  idle: "Idle",
  working: "Working",
  attention: "Needs input",
  disconnected: "Disconnected",
  ended: "Ended",
  interrupted: "Interrupted",
};

function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

const setText = (node, text) => { if (node.textContent !== text) node.textContent = text; };

export function chip(state) {
  const node = el("span", { class: "state" });
  paintChip(node, state);
  return node;
}

function paintChip(node, state) {
  if (node.dataset.state === state) return;
  node.dataset.state = state;
  const sign = state === "attention" ? "!" : "";
  node.replaceChildren(el("span", { class: "state-icon", "aria-hidden": "true" }, sign), STATES[state] ?? state);
}

// Brings parent's children to `wanted` without moving those already in place, so
// that focus and scrolling survive.
function arrange(parent, wanted) {
  const keep = new Set(wanted);
  for (const child of [...parent.children]) if (!keep.has(child)) child.remove();
  wanted.forEach((node, i) => {
    if (parent.children[i] !== node) parent.insertBefore(node, parent.children[i] ?? null);
  });
}

// --- Live runs: the rail and the board ---

let live = [];
let interrupted = [];
const archived = new Set();
const recoveringRuns = new Map();
const recoveryFeedback = new Map();
const recoveryKeyName = (id) => `lunar-recovery-${id}`;
const recoveryKeys = new Map();

function recoveryKey(id) {
  let key = recoveryKeys.get(id);
  try { key ??= sessionStorage.getItem(recoveryKeyName(id)); } catch {}
  key ??= crypto.randomUUID();
  recoveryKeys.set(id, key);
  try { sessionStorage.setItem(recoveryKeyName(id), key); } catch {}
  return key;
}

function clearRecoveryKey(id) {
  recoveryKeys.delete(id);
  try { sessionStorage.removeItem(recoveryKeyName(id)); } catch {}
}
let liveKnown = false;
let observing = true; // false while the live runs cannot be read
const titles = new Map(); // card id -> title
const railItems = new Map(); // run id -> node
let rail, railList, railCount, showDetails, startAgain, observed, announce;

export const liveRun = (card) => live.find((run) => run.cardId === card);

// The state of a live run, worded alike in the rail, the board and the header.
const activity = (run) => observing ? run.activity ?? "starting" : "disconnected";

// The state of a run that has not ended, as far as the live list tells it.
export function liveState(run) {
  const listed = live.find((other) => other.id === run.id);
  return listed ? activity(listed) : run.state === "ready" ? "idle" : "starting";
}

async function readTitle(card) {
  try {
    const detail = await loadCard(card);
    titles.set(card, detail.title);
    if (detail.archived) archived.add(card);
    else archived.delete(card);
  } catch (error) {
    // An archived card keeps the title it was last seen with.
    if (!titles.has(card)) console.warn(error);
  }
}

// Resolves to the title of a card, or its ID if that cannot be read.
export async function cardTitle(card) {
  if (!titles.has(card)) await readTitle(card);
  return titles.get(card) ?? card;
}

// Takes the titles of a board just read, so that the rail and the open
// conversation follow a title that changed.
export function showTitles({ lanes }) {
  let changed = false;
  for (const { id, title } of lanes.flatMap((lane) => lane.cells.flatMap((cell) => cell.cards))) {
    if (titles.get(id) === title) continue;
    titles.set(id, title);
    changed = true;
  }
  if (!changed) return;
  drawRail();
  view?.header();
}

const dot = () => el("span", { class: "dot", "aria-hidden": "true" });

// The board as last given to decorate(), which its page also changes in place.
let board = { lanes: [] };

// Marks the board cards that have a live run, and counts them in their lane's
// header, including cards the page has not loaded. Also called after each redraw
// and for cards added to the page.
export function decorate(shown = board) {
  board = shown;
  for (const open of document.querySelectorAll(".card-open")) {
    const card = open.closest(".card");
    const run = liveRun(open.dataset.id);
    const mark = card.querySelector(".state");
    const badge = card.querySelector(".question-badge");
    if (!run?.questionIds?.length) badge?.remove();
    else if (!badge) {
      card.querySelector(".card-id").after(el("span", {
        class: "question-badge", role: "img", "aria-label": "Open Codex question", title: "Open Codex question",
      }, "?"));
    }
    if (!run) {
      mark?.remove();
      delete card.dataset.state;
      continue;
    }
    card.dataset.state = activity(run);
    if (mark) paintChip(mark, activity(run));
    else card.querySelector(".card-id").after(chip(activity(run)));
  }
  for (const lane of document.querySelectorAll(".lane")) {
    const cells = board.lanes.find(({ slug }) => slug === lane.dataset.slug)?.cells ?? [];
    const states = cells.flatMap(({ cards }) => cards).map(({ id }) => liveRun(id)).filter(Boolean).map(activity);
    let after = lane.querySelector(".lane-count");
    for (const [state, words] of [["working", "working"], ["attention", "needs input"]]) {
      const count = states.filter((other) => other === state).length;
      let tally = lane.querySelector(`.tally[data-state="${state}"]`);
      if (!count) {
        tally?.remove();
        continue;
      }
      if (!tally) {
        tally = el("span", { class: "tally mono", "data-state": state }, dot(), el("span"));
        after.after(tally);
      }
      setText(tally.lastChild, `${count} ${words}`);
      after = tally;
    }
  }
  showLink();
}

// --- The link between an agent and its card ---

// What the pointer is on and what last took focus: { from: "agent" or "card",
// card } or null. The one that changed last decides while both name a live run.
const links = { hover: null, focus: null };
let latest = "hover";

function linkOf(node) {
  const agent = node?.closest?.(".rail-item");
  if (agent) return { from: "agent", card: agent.dataset.card };
  const open = node?.closest?.(".card")?.querySelector(".card-open");
  return open ? { from: "card", card: open.dataset.id } : null;
}

// A redraw replaces the node under the pointer and focuses its successor. Both
// are reported again, but nothing changed, so `latest` stays.
function noteLink(source, link) {
  const old = links[source];
  links[source] = link;
  if (link && (old?.from !== link.from || old.card !== link.card)) latest = source;
  showLink();
}

// Rings the card of the linked agent, or marks the agent of the linked card.
function showLink() {
  // A focused node may have been removed, which need not be reported.
  const now = { hover: links.hover, focus: linkOf(document.activeElement) };
  const link = [now[latest], now.hover, now.focus].find((l) => l && liveRun(l.card));
  for (const open of document.querySelectorAll(".card-open")) {
    open.closest(".card").classList.toggle("ring", link?.from === "agent" && link.card === open.dataset.id);
  }
  for (const agent of document.querySelectorAll(".rail-item")) {
    agent.classList.toggle("linked", link?.card === agent.dataset.card);
  }
}

function watchLinks() {
  document.addEventListener("pointerover", (event) => noteLink("hover", linkOf(event.target)));
  // Without a related target the pointer has left the page.
  document.addEventListener("pointerout", (event) => { if (!event.relatedTarget) noteLink("hover", null); });
  document.addEventListener("focusin", (event) => noteLink("focus", linkOf(event.target)));
  document.addEventListener("focusout", showLink);
}

function drawRail() {
  const rows = agentRows(live, interrupted);
  rail.hidden = rows.length === 0;
  for (const id of railItems.keys()) if (!rows.some((run) => run.id === id)) railItems.delete(id);
  setText(railCount, String(live.length));
  // Newest first; the server lists the oldest first.
  arrange(railList, rows.toReversed().map((run) => {
    let item = railItems.get(run.id);
    if (!item) {
      const button = el("button", { type: "button", class: "rail-item", "data-run": run.id, "data-card": run.cardId },
        dot(), el("span", { class: "agent-title" }),
        el("span", { class: "agent-state visually-hidden", "aria-hidden": "true" }),
        icon(ARROW, 12, 1.6));
      button.addEventListener("click", () => {
        const running = live.find((entry) => entry.id === run.id);
        if (running) openConversation(run.cardId, running);
        else openRun(run.cardId, run.id);
      });
      item = el("li", {}, button);
      railItems.set(run.id, item);
    }
    const button = item.firstChild;
    const title = titles.get(run.cardId) ?? run.cardId;
    const kind = run.state === "ended" ? "interrupted" : activity(run);
    const state = STATES[kind] ?? kind;
    const tip = `${title} · ${state} · ${RUNTIMES[run.runtime] ?? run.runtime}`;
    setText(button.querySelector(".agent-title"), title);
    const label = button.querySelector(".agent-state");
    setText(label, state);
    label.classList.toggle("visually-hidden", kind !== "interrupted");
    if (button.title !== tip) button.title = tip;
    button.dataset.state = kind;
    button.setAttribute("aria-label", `${title}, ${state}`);
    if (view?.run?.id === run.id) button.setAttribute("aria-current", "page");
    else button.removeAttribute("aria-current");
    return item;
  }));
}

let runsTimer;
let readingRuns = false;
let readRunsAgain = false;

// Reads the live runs now, after any read already on its way.
export function refreshRuns() {
  readRunsAgain = true;
  pollRuns();
}

async function pollRuns() {
  clearTimeout(runsTimer);
  if (readingRuns || document.visibilityState !== "visible") return;
  readRunsAgain = false;
  readingRuns = true;
  try {
    const { runs: next, interrupted: saved = [] } = await loadAgentRuns();
    observed(next);
    const titleReads = new Set(next.filter((run) => !titles.has(run.cardId) || !liveRun(run.cardId)).map((run) => run.cardId));
    for (const run of saved) {
      if (!titles.has(run.cardId) || !isInterrupted(run, interrupted)) titleReads.add(run.cardId);
    }
    await Promise.all([...titleReads].map(readTitle));
    live = next;
    interrupted = saved;
    liveKnown = true;
    observing = true;
    drawRail();
    decorate();
    view?.update();
  } catch (error) {
    // The live entries stay; losing sight of Lunar ends nothing.
    console.warn(error);
    observing = false;
    drawRail();
    decorate();
    view?.header();
  }
  readingRuns = false;
  runsTimer = setTimeout(pollRuns, readRunsAgain ? 0 : RUNS_MS);
}

// --- Routing: #conversation=<card id>[&run=<run id>] ---

const ROUTE = "#conversation=";
let view = null;

// The address of a card's conversation, or of one exact run of it.
export const conversationHash = (card, run) =>
  ROUTE + encodeURIComponent(card) + (run ? `&run=${encodeURIComponent(run)}` : "");

function address() {
  if (!location.hash.startsWith(ROUTE)) return { card: null, pinned: null };
  const [card, ...rest] = location.hash.slice(ROUTE.length).split("&");
  const decode = (text) => { try { return decodeURIComponent(text); } catch { return text; } };
  // An empty run ID still names a run, one that does not exist.
  const run = rest.find((part) => part.startsWith("run="));
  return { card: decode(card), pinned: run === undefined ? null : decode(run.slice(4)) };
}

// Shows `run` of the card; without one, its live run or else its latest.
export function openConversation(card, run = liveRun(card)) {
  const hash = conversationHash(card);
  if (location.hash !== hash) history.pushState(null, "", hash);
  if (!route(run)) view.focus();
}

// Shows exactly the run of that ID, under its own address.
export function openRun(card, id) {
  const hash = conversationHash(card, id);
  if (location.hash !== hash) history.pushState(null, "", hash);
  if (!route()) view.focus();
}

export const conversationOpen = () => view !== null;
export const focusConversation = () => view?.focus();

// Makes the view match the address and `run`, and reports whether it changed. A
// view only ever shows one run: another one gets a new view, so nothing read for
// the former can reach it.
function route(run) {
  const { card, pinned } = address();
  if ((view?.card ?? null) === card && (view?.pinned ?? null) === pinned && (!run || view.run?.id === run.id)) return false;
  view?.close();
  view = card ? conversation(card, pinned, run) : null;
  document.querySelector(".content").hidden = view !== null;
  const overview = document.querySelector("nav a");
  if (view) overview.removeAttribute("aria-current");
  else overview.setAttribute("aria-current", "page");
  drawRail();
  return true;
}

// Overview is the page without a hash; following it must not reload.
function openOverview() {
  if (!location.hash) return;
  history.pushState(null, "", location.pathname + location.search);
  route();
}

// `onRuns` is given the live runs after each read of them, and `notice` shows a
// message, as a failure if its second argument is true.
export function initConversations({ details, launch, onRuns, notice }) {
  announce = notice;
  observed = onRuns;
  showDetails = details;
  startAgain = launch;
  railList = el("ul");
  railCount = el("span", { class: "count mono", "aria-label": "Live agents" });
  rail = el("section", { class: "live-agents", "aria-labelledby": "agents-title", hidden: "" },
    el("div", { class: "agents-head" }, el("h2", { id: "agents-title" }, "Agents"), railCount), railList);
  document.getElementById("desktop-update-notice").before(rail);
  watchLinks();
  document.querySelector("nav a").addEventListener("click", (event) => {
    event.preventDefault();
    openOverview();
  });
  window.addEventListener("hashchange", () => route());
  window.addEventListener("popstate", () => route());
  document.addEventListener("visibilitychange", pollRuns);
  route();
  pollRuns();
}

// --- Rendering content ---

const OPEN_ERRORS = {
  invalid: "That link isn’t a valid file path.",
  file_not_allowed: "Lunar only opens files in the conversation’s own folder and in folders added to Lunar.",
  file_not_found: "That file doesn’t exist.",
  open_unsupported: "Opening files is not supported on this system.",
};

async function openLinked(target, run, outside) {
  // Cleared so that a repeated message is announced again.
  announce("");
  try {
    await openFile(target, run, outside);
  } catch (error) {
    console.warn(error);
    const action = !outside && error.code === "file_not_allowed"
      ? { label: "Open anyway", run: () => openLinked(target, run, true) }
      : undefined;
    announce(OPEN_ERRORS[error.code] ?? "Couldn’t open that file. Try again.", true, false, action);
  }
}

function inlineNodes(nodes, run) {
  return nodes.flatMap((node) => {
    if (typeof node === "string") return node;
    if (node.type === "code") return el("code", {}, node.text);
    if (node.type === "link") {
      return el("a", { href: node.href, target: "_blank", rel: "noopener noreferrer" }, ...inlineNodes(node.children, run));
    }
    if (node.type === "file") {
      // Without a run, a relative path has no folder to start from.
      if (!run && !node.target.startsWith("/")) return ["[", ...inlineNodes(node.children, run), `](${node.target})`];
      const button = el("button", { type: "button", class: "file-link", title: node.target }, ...inlineNodes(node.children, run));
      if (run?.remote) {
        button.setAttribute("aria-haspopup", "dialog");
        button.addEventListener("click", () => view?.openRemoteFile(run, node.target, button));
      } else button.addEventListener("click", () => openLinked(node.target, run?.id));
      return button;
    }
    return el(node.type, {}, ...inlineNodes(node.children, run));
  });
}

function blockNodes(nodes, run) {
  return nodes.map((node) => {
    switch (node.type) {
      case "pre": return code(node.text);
      case "heading": return el(`h${Math.min(node.level + 2, 6)}`, {}, ...inlineNodes(node.children, run));
      case "quote": return el("blockquote", {}, ...blockNodes(node.blocks, run));
      case "list": {
        const list = el(node.ordered ? "ol" : "ul", {}, ...node.items.map((item) => el("li", {}, ...blockNodes(item, run))));
        if (node.start !== 1) list.start = node.start;
        return list;
      }
      case "table": return el("div", { class: "table" }, el("table", {},
        el("thead", {}, el("tr", {}, ...node.head.map((cell) => el("th", {}, ...inlineNodes(cell, run))))),
        el("tbody", {}, ...node.rows.map((row) => el("tr", {}, ...row.map((cell) => el("td", {}, ...inlineNodes(cell, run))))))));
      default: return el("p", {}, ...inlineNodes(node.children, run));
    }
  });
}

// `run` is the run the text is from, if any. Its location determines how its file
// links are opened, and relative links start from its folder.
export const rich = (text, run) => el("div", { class: "markdown" }, ...blockNodes(markdown(text), run));
const code = (text) => el("pre", { tabindex: "0" }, el("code", {}, text));
const diff = (lines) => el("pre", { class: "diff", tabindex: "0" },
  ...lines.map((line) => el("span", { class: line.kind }, `${line.text}\n`)));
const box = (label, text, kind = "") => el("pre", { class: `out ${kind}`.trim(), role: "group", "aria-label": label, tabindex: "0" }, el("code", {}, text));
const placeholder = () => el("p", { class: "image-placeholder" }, "[Image — not shown in Lunar]");

// --- Tool calls: one is a row, several in a row are a group of them ---

const statusOf = (tool, ended) => tool.done ? tool.error ? "error" : "done" : ended ? "unfinished" : "running";
const STATUSES = {
  done: ["✓", "done"],
  error: ["✗", "failed"],
  running: ["", "running"],
  unfinished: ["–", "no result recorded"],
};

// The line of a call: how it went, its name and its subject. Inside a flex line
// the spaces do not show; they keep the words apart when read as text.
function toolLine(tool, ended, subject = toolInput(tool.input).subject) {
  const status = statusOf(tool, ended);
  const [sign, words] = STATUSES[status];
  return [
    el("span", { class: "mark", "data-status": status, title: words, "aria-hidden": "true" }, status === "running" ? dot() : sign),
    el("span", { class: "visually-hidden" }, `${words}:`), " ",
    el("span", { class: "tool-name" }, tool.name ?? "Tool"), " ",
    el("span", { class: "subject" }, subject),
  ];
}

function newRow() {
  const node = el("details", { class: "tool", "data-anchor": "" }, el("summary"), el("div", { class: "tool-body" }));
  // The click opens the row after this handler.
  node.firstChild.addEventListener("click", () => node.fill?.());
  return node;
}

// Opens a row other than by a click on it.
function openRow(node) {
  node.open = true;
  node.fill?.();
}

function paintRow(node, tool, ended) {
  const input = toolInput(tool.input);
  node.dataset.status = statusOf(tool, ended);
  node.firstChild.replaceChildren(...toolLine(tool, ended, input.subject), el("span", { class: "caret", "aria-hidden": "true" }, "▾"));
  // A change can be long, so a closed row leaves it out until it is opened.
  node.fill = () => {
    node.fill = null;
    node.lastChild.replaceChildren(...toolBody(tool, input, ended));
  };
  if (node.open || !("diff" in input)) node.fill();
  else node.lastChild.replaceChildren();
}

const newGroup = () => el("details", { class: "cluster" }, el("summary", { "data-anchor": "" }), el("div", { class: "rows" }));

// The head of a group, over the one call that stands for all while it is closed.
function paintGroup(node, tools, ended) {
  const count = (status) => tools.filter((tool) => statusOf(tool, ended) === status).length;
  const shown = previewCall(tools, ended);
  const signature = JSON.stringify([tools.length, count("running"), count("done"), count("error"), ended, shown]);
  if (node.signature === signature) return;
  node.signature = signature;
  const tally = (status) => count(status) ? [" ", el("span", { class: "mark", "data-status": status },
    el("span", { "aria-hidden": "true" }, `${STATUSES[status][0]} ${count(status)}`),
    el("span", { class: "visually-hidden" }, `${count(status)} ${STATUSES[status][1]}`))] : [];
  node.firstChild.replaceChildren(
    el("span", { class: "group-head" }, el("span", { class: "group-count" }, `${count("running") ? "Running" : "Ran"} ${tools.length} tools`),
      ...tally("done"), ...tally("error"), icon(ARROW, 10, 1.8)), " ",
    el("span", { class: "preview" }, ...toolLine(shown, ended), " ", el("span", { class: "more" }, `+${tools.length - 1} more`)),
  );
}

// What an opened call shows: the change it made, or its input, unless the row
// already says all of it, and its output.
function toolBody(tool, input, ended) {
  const out = [];
  if ("diff" in input) {
    const lines = input.diff;
    const { added, removed } = countChanges(lines);
    out.push(el("div", { class: "change" },
      el("div", { class: "change-bar" }, el("span", { class: "subject" }, input.subject), " ",
        el("span", { class: "added" }, `+${added}`), " ", el("span", { class: "removed" }, `−${removed}`)),
      diff(lines)));
    // The output of an edit that worked only repeats the change.
    if (tool.done && !tool.error) return out;
  } else if (input.text) out.push(box("Input", input.text, "input"));
  if (!tool.done) {
    out.push(el("p", { class: "no-output" }, ended ? "No result was recorded." : "No result yet."));
    return out;
  }
  for (const part of tool.output) {
    if (part.type === "image") out.push(placeholder());
    else if (tool.error) out.push(box("Error", part.text, "failed"));
    else out.push(looksLikeDiff(part.text) ? diff(diffLines(part.text)) : box("Output", part.text));
  }
  if (!tool.output.length) out.push(el("p", { class: "no-output" }, "No output."));
  return out;
}

function answerRecap(questions, answers) {
  return questions.map((q, i) => {
    const answer = answers?.[i];
    const options = (q.options ?? []).map((option) => {
      const chosen = answer?.selected?.includes(option.label);
      return el("li", chosen ? { class: "chosen" } : {},
        `${chosen ? "✓ " : ""}${option.label}${option.description ? ` — ${option.description}` : ""}`);
    });
    return el("div", { class: "question" },
      el("p", {}, el("strong", {}, q.question ?? "")),
      el("ul", {}, ...options),
      ...(answer?.text ? [el("p", { class: "custom-answer" }, `Answer: ${answer.text}`)] : []));
  });
}

const planStatus = { approved: "Plan approved", declined: "Plan declined" };

// The read-only record of a request: what was asked and what was confirmed.
function requestBody({ request, resolved }, run, ended) {
  const { runtime } = run;
  const out = [el("h3", {}, resolved ? resolvedHeading(runtime, request, resolved) : HEADINGS[request.type] ?? HEADINGS.selection)];
  const { offered, given } = recapChoices(runtime, request, resolved);
  if (request.title) out.push(el("p", {}, request.title));
  if (request.command) out.push(code(String(request.command)));
  if (request.plan) out.push(rich(request.plan, run));
  else if (request.type === "plan") out.push(el("p", {}, "The plan text is unavailable."));
  if (request.questions) out.push(...answerRecap(request.questions, resolved && recapAnswers(runtime, request, resolved)));
  else if (given) out.push(el("button", { type: "button", class: "given", disabled: "" }, given));
  else if (offered) {
    out.push(el("ul", {}, ...offered.map((o) => {
      const chosen = resolved && !resolved.error && [o.id, o.label].includes(resolved.outcome);
      return el("li", chosen ? { class: "chosen" } : {}, `${chosen ? "✓ " : ""}${o.label ?? o}`);
    })));
  }
  if (resolved?.error) out.push(el("p", { class: "notice" }, String(resolved.error)));
  else if (resolved && unconfirmed(runtime, request, resolved)) {
    out.push(el("p", { class: "notice" }, "The runtime’s result doesn’t confirm an answer to every question."));
  }
  if (!resolved) {
    out.push(el("p", { class: "waiting" }, ended ? "No decision was confirmed before the session ended." : "Waiting for a decision."));
  }
  return out;
}

function itemBody(item, run, ended) {
  switch (item.type) {
    case "message": return [
      el("p", { class: "who visually-hidden" }, item.role === "user" ? "You" : RUNTIMES[run.runtime] ?? run.runtime),
      // What the user typed is shown as typed, without the instructions Lunar adds
      // to a bug report; the agent writes Markdown.
      ...item.parts.map((part) => part.type === "image" ? placeholder()
        : item.role === "user" ? el("p", { class: "typed" }, withoutInstructions(part.text)) : rich(part.text, run)),
    ];
    case "plan": return [el("h3", {}, planStatus[item.status] ?? "Plan"), rich(item.text ?? "Plan text is unavailable.", run)];
    case "request": return requestBody(item, run, ended);
    default: return [el("p", {}, item.text)];
  }
}

const itemClass = (item) => item.type === "message" ? `message ${item.role}`
  : item.type === "notice" && item.failed ? "task-notice failed"
    : item.type === "notice" ? "task-notice"
      : item.type === "request" && !item.resolved ? "request pending"
        : item.type === "request" && withdrawnQuestion(item.request, item.resolved) ? "request withdrawn" : item.type;

// --- Keeping focus and opened calls through a redraw ---

// Finds the way back to a focused link or code block whose message or tool is
// about to be rendered anew, or to the transcript if it is gone. `nodes` gives the
// entry of every key, before and after.
function holdFocus(list, nodes) {
  const focused = document.activeElement;
  if (!list.contains(focused)) return () => {};
  const owner = focused.closest("article, .tool");
  const group = owner ? null : focused.closest(".cluster");
  const key = owner?.dataset.key ?? owner?.dataset.tool ?? group?.toolKeys[0];
  const alike = (within) => [...within.querySelectorAll(focused.tagName)]
    .filter((node) => ["href", "title"].every((name) => node.getAttribute(name) === focused.getAttribute(name)));
  const nth = owner ? alike(owner).indexOf(focused) : -1;
  return () => {
    if (focused === document.activeElement) return;
    // A row that enters, leaves or changes group loses focus on the way.
    const survivor = nodes.get(key)?.node;
    // A group left with one call gives way to its row, or to another group.
    const target = focused.isConnected ? focused
      : group ? (survivor?.closest(".cluster") ?? survivor)?.firstChild : survivor && alike(survivor)[nth];
    (target?.isConnected ? target : list.closest(".reading")).focus({ preventScroll: true });
  };
}

// Whether one of these rows was open or focused on its own, outside any group in
// `list`: the group it joins then has to keep it in view.
const heldAlone = (rows, list) =>
  rows.some((row) => row.parentElement === list && (row.open || row.contains(document.activeElement)));

// --- Earlier messages ---

// Whether a part of the transcript, going by the events it holds, has earlier ones.
const lacksStart = (events) => events.length > 0 && events[0].seq > 1;

// Loads the events before those a part of the transcript holds, a page at a
// time, whenever the top of its `list` is within a viewport's height of what
// `scroller` shows. `held()` is the events, `add(page)` puts more in front and
// draws them. `check` is to be called when either of the two nodes scrolled or
// changed its size; `line` says what is going on, and goes right before the list.
function earlierPages({ scroller, list, run, held, add }) {
  const line = el("p", { class: "earlier", hidden: "" });
  let closed = false;
  let loading = false;
  let pause = null; // the timer of the next try, after a failed one

  const near = () => {
    if (!list.checkVisibility()) return false;
    const view = scroller.getBoundingClientRect();
    const { top } = list.getBoundingClientRect();
    return top > view.top - view.height && top < view.bottom + view.height;
  };

  async function check() {
    if (closed || loading || pause !== null || !lacksStart(held()) || !near()) return;
    loading = true;
    line.textContent = "Loading earlier messages…";
    line.hidden = false;
    try {
      const page = await loadEvents(run().id, { before: held()[0].seq, limit: PAGE });
      if (closed) return;
      // Asking again at once would bring the same.
      if (!page.length) throw new Error("the record has no earlier events");
      line.hidden = true;
      // Others may have come in front since this was asked for.
      const lacking = page.filter((event) => event.seq < held()[0].seq);
      if (lacking.length) add(lacking);
    } catch (error) {
      console.warn(error);
      if (closed) return;
      line.textContent = "Couldn’t load earlier messages. Retrying…";
      line.hidden = false;
      pause = setTimeout(() => {
        pause = null;
        line.hidden = true;
        check();
      }, ENDED_MS);
    }
    loading = false;
    check(); // a page can draw as little as one more call in a closed group
  }

  return { line, check, close: () => { closed = true; clearTimeout(pause); } };
}

// --- Inherited history ---

// What a continued run inherited from one ancestor: its record up to `through`,
// shown without any control over it. `place` keeps the reader's position in
// `scroller` while the segment changes. It starts out hidden (see reveal()).
function fallbackLine(run) {
  const text = fallbackNotice(run);
  return el("p", { class: "recovery-notice", ...(text ? {} : { hidden: "" }) }, text);
}

function segment({ run, through }, label, scroller, place) {
  let events = [];
  let closed = false;
  let loaded = false;
  const note = el("p", { class: "empty" }, "Loading earlier conversation…");
  const list = el("div", { class: "turns" });
  const earlier = earlierPages({
    scroller,
    list,
    run: () => run,
    held: () => events,
    add: (page) => {
      events = page.concat(events);
      place(draw);
    },
  });
  const node = el("section", { class: "segment", "aria-label": label, hidden: "" },
    // No anchor: an earlier page goes in below it, above what is being read.
    el("p", { class: "divider" }, label), fallbackLine(run), note, earlier.line, list);
  const nodes = new Map(); // every key of an item -> { node }, as last drawn

  function draw() {
    const shown = blocks(transcript(events));
    const restoreFocus = holdFocus(list, nodes);
    const former = new Map(nodes);
    const formerNodes = (item) => item.keys.map((key) => former.get(key)?.node).filter(Boolean);
    // An item that is still the same keeps its node, and so the reader's place.
    const keep = (item, create) => {
      const signature = JSON.stringify(item);
      const node = formerNodes(item).find((was) => was.signature === signature) ?? create();
      node.signature = signature;
      for (const key of item.keys) nodes.set(key, { node });
      return node;
    };
    const toolRow = (tool) => {
      const open = formerNodes(tool).some((was) => was.open);
      const row = keep(tool, () => {
        const node = newRow();
        node.dataset.tool = tool.key;
        paintRow(node, tool, true);
        return node;
      });
      if (open) openRow(row);
      else row.open = false;
      return row;
    };
    const group = (tools) => {
      const rows = tools.flatMap(formerNodes);
      const node = newGroup();
      node.toolKeys = tools.flatMap((tool) => tool.keys);
      node.open = heldAlone(rows, list) || rows.some((was) => was.closest(".cluster")?.open);
      paintGroup(node, tools, true);
      node.lastChild.append(...tools.map(toolRow));
      return node;
    };
    nodes.clear();
    arrange(list, shown.map((block) => {
      if (block.type === "cluster") return block.tools.length > 1 ? group(block.tools) : toolRow(block.tools[0]);
      // Nothing here is waiting for anyone.
      const node = keep(block, () => el("article", { class: itemClass(block).replace(" pending", ""), "data-anchor": "" }, ...itemBody(block, run, true)));
      node.dataset.key = block.key;
      return node;
    }));
    restoreFocus();
    note.hidden = shown.length > 0 || lacksStart(events);
    note.textContent = "No messages were recorded.";
  }

  // The latest page. Those before it follow as the reader comes near.
  async function read() {
    try {
      const page = through ? await loadEvents(run.id, { before: through + 1, limit: PAGE }) : [];
      if (closed) return;
      events = page;
      loaded = true;
      place(draw);
    } catch (error) {
      console.warn(error);
      if (closed) return;
      note.textContent = "Couldn’t read this part of the history. Retrying…";
      setTimeout(() => { if (!closed) read(); }, ENDED_MS);
    }
  }

  read();
  return {
    node,
    whole: () => loaded && !lacksStart(events),
    check: earlier.check,
    close: () => {
      closed = true;
      earlier.close();
    },
  };
}

// --- Pending launch: folder trust and delivery of the first prompt ---

async function hasEnded(run) {
  if (run.state === "ended") return true;
  try {
    return (await loadInteraction(run.id)).run.state === "ended";
  } catch (error) {
    console.warn(error);
    return error.code === "run_not_found";
  }
}

const TRUST_ERRORS = {
  stale: "That prompt has changed. Check it and decide again.",
  unconfirmed: "Couldn’t confirm that your answer took effect. Check again below.",
  remote_unreachable: "The machine can’t be reached. Nothing was sent.",
  relay_updating: "Lunar is checking relay ownership. Nothing was sent.",
  recovery_required: "Lunar couldn’t confirm relay recovery. Nothing was sent.",
  remote_machine_changed: "The SSH destination leads to another machine now. Nothing was sent.",
  remote_relay_unsupported: "The relay on the machine is too old to take an answer. Nothing was sent.",
};

// The banner over a run's transcript. `shownRun` is the run of the view, and
// `changed` follows a decision that may have changed it.
function launchBanner(card, shownRun, changed, pinned, relayPaused) {
  const node = el("div", { class: "launch-banner", role: "status", hidden: "" });
  const message = el("p", { class: "notice" });
  let shown = ""; // what the banner says, so that polling keeps its controls
  let notice = ""; // why the last answer failed
  let deciding = null; // the answer on its way, as { request }
  let closed = false;
  let timer;
  let last = null;
  let trustStale = false;
  const stale = (run) => Boolean(run?.remote && (!observing || relayPaused() || run.disconnected || run.remote.stop));

  // An answer holds back others to the same prompt until it settles or times
  // out. It is never repeated here: each one sent is a click on the prompt shown.
  async function decide(run, request, decision) {
    if (deciding?.request === request || trustStale || stale(shownRun())) return;
    const opener = clickSequence();
    const mine = deciding = { request };
    notice = "";
    paint(last);
    let view;
    let failed = "";
    try {
      view = await decideTrust(run, request, decision);
    } catch (error) {
      console.warn(error);
      failed = TRUST_ERRORS[error.code] ?? (error.lost ? TRUST_ERRORS.unconfirmed : "Couldn’t send your answer. Try again.");
    }
    // A replacement prompt may have been answered meanwhile.
    if (closed || deciding !== mine) return;
    deciding = null;
    notice = failed;
    changed();
    paint(view ?? last);
    // A cancelled launch goes back to the launcher, with the prompt kept.
    if (view && decision === "cancel") startAgain(card, opener);
    else watch();
  }

  function content(view) {
    const { run, trust, kickoff } = view;
    const runtime = RUNTIMES[run.runtime] ?? run.runtime;
    const delivered = kickoff?.state === "delivered";
    if (run.state !== "ended" && trust) {
      const answer = (decision) => () => decide(run.id, trust.id, decision);
      const buttons = [el("button", { type: "button", class: "primary" }, "Trust")];
      buttons[0].addEventListener("click", answer("trust"));
      // Only a launch that has not become ready can be cancelled.
      if (run.state !== "ready") {
        buttons.push(el("button", { type: "button" }, "Cancel launch"));
        buttons[1].addEventListener("click", answer("cancel"));
      }
      return [
        `trust ${trust.id} ${run.state} ${delivered}`,
        el("div", { class: "launch-text" },
          el("strong", {}, `${RUNTIMES[trust.runtime] ?? trust.runtime} needs your permission to open ${trust.dir}`),
          el("p", {}, delivered ? "The agent is waiting for your decision."
            : "The launch is waiting. Your prompt will be sent after folder access is confirmed.")),
        ...buttons,
      ];
    }
    // A withdrawn prompt was dismissed or moved to the composer.
    if (!kickoff || delivered || kickoff.state === "cancelled") return null;
    // A run read out of history offers nothing to act on once it has ended.
    if (run.state === "ended" && (pinned() || isInterrupted(run, interrupted))) return null;
    const text = (key, title, detail) => [key, el("div", { class: "launch-text" }, el("strong", {}, title), el("p", {}, detail))];
    if (run.state === "ended") {
      // Its last records may still be on their way.
      if (kickoff.state === "sending") return null;
      const retry = el("button", { type: "button", class: "primary" }, "Try again");
      retry.addEventListener("click", () => startAgain(card));
      return [...text("failed",
        run.endReason === "spawn_failed" ? `${runtime} couldn’t start` : "The session ended before your prompt was confirmed",
        "Your prompt is saved in the launcher. Anything reported about it is below."), retry];
    }
    // The runtime would have changed the text, so none of it was written.
    if (kickoff.state === "failed") {
      return text("rejected", `${runtime} can’t receive this prompt unchanged`,
        `${UNSUPPORTED[kickoff.error] ?? ""} It was not sent. Your prompt is saved; edit it and start again after this session ends.`);
    }
    if (kickoff.state === "unknown") {
      return text("unknown", `Couldn’t confirm that ${runtime} received your prompt`,
        "It was not sent again. Your prompt is saved in this card’s launcher.");
    }
    // A screen only the user can get past, outside Lunar.
    if (view.blocked) return text(`blocked ${view.blocked}`, view.slow ? `${runtime} is taking long to start` : `${runtime} is waiting for you`, view.blocked);
    return text("pending", `Starting ${runtime}…`, "Your prompt will be sent when it is ready.");
  }

  function paint(view) {
    last = view;
    const [key, ...children] = content(view) ?? [""];
    if (key !== shown) {
      shown = key;
      node.hidden = !key;
      node.replaceChildren(...children, message);
    }
    // Only a prompt still in view needs a word on its answer.
    const asking = view.run.state !== "ended" && view.trust;
    if (!asking && view.kickoff?.state === "delivered") notice = "";
    const sending = asking && deciding?.request === view.trust.id;
    const locked = asking && (trustStale || stale(shownRun()));
    if (asking && view.run.remote) {
      for (const button of node.querySelectorAll("button")) button.disabled = Boolean(locked);
    }
    const text = sending ? "Sending your answer…" : locked ? "Waiting for Lunar to verify this request." : asking ? notice : "";
    message.classList.toggle("sending", Boolean(sending));
    if (message.textContent !== text) message.textContent = text;
    message.hidden = !text;
  }

  async function watch() {
    clearTimeout(timer);
    const run = shownRun();
    if (closed || !run) return;
    try {
      const view = await loadInteraction(run.id);
      if (closed || shownRun()?.id !== view.run.id) return;
      trustStale = stale(view.run);
      if (trustStale && view.run.state !== "ended" && !view.trust && last?.trust) view.trust = last.trust;
      paint(view);
    } catch (error) {
      console.warn(error);
      if (!closed && run.remote && last) {
        trustStale = true;
        paint(last);
      }
    }
    clearTimeout(timer);
    // A trust dialog can appear at any point of a live run.
    const settled = last?.run.state === "ended" && last.kickoff?.state !== "sending";
    if (!closed && !settled) timer = setTimeout(watch, 1000);
  }

  return {
    node,
    watch,
    update() {
      if (last && stale(shownRun())) {
        trustStale = true;
        paint(last);
      }
    },
    close: () => {
      closed = true;
      clearTimeout(timer);
    },
  };
}

// --- The conversation view ---

function conversation(card, pinned, run) {
  let closed = false;
  let segments = null; // the inherited history, once asked for
  let events = [];
  let timer;
  let reading = false;
  let loaded = false;
  let follow = true;
  let viewer;
  const nodes = new Map(); // every key of an item -> { node, signature }
  // The recorded items in order, as [{ node, user }], `user` being the event of a
  // user message.
  let rounds = [];
  let hidden = Infinity; // the user message from which on they are left out (see `place`)
  let sent = []; // messages that are not recorded yet, as [{ id, text, node }]
  // What the composer needs to know of the events held (see `place`).
  const record = { loaded: false, last: 0, begun: 0, done: 0, users: [] };
  const openClusters = new Set(); // keys of calls whose group is expanded

  const title = el("h1", {}, titles.get(card) ?? card);
  const details = el("button", { type: "button", class: "card-link", title: "Open card details" }, card);
  const facts = el("div", { class: "facts" });
  const machine = el("span", { class: "remote-machine" });
  const directory = el("span", { class: "remote-directory" });
  const connectionText = el("span", { role: "status" });
  const connectionDetails = el("span", { id: "remote-connection-details", class: "remote-connection-details" });
  const connection = el("span", { class: "remote-connection", tabindex: "0", "aria-describedby": connectionDetails.id },
    dot(), connectionText, connectionDetails);
  const remoteLocation = el("div", { class: "remote-location", hidden: "" }, machine, directory, connection);
  let snapshot;
  const relayPaused = () => ["updating", "recovery_required"].includes(snapshot?.upgradeState);
  let readingMachine = false;
  let machineReadAt = 0;
  const mode = el("span", { class: "run-mode", role: "img", hidden: "" });
  // Announced when it changes, so the time, which always does, stays outside.
  const state = el("span", { class: "state", role: "status" });
  const took = el("span", { class: "took" });
  const list = el("div", { class: "turns" });
  const empty = el("p", { class: "empty" }, "Loading conversation…");
  const inherited = el("div", { class: "inherited" });
  const opening = el("p", { class: "divider opening", "data-anchor": "", hidden: "" });
  const boundary = el("p", { class: "divider boundary", "data-anchor": "", hidden: "" });
  const fallback = el("p", { class: "recovery-notice", hidden: "" });
  // The last line. It takes no space while empty, so tick() keeps a reader at
  // the end there as turns start and stop.
  const working = el("p", { class: "working" }, dot(), el("span"));
  const scroller = el("div", { class: "reading", tabindex: "0", role: "region", "aria-label": "Transcript" });
  const earlier = earlierPages({
    scroller,
    list,
    run: () => current.run,
    held: () => events,
    add: (page) => {
      events = page.concat(events);
      draw();
    },
  });
  scroller.append(inherited, boundary, fallback, opening, empty, earlier.line, list, working);
  let deciding = null; // the controls of a pending request, while the run is live
  let decidingIDs = []; // the requests they show
  const jump = el("button", { type: "button", class: "jump", hidden: "" }, icon(DOWN, 11, 2, ROUND), "Jump to latest");
  const banner = launchBanner(card, () => current.run, () => { current.update(); refreshRuns(); }, () => pinned !== null, relayPaused);
  const root = el("section", { class: "conversation", "aria-label": "Conversation" },
    el("header", {}, title, details, facts, mode, el("span", { class: "run-state" }, state, took)),
    remoteLocation,
    banner.node,
    el("div", { class: "transcript" }, scroller, jump),
  );
  document.body.insertBefore(root, document.getElementById("toast"));

  let composing = null; // the composer, once the run is known
  let greeted = false; // a continuation's composer has had the keyboard
  let recoveryBusy = false;
  let recoveryFailure = null;
  const resume = button("Resume", {}, () => recover());
  const recoveryNote = el("p", { class: "recovery-error", role: "status" });
  const jumpLive = button("Jump to live conversation", { hidden: "" }, () => {
    const holder = liveRun(card) ?? recoveryFailure?.run;
    if (holder && holder.state !== "ended") openConversation(card, holder);
  });
  const recoveryActions = el("div", { class: "recovery-actions" }, resume, jumpLive, recoveryNote);
  const interruptedHere = () => isInterrupted(current.run, interrupted);

  function recoveryControls() {
    const available = current.ended && interruptedHere();
    composing.setRecovery(available, recoveryBusy);
    if (available) {
      if (!recoveryActions.isConnected) composing.root.append(recoveryActions);
    } else {
      recoveryActions.remove();
    }
    resume.hidden = archived.has(card);
    resume.disabled = recoveryBusy;
    jumpLive.hidden = recoveryFailure?.code !== "card_busy";
    setText(recoveryNote, recoveryFailure ? ({
      not_interrupted: "This conversation is no longer interrupted.",
      card_not_found: "This card is unavailable for recovery.",
      transcript_unsettled: "Lunar is still saving the transcript. Try again shortly.",
      invalid: "The saved model or effort is unavailable for this runtime.",
    }[recoveryFailure.code] ?? RESUME_ERRORS[recoveryFailure.code] ?? RESUME_ERRORS.launch_failed) : "");
    const head = root.querySelector("header");
    if (!current.ended || available) {
      if (!composing.end.isConnected) head.append(composing.end);
    } else {
      composing.end.remove();
    }
  }

  async function recover(action) {
    if (recoveryBusy || !action && !interruptedHere()) return;
    action ??= { source: current.run.id, key: recoveryKey(current.run.id) };
    recoveryBusy = true;
    recoveryFailure = null;
    recoveryControls();
    try {
      const made = await resumeRun(card, action.source, { mode: "recovery", key: action.key });
      if (made.state === "ready" || made.state === "ended") clearRecoveryKey(action.source);
      else recoveringRuns.set(made.id, action);
      if (!closed && made.id !== current.run.id) openConversation(card, made);
      refreshRuns();
    } catch (error) {
      if (!keepRecoveryKey(error)) clearRecoveryKey(action.source);
      if (closed) return;
      if (action.source !== current.run.id && isInterrupted({ id: action.source, cardId: card }, interrupted)) {
        recoveryFeedback.set(action.source, error);
        openRun(card, action.source);
      } else {
        recoveryFailure = error;
      }
      refreshRuns();
    } finally {
      recoveryBusy = false;
      if (!closed) recoveryControls();
    }
  }

  function followRecovery() {
    const action = recoveringRuns.get(current.run?.id);
    if (!action) return;
    if (current.ended) {
      recoveringRuns.delete(current.run.id);
      if (!composing.endRequested && !interruptedHere()) recover(action);
      else clearRecoveryKey(action.source);
    } else if (current.run.state === "ready") {
      recoveringRuns.delete(current.run.id);
      clearRecoveryKey(action.source);
    }
  }

  function returnToOverview() {
    if (!composing?.endRequested || (!composing.endConfirmed && !current.run?.remote)) return;
    // Let the composer finish processing the interaction that reported the end.
    queueMicrotask(() => {
      const { card, pinned } = address();
      if (closed || card !== current.card || pinned !== current.pinned) return;
      // Keep Back tied to this transcript even if the card gets another run.
      if (pinned === null) history.replaceState(history.state, "", conversationHash(card, current.run.id));
      openOverview();
      if (!document.querySelector("dialog[open]")) document.querySelector("nav a").focus();
    });
  }

  // A live run gets a composer; an ended one only shows what was not delivered.
  function compose() {
    const { run, ended } = current;
    if (!run) return;
    if (!composing) {
      composing = composer(run, {
        activity: () => activity(current.run),
        paused: relayPaused,
        ended: (terminal) => {
          if (closed || terminal.id !== current.run.id) return;
          current.run = terminal;
          current.ended = true;
          header();
          read();
          banner.watch();
          refreshRuns();
          returnToOverview();
        },
        record: () => record,
        show: showSent,
        // Whoever sends a message wants to see it, wherever they were reading.
        sent: () => { follow = true; },
      });
      recoveryActions.insertBefore(composing.recoveryEnd, jumpLive);
      root.append(composing.root);
      recoveryFailure = recoveryFeedback.get(run.id) ?? null;
      recoveryFeedback.delete(run.id);
    }
    const hadPromptFocus = ended && composing.root.querySelector(".composer-row :focus");
    if (ended) composing.finish();
    else composing.update(run);
    recoveryControls();
    if (hadPromptFocus && interruptedHere()) {
      if (resume.hidden) composing.end.focus();
      else resume.focus();
    }
    // A continuation opens ready for the user's first words, which only they
    // write. Once, and only if the keyboard has not been taken elsewhere.
    if (!ended && run.lineage && !greeted) {
      greeted = true;
      // Focus the board left behind when a dialog closed does not count as taken.
      const held = document.activeElement;
      if (!held || held === document.body || root.contains(held) || !held.closest("dialog, input, textarea, select, [contenteditable]")) composing.focus();
    }
  }

  details.addEventListener("click", () => showDetails(card, { focusRun: pinned ?? current.run?.id }));
  const atBottom = () => scroller.scrollHeight - scroller.scrollTop - scroller.clientHeight < 24;
  let lastTop = 0;
  const toEnd = () => {
    if (viewer?.open) return;
    scroller.scrollTop = scroller.scrollHeight;
    lastTop = scroller.scrollTop;
  };
  // The banner or composer can resize the transcript before the event of an
  // earlier scroll arrives, so only moving up stops following.
  scroller.addEventListener("scroll", () => {
    if (atBottom()) follow = true;
    else if (scroller.scrollTop < lastTop) follow = false;
    lastTop = scroller.scrollTop;
    jump.hidden = follow;
    loadEarlier();
  });
  jump.addEventListener("click", () => {
    follow = true;
    toEnd();
    jump.hidden = true;
    scroller.focus({ preventScroll: true });
  });

  // The composer below grows and shrinks; a reader at the end stays there.
  const resized = new ResizeObserver(() => { if (follow) toEnd(); });
  resized.observe(scroller);

  // Besides a scroll, a larger window or a group that is closed can bring the
  // top of a part near, with nothing left to scroll.
  function loadEarlier() {
    earlier.check();
    for (const part of segments ?? []) part.check();
  }
  const refitted = new ResizeObserver(loadEarlier);
  for (const node of [scroller, inherited, list]) refitted.observe(node);

  // Shows an inherited part once all that comes after it is loaded, so that
  // nobody scrolls up past messages that are still missing.
  function reveal() {
    let whole = loaded && !lacksStart(events);
    for (const part of (segments ?? []).toReversed()) {
      if (!whole) return;
      part.node.hidden = false;
      whole = part.whole();
    }
  }

  const editingQuestion = () => scroller.querySelector(".async-questions :focus") !== null;

  // Runs a change, then follows the end or keeps put the first visible row that
  // is still shown afterwards: a merge or a closed group can take the first away.
  function keepingPlace(change) {
    // The event of a scroll up may still be on its way.
    if (scroller.scrollTop < lastTop && !atBottom()) follow = false;
    const top = scroller.getBoundingClientRect().top;
    const following = follow && !viewer?.open && !editingQuestion();
    const held = following ? [] : [...scroller.querySelectorAll("[data-anchor]")]
      .filter((node) => node.checkVisibility())
      .map((node) => ({ node, box: node.getBoundingClientRect() }))
      .filter(({ box }) => box.bottom > top);
    change();
    if (following) toEnd();
    else {
      const left = held.filter(({ node }) => node.isConnected && node.checkVisibility());
      // Earlier messages go in below a divider, and earlier calls below the head
      // of an open group, so either would push down what is being read.
      const anchor = left.find(({ node }) => !node.matches(".divider, .cluster[open] > summary")) ?? left[0];
      if (anchor) scroller.scrollTop += anchor.node.getBoundingClientRect().top - anchor.box.top;
    }
    jump.hidden = follow || atBottom();
  }

  // The row of an item, kept when it takes another id or two rows become one.
  function row(item, create) {
    const known = item.keys.map((key) => nodes.get(key)).filter(Boolean);
    const entry = known[0] ?? { node: create() };
    if (known.some((other) => other.node.open)) openRow(entry.node);
    for (const key of item.keys) nodes.set(key, entry);
    return entry;
  }

  function toolRow(tool) {
    const entry = row(tool, newRow);
    entry.node.dataset.tool = tool.key;
    const signature = JSON.stringify([tool, current.ended]);
    if (entry.signature !== signature) {
      entry.signature = signature;
      paintRow(entry.node, tool, current.ended);
    }
    return entry.node;
  }

  function cluster(block, taken) {
    const rows = block.tools.flatMap((tool) => tool.keys).map((key) => nodes.get(key)?.node).filter(Boolean);
    const held = heldAlone(rows, list);
    // Found by any member, so earlier pages may add calls in front.
    let node = rows.map((found) => found.closest(".cluster")).find((found) => found && !taken.has(found));
    if (!node) {
      node = newGroup();
      node.firstChild.addEventListener("click", () => {
        // The click toggles after this handler.
        const opening = !node.open;
        for (const key of node.toolKeys) openClusters[opening ? "add" : "delete"](key);
      });
    }
    taken.add(node);
    // Every id its calls have gone by, so that collapsing forgets them all.
    node.toolKeys = block.tools.flatMap((tool) => tool.keys);
    paintGroup(node, block.tools, current.ended);
    arrange(node.lastChild, block.tools.map(toolRow));
    if (held || block.tools.some((tool) => tool.keys.some((key) => openClusters.has(key)))) {
      node.open = true;
      for (const tool of block.tools) openClusters.add(tool.key);
    }
    return node;
  }

  // The request with controls is not shown a second time in the transcript.
  function hideDecided() {
    for (const node of list.children) node.hidden = decidingIDs.some((id) => node.requestKeys?.includes(`request:${id}`));
  }

  // Starts controls on a live run. An ended run can still show a withdrawn draft.
  function decide() {
    if (!current.ended && !deciding && current.run) {
      deciding = decisionPanel(current.run, {
        rich,
        code,
        place: keepingPlace,
        leave: () => scroller.focus({ preventScroll: true }),
        showing: (ids) => {
          decidingIDs = ids;
          hideDecided();
          if (ids.length) empty.hidden = true;
        },
      });
      working.before(deciding.questions, deciding.root);
    }
    deciding?.update(current.run, observing && !relayPaused());
  }

  // Puts what is sent but not recorded yet after the last recorded item.
  function lay() {
    const cut = rounds.findIndex(({ user }) => user >= hidden);
    const visible = (cut < 0 ? rounds : rounds.slice(0, cut)).map(({ node }) => node);
    arrange(list, [...visible, ...sent.map(({ node }) => node)]);
    empty.hidden = visible.length > 0 || decidingIDs.length > 0 || (record.loaded && sent.length > 0) || lacksStart(events);
  }

  // Draws the messages `wanted`, [{ id, text }], just as their rounds will be, and
  // leaves out what is recorded from event `from` on.
  function showSent(wanted, from) {
    if (from === hidden && wanted.length === sent.length && wanted.every(({ id, text }, i) => id === sent[i].id && text === sent[i].text)) return;
    hidden = from;
    sent = wanted.map(({ id, text }) => sent.find((was) => was.id === id && was.text === text) ?? {
      id,
      text,
      node: el("article", { class: "message user", "data-anchor": "", "data-sent": id },
        ...itemBody({ type: "message", role: "user", parts: [{ type: "text", text }] }, current.run)),
    });
    keepingPlace(() => {
      lay();
      hideDecided();
    });
  }

  function draw() {
    const shown = blocks(transcript(events));
    const taken = new Set();
    record.users = shown.filter((block) => block.type === "message" && block.role === "user")
      .map(({ seq, parts }) => ({ seq, text: parts.map((part) => part.text ?? "").join("\n") }));
    keepingPlace(() => {
      const restoreFocus = holdFocus(list, nodes);
      const nodeOf = (block) => {
        if (block.type === "cluster") return block.tools.length > 1 ? cluster(block, taken) : toolRow(block.tools[0]);
        const entry = row(block, () => el("article", { "data-anchor": "" }));
        entry.node.dataset.key = block.key;
        if (block.type === "request") entry.node.requestKeys = block.keys;
        const signature = JSON.stringify([block, block.type === "request" && current.ended]);
        if (entry.signature !== signature) {
          entry.signature = signature;
          entry.node.className = itemClass(block);
          entry.node.replaceChildren(...itemBody(block, current.run, current.ended));
        }
        return entry.node;
      };
      rounds = shown.map((block) => ({
        node: nodeOf(block),
        user: block.type === "message" && block.role === "user" ? block.seq : undefined,
      }));
      lay();
      // In the same go, so that a round and its message never show together.
      composing?.refresh();
      hideDecided();
      restoreFocus();
      const decided = shown.filter((block) => block.resolved);
      deciding?.confirmed(
        decided.filter((block) => !unconfirmed(current.run.runtime, block.request, block.resolved) &&
          !withdrawnQuestion(block.request, block.resolved))
          .flatMap((block) => block.keys.map((key) => key.slice("request:".length))),
        decided.filter((block) => block.request.async).map((block) => [block.request.id, block.resolved.outcome ?? "answered"]),
      );
      empty.textContent = "No messages recorded yet.";
      // A continued run has a divider of its own.
      opening.hidden = events[0]?.seq !== 1 || Boolean(current.run.lineage);
      setText(opening, `${shortDate(current.run.createdAt)} · session started`);
      reveal();
    });
  }

  // Reads what follows the last event held, so a gap of any length, a restart of
  // Lunar included, is filled from where it began.
  async function read() {
    clearTimeout(timer);
    if (closed || reading || !current.run) return;
    reading = true;
    let more = false;
    const turn = ++record.begun;
    try {
      const last = events.at(-1)?.seq;
      const page = await loadEvents(current.run.id, last ? { after: last, from: events[0].seq } : { limit: PAGE });
      if (closed) return;
      // The first read of an empty record is also the latest page. A later one
      // may reach back for the start of something that has only now continued.
      const lacking = events.length ? page.filter((event) => event.seq < events[0].seq) : [];
      const fresh = page.filter((event) => event.seq > (events.at(-1)?.seq ?? 0));
      events = lacking.concat(events, fresh);
      more = Boolean(last) && fresh.length === 500;
      record.loaded = true;
      record.last = events.at(-1)?.seq ?? 0;
      if (!more) record.done = turn;
      const first = !loaded;
      loaded = true;
      if (lacking.length || fresh.length || first) draw();
      else composing?.refresh();
    } catch (error) {
      console.warn(error);
      if (!loaded) empty.textContent = "Couldn’t read the conversation. Retrying…";
    } finally {
      reading = false;
    }
    // An ended run is still read now and then, for output flushed after exit.
    if (!closed) timer = setTimeout(read, more ? 0 : current.ended ? ENDED_MS : EVENTS_MS);
  }

  // Puts what a continued run inherited above its own record, oldest first.
  function showAncestry({ run, ancestry, ancestryBroken }) {
    if (closed || !run.lineage) return;
    const name = (runtime) => RUNTIMES[runtime] ?? runtime;
    const continued = (to, from) => `Continued with ${name(to)} · from ${name(from)}`;
    keepingPlace(() => {
      segments = ancestry.map((part, i) => segment(part,
        i ? continued(part.run.runtime, ancestry[i - 1].run.runtime)
          : `Earlier conversation · ${name(part.run.runtime)} · ${shortDate(part.run.createdAt)}`,
        scroller,
        (change) => keepingPlace(() => {
          change();
          reveal();
        })));
      inherited.replaceChildren(...segments.map((part) => part.node));
      boundary.textContent = ancestryBroken ? "The earlier history of this conversation can’t be shown."
        : ancestry.length ? continued(run.runtime, ancestry.at(-1).run.runtime) : "";
      boundary.hidden = !boundary.textContent;
      setText(fallback, fallbackNotice(run));
      fallback.hidden = !fallback.textContent;
      reveal();
    });
  }

  let askingAncestry = false;
  async function readAncestry() {
    if (segments || askingAncestry || !current.run?.lineage) return;
    askingAncestry = true;
    try {
      showAncestry(await loadCardRun(card, current.run.id));
    } catch (error) {
      console.warn(error); // asked again at the next look at the run
    }
    askingAncestry = false;
  }

  // What the run was started with. None of it changes.
  function showFacts(run) {
    if (facts.hasChildNodes()) return;
    const folder = run.cwd?.split("/").findLast(Boolean) ?? run.cwd;
    const fact = (text, tip, ...before) => text ? [el("span", { class: "fact", title: tip }, ...before, el("span", {}, text))] : [];
    const runtime = RUNTIMES[run.runtime] ?? run.runtime;
    facts.append(
      ...fact(runtime, `Runtime: ${runtime}`, dot()),
      ...fact(run.model, `Model: ${run.model}`),
      ...fact(run.effort, `Effort: ${run.effort}`),
      ...fact(run.remote ? null : folder, run.cwd, icon(FOLDER, 11, 1.4, ROUND)),
    );
    if (run.mode !== "yolo") return;
    const text = `Permission mode: ${MODES.yolo.text}`;
    mode.title = text;
    mode.setAttribute("aria-label", text);
    mode.append(icon(MODES.yolo.icon, 15, 1.4, ROUND));
    mode.hidden = false;
  }

  function paintRemote() {
    const { run, ended } = current;
    const remote = run.remote;
    if (!remote) return;
    remoteLocation.hidden = false;
    const name = machineName(remote.machine);
    setText(machine, name);
    machine.title = name;
    setText(directory, remote.cwd);
    directory.title = remote.cwd;
    const label = ended ? "Session ended"
      : snapshot?.upgradeState === "updating" ? "Updating relay…"
      : snapshot?.upgradeState === "recovery_required" ? "Relay recovery required"
      : run.disconnected || snapshot?.state === "disconnected" ? "Target offline"
      : !observing ? "Connection unknown"
      : snapshot?.connected ? "Connected"
      : snapshot?.state === "probing" || run.state === "reserved" ? "Connecting"
      : snapshot ? "Target offline" : "Connection unknown";
    connection.dataset.connected = String(label === "Connected");
    setText(connectionText, label);
    const date = (value) => Number.isFinite(Date.parse(value)) ? shortDate(value) : null;
    setText(connectionDetails, `Last sync · ${date(snapshot?.lastSync) ?? "No sync recorded"}\nNext retry · ${date(snapshot?.nextRetry) ?? "None scheduled"}`);
  }

  function machineName(id) {
    const saved = machines.find((machine) => machine.id === id);
    return saved?.label || saved?.destination || id;
  }

  let machines = [];
  async function readMachine() {
    const { run, ended } = current;
    if (readingMachine || Date.now() - machineReadAt < RUNS_MS || ended && machineReadAt) return;
    readingMachine = true;
    try {
      const saved = await liveRemote.machines();
      if (closed) return;
      machines = saved;
      snapshot = machines.find(({ id }) => id === run.remote.machine);
      paintRemote();
      composing?.refresh();
      deciding?.update(current.run, observing && !relayPaused());
      banner.update();
    } catch (error) {
      if (!closed) console.warn(error);
    } finally {
      readingMachine = false;
      machineReadAt = Date.now();
    }
  }

  function header() {
    const { run, ended } = current;
    setText(title, titles.get(card) ?? card);
    title.title = title.textContent;
    document.title = `${title.textContent} · Lunar`;
    if (!run) return;
    showFacts(run);
    if (run.remote) {
      paintRemote();
      readMachine();
      banner.update();
    }
    paintChip(state, ended ? interruptedHere() ? "interrupted" : "ended" : activity(run));
    const wasEnded = root.classList.contains("ended");
    root.classList.toggle("ended", ended);
    compose();
    followRecovery();
    decide();
    readAncestry();
    if (ended !== wasEnded && loaded) draw();
    tick();
  }

  function tick() {
    const { run, ended } = current;
    const busy = Boolean(run) && !ended && activity(run) === "working";
    const time = busy && run.since ? ` · ${elapsed(Date.now() - Date.parse(run.since))}` : "";
    setText(took, time);
    const { height } = working.getBoundingClientRect();
    working.classList.toggle("busy", busy);
    setText(working.lastChild, ended ? interruptedHere() ? "Transcript is read-only" : "Session ended · Transcript is read-only"
      : busy ? `Working${time}${run.stalled ? " · the runtime reports no progress" : ""}` : "");
    // Only if it came, went or wrapped: every second would fight a reader who
    // opened a call.
    if (follow && !editingQuestion() && working.getBoundingClientRect().height !== height) toEnd();
  }
  const clock = setInterval(tick, 1000);

  // The run shown. It stays this one, even if the card gets a later run. One
  // named by the address is shown only once the server says it is this card's.
  const current = { card, pinned, run: pinned === null ? run ?? null : null, ended: pinned === null && run?.state === "ended" };
  let finding = false;
  let missing = false;

  function begin(found) {
    current.run = found;
    current.ended = found.state === "ended";
    header();
    read();
    banner.watch();
  }

  async function findPinned() {
    if (finding || missing) return;
    finding = true;
    try {
      // The server has no address for an empty ID, and the browser resolves a
      // dot segment away before the request is sent.
      if ([card, pinned].some((id) => ["", ".", ".."].includes(id))) throw Object.assign(new Error("no run named"), { code: "run_not_found" });
      const found = await loadCardRun(card, pinned);
      if (closed) return;
      segments = null;
      showAncestry(found);
      begin(found.run);
      drawRail();
      if (!current.ended) current.update();
    } catch (error) {
      console.warn(error);
      if (closed) return;
      missing = error.code === "run_not_found";
      empty.textContent = missing ? "This conversation wasn’t found on this card."
        : "Couldn’t read the conversation. Retrying…";
      if (!missing) setTimeout(() => { if (!closed && !current.run) findPinned(); }, ENDED_MS);
    } finally {
      finding = false;
    }
  }

  current.update = async () => {
    if (closed) return;
    if (pinned !== null && !current.run) return findPinned();
    const now = current.run ? live.find((run) => run.id === current.run.id) : liveRun(card);
    // An ended run never comes back, so a list that still holds it is out of date.
    if (now && !current.ended) {
      const first = !current.run;
      current.run = now;
      current.ended = false;
      header();
      if (first) read();
      banner.watch();
    } else if (current.run && liveKnown) {
      // The list may be older than a run that was only just started.
      const saved = interrupted.find((run) => run.id === current.run.id);
      if (!current.ended && !saved && !(await hasEnded(current.run))) return;
      if (closed) return;
      const was = current.ended;
      current.ended = true;
      if (saved) {
        current.run = saved;
        if (pinned === null) {
          pinned = current.pinned = saved.id;
          history.replaceState(history.state, "", conversationHash(card, saved.id));
        }
      }
      header();
      if (!was) read(); // the final output
      banner.watch();
      if (!was) returnToOverview();
    } else if (!current.run && liveKnown && !finding) {
      finding = true;
      try {
        const latest = await loadLatestRun(card);
        // The live poll may have chosen a run while this was on its way.
        if (closed || current.run) return;
        if (!latest) empty.textContent = "This card has no conversation.";
        else begin(latest);
      } catch (error) {
        console.warn(error);
      } finally {
        finding = false;
      }
    }
  };
  current.header = header;
  current.focus = () => details.focus();
  current.openRemoteFile = (origin, target, opener) => {
    viewer?.close();
    viewer = showRemoteFile({
      run: origin,
      target,
      machine: machineName(origin.remote.machine),
      restoreFocus: linkFocus(opener, scroller),
      onClose: () => { viewer = null; },
    });
  };
  current.close = () => {
    closed = true;
    viewer?.close();
    clearTimeout(timer);
    clearInterval(clock);
    banner.close();
    earlier.close();
    for (const part of segments ?? []) part.close();
    refitted.disconnect();
    composing?.close();
    resized.disconnect();
    deciding?.close();
    root.remove();
    document.title = "Overview · Lunar";
  };
  if (!titles.has(card)) readTitle(card).then(() => { if (!closed) header(); });
  queueMicrotask(() => {
    if (current.run) {
      header();
      read();
      banner.watch();
    }
    current.update();
    // A continuation waits for the user's first words, so the composer keeps the keyboard.
    if (!(composing && current.run?.lineage && !current.ended)) scroller.focus({ preventScroll: true });
  });
  return current;
}

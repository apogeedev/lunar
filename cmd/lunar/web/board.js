import { ARROW, clickSequence, dismissOutside, icon } from "./dom.js";
import { finishSend, initLauncher, openLauncher, unsentTexts } from "./launcher.js";
import { isBlank } from "./launch-model.js";
import { initSettings } from "./settings.js";
import { createRemoteAdd } from "./remote-add.js";
import { createRemoteRuntimes } from "./remote-runtimes.js";
import { archiveCard, createCard, createProject, deleteProject, moveProject, loadBoard, loadCard, moveCard, liveFolders, liveRuntimes, loadHistory, loadLatestRun, loadRuns, loadVersion, searchCards, unarchiveCard } from "./adapter.js";
import { cardTitle, conversationHash, conversationOpen, decorate, focusConversation, initConversations, liveRun, openConversation, openRun, refreshRuns, rich, showTitles } from "./conversation.js";
import { openBugReport } from "./bug-report.js";
import { openContinuation } from "./continuation.js";
import { cardConversations } from "./history.js";
import { createNotifications } from "./notify.js";
import { host, onCommand, switchActive } from "./platform.js";
import { onSwitch, pageFailed, pageReady } from "./profiles.js";
import { initProfileMenu, profileButton } from "./profile-menu.js";
import { initDesktopUpdate } from "./desktop-update.js";
import { shortDate } from "./transcript.js";
import "./focus-ring.js";

document.documentElement.dataset.host = host;

const MOVE_FAILED = "Couldn’t move card. Try again.";
const DRAG_TYPE = "application/x-lunar-card";
const PROJECT_MOVE_FAILED = "Couldn’t move project. Try again.";
const PROJECT_DRAG_TYPE = "application/x-lunar-project";
// How long a visible board waits between reads that pick up outside changes.
const REVALIDATE_MS = 5000;
// How long the first render waits for the saved lane states.
const LANE_MEMORY_MS = 1000;
// A cell shows this many whole cards and the top of the next, and scrolls to the
// rest.
const CARDS_HIGH = 5;
// How many Done cards a cell starts with, and how many more each load adds.
const DONE_STEP = 10;
// How close to its end, in pixels, a list is scrolled when it loads more.
const NEAR_END = 100;

// The board as last drawn.
let current;

// Reloads run one at a time, so an earlier response cannot overwrite a later
// one, and what follows each reload (focus, notices) happens in the same order.
let refreshed = Promise.resolve();

function refreshBoard(beforeRender) {
  return local(() => {
    const next = refreshed.then(async () => {
      const [data] = await Promise.all([freshBoard(), beforeRender]);
      render(data);
    });
    refreshed = next.catch(() => {});
    return next;
  });
}

// This page's own writes and reloads: how many are running, and how many have
// started. A background read that overlaps any of them may be older than what
// the page already knows, so it is dropped.
let pending = 0;
let started = 0;

async function local(task) {
  pending++;
  started++;
  try {
    return await task();
  } finally {
    pending--;
  }
}

// All board text goes through textContent, so stored titles stay inert.
function el(tag, attrs = {}, ...children) {
  const node = document.createElement(tag);
  for (const [name, value] of Object.entries(attrs)) node.setAttribute(name, value);
  node.append(...children);
  return node;
}

function button(text, attrs, onClick) {
  const node = el("button", { type: "button", ...attrs }, text);
  if (onClick) node.addEventListener("click", onClick);
  return node;
}

const PLUS = "M8 3v10M3 8h10";
const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";
const BOX = "M2.8 3h10.4a.8.8 0 0 1 .8.8v1.4a.8.8 0 0 1-.8.8H2.8a.8.8 0 0 1-.8-.8V3.8a.8.8 0 0 1 .8-.8ZM3 6v6.5c0 .3.2.5.5.5h9c.3 0 .5-.2.5-.5V6M6.5 9h3";

const iconButton = (svg, attrs, onClick) => button(svg, { ...attrs, class: `icon-button ${attrs.class}` }, onClick);

const plural = (n, word) => `${n} ${word}${n === 1 ? "" : "s"}`;
const marker = (key) => el("span", { class: `marker ${key}`, "aria-hidden": "true" });
const cardCount = (lane) => lane.cells.reduce((sum, cell) => sum + cell.count, 0);

function columnHeaders(columns) {
  const { open, row } = addProject();
  return el("div", { class: "board-head" },
    el("div", { class: "row columns" },
      el("div", {}, el("span", {}, "Project"), open),
      ...columns.map((column) => el("div", {},
        marker(column.key),
        el("span", {}, column.name),
        el("span", { class: "count mono" }, String(column.count)),
      )),
    ),
    row,
  );
}

const cardButton = (id) => document.querySelector(`.card-open[data-id="${CSS.escape(id)}"]`);

// Slugs of the collapsed lanes, including choices made before memory is ready.
const collapsed = new Set();

// A control inside a collapsed lane cannot take focus; its lane header can.
const reachable = (node) => node?.closest(".cells[hidden]")
  ? node.closest(".lane").querySelector(".disclosure")
  : node;

function focusCard(id, options) {
  loadThrough(id);
  const target = reachable(cardButton(id));
  target?.focus(options);
  return Boolean(target);
}

const searchField = () => document.getElementById("card-search-input");

// The card lists of the board by listKey(), one for each cell with cards:
// { node, cell, column, top, loaded, placed }. `top` is how far the list is
// scrolled and `loaded` how many of its cards the page may show. Both are kept by
// the page across redraws. `placed` is false until a list that can be seen has
// been scrolled to `top`; a hidden one cannot scroll.
const lists = new Map();
const listKey = (slug, column) => `${slug}/${column}`;

// Fades the bottom edge of the lists that have cards further down: below what
// they are scrolled to, or not loaded yet. A list scrolled to its end can be a
// fraction of a pixel short of it.
function markMore(shown) {
  const states = shown.map(({ node, cell }) => {
    const partial = cell.cards.length > node.childElementCount;
    const below = node.scrollHeight - node.scrollTop - node.clientHeight > 1;
    return { partial, more: node.classList.contains("capped") && (partial || below) };
  });
  shown.forEach(({ node }, i) => {
    node.classList.toggle("partial", states[i].partial);
    node.classList.toggle("more", states[i].more);
  });
}

// Limits each list to the height of its first cards and a part of the next,
// which differs with how their titles wrap. Hidden lists measure zero and wait
// until they are shown.
function fitLists() {
  const shown = [];
  for (const list of lists.values()) {
    if (list.node.clientHeight) shown.push(list);
    else list.placed = false;
  }
  // Reads and writes are kept apart, so that the layout is computed only once for
  // each round.
  for (const { node } of shown) node.classList.toggle("capped", node.childElementCount > CARDS_HIGH);
  const heights = shown.map(({ node }) => {
    const last = node.children[CARDS_HIGH - 1];
    return last ? last.getBoundingClientRect().bottom - node.firstElementChild.getBoundingClientRect().top : 0;
  });
  shown.forEach(({ node }, i) => node.style.setProperty("--cards-height", `${heights[i]}px`));
  for (const list of shown) {
    if (!list.placed) list.node.scrollTop = list.top;
    list.placed = true;
    list.top = list.node.scrollTop;
  }
  markMore(shown);
}

// Cards change size when the window does, and when a collapsed lane or the board
// behind a conversation is shown again. Their size does not depend on the height
// of their list, so fitting it does not report them again.
const cardSizes = new ResizeObserver(fitLists);

// Adds cards to a list until it shows `count`, or all it has.
function loadCards(list, count) {
  const more = list.cell.cards.slice(list.node.childElementCount, count);
  if (!more.length) return;
  list.loaded = Math.max(list.loaded, count);
  list.node.append(...more.map((card) => cardItem(card, list.column)));
  markMore([list]);
  decorate(current);
}

// Loads a card that is on the board but not yet on the page, with those before it.
function loadThrough(id) {
  for (const list of lists.values()) {
    const index = list.cell.cards.findIndex((card) => card.id === id);
    if (index >= 0) return loadCards(list, Math.ceil((index + 1) / DONE_STEP) * DONE_STEP);
  }
}

function cardList(lane, cell, column) {
  const key = listKey(lane.slug, column.key);
  const { top = 0, loaded = column.key === "done" ? DONE_STEP : Infinity } = lists.get(key) ?? {};
  const node = el("ul", {}, ...cell.cards.slice(0, loaded).map((card) => cardItem(card, column)));
  const list = { node, cell, column, top, loaded, placed: false };
  lists.set(key, list);
  node.addEventListener("scroll", () => {
    if (!list.placed || !node.clientHeight) return;
    list.top = node.scrollTop;
    if (node.scrollHeight - node.scrollTop - node.clientHeight < NEAR_END) {
      loadCards(list, node.childElementCount + DONE_STEP);
    }
    markMore([list]);
  });
  return node;
}

// A modal dialog that removes itself once closed. A click outside it is ignored
// while `heldOpen()`. `opener` is the click that opened it, if that was earlier.
function openDialog({ heldOpen, opener, ...attrs }, ...children) {
  // The Mac app's switch of board has fenced the page; a late answer must not
  // put a dialog in front of it.
  if (switchActive()) throw new Error("A switch of profile is under way.");
  // A modal hides the rest of the page from assistive technology, so it carries
  // its own live region for notices that arrive while it is open.
  const toast = el("p", { class: "toast", role: "status" });
  const dialog = el("dialog", attrs, ...children, toast);
  dialog.addEventListener("close", () => {
    dialog.remove();
    // A notice still showing moves to the page, so closing does not cut it off.
    if (notice?.toast === toast) renderToast(notice);
  });
  dismissOutside(dialog, { heldOpen, opener });
  document.body.append(dialog);
  dialog.showModal();
  return dialog;
}

const closeButton = (onClick) => button("×", { class: "close", "aria-label": "Close" }, onClick);

// Repeat a read that overlaps a change to a card's archive state.
let archiveChanges = 0;

async function freshBoard() {
  let seen, board;
  do {
    seen = archiveChanges;
    board = await loadBoard();
  } while (seen !== archiveChanges);
  return board;
}

let openingCard = false;
let moves = 0; // through the browser's history, each of which drops a pending open

// A section of the card details under a button that shows and hides it. `extra`
// is shown in the header, and what it marks .preview only while collapsed.
function cardSection(name, open, content, ...extra) {
  const body = el("div", { class: "section-body", id: `card-${name.toLowerCase()}` }, ...content);
  const action = el("span", { class: "section-action" });
  const head = button(icon(ARROW, 10, 1.8), { class: "section-head", "aria-controls": body.id }, () => show(body.hidden));
  head.append(el("span", { class: "eyebrow" }, name), ...extra, action);
  const show = (shown) => {
    body.hidden = !shown;
    head.setAttribute("aria-expanded", String(shown));
    action.textContent = shown ? "collapse" : "expand";
  };
  show(open);
  return el("section", { class: "card-section", "aria-label": name }, head, body);
}

function cardNotes(notes) {
  const newest = notes.toReversed();
  const preview = newest[0].body.split(/\r\n?|\n/).find((line) => line.trim()) ?? "";
  return cardSection("Notes", false,
    newest.map((note) => el("article", {},
      el("p", { class: "note-meta mono" }, [note.author, shortDate(note.createdAt)].filter(Boolean).join(" · ")),
      rich(note.body))),
    el("span", { class: "badge" }, String(notes.length)),
    el("span", { class: "preview" }, preview.trim()),
  );
}

function cardDates(card) {
  const created = shortDate(card.createdAt);
  const updated = shortDate(card.updatedAt);
  const line = el("p", { class: "dates mono" }, `created ${created}`);
  if (updated !== created) line.append(el("span", { class: "faint" }, " · "), `updated ${updated}`);
  return line;
}

const BUBBLE = "M3 3.5h10v7H7l-3 2.5v-2.5H3z";
const FORWARD = "M3 8h10M9 4l4 4-4 4";

// The one thing to do next with a card.
function cardAction(card, live, onClick) {
  const [heading, text, label] = live
    ? ["Live conversation", "An agent is open on this card.", "Jump to conversation"]
    : card.column === "draft"
      ? ["Still a draft", "Refine it with an agent before work starts.", "Refine"]
      : ["No live conversation", "Pick this card up again with a new conversation.", "Start conversation"];
  const go = button(label, { class: "primary" }, onClick);
  go.append(icon(FORWARD, 12, 1.8, { "stroke-linecap": "round" }));
  return el("div", { class: "card-action" },
    el("span", { class: "action-icon" }, icon(BUBBLE, 14, 1.4, { "stroke-linejoin": "round" })),
    el("div", { class: "action-text" }, el("p", { class: "eyebrow" }, heading), el("p", {}, text)),
    go,
  );
}

// The later of two runs of a card, either of which may be missing; `a` if they
// are the same run.
const laterRun = (a, b) => (!a || (b && Date.parse(b.createdAt) > Date.parse(a.createdAt)) ? b : a);

// Closes the open card details, if any, for a move through the browser's history.
let leaveCard = () => {};

// Opens the card details, with `focusRun` on that entry of its conversations.
async function showCard(id, { focusRun, fromSearch = false } = {}) {
  if (openingCard || document.querySelector("dialog")) return;
  openingCard = true;
  const opener = clickSequence();
  const move = moves;
  const from = location.href;
  let card, failure, run, runs;
  try {
    // The card stays readable if its runs cannot be read.
    const unread = (error) => { console.warn(error); };
    [card, run, runs] = await Promise.all([loadCard(id), loadLatestRun(id).catch(unread), loadHistory(id).catch(unread)]);
  } catch (error) {
    console.error(error);
    failure = error.code === "card_not_found"
      ? "This card is no longer on the board."
      : "Couldn’t open card. Try again.";
  }
  // The history has moved on, and a later open may be on its way.
  if (move !== moves) return;
  openingCard = false;
  // While the card was loading, another dialog may have opened, or the page
  // under it may have changed.
  if (location.href !== from || document.querySelector("dialog") || switchActive()) return;
  // The live list can lag: it may miss a run just started, or still hold one that
  // has ended.
  const listed = liveRun(id);
  const latest = laterRun(run, listed);
  const live = latest?.state === "ended" ? undefined : latest;
  if (live?.id !== listed?.id) refreshRuns();

  let dialog;
  let leaving = false;
  const close = iconButton(icon(CROSS, 12, 1.6, { "stroke-linecap": "round" }), { class: "card-close", "aria-label": "Close" }, () => dialog.close());
  close.autofocus = true;
  const slash = () => el("span", { class: "faint" }, " / ");
  const strip = el("div", { class: "dialog-strip mono" },
    el("span", { class: "breadcrumb" }, ...(card
      ? [el("span", { class: "crumb-project", title: card.projectName }, card.projectName), slash(), el("span", {}, card.columnName), slash()]
      : []), el("span", { class: "crumb-id" }, id)),
    el("span", { "aria-hidden": "true" }, "esc"),
    close,
  );
  const title = el("h2", { id: "card-title" }, card ? card.title : failure);
  const conversations = card && cardConversations(id, runs, (entry) => {
    leaving = true;
    dialog.close();
    if (location.hash === conversationHash(id, entry)) return focusConversation();
    // Back returns to this card and this entry.
    history.replaceState({ reopen: { card: id, run: entry } }, "");
    openRun(id, entry);
  }, {
    // A resumed run opens with its composer empty and focused.
    resumed: (run) => {
      leaving = true;
      dialog.close();
      openConversation(id, run);
      refreshRuns();
    },
    jump: (run) => {
      leaving = true;
      dialog.close();
      openConversation(id, run);
    },
    change: (run) => {
      leaving = true;
      dialog.close();
      continueWithAnother(card, run, { card: id, run: run.id });
    },
    readOnly: Boolean(card.archived),
  });
  const body = card
    ? [
        el("div", { class: "card-head" },
          el("div", { class: "card-tags" },
            el("span", { class: `stage mono ${card.column}` }, card.columnName),
            ...(card.archived ? [el("span", { class: "archived-badge mono" }, "Archived")] : []),
          ),
          title,
          cardDates(card),
        ),
        cardSection("Description", false, [card.description.trim() ? rich(card.description) : el("p", { class: "empty" }, "No description")]),
        ...(card.notes.length ? [cardNotes(card.notes)] : []),
        ...(card.archived ? [] : [cardAction(card, live, () => {
          leaving = true;
          dialog.close();
          if (live) openConversation(id, laterRun(live, liveRun(id)));
          else launch(card);
        })]),
        conversations.node,
      ]
    : [title];
  dialog = openDialog({ class: "card-detail", "aria-labelledby": "card-title", opener },
    strip,
    el("div", { class: "dialog-body", tabindex: "0" }, ...body),
  );
  leaveCard = () => {
    if (!dialog.isConnected) return;
    leaving = true;
    dialog.close();
    // At once, so that another card's details can open.
    dialog.remove();
  };
  dialog.addEventListener("close", () => {
    if (leaving) return;
    // Closed by the user, so a reload does not bring it back.
    if (history.state?.reopen) history.replaceState(null, "");
    if (conversationOpen()) focusConversation();
    else if (!focusCard(id) && fromSearch) searchField()?.focus();
  });
  if (focusRun) conversations?.focus(focusRun);
}

// Brings back the card details an entry's conversation was opened from.
function reopen() {
  const from = history.state?.reopen;
  if (from) showCard(from.card, { focusRun: from.run });
}

// Shows a run's conversation from wherever the page is, closing an open dialog
// as Escape would; one that is saving stays in front of it.
function showRun(card, run) {
  moves++;
  openingCard = false;
  leaveCard();
  const dialog = document.querySelector("dialog[open]");
  if (dialog?.dispatchEvent(new Event("cancel", { cancelable: true }))) dialog.close();
  openRun(card, run);
}

let moving = false;
// The runtime source Settings reads, which the launcher shares.
let runtimeSource = liveRuntimes;

function launch(card, opener = clickSequence()) {
  openLauncher({
    card,
    runtimes: runtimeSource,
    openDialog: (attrs, ...children) => openDialog({ opener, ...attrs }, ...children),
    onStarted: (run) => {
      openConversation(card.id, run);
      refreshRuns();
    },
    onDismissed: () => {
      if (conversationOpen()) focusConversation();
      else focusCard(card.id);
    },
  });
}

// The picker that continues an ended run with another agent. Closing it returns
// to the card and the entry it came from.
function continueWithAnother(card, source, from) {
  openContinuation({
    card,
    source,
    runtimes: runtimeSource,
    permission: "",
    openDialog,
    onStarted: (run) => {
      openConversation(card.id, run);
      refreshRuns();
    },
    onLive: (run) => openConversation(card.id, run),
    onDismissed: () => showCard(from.card, { focusRun: from.run }),
  });
}

// The bug report dialog, over the board or a conversation.
function reportBug() {
  if (document.querySelector("dialog")) return;
  openBugReport({
    runtimes: runtimeSource,
    settings: liveFolders,
    openDialog,
    onStarted: (card, run) => {
      openConversation(card.id, run);
      refreshRuns();
    },
    onClosed: (started) => {
      if (!started) document.getElementById("report-bug").focus();
      // The report may have made a card, whether or not its agent started.
      revalidate();
    },
  });
}

// The launcher for a card named only by its ID.
async function launchCard(id, opener = clickSequence()) {
  let card;
  try {
    card = await loadCard(id);
  } catch (error) {
    console.error(error);
    return announce("Couldn’t open card. Try again.", true);
  }
  if (!document.querySelector("dialog")) launch(card, opener);
}

// Renders the board after a successful move, focusing and announcing the card.
// The board stays where it is scrolled, even if the card is now out of view.
async function showMoved(id, project, column) {
  try {
    await refreshBoard();
  } catch (error) {
    console.error(error);
    return showLoadError();
  }
  focusCard(id, { preventScroll: true });
  const lane = current.lanes.find((l) => l.slug === project);
  const stage = current.columns.find((c) => c.key === column);
  // The board shows the move, so only a screen reader needs to be told.
  if (lane) announce(`Moved to ${lane.name} / ${stage.name}.`, false, true);
}

// The card being dragged from this page, with its saved location.
let dragged = null;

const clearDropTargets = () => {
  for (const cell of document.querySelectorAll(".drop-target")) cell.classList.remove("drop-target");
};

async function dropCard({ id, project, column }, to) {
  if (moving || (to.project === project && to.column === column)) return;
  moving = true;
  showNotice(project, "");
  try {
    await local(() => moveCard(id, to.project, to.column));
  } catch (failure) {
    console.error(failure);
    try {
      await refreshBoard();
    } catch (reload) {
      // The board on screen still shows the card where it was.
      console.error(reload);
    }
    showNotice(project, MOVE_FAILED);
    focusCard(id, { preventScroll: true });
    return;
  } finally {
    moving = false;
  }
  await showMoved(id, to.project, to.column);
}

// Makes a cell accept cards dragged from this page.
function dropTarget(node, to) {
  const accepts = (event) => dragged && event.dataTransfer.types.includes(DRAG_TYPE);
  const over = (event) => {
    if (!accepts(event)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
    if (!node.classList.contains("drop-target")) {
      clearDropTargets();
      node.classList.add("drop-target");
    }
  };
  node.addEventListener("dragenter", over);
  node.addEventListener("dragover", over);
  node.addEventListener("dragleave", (event) => {
    if (!node.contains(event.relatedTarget)) node.classList.remove("drop-target");
  });
  node.addEventListener("drop", (event) => {
    if (!accepts(event)) return;
    event.preventDefault();
    clearDropTargets();
    const card = dragged;
    dragged = null;
    dropCard(card, to);
  });
}

// Unsent New card text by project slug. Until the store of them is known, the
// page holds each edit and each clear, so that a reopened form starts from them.
let texts = null;
const unstored = new Map();
// Toggles and project changes made before memory can supply the saved lanes.
const touchedLanes = new Set();
const cardText = (slug) => unstored.get(slug) ?? texts?.cardText(slug) ?? "";

function keepCardText(slug, text) {
  if (texts) texts.saveCardText(slug, text);
  else unstored.set(slug, text);
}

const textsKnown = unsentTexts(() => unstored.size > 0 || touchedLanes.size > 0).then((memory) => {
  texts = memory;
  for (const [slug, text] of unstored) texts.saveCardText(slug, text);
  unstored.clear();
  restoreLanes(memory);
});

function restoreLanes(memory) {
  const saved = new Set(memory.collapsedLanes());
  const slugs = current && new Set(current.lanes.map((lane) => lane.slug));
  for (const slug of saved) {
    const missing = slugs && !slugs.has(slug);
    const opened = touchedLanes.has(slug) && !collapsed.has(slug);
    if (missing || opened) {
      memory.saveLaneCollapsed(slug, false);
    } else if (!collapsed.has(slug)) {
      collapsed.add(slug);
      const section = laneElement(slug);
      if (!section) continue;
      const name = section.querySelector(".disclosure");
      const cells = section.querySelector(".cells");
      const hadFocus = cells.contains(document.activeElement);
      showDisclosure(name, cells, true);
      if (hadFocus) name.focus({ preventScroll: true });
    }
  }
  for (const slug of collapsed) {
    if (!saved.has(slug)) memory.saveLaneCollapsed(slug, true);
  }
  touchedLanes.clear();
}

function forgetLane(slug) {
  const wasCollapsed = collapsed.delete(slug);
  if (!texts) touchedLanes.add(slug);
  else if (wasCollapsed) texts.saveLaneCollapsed(slug, false);
}

function newCard(lane) {
  const input = el("textarea", { id: "card-prompt", class: "text-field", rows: "6", placeholder: "Describe the task…", autofocus: "" });
  const error = el("p", { class: "notice", role: "alert" });
  // Any other way out keeps the text.
  const cancel = button("cancel", {}, () => {
    keepCardText(lane.slug, "");
    dialog.close();
  });
  const close = closeButton(() => dialog.close());
  const create = el("button", { type: "submit", class: "primary", disabled: "" }, "create");
  let saving = false;
  let created = false;
  const setSaving = (value) => {
    saving = input.readOnly = cancel.disabled = close.disabled = value;
    create.disabled = value || isBlank(input.value);
  };
  const fill = () => {
    input.value = cardText(lane.slug);
    setSaving(saving);
  };
  fill();
  input.addEventListener("input", () => {
    keepCardText(lane.slug, input.value);
    setSaving(false);
  });
  const form = el("form", {},
    el("div", { class: "dialog-strip" },
      el("h2", { id: "new-card-title" }, "new card"),
      el("span", { class: "mono" }, lane.name),
      close,
    ),
    el("div", { class: "dialog-body" },
      el("label", { for: "card-prompt" }, "What do you want to do today?"),
      input,
      error,
      el("div", { class: "actions" }, cancel, create),
    ),
  );
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (create.disabled) return;
    error.textContent = "";
    // Disabling the button would drop focus outside the dialog, where the
    // Escape guard below cannot see the key.
    input.focus();
    setSaving(true);
    let card;
    try {
      card = await finishSend(local(() => createCard(lane.slug, input.value)).then((made) => {
        keepCardText(lane.slug, "");
        return made;
      }));
    } catch (failure) {
      console.error(failure);
      setSaving(false);
      error.textContent = "Couldn’t create card. Try again.";
      input.focus();
      return;
    }
    created = true;
    dialog.close();
    try {
      await refreshBoard();
    } catch (failure) {
      console.error(failure);
      return showLoadError();
    }
    focusCard(card.id);
  });
  // Text that cannot be stored yet is not left to a stray click.
  const heldOpen = () => !texts && input.value !== "";
  const dialog = openDialog({ class: "new-card", "aria-labelledby": "new-card-title", heldOpen }, form);
  // Stored text that arrives late fills a field nothing was typed in. One that
  // was edited already shows what is kept, and is left alone with its caret.
  if (!texts) textsKnown.then(() => { if (input.value !== cardText(lane.slug)) fill(); });
  // Escape must not discard a draft that is still being saved.
  dialog.addEventListener("keydown", (event) => { if (saving && event.key === "Escape") event.preventDefault(); });
  dialog.addEventListener("cancel", (event) => { if (saving) event.preventDefault(); });
  dialog.addEventListener("close", () => {
    // After a save the board is rendered again and the new card takes focus.
    // The close event is late, and must not take focus from the new card.
    if (!created) laneElement(lane.slug)?.querySelector(".new-card-button").focus();
  });
}

let notice;

// Notices go to a live region that exists before its text changes, so that they
// are announced: the open dialog's if there is one, else the page's. A quiet one
// is announced without being shown.
function announce(text, failed = false, quiet = false, action) {
  renderToast(text ? { text, failed, quiet, action } : null);
}

function renderToast(next, { retry = false, focusAction = false } = {}) {
  notice?.stop();
  notice = next;
  if (!next) return;

  const toast = document.querySelector("dialog[open] .toast") ?? document.getElementById("toast");
  const { action } = next;
  const listeners = new AbortController();
  const { signal } = listeners;
  let timer;
  let deadline;
  let hovered = false;
  let focused = false;
  if (retry || next.remaining === undefined) next.remaining = action ? 10000 : 5000;

  const pause = () => {
    if (timer === undefined) return;
    clearTimeout(timer);
    timer = undefined;
    next.remaining = Math.max(0, deadline - performance.now());
  };
  next.updateTimer = () => {
    if (hovered || focused || action?.pending) {
      pause();
    } else if (timer === undefined) {
      deadline = performance.now() + next.remaining;
      timer = setTimeout(() => renderToast(null), next.remaining);
    }
  };
  next.toast = toast;
  next.stop = () => {
    pause();
    listeners.abort();
    toast.textContent = "";
  };
  toast.classList.toggle("failed", next.failed);
  toast.classList.toggle("quiet", next.quiet);
  toast.textContent = next.text;
  if (action) {
    const control = button(action.label, { class: "toast-action" }, async () => {
      if (notice !== next || action.pending) return;
      action.pending = true;
      next.updateTimer();
      try {
        await action.run(next);
      } finally {
        action.pending = false;
        if (notice === next) next.updateTimer();
      }
    });
    toast.append(" ", control);
    hovered = toast.matches(":hover");
    toast.addEventListener("pointerenter", () => { hovered = true; next.updateTimer(); }, { signal });
    toast.addEventListener("pointerleave", () => { hovered = false; next.updateTimer(); }, { signal });
    control.addEventListener("focus", () => { focused = true; next.updateTimer(); }, { signal });
    control.addEventListener("blur", () => { focused = false; next.updateTimer(); }, { signal });
    if (focusAction) control.focus();
  }
  next.updateTimer();
}

async function undoArchive(id, archivedNotice) {
  try {
    await local(() => unarchiveCard(id));
  } catch (error) {
    console.error(error);
    if (notice === archivedNotice) {
      const focusAction = notice.toast.contains(document.activeElement);
      notice.text = "Couldn’t undo archive. Try again.";
      notice.failed = true;
      renderToast(notice, { retry: true, focusAction });
    }
    return;
  }
  archiveChanges++;
  if (notice === archivedNotice) renderToast(null);
  try {
    await refreshBoard();
  } catch (error) {
    console.error(error);
    return showLoadError();
  }
  if (!document.querySelector("dialog[open]")) focusCard(id);
}

const archiving = new Set();

async function archive(id) {
  // The button stays enabled while saving, so that it keeps focus.
  if (archiving.has(id)) return;
  archiving.add(id);
  // Cleared so that a repeated message is announced again.
  announce("");
  try {
    await local(() => archiveCard(id));
  } catch (error) {
    console.error(error);
    announce("Couldn’t archive card. Try again.", true);
    return;
  } finally {
    archiving.delete(id);
  }
  archiveChanges++;
  announce("Archived", false, false, { label: "Undo", run: (notice) => undoArchive(id, notice) });
  removeCard(id);
}

// Takes an archived card off the board without reading or redrawing the rest,
// which keeps open forms and their input.
function removeCard(id) {
  const lane = current.lanes.find((l) => l.cells.some((c) => c.cards.some((card) => card.id === id)));
  // Absent if the board was read again after the card was archived.
  if (!lane) return;
  const section = laneElement(lane.slug);
  // The load error stands in for the board, and the next read brings it back.
  if (!section) return;
  const column = lane.cells.findIndex((c) => c.cards.some((card) => card.id === id));
  const cell = lane.cells[column];
  cell.cards = cell.cards.filter((card) => card.id !== id);
  cell.count--;
  current.columns[column].count--;
  current.cardCount--;

  const key = listKey(lane.slug, cell.column);
  const list = lists.get(key);
  // Absent if a redraw during the save left the card among those not loaded.
  const item = cardButton(id)?.closest(".card");
  // Focus moves on only if it was on the card that is going away.
  const hadFocus = item?.contains(document.activeElement) || document.activeElement === document.body;
  let next;
  if (cell.cards.length) {
    const index = [...list.node.children].indexOf(item);
    item?.remove();
    // The next card that was not loaded takes the free place.
    loadCards(list, list.loaded);
    next = (list.node.children[index] ?? list.node.lastElementChild).querySelector(".card-open");
    fitLists();
  } else {
    list.node.replaceWith(emptyCell(current.columns[column]));
    lists.delete(key);
  }
  section.querySelector(".lane-count").textContent = plural(cardCount(lane), "card");
  if (!cardCount(lane)) section.querySelector(".notice")?.replaceChildren();
  renderCounts();
  decorate(current);
  if (hadFocus) (next ?? section.querySelector(".new-card-button")).focus({ preventScroll: true });
}

function cardItem(card, column) {
  // The button's hit area is stretched over the whole card in CSS.
  const open = button(card.title, { class: "card-open", "data-id": card.id }, () => showCard(card.id));
  const top = el("div", { class: "card-top" },
    el("span", { class: "card-id mono" }, card.id),
  );
  const done = column.key === "done";
  if (done) {
    top.append(iconButton(icon(BOX, 12, 1.4, { "stroke-linejoin": "round" }), {
      class: "archive",
      "aria-label": `Archive ${card.id}`,
      title: "Archive",
    }, () => archive(card.id)));
  }
  const item = el("li", { class: done ? "card done" : "card", draggable: "true" },
    top,
    el("h3", {}, open),
  );
  item.addEventListener("dragstart", (event) => {
    dragged = { id: card.id, project: card.project, column: card.column };
    event.dataTransfer.setData(DRAG_TYPE, card.id);
    event.dataTransfer.effectAllowed = "move";
  });
  item.addEventListener("dragend", () => {
    dragged = null;
    clearDropTargets();
  });
  cardSizes.observe(item);
  return item;
}

// The new-card button already fills an empty Draft cell.
const emptyCell = (column) => column.key === "draft"
  ? el("p", { class: "visually-hidden" }, "No cards")
  : el("p", { class: "empty-cell" },
      el("span", { "aria-hidden": "true" }, "—"),
      el("span", { class: "visually-hidden" }, "No cards"),
    );

function cellGroup(lane, cell, column) {
  const body = cell.cards.length
    ? cardList(lane, cell, column)
    : emptyCell(column);
  const cellNode = el("div", { class: "cell", role: "group", "aria-label": `${lane.name}, ${column.name}` }, body);
  if (column.key === "draft") {
    const add = button(icon(PLUS, 11, 1.7, { "stroke-linecap": "round" }), { class: "new-card-button" }, () => newCard(lane));
    add.append("New card");
    cellNode.prepend(add);
  }
  dropTarget(cellNode, { project: lane.slug, column: column.key });
  return cellNode;
}

function showDisclosure(name, cells, closed) {
  cells.hidden = closed;
  name.setAttribute("aria-expanded", String(!closed));
}

// The project name, as a button that shows and hides the lane's cells. The rest
// of the lane header does the same for a pointer, so the header takes the click.
function disclosure(lane, cells) {
  const name = button(icon(ARROW, 11, 1.8), { class: "disclosure", "aria-controls": cells.id, title: lane.name });
  name.append(el("span", {}, lane.name));
  const toggle = () => {
    const closed = !collapsed.delete(lane.slug);
    if (closed) collapsed.add(lane.slug);
    showDisclosure(name, cells, closed);
    if (texts) texts.saveLaneCollapsed(lane.slug, closed);
    else touchedLanes.add(lane.slug);
  };
  showDisclosure(name, cells, collapsed.has(lane.slug));
  return { name, toggle };
}

function laneSection(lane, columns) {
  const cells = el("div", { class: "row cells", id: `cells-${lane.slug}` },
    el("div", { class: "gutter" }),
    ...lane.cells.map((cell, i) => cellGroup(lane, cell, columns[i])),
  );
  const { name, toggle } = disclosure(lane, cells);
  // decorate() adds how many of the lane's agents are working or need input.
  const meta = el("div", { class: "lane-meta" },
    el("span", { class: "lane-count mono" }, plural(cardCount(lane), "card")),
    el("p", { class: "notice", role: "alert" }),
  );
  // Unassigned is not a project, so it cannot be moved; its name keeps in line.
  const grip = lane.slug ? reorderHandle(lane) : el("span", { class: "reorder-space", "aria-hidden": "true" });
  const band = el("div", { class: "band" }, el("h2", {}, grip, name), meta);
  band.addEventListener("click", (event) => {
    if (!event.target.closest(".remove-project, .reorder")) toggle();
  });
  // Unassigned is not a project, so it cannot be removed.
  if (lane.slug) {
    meta.append(iconButton(icon(CROSS, 12, 1.6, { "stroke-linecap": "round" }), {
      class: "remove-project",
      "aria-label": `Archive project ${lane.name}`,
      title: "Archive project",
    }, (event) => {
      // The next lane moves up under the pointer, where the second click of a
      // double click would remove it too.
      if (event.detail < 2) removeProject(lane);
    }));
  }
  const section = el("section", { class: "lane", "aria-label": lane.name, "data-slug": lane.slug },
    band,
    cells,
  );
  projectDropTarget(section);
  return section;
}

// The slug of the project being dragged from this page.
let draggedProject = null;
// Set while a project's new place is being saved and the board read again.
let movingProject = false;

// The project lanes in board order.
const projectSlugs = () => current.lanes.map((l) => l.slug).filter(Boolean);

const clearInsertion = () => {
  for (const node of document.querySelectorAll(".insert-above, .insert-below")) node.classList.remove("insert-above", "insert-below");
};

// The ≡ handle that drags a project, or moves it with ↑ and ↓. A span, because
// Firefox does not start a drag from a button.
function reorderHandle(lane) {
  const handle = el("span", {
    class: "reorder",
    role: "button",
    tabindex: "0",
    draggable: "true",
    "aria-label": `Reorder project ${lane.name}`,
    title: "Drag to reorder",
  }, "≡");
  handle.addEventListener("dragstart", (event) => {
    draggedProject = lane.slug;
    event.dataTransfer.setData(PROJECT_DRAG_TYPE, lane.slug);
    event.dataTransfer.effectAllowed = "move";
    const band = handle.closest(".band");
    const box = band.getBoundingClientRect();
    event.dataTransfer.setDragImage(band, event.clientX - box.left, event.clientY - box.top);
  });
  handle.addEventListener("dragend", () => {
    draggedProject = null;
    clearInsertion();
  });
  handle.addEventListener("keydown", (event) => {
    if (event.altKey || event.ctrlKey || event.metaKey || event.shiftKey) return;
    if (event.key === " ") event.preventDefault(); // would scroll the board
    if (event.key !== "ArrowUp" && event.key !== "ArrowDown") return;
    event.preventDefault();
    const order = projectSlugs();
    const from = order.indexOf(lane.slug);
    if (event.key === "ArrowUp" && from > 0) placeProject(lane.slug, order[from - 1]);
    if (event.key === "ArrowDown" && from >= 0 && from < order.length - 1) placeProject(lane.slug, order[from + 2] ?? "");
  });
  return handle;
}

// Where a project dropped at this point of a lane would go: the index of the lane
// it would come before, counting Unassigned as 0. The upper half of a lane means
// before it, the lower half after it, and Unassigned means first.
function insertionIndex(section, event) {
  const lanes = [...document.querySelectorAll(".lane")];
  const index = lanes.indexOf(section);
  if (!section.dataset.slug) return { lanes, at: 1 };
  const box = section.getBoundingClientRect();
  return { lanes, at: event.clientY < box.top + box.height / 2 ? index : index + 1 };
}

// Makes a lane accept projects dragged from this page. Cards are left to its cells.
function projectDropTarget(section) {
  const accepts = (event) => draggedProject !== null && event.dataTransfer.types.includes(PROJECT_DRAG_TYPE);
  const over = (event) => {
    if (!accepts(event)) return;
    event.preventDefault();
    event.dataTransfer.dropEffect = "move";
    const { lanes, at } = insertionIndex(section, event);
    // One line: above the lane it would precede, or below the last one.
    const [node, side] = at < lanes.length ? [lanes[at], "insert-above"] : [lanes.at(-1), "insert-below"];
    if (node.classList.contains(side)) return;
    clearInsertion();
    node.classList.add(side);
  };
  section.addEventListener("dragenter", over);
  section.addEventListener("dragover", over);
  section.addEventListener("dragleave", (event) => {
    if (accepts(event) && !event.relatedTarget?.closest?.(".lane")) clearInsertion();
  });
  section.addEventListener("drop", (event) => {
    if (!accepts(event)) return;
    event.preventDefault();
    clearInsertion();
    const { lanes, at } = insertionIndex(section, event);
    const slug = draggedProject;
    draggedProject = null;
    placeProject(slug, lanes[at]?.dataset.slug ?? "");
  });
}

// Moves a project directly before the project `before`, or last when it is empty.
// A move that would leave it where it is sends nothing.
async function placeProject(slug, before) {
  if (movingProject) return;
  const order = projectSlugs();
  const from = order.indexOf(slug);
  if (from < 0 || before === slug || (order[from + 1] ?? "") === before) return;
  movingProject = true;
  showNotice(slug, "");
  let failed = false;
  try {
    await local(() => moveProject(slug, before));
  } catch (error) {
    console.error(error);
    failed = true;
  }
  try {
    // A failed move can mean the board is stale, so it is read either way.
    await refreshBoard();
  } catch (error) {
    console.error(error);
    // After a failed move, the board on screen still shows the stored order.
    if (!failed) {
      movingProject = false;
      return showLoadError();
    }
  }
  movingProject = false;
  const handle = laneElement(slug)?.querySelector(".reorder");
  if (!handle) {
    // The project was archived elsewhere, so there is no lane left to say so.
    if (failed) announce(PROJECT_MOVE_FAILED, true);
    return focusAdd();
  }
  handle.focus({ preventScroll: true });
  if (failed) showNotice(slug, PROJECT_MOVE_FAILED);
  else {
    const now = projectSlugs();
    const lane = current.lanes.find((l) => l.slug === slug);
    // The board shows the move, so only a screen reader needs to be told.
    announce(`Moved ${lane.name} to position ${now.indexOf(slug) + 1} of ${now.length}.`, false, true);
  }
}

const laneElement = (slug) => document.querySelector(`.lane[data-slug="${CSS.escape(slug)}"]`);

function showNotice(slug, text) {
  const notice = laneElement(slug)?.querySelector(".notice");
  if (notice) notice.textContent = text;
}

// Hands focus to +. It sits in the first column, which may be scrolled out of
// view; the sticky header keeps it in view vertically.
function focusAdd() {
  const add = document.querySelector(".add-project");
  if (!add) return;
  add.focus({ preventScroll: true });
  const board = document.getElementById("board");
  if (add.getBoundingClientRect().left < board.getBoundingClientRect().left) board.scrollLeft = 0;
}

// Takes a removed project's lane off the board without reading it again.
function dropLane(slug) {
  const lane = current.lanes.find((l) => l.slug === slug);
  if (!lane) return;
  current.lanes = current.lanes.filter((l) => l !== lane);
  lane.cells.forEach((cell, i) => { current.columns[i].count -= cell.count; });
  current.cardCount -= cardCount(lane);
  forgetLane(slug);
  for (const cell of lane.cells) lists.delete(listKey(slug, cell.column));
  laneElement(slug)?.remove();
  renderCounts();
}

const removing = new Set();

// Takes a project off the board. Adding its name again restores it, so there is
// nothing to confirm.
async function removeProject({ slug }) {
  // The button stays enabled while saving, so that it keeps focus.
  if (removing.has(slug)) return;
  removing.add(slug);
  showNotice(slug, "");
  let failed = false;
  try {
    await local(() => deleteProject(slug));
  } catch (error) {
    // Already gone, for example removed in another tab, is what was asked.
    if (error.code !== "project_not_found") {
      console.error(error);
      failed = true;
    }
  } finally {
    removing.delete(slug);
  }
  // A failed removal can mean the board is stale, so reload either way. If that
  // fails too, the lane stays as it was.
  try {
    await refreshBoard();
  } catch (error) {
    console.error(error);
    if (!failed) {
      // The project is gone, so its lane goes too. The background read retries.
      dropLane(slug);
      announce("Project archived, but the board couldn’t be refreshed. Trying again.", true);
    }
  }
  if (failed) showNotice(slug, "Couldn’t archive project. Try again.");
  // The lane is also gone if only the answer to its removal was lost.
  const remove = laneElement(slug)?.querySelector(".remove-project");
  if (remove) remove.focus({ preventScroll: true });
  else focusAdd();
}

// The + button of the Project column, and the row under the column headers that
// holds the creation form while it is open.
function addProject() {
  // A save in progress cannot be cancelled.
  let saving = false;
  // The project once it is stored. If the board then fails to load, the row stays
  // open, and only the read is repeated: by Enter or by the background refresh.
  let added = null;
  const row = el("div");
  const open = iconButton(icon(PLUS, 13, 1.6, { "stroke-linecap": "round" }), {
    class: "add-project",
    "aria-label": "Add project",
    title: "Add project",
    "aria-expanded": "false",
  }, () => {
    if (form.isConnected) return close();
    row.append(form);
    open.setAttribute("aria-expanded", "true");
    input.focus({ preventScroll: true });
  });
  const input = el("input", { id: "project-name", maxlength: "80", autocomplete: "off", "aria-describedby": "project-hint" });
  const error = el("p", { class: "notice", role: "alert" });
  const hint = el("span", { class: "mono", id: "project-hint" });
  const showAdded = (project) => {
    added = project;
    input.readOnly = added !== null;
    form.classList.toggle("added", added !== null);
    hint.textContent = added ? "↵ retry · esc close" : "↵ create · esc cancel";
  };
  const form = el("form", { class: "new-project" },
    el("label", { for: "project-name" }, "New project"),
    input,
    error,
    hint,
  );
  showAdded(null);
  const close = () => {
    if (saving) return;
    showAdded(null);
    form.reset();
    error.textContent = "";
    form.remove();
    open.setAttribute("aria-expanded", "false");
    focusAdd();
  };
  for (const node of [open, form]) {
    node.addEventListener("keydown", (event) => {
      if (event.key === "Escape" && !event.isComposing && form.isConnected) close();
    });
  }
  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (saving) return;
    error.textContent = "";
    const name = input.value.trim();
    if (!name) {
      error.textContent = "Enter a project name.";
      return;
    }
    saving = input.readOnly = true;
    let project = added;
    try {
      project ??= await local(() => createProject(name));
    } catch (failure) {
      saving = input.readOnly = false;
      if (failure.code === "project_exists") {
        error.textContent = `“${name}” is already on the board.`;
      } else {
        console.error(failure);
        error.textContent = "Couldn’t create project. Try again.";
      }
      input.focus({ preventScroll: true });
      return;
    }
    try {
      await refreshBoard();
    } catch (failure) {
      console.error(failure);
      saving = false;
      showAdded(project);
      error.textContent = `“${name}” was added, but the board couldn’t be refreshed. Trying again.`;
      input.focus({ preventScroll: true });
      return;
    }
    focusAdd();
    laneElement(project.slug)?.scrollIntoView({ block: "nearest", inline: "nearest" });
  });
  return { open, row };
}

function renderTotals() {
  const { lanes, cardCount: total } = current;
  const projects = lanes.filter((lane) => lane.slug).length;
  document.getElementById("totals").textContent =
    `${plural(projects, "project")} · ${plural(total, "card")}`;
  document.getElementById("card-total").textContent = String(total);
}

// Shows the counts of `current` without redrawing the lanes.
function renderCounts() {
  document.querySelectorAll(".columns .count").forEach((node, i) => {
    node.textContent = String(current.columns[i].count);
  });
  renderTotals();
}

// Set while the load error stands in for the board.
let loadFailed = false;

function render(data) {
  loadFailed = false;
  const { columns, lanes } = data;
  const slugs = new Set(lanes.map((lane) => lane.slug));
  // While memory is late, a project that disappears or is added starts
  // expanded even if there is a saved record we have yet to read.
  if (current && !texts) {
    const previous = new Set(current.lanes.map((lane) => lane.slug));
    for (const slug of previous) {
      if (!slugs.has(slug)) forgetLane(slug);
    }
    for (const slug of slugs) {
      if (!previous.has(slug)) forgetLane(slug);
    }
  }
  // A removed project that is added again starts expanded.
  for (const slug of collapsed) {
    if (!slugs.has(slug)) forgetLane(slug);
  }
  current = data;
  renderTotals();
  // What is left in `lists` is the state the new lists start from.
  const filled = new Set(lanes.flatMap((lane) => lane.cells.filter((cell) => cell.cards.length).map((cell) => listKey(lane.slug, cell.column))));
  for (const [key, list] of lists) {
    // The scroll event of the last move may not have come yet.
    if (list.placed && list.node.clientHeight) list.top = list.node.scrollTop;
    if (!filled.has(key)) lists.delete(key);
  }

  const board = document.getElementById("board");
  const { scrollTop, scrollLeft } = board;
  board.replaceChildren(el("div", { class: "matrix" },
    columnHeaders(columns),
    ...lanes.map((lane) => laneSection(lane, columns)),
  ));
  // First, as the height of the board depends on it.
  fitLists();
  board.scrollTo(scrollLeft, scrollTop);
  decorate(current);
  showTitles(data);
}

function showLoadError() {
  loadFailed = true;
  document.getElementById("board").replaceChildren(
    el("p", { class: "load-error", role: "alert" }, "Couldn’t load the board. Reload to try again."),
  );
}

// A pointer that is down may be about to click or drag a card.
let pointerHeld = false;

// Space held on a button clicks it on release, so the button must survive.
let spaceHeld = false;

// Whether redrawing now would disturb something the user is in the middle of.
// An add-project row whose project is stored is only waiting for a redraw.
// A native drag cancels the pointer, so a dragged project is checked on its own.
const engaged = () => pending > 0 || openingCard || pointerHeld || spaceHeld || dragged !== null || draggedProject !== null ||
  document.querySelector("dialog[open], .new-project:not(.added)") !== null;

// The control of the board that has focus, as a way to find it again.
function boardFocus() {
  const node = document.activeElement;
  if (!document.getElementById("board").contains(node)) return null;
  const slug = node.closest(".lane")?.dataset.slug;
  const id = node.closest(".card")?.querySelector(".card-open").dataset.id;
  const find = () => {
    if (id !== undefined) {
      loadThrough(id);
      // A card that left Done has no archive button, and an archived one is gone.
      const card = cardButton(id);
      if (card) return (node.matches(".archive") && card.closest(".card").querySelector(".archive")) || card;
    }
    const lane = slug === undefined ? null : laneElement(slug);
    // A lane that was removed no longer has the same control.
    return (node.matches(".disclosure") && lane?.querySelector(".disclosure")) ||
      (node.matches(".remove-project") && lane?.querySelector(".remove-project")) ||
      (node.matches(".reorder") && lane?.querySelector(".reorder")) ||
      lane?.querySelector(".new-card-button") || document.querySelector(".add-project");
  };
  return () => reachable(find());
}

// Redraws for an outside change, keeping focus, scrolling and lane notices.
function applyOutsideChange(data) {
  // Also of an unchanged board: a title read elsewhere may be older than it.
  showTitles(data);
  // An unchanged board is left alone, unless an add-project row waits for a redraw.
  const added = document.querySelector(".new-project.added");
  if (!loadFailed && !added && JSON.stringify(data) === JSON.stringify(current)) return;
  const focus = boardFocus();
  const inRow = added?.contains(document.activeElement);
  const notices = [...document.querySelectorAll(".lane")]
    .map((lane) => [lane.dataset.slug, lane.querySelector(".notice").textContent])
    .filter(([, text]) => text);
  render(data);
  for (const [slug, text] of notices) showNotice(slug, text);
  if (inRow) focusAdd();
  else focus?.()?.focus({ preventScroll: true });
}

let revalidating = false;
let revalidateAgain = false;
let revalidateTimer;

// Reads the board in the background while the page is visible, one read at a
// time. A response that cannot be applied is dropped; a later read replaces it.
async function revalidate() {
  clearTimeout(revalidateTimer);
  if (document.visibilityState !== "visible") return;
  // The read in flight may predate this request, so another follows it.
  if (revalidating) {
    revalidateAgain = true;
    return;
  }
  revalidating = true;
  do {
    revalidateAgain = false;
    if (document.visibilityState !== "visible" || engaged()) break;
    const seen = started;
    try {
      const data = await loadBoard();
      if (document.visibilityState === "visible" && seen === started && !engaged()) applyOutsideChange(data);
    } catch (error) {
      // The board on screen stays, and the next read tries again.
      console.warn(error);
    }
  } while (revalidateAgain);
  revalidating = false;
  revalidateTimer = setTimeout(revalidate, REVALIDATE_MS);
}

document.addEventListener("pointerdown", () => {
  // No drag survives a new press; a redraw can swallow its dragend.
  dragged = draggedProject = null;
  clearInsertion();
  pointerHeld = true;
}, true);
for (const type of ["pointerup", "pointercancel", "contextmenu"]) {
  document.addEventListener(type, () => { pointerHeld = false; }, true);
}
document.addEventListener("keydown", (event) => { if (event.key === " ") spaceHeld = true; }, true);
document.addEventListener("keyup", (event) => { if (event.key === " ") spaceHeld = false; }, true);
// A release outside the window is never reported.
window.addEventListener("blur", () => { pointerHeld = spaceHeld = false; });
// Returning to the tab or the window reads at once.
document.addEventListener("visibilitychange", revalidate);
window.addEventListener("focus", revalidate);

const notifications = createNotifications({ loadSettings: liveFolders.load, loadRuns, cardTitle, open: showRun });
const remoteRuntimes = createRemoteRuntimes();
const remoteAdd = createRemoteAdd({ runtimes: remoteRuntimes });

// Runtime checks never block the board; ?runtimes=<name> selects a fixture.
async function startSettings() {
  const fixture = new URLSearchParams(location.search).get("runtimes");
  const source = fixture ? (await import("./fixtures.js")).fixtureSource(fixture) : liveRuntimes;
  runtimeSource = source;
  await initSettings({
    source,
    folderSource: liveFolders,
    remoteAdd,
    remoteRuntimes,
    notifications,
    opener: document.getElementById("settings-open"),
    banner: document.getElementById("attention"),
  });
}

// Until this succeeds, the footer keeps the placeholder in index.html.
async function showVersion() {
  const { version, commit } = await loadVersion();
  const build = document.getElementById("build-version");
  build.title = build.textContent = `v${version} (${commit})`;
}

showVersion().catch(console.warn);
initDesktopUpdate({ openDialog });
document.getElementById("report-bug").addEventListener("click", reportBug);
startSettings().catch(console.error);
// The Mac app's profile button appears only at the far right of the Overview header.
initProfileMenu({ notice: announce });
const overviewProfile = profileButton();
if (overviewProfile) document.querySelector(".content > header").append(overviewProfile);
initLauncher({ folders: liveFolders, remoteAdd, remoteRuntimes });
initConversations({ details: showCard, launch: launchCard, onRuns: notifications.observe, notice: announce });
// After the conversations' own listener, so the view under the details is right.
window.addEventListener("popstate", () => {
  moves++;
  openingCard = false;
  leaveCard();
  reopen();
});
reopen();
// A click on one of the Mac app's notifications: the run, or with null the
// card's conversation.
onCommand("open", (card, run) => showRun(card, run));

// The global card search beside Settings: a combobox over a listbox of results.
const SEARCH_DEBOUNCE_MS = 120;
const SEARCH_COLUMNS = { draft: "Draft", in_progress: "In progress", in_review: "In review", done: "Done" };

function initCardSearch() {
  const input = document.getElementById("card-search-input");
  const popup = document.getElementById("card-search-popup");
  const status = document.getElementById("card-search-status");
  const list = document.getElementById("card-search-listbox");
  if (!input || !popup || !status || !list) return;
  let timer = 0;
  let controller = null;
  let generation = 0;
  let results = [];
  let active = -1;

  function setOpen(shown) {
    popup.hidden = !shown;
    input.setAttribute("aria-expanded", String(shown));
    if (!shown) input.removeAttribute("aria-activedescendant");
  }

  function clearList() {
    list.replaceChildren();
    list.hidden = true;
    results = [];
    active = -1;
    input.removeAttribute("aria-activedescendant");
  }

  function stopPending() {
    clearTimeout(timer);
    timer = 0;
    controller?.abort();
    controller = null;
  }

  function dismiss() {
    stopPending();
    generation++;
    clearList();
    status.textContent = "";
    status.hidden = true;
    setOpen(false);
  }

  function showMessage(text) {
    clearList();
    status.textContent = text;
    status.hidden = false;
    setOpen(true);
  }

  const columnName = (key) => current?.columns.find((column) => column.key === key)?.name ?? SEARCH_COLUMNS[key] ?? key;
  const optionId = (index) => `card-search-option-${index}`;

  function setActive(index) {
    if (!results.length) return;
    active = ((index % results.length) + results.length) % results.length;
    [...list.children].forEach((node, i) => node.setAttribute("aria-selected", String(i === active)));
    input.setAttribute("aria-activedescendant", optionId(active));
    list.children[active]?.scrollIntoView({ block: "nearest" });
  }

  function render() {
    list.replaceChildren(...results.map((result, index) => {
      const option = el("li", {
        id: optionId(index), class: "search-result", role: "option", "aria-selected": "false", "data-id": result.id,
      },
        el("span", { class: "search-result-title" }, result.title),
        el("span", { class: "search-result-meta mono" },
          el("span", { class: "search-result-id" }, result.id),
          el("span", { class: "search-result-column" }, columnName(result.column)),
          ...(result.archived ? [el("span", { class: "search-result-archived" }, "Archived")] : []),
        ),
      );
      option.addEventListener("mousedown", (event) => event.preventDefault());
      option.addEventListener("click", () => choose(index));
      return option;
    }));
    status.textContent = "";
    status.hidden = true;
    list.hidden = results.length === 0;
    setOpen(results.length > 0);
  }

  function choose(index) {
    const result = results[index];
    if (!result) return;
    const id = result.id;
    dismiss(); // close the popup before opening the detail
    showCard(id, { fromSearch: true });
  }

  async function search(query, gen) {
    const request = new AbortController();
    controller = request;
    try {
      const found = await searchCards(query, { signal: request.signal });
      if (gen !== generation) return;
      results = Array.isArray(found) ? found : [];
      active = -1;
      if (!results.length) showMessage("No matches");
      else render();
    } catch (error) {
      if (gen !== generation || request.signal.aborted || error.name === "AbortError") return;
      console.warn(error);
      showMessage("Couldn’t search. Try again.");
    } finally {
      if (controller === request) controller = null;
    }
  }

  function onInput() {
    const query = input.value.trim();
    stopPending();
    const gen = ++generation;
    clearList();
    if (!query) {
      status.textContent = "";
      status.hidden = true;
      setOpen(false);
      return;
    }
    showMessage("Searching…");
    timer = setTimeout(() => { timer = 0; void search(query, gen); }, SEARCH_DEBOUNCE_MS);
  }

  input.addEventListener("input", onInput);
  input.addEventListener("keydown", (event) => {
    if (event.isComposing) return;
    if (event.key === "ArrowDown") {
      if (!results.length) return;
      event.preventDefault();
      setActive(active < 0 ? 0 : active + 1);
    } else if (event.key === "ArrowUp") {
      if (!results.length) return;
      event.preventDefault();
      setActive(active < 0 ? results.length - 1 : active - 1);
    } else if (event.key === "Enter") {
      if (!results.length) return;
      event.preventDefault();
      choose(active >= 0 ? active : 0);
    } else if (event.key === "Escape") {
      if (popup.hidden) return;
      event.preventDefault();
      dismiss();
    }
  });
  document.addEventListener("pointerdown", (event) => {
    if (popup.hidden || popup.contains(event.target) || input.contains(event.target)) return;
    dismiss();
  });
}

initCardSearch();

let failed = false;
let laneMemoryTimer;
try {
  await refreshBoard(Promise.race([
    textsKnown.catch(console.warn),
    new Promise((resolve) => { laneMemoryTimer = setTimeout(resolve, LANE_MEMORY_MS); }),
  ]));
} catch (error) {
  console.error(error);
  showLoadError();
  failed = true;
} finally {
  clearTimeout(laneMemoryTimer);
}
// A refused switch of the app's own command (menu, notification) has no control
// of its own to show why; say it here.
onSwitch((event) => { if (event.phase === "failed" && event.native) announce(event.error.message, true); });
if (failed) pageFailed();
else pageReady();
revalidateTimer = setTimeout(revalidate, REVALIDATE_MS);

// The prompt-first launcher of a card, and the care of its unsent prompt.
import { launchRun, loadInteraction, loadRunByKey, openDesktopState } from "./adapter.js";
import { desktopRecords, unsavedText } from "./desktop-state.js";
import { button, el, icon } from "./dom.js";
import { PICK_ERRORS } from "./folders.js";
import { UNSUPPORTED } from "./followup.js";
import { claim, createMemory, drop, edit, follow, isBlank, keepShown, memoryOn, outcome, select, settle } from "./launch-model.js";
import { createMenu, pathText } from "./menu.js";
import { beforeQuit, holdBusy, host, scoped } from "./platform.js";

const SETTLE_MS = 2000;
export const CHECK_MS = 30000; // how long Start waits for the runtime check
const ADD = "add"; // the value of "Add folder…", which no folder ID equals
const ADD_REMOTE = "add-remote";
const CHEVRON = "M4 6l4 4 4-4";
export const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";
export const FOLDER = "M2 4.5c0-.6.4-1 1-1h3.2l1.4 1.5H13c.6 0 1 .4 1 1V12c0 .6-.4 1-1 1H3c-.6 0-1-.4-1-1z";
export const SEND = "M8 13V3M3.5 7.5L8 3l4.5 4.5";
const SHIELD = "M8 1.8l5 2v4c0 3.2-2.2 5.3-5 6.4C5.2 13.1 3 11 3 7.8v-4z";
export const ROUND = { "stroke-linecap": "round", "stroke-linejoin": "round" };
export const MODES = {
  auto: { icon: SHIELD, text: "Auto. The runtime asks when an action needs your approval." },
  yolo: { icon: `${SHIELD}M8 4.8v3.6M8 10.7v.1`, text: "YOLO. Runtime actions run without the usual approval prompts." },
};
export const LAUNCH_ERRORS = {
  ...UNSUPPORTED,
  invalid: "That prompt can’t be sent. Remove any control characters and try again.",
  folder_unavailable: "That folder can’t be opened. Choose another one.",
  folder_not_found: "That folder is no longer registered. Choose another one.",
  runtime_unsupported: "Lunar can’t start this runtime yet.",
  runtime_missing: "Lunar can’t find this runtime on its PATH. Your prompt is saved. Install the runtime, restart Lunar if needed, and try again.",
  tmux_missing: "Lunar runs agents in tmux, which isn’t installed or isn’t on its PATH. Install tmux 3.2 or newer, restart Lunar if needed, and try again.",
  card_not_found: "This card is no longer on the board.",
  card_busy: "This card already has a live conversation.",
  mode_changed: "The permission mode has changed. Review it before starting.",
};

export const CHANGED = {
  draft: "This draft was changed or sent elsewhere. Review it before starting.",
  selection: "What this runtime offers has changed. Review the selection before starting.",
  unchecked: "Couldn’t check your runtimes. Try again.",
};

const memories = new Map(); // instance -> its memory, so unsaved values last
let desktopMemory = null; // the Mac app's, for the one instance it shows; null until read
let desktopRead = null; // its read, under way
let folderSource;
let remoteAdd;
let instance; // the one the sweep read at app start, known long before a dialog opens
let instanceRead; // its read, shared so that opening a dialog needs none of its own

// The instance, from the first read of the folder source. A failed first read
// is made again by whoever needs it next.
async function instanceOf() {
  instanceRead ??= folderSource.load();
  const read = instanceRead;
  try {
    const { instance: shared } = await read;
    await openMemory();
    instance ??= shared;
    return instance;
  } catch (error) {
    if (instanceRead === read) instanceRead = null;
    throw error;
  }
}

// Reads what the Mac app keeps, before memoryOf() is first called. A browser's is
// at hand. A failed read is made again by whoever needs it next.
async function openMemory() {
  if (host !== "mac" || desktopMemory) return;
  desktopRead ??= openDesktopState().then(({ records, save }) => {
    desktopMemory = memoryOn(desktopRecords(records, save));
  }).finally(() => { desktopRead = null; });
  await desktopRead;
}

function memoryOf(shared) {
  if (desktopMemory) return desktopMemory;
  if (!memories.has(shared)) memories.set(shared, createMemory(() => window.localStorage, shared));
  return memories.get(shared);
}

// A run's interaction. One that Lunar does not know will never report.
async function readOutcome(run) {
  try {
    return await loadInteraction(run);
  } catch (error) {
    if (error.code !== "run_not_found") throw error;
    return { run: { id: run, state: "ended" } };
  }
}

// Brings a card's draft up to date with the delivery of what was submitted from
// it. A submission whose response was lost is found again by its key; until
// Lunar has a run for it, its key is kept for the next attempt.
async function settleDraft(memory, card) {
  for (const { key, run } of memory.draft(card).pending ?? []) {
    try {
      const id = run ?? (await loadRunByKey(card, key))?.id;
      if (!id) continue;
      const view = await readOutcome(id);
      memory.update(card, (draft) => settle(draft, key, view));
    } catch (error) {
      console.warn(error);
    }
  }
}

// What became of a run: `result` is "live" while it holds the card.
export async function inspect(run) {
  if (run.state !== "ended") return { run, result: "live" };
  try {
    const view = await readOutcome(run.id);
    return { run, view, result: outcome(view) };
  } catch (thrown) {
    console.warn(thrown);
    return { run, result: "waiting" };
  }
}

// Shows a menu's current choice in its button.
function showChoice({ trigger }, label, value, text, ...content) {
  trigger.dataset.value = value;
  trigger.setAttribute("aria-label", `${label}: ${text}`);
  const next = [...content, icon(CHEVRON, 10, 1.8, { class: "chevron" })];
  // Left as it is if unchanged: a repaint during a click would lose the click.
  if (next.length === trigger.childNodes.length && next.every((node, i) => node.isEqualNode(trigger.childNodes[i]))) return;
  trigger.replaceChildren(...next);
}
const name = (text) => el("span", { class: "launch-value", title: text }, text);

// Shows the permission mode in `mode`, an image. Nothing is shown before it is known.
export function paintMode(mode, permission) {
  const shown = MODES[permission];
  mode.hidden = !shown;
  if (!shown || mode.dataset.mode === permission) return;
  const text = `Permission mode: ${shown.text} Change it in Settings.`;
  mode.dataset.mode = permission;
  mode.title = text;
  mode.setAttribute("aria-label", text);
  mode.replaceChildren(icon(shown.icon, 15, 1.4, ROUND));
}

// Shows `chosen`, made by select(), in the menus of the runtime, model and effort.
// `checked` says whether the runtimes have been read.
export function paintAgent({ runtime, model, effort }, chosen, checked) {
  const current = chosen?.runtimes.find((r) => r.id === chosen.runtime);
  const text = current?.name ?? (checked ? "None ready" : "Checking…");
  showChoice(runtime, "Runtime", current?.id ?? "", text, ...(current ? [el("span", { class: "launch-dot" })] : []), name(text));
  runtime.trigger.classList.toggle("ready", Boolean(current));
  runtime.update([{ items: (chosen?.runtimes ?? []).map((r) => ({
    value: r.id, label: r.name, note: r.ready ? "" : r.status, disabled: !r.ready, selected: r === current,
  })) }]);

  const groups = chosen?.groups ?? [];
  const shown = groups.flatMap((group) => group.models).find((m) => m.key === chosen.model)?.name ?? "";
  showChoice(model, "Model", chosen?.model ?? "", shown, name(shown));
  model.update(groups.map((group) => ({
    label: group.provider || current?.name,
    items: group.models.map((m) => ({ value: m.key, label: m.name, selected: m.key === chosen.model })),
  })));

  const efforts = chosen?.efforts ?? [];
  const level = efforts.indexOf(chosen?.effort) + 1;
  showChoice(effort, "Effort", chosen?.effort ?? "", chosen?.effort ?? "",
    el("span", { class: "launch-meter" }, ...Array.from({ length: level }, () => el("i"))), name(chosen?.effort ?? ""));
  effort.update([{ items: efforts.map((e) => ({ value: e, label: e, selected: e === chosen.effort })) }]);
}

let remembers;
const remembered = new Promise((resolve) => { remembers = resolve; });

const holders = []; // say whether the page has text that waits for the memory
const sends = new Set(); // under way, each clearing its text at the end

// Where unsent New card and bug report texts are kept, once the sweep has read
// the instance. `holds()` says whether the caller has text waiting for it.
export function unsentTexts(holds) {
  holders.push(holds);
  return remembered;
}

// Keeps the Mac app from quitting between a send that succeeds and the clearing
// of its text, both part of `send`, as the text would come back. Returns `send`.
export function finishSend(send) {
  sends.add(send);
  const done = () => sends.delete(send);
  send.then(done, done);
  return send;
}

// Before the Mac app quits, all that this file promises to keep has to be stored.
beforeQuit(async () => {
  await Promise.allSettled(sends);
  try {
    if (!desktopMemory) {
      if (!holders.some((holds) => holds())) return;
      await openMemory();
      remembers(desktopMemory);
      await remembered; // after those who wait for it, who then write to it
    }
    await desktopMemory.allSaved();
  } catch (error) {
    console.error(error);
    throw new Error(unsavedText(error));
  }
});

// Clears delivered prompts even when no launcher or conversation shows them.
export function initLauncher({ folders, remoteAdd: addRemote }) {
  folderSource = folders;
  remoteAdd = addRemote;
  const sweep = async () => {
    try {
      const memory = memoryOf(await instanceOf());
      remembers(memory);
      await Promise.all(memory.pending().map((card) => settleDraft(memory, card)));
    } catch (error) {
      console.warn(error);
    }
    setTimeout(sweep, SETTLE_MS);
  };
  sweep();
}

// The last runtime chosen, the last model and effort for each, and a way to keep
// those. Only these are kept; no conversation content ever is.
const keepModels = (memory) => ({
  runtime: () => memory.prefs().runtime,
  models: () => memory.prefs().models,
  keep(models) {
    const prefs = memory.prefs();
    prefs.models = { ...prefs.models, ...models };
    memory.savePrefs(prefs);
  },
});

export async function modelMemory() {
  return keepModels(memoryOf(await instanceOf()));
}

// The saved model memory, or null before the sweep has read the instance. A
// dialog that has it paints its saved selection without waiting for a read.
export const savedModels = () => instance ? keepModels(memoryOf(instance)) : null;

// Opens the launcher in a dialog made by `openDialog`. `runtimes` is the source
// Settings reads. `onStarted(run)` shows the run that now holds the card, and
// `onDismissed` follows a close without one.
export function openLauncher({ card, runtimes, openDialog, onStarted, onDismissed }) {
  let memory = null;
  let settings = null;
  let rows = null;
  let wanted = { runtime: "", models: {} }; // the selections asked for, valid or not
  let selectionEdited = false;
  let chosen = null; // the valid selection made from them
  let saving = false;
  let picking = false;
  let started = false;
  let busyRun = null;
  let shownRev = ""; // the draft revision in the textarea
  let uncertain = null; // { key, rev } of a launch this dialog lost track of

  const repository = createMenu({ id: "launch-folder", label: "Repository", onChoose: chooseFolder }, { class: "launch-repository" });
  const pill = (id, label, onChoose) => createMenu({ id, label, above: true, onChoose }, { class: "launch-pill" });
  const runtime = pill("launch-runtime", "Runtime", chooseRuntime);
  const model = pill("launch-model", "Model", (value) => chooseModel({ model: value }));
  const effort = pill("launch-effort", "Effort", (value) => chooseModel({ effort: value }));
  const mode = el("span", { class: "launch-mode", role: "img", hidden: "" });
  const hint = el("p", { class: "launch-hint", role: "status" });
  const retry = button("Retry", { class: "launch-retry", hidden: "" }, () => load(true));
  const prompt = el("textarea", { id: "launch-prompt", readonly: "", autofocus: "", placeholder: "What should the agent do?" });
  const error = el("p", { class: "notice", role: "alert" });
  const open = button("Open conversation", { hidden: "" }, () => {
    started = true;
    dialog.close();
    onStarted(busyRun);
  });
  const close = button("", { class: "icon-button", "aria-label": "Close" }, () => dialog.close());
  close.append(icon(CROSS, 12, 1.6, ROUND));
  const start = el("button", { type: "submit", class: "launch-send", "aria-label": "Start conversation", title: "Start conversation", disabled: "" }, icon(SEND, 14, 1.9, ROUND));

  const form = el("form", {},
    el("div", { class: "launch-strip" },
      el("h2", { id: "launch-title" }, "New conversation"),
      el("span", { class: "launch-id mono" }, card.id),
      el("span", { id: "launch-card", title: card.title }, card.title),
      el("span", { class: "launch-key mono", "aria-hidden": "true" }, "esc"),
      close),
    el("div", { class: "launch-body" },
      el("div", { class: "launch-folder" }, el("span", {}, "Repository"), repository.trigger, repository.list),
      el("div", { class: "launch-composer" },
        el("label", { for: "launch-prompt", class: "visually-hidden" }, "Prompt"),
        prompt,
        el("div", { class: "launch-controls" },
          ...[runtime, model, effort].flatMap((menu) => [menu.trigger, menu.list]),
          mode,
          el("div", { class: "launch-submit" }, el("span", { class: "launch-key mono" }, "↵ send · ⇧↵ new line"), start))),
      el("div", { class: "launch-status" }, hint, retry, error, open)),
  );

  const currentFolder = () => settings?.folders.find((f) => f.id === wanted?.folderId);
  const ready = () => Boolean(!saving && memory && currentFolder()?.available && chosen?.model && !isBlank(prompt.value));

  function paintFolders() {
    const current = currentFolder();
    const none = !settings ? "Loading…" : settings.folders.length ? "Choose a folder" : "No folders yet";
    showChoice(repository, "Repository", current ? String(current.id) : "",
      current ? `${current.name}, ${current.path}${current.available ? "" : ", missing"}` : none,
      icon(FOLDER, 14, 1.4, ROUND), name(current?.name ?? none), ...(current ? [pathText(current.path)] : []));
    repository.update([
      { items: (settings?.folders ?? []).map((f) => ({
        value: String(f.id), label: f.name, path: f.path, note: f.available ? "" : "missing", disabled: !f.available, selected: f === current,
      })) },
      { separator: true, items: [
        { value: ADD, label: "Add folder…", add: true, disabled: picking },
        ...(remoteAdd ? [{ value: ADD_REMOTE, label: "Add remote target…", add: true }] : []),
      ] },
    ]);
  }

  function paint() {
    let text = "";
    if (rows) {
      chosen = select(rows, wanted);
      if (!chosen.runtime) text = "No runtime is ready. Open Settings to install, update or log in to one.";
      else if (!chosen.model) text = "Couldn’t list this runtime’s models.";
    } else if (!rows) {
      text = "Checking runtimes…";
    }
    if (currentFolder() && !currentFolder().available) text = "This folder is missing or can’t be read. Choose another one.";
    paintFolders();
    paintMode(mode, settings?.permissionMode);
    paintAgent({ runtime, model, effort }, chosen, Boolean(rows));
    hint.textContent = text;
    const retryable = (chosen && !chosen.model) || (!settings && error.textContent);
    if (!retryable && document.activeElement === retry) prompt.focus();
    retry.hidden = !retryable;
    effort.hide(!chosen?.efforts.length, chosen?.model ? model.trigger : prompt);
    model.hide(!chosen?.model, prompt);
    runtime.trigger.disabled = saving || !rows || !chosen?.runtimes.length;
    model.trigger.disabled = saving || !rows;
    effort.trigger.disabled = saving;
    repository.trigger.disabled = saving || !settings;
    close.disabled = saving;
    prompt.readOnly = saving || !memory;
    start.disabled = !ready();
  }

  let settingsReads = 0;
  let settingsShown = 0; // the latest read on screen, which an older one must not replace

  async function loadSettings() {
    const read = ++settingsReads;
    try {
      const next = await folderSource.load();
      await openMemory();
      instance ??= next.instance;
      if (!memory) {
        const held = memoryOf(next.instance);
        // A delivered prompt is cleared before it could be shown again.
        await settleDraft(held, card.id);
        const prefs = held.prefs();
        wanted = selectionEdited
          ? { ...prefs, ...wanted, models: { ...prefs.models, ...wanted.models }, folderId: wanted.folderId ?? prefs.folderId ?? next.folders.find((f) => f.available)?.id ?? null }
          : { ...prefs, folderId: prefs.folderId ?? next.folders.find((f) => f.available)?.id ?? null };
        display(held.draft(card.id));
        error.textContent = "";
        memory = held;
        if (selectionEdited) remember();
      } else if (wanted.folderId == null) {
        // The memory was shown before the folders were read, so the saved
        // folder could not have been checked against them yet.
        wanted = { ...wanted, folderId: next.folders.find((f) => f.available)?.id ?? null };
      }
      if (read < settingsShown) return;
      settingsShown = read;
      settings = next;
    } catch (failure) {
      console.error(failure);
      if (!settings) error.textContent = "Couldn’t load your folders. Retry.";
    }
  }

  let reads = 0; // so that an overtaken runtime check is not applied

  // Resolves to whether the runtimes could be read.
  async function loadRows(refresh) {
    const read = ++reads;
    try {
      const next = (await runtimes.load({ refresh })).runtimes;
      if (read === reads) show(next);
      return true;
    } catch (failure) {
      console.error(failure);
      rows ??= [];
      return false;
    }
  }

  // Takes a newer runtime check, saying so if it changes what was selected.
  function show(next) {
    const before = chosen;
    // What is on screen is what has to remain valid, chosen or defaulted.
    if (before?.model) wanted = { ...wanted, runtime: before.runtime, models: keepShown(wanted.models, before) };
    rows = next;
    paint();
    if (before?.model && ["runtime", "model", "effort"].some((k) => before[k] !== chosen[k])) {
      error.textContent = CHANGED.selection;
    }
  }

  function display({ text, rev = "" }) {
    prompt.value = text;
    shownRev = rev;
  }

  // With the instance the sweep read at app start, the saved folder, runtime,
  // model and effort are on screen at the first paint, before any read
  // answers. A draft with a launch whose delivery is not known waits for the
  // settled prompt, as a read would show it.
  function wake() {
    const draft = memoryOf(instance).draft(card.id);
    if (draft.pending?.length) return;
    memory = memoryOf(instance);
    const prefs = memory.prefs();
    wanted = { ...prefs, folderId: prefs.folderId ?? null };
    display(draft);
    error.textContent = "";
  }

  // Shows the draft as it is now: another tab may have edited or sent it.
  function reconcile() {
    if (!memory || saving) return;
    const draft = memory.draft(card.id);
    const same = draft.text === prompt.value;
    display(draft);
    if (same) return;
    uncertain = null;
    paint();
  }

  async function load(refresh = false) {
    if (!memory && instance) wake();
    if (refresh) rows = null;
    // A warm runtime source paints its last good check at once; the fresh one
    // below reconciles with what is on screen.
    rows ??= runtimes.peek?.() ?? null;
    paint();
    await Promise.all([
      loadSettings().then(paint),
      loadRows(refresh).then(paint),
    ]);
    paint();
  }

  function remember() {
    if (!memory) return;
    const prefs = memory.prefs();
    prefs.folderId = wanted.folderId;
    if (wanted.runtime) prefs.runtime = wanted.runtime;
    prefs.models = { ...prefs.models, ...wanted.models };
    memory.savePrefs(prefs);
  }

  // Records a choice the person made.
  function choose(change) {
    selectionEdited = true;
    wanted = { ...wanted, ...change };
    paint();
    remember();
  }

  function chooseFolder(value) {
    if (value === ADD) pick();
    else if (value === ADD_REMOTE) remoteAdd.open(repository.trigger);
    else choose({ folderId: Number(value) });
  }
  // The runtime's own last model and effort come with it.
  function chooseRuntime(value) {
    choose({ runtime: value });
  }
  // Also without a change, to record what is on screen.
  function chooseModel(change) {
    choose({ runtime: chosen.runtime, models: keepShown(wanted.models, chosen, change) });
  }

  prompt.addEventListener("keydown", (event) => {
    // Safari ends a composition before its Enter, which then has key code 229.
    if (event.key !== "Enter" || event.shiftKey || event.isComposing || event.keyCode === 229) return;
    event.preventDefault();
    // A held Enter must not send again after a refusal, nor send a draft as the
    // launcher opens.
    if (!event.repeat) form.requestSubmit();
  });
  prompt.addEventListener("input", () => {
    uncertain = null;
    shownRev = crypto.randomUUID();
    memory.update(card.id, (draft) => edit(draft, prompt.value, shownRev));
    start.disabled = !ready();
  });

  async function pick() {
    if (picking) return;
    picking = true;
    paint();
    // The chooser outlives the launcher if it is dismissed: no switch meanwhile.
    const release = holdBusy("The folder chooser");
    try {
      const added = await folderSource.pick();
      // Null means the chooser was cancelled, which leaves everything as it was, any notice included.
      if (added) {
        error.textContent = "";
        await loadSettings();
        wanted = { ...wanted, folderId: added.id };
        remember();
      }
    } catch (failure) {
      console.error(failure);
      error.textContent = PICK_ERRORS[failure.code] ?? "Couldn’t add that folder. Try again.";
    }
    release();
    picking = false;
    paint();
  }

  // Whether the runtime still offers what a request for a new run asks of it.
  // Returns the reason if not. Also brings the draft up to date before a claim.
  async function stale(request) {
    let timer;
    const late = new Promise((resolve) => { timer = setTimeout(resolve, CHECK_MS, false); });
    const checked = await Promise.race([loadRows(true), late]);
    clearTimeout(timer);
    if (!checked) return "unchecked";
    if (["runtime", "model", "effort"].some((k) => chosen[k] !== request[k])) return "selection";
    await settleDraft(memory, card.id);
    return null;
  }

  // The launch already claimed for what is on screen, if any: this dialog's
  // lost one, or that of the shown revision.
  function earlier(rev) {
    const draft = memory.draft(card.id);
    // An emptied draft means the lost launch was seen to deliver.
    if (uncertain && (!draft.text || (draft.rev ?? "") === uncertain.rev)) return uncertain;
    return draft.pending?.find((entry) => entry.rev === rev);
  }

  function succeed(key, { run, view }) {
    memory.update(card.id, (draft) => view ? settle(draft, key, view) : follow(draft, key, run.id));
    started = true;
    dialog.close();
    onStarted(run);
  }

  // Ends an attempt that leaves the launcher open.
  function stay(message) {
    saving = false;
    reconcile();
    error.textContent = message;
    paint();
    prompt.focus();
  }

  const UNSAVED = "Lunar couldn’t save this launch, so nothing was started. Try again.";
  const unconfirmed = "Couldn’t confirm the launch. Start again to retry; it won’t start twice.";
  const failed = "The agent couldn’t start. Your prompt is saved. The card’s latest conversation may say why.";

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (!ready()) return;
    const request = {
      folderId: wanted.folderId, runtime: chosen.runtime, model: chosen.model,
      effort: chosen.effort, prompt: prompt.value, mode: settings.permissionMode,
    };
    // What was clicked: the draft may be replaced while the checks below wait.
    const shown = shownRev;
    chooseModel();
    const known = earlier(shown);
    error.textContent = "";
    open.hidden = true;
    // Disabling the button would drop focus outside the dialog.
    prompt.focus();
    saving = true;
    paint();

    // A key that already has a run is answered by that run, unless it is known
    // to have ended without the prompt.
    const reserved = known && await loadRunByKey(card.id, known.key).catch(() => null);
    if (reserved) {
      const seen = await inspect(reserved);
      if (seen.result === "live" || seen.result === "delivered") return succeed(known.key, seen);
      if (seen.result === "waiting") return stay(unconfirmed);
      memory.update(card.id, (draft) => drop(draft, known.key));
      uncertain = null;
    }
    const reason = await stale(request);
    if (reason) return stay(CHANGED[reason]);
    // Checked and claimed in one step, so that two tabs cannot each make a key.
    const claimed = await navigator.locks.request(scoped(`lunar.launch.${card.id}`), () => {
      const next = claim(memory.draft(card.id), request.prompt, shown, () => crypto.randomUUID());
      if (next) memory.saveDraft(card.id, next.draft);
      return next;
    });
    if (!claimed) return stay(CHANGED.draft);
    const { key, rev } = claimed;
    // Only a stored key keeps a retry after Quit from starting a second run.
    try {
      await memory.draftSaved(card.id);
    } catch (failure) {
      console.error(failure);
      return stay(UNSAVED);
    }

    let run, failure;
    try {
      run = await launchRun(card.id, { key, ...request });
    } catch (thrown) {
      console.error(thrown);
      failure = thrown;
      if (thrown.run && thrown.code !== "card_busy") run = thrown.run;
      // An unanswered launch may be waiting on a decision in its conversation.
      // And another tab may have used the key first, with other selections.
      else if (thrown.code === "timeout" || thrown.status < 500) run = await loadRunByKey(card.id, key).catch(() => null) ?? undefined;
    }
    // A repeated key can answer with a run that has already ended, whether or
    // not it received the prompt.
    const seen = run && await inspect(run);
    if (seen?.result === "live" || seen?.result === "delivered") return succeed(key, seen);
    // No status, or an unexplained server error: the run may exist. So may the
    // delivery of an ended run that cannot be read yet.
    const unknown = seen ? seen.result === "waiting"
      : failure.code !== "launch_failed" && !(failure.status < 500) && !LAUNCH_ERRORS[failure.code];
    // A key Lunar made no run for stays claimed: a delayed request may use it.
    if (run) memory.update(card.id, (draft) => unknown ? follow(draft, key, run.id) : drop(draft, key));
    if (failure?.code === "card_busy") {
      busyRun = failure.run;
      open.hidden = false;
    }
    // The new mode is on screen before Start can be clicked again.
    if (failure?.code === "mode_changed") await loadSettings();
    stay(unknown ? unconfirmed : LAUNCH_ERRORS[failure?.code] ?? failed);
    uncertain = unknown ? { key, rev } : null;
    if (failure?.code?.startsWith("folder_")) loadSettings().then(paint);
  });

  const dialog = openDialog({ class: "launcher", "aria-labelledby": "launch-title launch-card" }, form);
  const guard = (event) => { if (saving) event.preventDefault(); };
  dialog.addEventListener("keydown", (event) => {
    // A held Escape that closed a menu must not go on to close the launcher.
    if (event.key === "Escape" && (saving || event.repeat)) event.preventDefault();
  });
  dialog.addEventListener("cancel", guard);
  // Folders, the mode and sign-ins may have been changed elsewhere.
  const refresh = () => {
    if (!memory || saving) return;
    reconcile();
    loadSettings().then(paint);
    loadRows(true).then(paint);
  };
  window.addEventListener("focus", refresh);
  window.addEventListener("storage", reconcile);
  dialog.addEventListener("close", () => {
    window.removeEventListener("focus", refresh);
    window.removeEventListener("storage", reconcile);
    if (!started) onDismissed();
  });
  load();
}

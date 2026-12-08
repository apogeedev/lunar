// The prompt-first launcher of a card, and the care of its unsent prompt.
import { launchRun, loadInteraction, loadRunByKey } from "./adapter.js";
import { button, el } from "./dom.js";
import { PICK_ERRORS } from "./folders.js";
import { UNSUPPORTED } from "./followup.js";
import { claim, createMemory, drop, edit, follow, isBlank, outcome, select, settle } from "./launch-model.js";

const SETTLE_MS = 2000;
const CHECK_MS = 30000; // how long Start waits for the runtime check
const MODES = {
  auto: "Auto — the runtime asks when an action needs your approval.",
  yolo: "YOLO — runtime actions run without the usual approval prompts.",
};
const LAUNCH_ERRORS = {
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

const CHANGED = {
  draft: "This draft was changed or sent elsewhere. Review it before starting.",
  selection: "What this runtime offers has changed. Review the selection before starting.",
  unchecked: "Couldn’t check your runtimes. Try again.",
};

const memories = new Map(); // instance -> its memory, so unsaved values last
let folderSource;

function memoryOf(instance) {
  if (!memories.has(instance)) memories.set(instance, createMemory(() => window.localStorage, instance));
  return memories.get(instance);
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

// Clears delivered prompts even when no launcher or conversation shows them.
export function initLauncher({ folders }) {
  folderSource = folders;
  let instance;
  const sweep = async () => {
    try {
      instance ??= (await folderSource.load()).instance;
      const memory = memoryOf(instance);
      await Promise.all(memory.pending().map((card) => settleDraft(memory, card)));
    } catch (error) {
      console.warn(error);
    }
    setTimeout(sweep, SETTLE_MS);
  };
  sweep();
}

const option = (value, text, attrs = {}) => el("option", { value, ...attrs }, text);
const field = (label, ...controls) => el("div", { class: "launch-field" }, label, ...controls);

// Opens the launcher in a dialog made by `openDialog`. `runtimes` is the source
// Settings reads. `onStarted(run)` shows the run that now holds the card, and
// `onDismissed` follows a close without one.
export function openLauncher({ card, runtimes, openDialog, onStarted, onDismissed }) {
  let memory = null;
  let settings = null;
  let rows = null;
  let wanted = null; // the selections asked for, valid or not
  let chosen = null; // the valid selection made from them
  let saving = false;
  let picking = false;
  let started = false;
  let busyRun = null;
  let shownRev = ""; // the draft revision in the textarea
  let uncertain = null; // { key, rev } of a launch this dialog lost track of

  const label = (id, text) => el("label", { for: id }, text);
  const folder = el("select", { id: "launch-folder" });
  const add = button("Add repo…", {}, pick);
  const runtime = el("select", { id: "launch-runtime" });
  const model = el("select", { id: "launch-model" });
  const effort = el("select", { id: "launch-effort" });
  const effortField = field(label("launch-effort", "Effort"), effort);
  const mode = el("p", { class: "launch-mode" });
  const hint = el("p", { class: "launch-hint", role: "status" });
  const retry = button("Retry", { class: "launch-retry", hidden: "" }, () => load(true));
  const prompt = el("textarea", { id: "launch-prompt", rows: "9", readonly: "" });
  const error = el("p", { class: "notice", role: "alert" });
  const open = button("Open conversation", { hidden: "" }, () => {
    started = true;
    dialog.close();
    onStarted(busyRun);
  });
  const close = button("×", { class: "close", "aria-label": "Close" }, () => dialog.close());
  const cancel = button("Cancel", {}, () => dialog.close());
  const start = el("button", { type: "submit", class: "primary", disabled: "" }, "Start");

  const form = el("form", {},
    el("div", { class: "dialog-strip" },
      el("h2", { id: "launch-title" }, card.column === "draft" ? "Refine" : "Start conversation"),
      el("span", { class: "mono" }, `${card.projectName} / ${card.columnName}`),
      close),
    el("div", { class: "dialog-body" },
      el("p", { class: "launch-card" }, card.title),
      el("div", { class: "launch-fields" },
        field(label("launch-folder", "Folder"), el("div", { class: "launch-folder" }, folder, add)),
        field(label("launch-runtime", "Runtime"), runtime),
        field(label("launch-model", "Model"), model),
        effortField),
      mode,
      el("div", { class: "launch-status" }, hint, retry),
      label("launch-prompt", "Your prompt"),
      prompt,
      error,
      el("div", { class: "actions" }, open, cancel, start)),
  );

  const currentFolder = () => settings?.folders.find((f) => f.id === wanted?.folderId);
  const ready = () => Boolean(!saving && memory && currentFolder()?.available && chosen?.model && !isBlank(prompt.value));

  function paint() {
    if (settings) {
      folder.replaceChildren(
        ...(currentFolder() ? [] : [option("", settings.folders.length ? "Choose a folder" : "No folders yet")]),
        ...settings.folders.map((f) => option(String(f.id), `${f.name}${f.available ? "" : " (unavailable)"} — ${f.path}`)));
      folder.value = currentFolder() ? String(wanted.folderId) : "";
      mode.textContent = `Permission mode: ${MODES[settings.permissionMode]}`;
    }
    let text = "";
    if (rows && wanted) {
      chosen = select(rows, wanted);
      runtime.replaceChildren(
        ...(chosen.runtime ? [] : [option("", "None ready")]),
        ...chosen.runtimes.map((r) => option(r.id, r.ready ? r.name : `${r.name} — ${r.status}`, r.ready ? {} : { disabled: "" })));
      runtime.value = chosen.runtime;
      model.replaceChildren(...chosen.groups.flatMap((group) => {
        const options = group.models.map((m) => option(m.key, m.name));
        return group.provider ? [el("optgroup", { label: group.provider }, ...options)] : options;
      }));
      model.value = chosen.model;
      effort.replaceChildren(...chosen.efforts.map((e) => option(e, e)));
      effort.value = chosen.effort;
      if (!chosen.runtime) text = "No runtime is ready. Open Settings to install, update or log in to one.";
      else if (!chosen.model) text = "Couldn’t list this runtime’s models.";
    } else if (!rows) {
      text = "Checking runtimes…";
    }
    if (currentFolder() && !currentFolder().available) text = "This folder is missing or can’t be read. Choose another one.";
    hint.textContent = text;
    retry.hidden = !((chosen && !chosen.model) || (!settings && error.textContent));
    effortField.hidden = !chosen?.efforts.length;
    runtime.disabled = model.disabled = saving || !rows;
    folder.disabled = saving || !settings;
    effort.disabled = saving;
    cancel.disabled = close.disabled = saving;
    add.disabled = saving || picking || !settings;
    prompt.readOnly = saving || !memory;
    start.disabled = !ready();
  }

  async function loadSettings() {
    try {
      const next = await folderSource.load();
      if (!memory) {
        const held = memoryOf(next.instance);
        // A delivered prompt is cleared before it could be shown again.
        await settleDraft(held, card.id);
        const prefs = held.prefs();
        wanted = { ...prefs, folderId: prefs.folderId ?? next.folders.find((f) => f.available)?.id ?? null };
        display(held.draft(card.id));
        error.textContent = "";
        memory = held;
      }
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
    if (before?.model) wanted = { ...wanted, runtime: before.runtime, models: shownModels() };
    rows = next;
    paint();
    if (before?.model && ["runtime", "model", "effort"].some((k) => before[k] !== chosen[k])) {
      error.textContent = CHANGED.selection;
    }
  }

  // The remembered models, with the selection on screen. A model without
  // efforts keeps the effort last chosen for the runtime.
  const shownModels = () => ({
    ...wanted.models,
    [chosen.runtime]: { ...wanted.models[chosen.runtime], model: chosen.model, ...(chosen.effort ? { effort: chosen.effort } : {}) },
  });

  function display({ text, rev = "" }) {
    prompt.value = text;
    shownRev = rev;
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
    if (refresh) rows = null;
    paint();
    await Promise.all([
      loadSettings().then(paint),
      loadRows(refresh).then(paint),
    ]);
    paint();
  }

  function remember() {
    if (!memory || !chosen) return;
    const prefs = memory.prefs();
    prefs.folderId = wanted.folderId;
    if (wanted.runtime) prefs.runtime = wanted.runtime;
    prefs.models = { ...prefs.models, ...wanted.models };
    memory.savePrefs(prefs);
  }

  // Records a choice the person made.
  function choose(change) {
    wanted = { ...wanted, runtime: chosen.runtime, models: shownModels(), ...change };
    paint();
    remember();
  }

  folder.addEventListener("change", () => {
    wanted = { ...wanted, folderId: Number(folder.value) || null };
    paint();
    remember();
  });
  runtime.addEventListener("change", () => {
    wanted = { ...wanted, runtime: runtime.value };
    paint();
    remember();
  });
  const chooseModel = (value) => choose({
    models: { ...wanted.models, [chosen.runtime]: { ...wanted.models[chosen.runtime], ...value } },
  });
  model.addEventListener("change", () => {
    wanted = { ...wanted, runtime: chosen.runtime };
    chooseModel({ model: model.value });
  });
  effort.addEventListener("change", () => {
    wanted = { ...wanted, runtime: chosen.runtime };
    chooseModel({ model: chosen.model, effort: effort.value });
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
    error.textContent = "";
    paint();
    try {
      const added = await folderSource.pick();
      // Null means the chooser was cancelled, which changes nothing.
      if (added) {
        await loadSettings();
        wanted = { ...wanted, folderId: added.id };
        remember();
      }
    } catch (failure) {
      console.error(failure);
      error.textContent = PICK_ERRORS[failure.code] ?? "Couldn’t add that folder. Try again.";
    }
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

  // What became of a run: `result` is "live" while it holds the card.
  async function inspect(run) {
    if (run.state !== "ended") return { run, result: "live" };
    try {
      const view = await readOutcome(run.id);
      return { run, view, result: outcome(view) };
    } catch (thrown) {
      console.warn(thrown);
      return { run, result: "waiting" };
    }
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
    choose({ runtime: chosen.runtime });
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
    const claimed = await navigator.locks.request(`lunar.launch.${card.id}`, () => {
      const next = claim(memory.draft(card.id), request.prompt, shown, () => crypto.randomUUID());
      if (next) memory.saveDraft(card.id, next.draft);
      return next;
    });
    if (!claimed) return stay(CHANGED.draft);
    const { key, rev } = claimed;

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

  const dialog = openDialog({ class: "launcher", "aria-labelledby": "launch-title" }, form);
  const guard = (event) => { if (saving) event.preventDefault(); };
  dialog.addEventListener("keydown", (event) => { if (event.key === "Escape") guard(event); });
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
  load().then(() => { if (dialog.open && memory) prompt.focus(); });
}

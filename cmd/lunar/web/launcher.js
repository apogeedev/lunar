// The prompt-first launcher of a card, and the care of its unsent prompt.
import { launchRun, loadInteraction, loadRunByKey } from "./adapter.js";
import { button, el } from "./dom.js";
import { PICK_ERRORS } from "./folders.js";
import { createMemory, drop, edit, follow, isBlank, outcome, select, settle, submit } from "./launch-model.js";

const SETTLE_MS = 2000;
const MODES = {
  auto: "Auto — the runtime asks when an action needs your approval.",
  yolo: "YOLO — runtime actions run without the usual approval prompts.",
};
const LAUNCH_ERRORS = {
  invalid: "That prompt can’t be sent. Remove any control characters and try again.",
  folder_unavailable: "That folder can’t be opened. Choose another one.",
  folder_not_found: "That folder is no longer registered. Choose another one.",
  runtime_unsupported: "Lunar can’t start this runtime yet.",
  card_not_found: "This card is no longer on the board.",
  card_busy: "This card already has a live conversation.",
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
// Lunar has a run for it, it is kept so that a retry repeats the key.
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
  let uncertain = null; // { key, signature } of a launch this dialog lost track of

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
        prompt.value = held.draft(card.id).text;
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

  // Shows the draft as it is now: another tab may have edited or sent it.
  function reconcile() {
    if (!memory || saving) return false;
    const { text } = memory.draft(card.id);
    if (text === prompt.value) return false;
    prompt.value = text;
    paint();
    return true;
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
    memory.update(card.id, (draft) => edit(draft, prompt.value, crypto.randomUUID()));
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

  // Whether a request that would reserve a new run is still what the person
  // sees and the runtime offers. Returns the reason if not.
  async function stale(request) {
    if (!await loadRows(true)) return "unchecked";
    if (["runtime", "model", "effort"].some((k) => chosen[k] !== request[k])) return "selection";
    // Read last, so that nothing is awaited between this and the submission.
    await settleDraft(memory, card.id);
    return memory.draft(card.id).text === request.prompt ? null : "draft";
  }

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (!ready()) return;
    const request = {
      folderId: wanted.folderId, runtime: chosen.runtime, model: chosen.model,
      effort: chosen.effort, prompt: prompt.value,
    };
    choose({ runtime: chosen.runtime });
    // The key is repeated while the outcome of the same request is unknown. The
    // dialog keeps its own, as the draft forgets it once delivery is seen.
    const signature = JSON.stringify(request);
    const known = uncertain?.signature === signature ? uncertain
      : memory.draft(card.id).pending?.find((entry) => entry.signature === signature);
    error.textContent = "";
    open.hidden = true;
    // Disabling the button would drop focus outside the dialog.
    prompt.focus();
    saving = true;
    paint();

    // A key that already has a run only repeats it. Anything else is checked
    // against what may have changed while the dialog was open.
    const reserved = known && await loadRunByKey(card.id, known.key).catch(() => null);
    const reason = reserved ? null : await stale(request);
    if (reason) {
      saving = false;
      reconcile();
      error.textContent = CHANGED[reason];
      paint();
      prompt.focus();
      return;
    }
    const key = known?.key ?? crypto.randomUUID();
    memory.update(card.id, (draft) => submit(draft, { key, signature, prompt: request.prompt }));

    let run, failure;
    try {
      run = await launchRun(card.id, { key, ...request });
    } catch (thrown) {
      console.error(thrown);
      failure = thrown;
      // A reserved run that may yet start is followed like a started one.
      if (thrown.code === "launch_failed" && thrown.run?.state !== "ended") run = thrown.run;
    }
    // A retried key can answer with a run that has already ended, whether or
    // not it received the prompt.
    if (failure?.code === "launch_failed") run ??= failure.run;
    let result = "waiting";
    let view;
    if (run?.state === "ended") {
      try {
        view = await readOutcome(run.id);
        result = outcome(view);
      } catch (thrown) {
        console.warn(thrown);
      }
    }
    saving = false;

    if (run && (run.state !== "ended" || result === "delivered")) {
      memory.update(card.id, (draft) => view ? settle(draft, key, view) : follow(draft, key, run.id));
      started = true;
      dialog.close();
      onStarted(run);
      return;
    }
    // No status, or an unexplained server error: the run may exist. So may the
    // delivery of an ended run that cannot be read yet.
    const unknown = run ? result === "waiting"
      : failure.code !== "launch_failed" && !(failure.status < 500) && !LAUNCH_ERRORS[failure.code];
    uncertain = unknown ? { key, signature } : null;
    memory.update(card.id, (draft) => !unknown ? drop(draft, key) : run ? follow(draft, key, run.id) : draft);
    if (unknown) error.textContent = "Couldn’t confirm the launch. Start again to retry; it won’t start twice.";
    else error.textContent = LAUNCH_ERRORS[failure?.code] ?? "The agent couldn’t start. Your prompt is saved; check the runtime and try again.";
    if (failure?.code === "card_busy") {
      busyRun = failure.run;
      open.hidden = false;
    }
    reconcile();
    paint();
    if (failure?.code?.startsWith("folder_")) loadSettings().then(paint);
    prompt.focus();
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

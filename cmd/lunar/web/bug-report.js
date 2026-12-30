// The dialog that reports a bug in Lunar: it makes a card of the description and
// starts an agent on it in Lunar's data folder.
import { createBugReport, launchRun, loadRunByKey } from "./adapter.js";
import { button, el, icon } from "./dom.js";
import { CHANGED, CHECK_MS, CROSS, finishSend, inspect, LAUNCH_ERRORS, modelMemory, paintAgent, paintMode, ROUND, savedModels, SEND, unsentTexts } from "./launcher.js";
import { isBlank, keepShown, select } from "./launch-model.js";
import { createMenu } from "./menu.js";

const DATA_FOLDER = -1; // board.DataFolder
// The bytes Lunar leaves for a launch request without its prompt: maxRequestBytes,
// in launchFits of bugreport.go.
const LAUNCH_FIELDS = 4096;
const ERRORS = {
  ...LAUNCH_ERRORS,
  invalid: "That report can’t be sent. Remove any control characters and try again.",
  too_large: "That report is too long to send. Shorten it and try again.",
  folder_unavailable: "Lunar’s data folder can’t be opened.",
  runtime_missing: "Lunar can’t find this runtime on its PATH. Install it, restart Lunar if needed, and try again.",
};
const NOT_CREATED = "Couldn’t create a card for the report. Try again.";
const FAILED = "The agent couldn’t start. The report is saved on its card, in Unassigned. Try again, or with another model.";
const LONG_MODEL = "This model’s ID is too long to start an agent with. Choose another model.";
const UNCONFIRMED = "Couldn’t confirm the launch. Send again to retry; it won’t start twice.";

const same = (a, b) => ["runtime", "model", "effort"].every((k) => a[k] === b[k]);
const launchBody = (key, selection, prompt) => ({ key, folderId: DATA_FOLDER, ...selection, prompt });
const fits = (body) => new TextEncoder().encode(JSON.stringify(body)).length <= LAUNCH_FIELDS;

// The unsent report. Until the store of it is known, the page holds the last
// edit or clear, so that a reopened dialog starts from it.
let texts = null;
let unstored = null;
const savedText = () => unstored ?? texts?.bugReportText() ?? "";

function keepText(text) {
  if (texts) texts.saveBugReportText(text);
  else unstored = text;
}

const textsKnown = unsentTexts(() => unstored !== null).then((memory) => {
  texts = memory;
  if (unstored !== null) texts.saveBugReportText(unstored);
  unstored = null;
});

// Opens the dialog, made by `openDialog`. `runtimes` is the source Settings reads
// and `settings` that of the permission mode. `onStarted(card, run)` shows the
// run, and `onClosed(started)` follows every close.
export function openBugReport({ runtimes, settings, openDialog, onStarted, onClosed }) {
  let rows = null;
  let permission = null;
  let remembered = false; // whether the saved selection has been read
  let wanted = { runtime: "", models: {} };
  let selectionEdited = false;
  let chosen = null; // the valid selection made from them
  let saving = false;
  let started = false;
  let report = null; // { card, prompt } once the card exists
  let attempt = null; // the last launch of it: { key, runtime, model, effort, mode }

  const pill = (id, label, onChoose, search) => createMenu({ id, label, above: true, onChoose, search }, { class: "launch-pill" });
  // Only for this report: the launcher keeps its own selection.
  const choose = (change) => {
    selectionEdited = true;
    wanted = { ...wanted, ...change };
    paint();
  };
  const chooseModel = (change) => choose({ runtime: chosen.runtime, models: keepShown(wanted.models, chosen, change) });
  const runtime = pill("launch-runtime", "Runtime", (value) => choose({ runtime: value }));
  const model = pill("launch-model", "Model", (value) => chooseModel({ model: value }), "models");
  const effort = pill("launch-effort", "Effort", (value) => chooseModel({ effort: value }));
  const mode = el("span", { class: "launch-mode", role: "img", hidden: "" });
  const hint = el("p", { class: "launch-hint", role: "status" });
  const retry = button("Retry", { class: "launch-retry", hidden: "" }, () => load(true));
  const text = el("textarea", { id: "bug-report", autofocus: "", placeholder: "Describe the bug" });
  text.value = savedText();
  const error = el("p", { class: "notice", role: "alert" });
  const close = button("", { class: "icon-button", "aria-label": "Close" }, () => dialog.close());
  close.append(icon(CROSS, 12, 1.6, ROUND));
  const send = el("button", { type: "submit", class: "launch-send", "aria-label": "Send bug report", title: "Send bug report", disabled: "" }, icon(SEND, 14, 1.9, ROUND));

  const form = el("form", {},
    el("div", { class: "launch-strip" },
      el("h2", { id: "launch-title" }, "Report bug"),
      el("span", { class: "launch-key mono", "aria-hidden": "true" }, "esc"),
      close),
    el("div", { class: "launch-body" },
      el("div", { class: "launch-composer" },
        el("label", { for: "bug-report", class: "visually-hidden" }, "Describe the bug"),
        text,
        el("div", { class: "launch-controls" },
          ...[runtime, model, effort].flatMap((menu) => [menu.trigger, menu.list]),
          mode,
          el("div", { class: "launch-submit" }, el("span", { class: "launch-key mono" }, "↵ send · ⇧↵ new line"), send))),
      el("div", { class: "launch-status" }, hint, retry, error)),
  );

  const ready = () => Boolean(!saving && permission && chosen?.model && !isBlank(text.value));

  function paint() {
    if (rows) chosen = select(rows, wanted);
    paintAgent({ runtime, model, effort }, chosen, Boolean(rows));
    paintMode(mode, permission);
    hint.textContent = !rows ? "Checking runtimes…"
      : !chosen.runtime ? "No runtime is ready. Open Settings to install, update or log in to one."
        : !chosen.model ? "Couldn’t list this runtime’s models." : "";
    const retryable = (chosen && !chosen.model) || (!permission && error.textContent);
    if (!retryable && document.activeElement === retry) text.focus();
    retry.hidden = !retryable;
    effort.hide(!chosen?.efforts.length, chosen?.model ? model.trigger : text);
    model.hide(!chosen?.model, text);
    runtime.trigger.disabled = saving || !rows || !chosen?.runtimes.length;
    model.trigger.disabled = saving || !rows;
    effort.trigger.disabled = saving;
    close.disabled = saving;
    // The card already holds the text.
    text.readOnly = saving || report !== null;
    send.disabled = !ready();
  }

  // Starts from the launcher's selection, under any made here already.
  function recall(memory) {
    remembered = true;
    const models = memory.models();
    wanted = selectionEdited ? { ...wanted, models: { ...models, ...wanted.models } } : { runtime: memory.runtime(), models };
  }

  async function loadSettings() {
    try {
      const { permissionMode } = await settings.load();
      if (!remembered) recall(await modelMemory());
      if (!permission) error.textContent = "";
      permission = permissionMode;
    } catch (failure) {
      console.error(failure);
      if (!permission) error.textContent = "Couldn’t load your settings. Retry.";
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
    const before = remembered && chosen?.model ? chosen : null;
    if (before) wanted = { ...wanted, runtime: before.runtime, models: keepShown(wanted.models, before) };
    rows = next;
    paint();
    if (before && !same(before, chosen)) error.textContent = CHANGED.selection;
  }

  async function load(refresh = false) {
    const memory = !remembered && savedModels();
    if (memory) recall(memory);
    if (refresh) rows = null;
    rows ??= runtimes.peek?.() ?? null;
    paint();
    await Promise.all([loadSettings().then(paint), loadRows(refresh).then(paint)]);
  }

  text.addEventListener("keydown", (event) => {
    // Safari ends a composition before its Enter, which then has key code 229.
    if (event.key !== "Enter" || event.shiftKey || event.isComposing || event.keyCode === 229) return;
    event.preventDefault();
    // A held Enter must not send again after a refusal.
    if (!event.repeat) form.requestSubmit();
  });
  text.addEventListener("input", () => {
    keepText(text.value);
    send.disabled = !ready();
  });
  // Stored text that arrives late fills a field nothing was typed in. One that was
  // edited already shows what is kept, and one whose report has a card shows that.
  if (!texts) textsKnown.then(() => {
    if (report || text.value === savedText()) return;
    text.value = savedText();
    send.disabled = !ready();
  });

  // Whether the runtimes still offer the selection. Returns the reason if not.
  async function stale(selection) {
    let timer;
    const late = new Promise((resolve) => { timer = setTimeout(resolve, CHECK_MS, false); });
    const checked = await Promise.race([loadRows(true), late]);
    clearTimeout(timer);
    return !checked ? CHANGED.unchecked : same(chosen, selection) ? "" : CHANGED.selection;
  }

  // Makes the card, unless it exists, and starts the agent on it, unless an earlier
  // attempt did. Returns { run } to show, or else { message }.
  async function submit(url, selection) {
    if (attempt) {
      let earlier;
      try {
        earlier = await loadRunByKey(report.card.id, attempt.key);
      } catch (failure) {
        console.error(failure);
        return { message: UNCONFIRMED };
      }
      if (earlier) {
        const { result } = await inspect(earlier);
        if (result === "waiting") return { message: UNCONFIRMED };
        if (result !== "failed") return { run: earlier };
      }
      // A key with a run always answers with that run, and one without may still
      // reach Lunar, for the selection it was sent with.
      if (earlier || !same(attempt, selection)) attempt = null;
    }
    // Lunar would refuse the launch, by then with a card made for it.
    const key = attempt?.key ?? crypto.randomUUID();
    if (!fits(launchBody(key, selection, ""))) return { message: LONG_MODEL };
    const changed = await stale(selection);
    if (changed) return { message: changed };
    try {
      if (!report) {
        const sent = text.value;
        report = await finishSend(createBugReport(sent, url, selection.runtime).then((made) => {
          // The card holds the text now. Newer text, from another tab, stays.
          if (savedText() === sent) keepText("");
          return made;
        }));
      }
    } catch (failure) {
      console.error(failure);
      return { message: ERRORS[failure.code] ?? NOT_CREATED };
    }
    const { card, prompt } = report;
    attempt ??= { key, ...selection };

    let run, failure;
    try {
      run = await launchRun(card.id, launchBody(attempt.key, selection, prompt));
    } catch (thrown) {
      console.error(thrown);
      failure = thrown;
      // The card's live run, or the one that did not start; after a lost answer
      // the key tells.
      run = thrown.run ?? await loadRunByKey(card.id, attempt.key).catch(() => null);
    }
    const result = run && (await inspect(run)).result;
    if (result === "live" || result === "delivered") return { run };
    if (result === "waiting") return { message: UNCONFIRMED };
    // The new mode is on screen before the report can be sent again.
    if (failure?.code === "mode_changed") await loadSettings();
    if (failure?.code?.startsWith("unsupported_")) return { message: "This runtime would change the report. Choose another one." };
    if (ERRORS[failure?.code]) return { message: ERRORS[failure.code] };
    return { message: run || failure.status < 500 ? FAILED : UNCONFIRMED };
  }

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (!ready()) return;
    const url = location.href;
    const selection = { runtime: chosen.runtime, model: chosen.model, effort: chosen.effort, mode: permission };
    error.textContent = "";
    // Disabling the button would drop focus outside the dialog.
    text.focus();
    saving = true;
    paint();
    const { run, message } = await submit(url, selection);
    if (run) {
      started = true;
      dialog.close();
      return onStarted(report.card, run);
    }
    saving = false;
    error.textContent = message;
    paint();
    text.focus();
  });

  const dialog = openDialog({ class: "launcher", "aria-labelledby": "launch-title" }, form);
  dialog.addEventListener("keydown", (event) => {
    // A held Escape that closed a menu must not go on to close the dialog.
    if (event.key === "Escape" && (saving || event.repeat)) event.preventDefault();
  });
  dialog.addEventListener("cancel", (event) => { if (saving) event.preventDefault(); });
  // The mode and sign-ins may have been changed elsewhere.
  const refresh = () => {
    if (saving) return;
    loadSettings().then(paint);
    loadRows(true).then(paint);
  };
  window.addEventListener("focus", refresh);
  dialog.addEventListener("close", () => {
    window.removeEventListener("focus", refresh);
    onClosed(started);
  });
  load();
}

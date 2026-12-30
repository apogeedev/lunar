// The picker that continues an ended conversation with another agent. It keeps the
// source card, folder and run in view, offers the other ready runtimes with their
// own last model and effort, and has no prompt: the user's first words are written
// in the conversation it opens.
import { loadBriefing, loadContinuationCatalog, resumeRun } from "./adapter.js";
import { button, el, icon } from "./dom.js";
import { modelMemory, savedModels } from "./launcher.js";
import { keepShown } from "./launch-model.js";
import { createMenu } from "./menu.js";
import { canPlay, describeBriefing, remoteRows, RESUME_ERRORS, sameChoice, targets } from "./resume-model.js";
import { runTimes } from "./transcript.js";

const CHECK_MS = 30000;
const CHEVRON = "M4 6l4 4 4-4";
const CROSS = "M4.5 4.5l7 7M11.5 4.5l-7 7";
const PLAY = "M5 3.5l8 4.5-8 4.5z";
const ROUND = { "stroke-linecap": "round", "stroke-linejoin": "round" };
const NAMES = { claude: "Claude Code", codex: "Codex", opencode: "OpenCode" };

// Opens the picker for `source`, an ended run of `card`, in a dialog made by
// `openDialog`. `runtimes` is the source Settings reads and `permission` the permission
// mode the page shows. `onStarted(run)` shows the new run, `onLive(run)` the one
// that holds the card, and `onDismissed` follows a close without either.
export function openContinuation({ card, source, runtimes, permission, openDialog, onStarted, onLive, onDismissed }) {
  let rows = null;
  let catalogError = "";
  let catalogPermission = permission;
  const onSSH = Boolean(source.remote);
  const folder = source.remote ? [source.remote.label, source.remote.cwd].filter(Boolean).join(" · ") : source.cwd;
  let remembered = null;
  let wanted = { runtime: "", models: {} };
  let selectionEdited = false;
  let chosen = null;
  let saving = false;
  let busyRun = null;
  let key = null; // of the attempt under way, kept while its selection is
  let keyed = null; // the selection that key was made for
  let reads = 0;
  let briefed = ""; // the runtime whose briefing is shown
  let refused = ""; // the runtime whose briefing cannot be built

  const runtime = createMenu({ id: "launch-runtime", label: "Runtime", above: true, onChoose: (value) => choose({ runtime: value }) }, { class: "launch-pill" });
  const model = createMenu({ id: "launch-model", label: "Model", above: true, search: "models", onChoose: (value) => chooseModel({ model: value }) }, { class: "launch-pill" });
  const effort = createMenu({ id: "launch-effort", label: "Effort", above: true, onChoose: (value) => chooseModel({ effort: value }) }, { class: "launch-pill" });
  const mode = el("p", { class: "launch-hint", hidden: "" });
  const hint = el("p", { class: "launch-hint", role: "status" });
  const error = el("p", { class: "notice", role: "alert" });
  const retry = button("Retry", { class: "launch-retry", hidden: "" }, () => load(true));
  // What to show once the dialog is gone: closing it moves focus, so a view
  // that takes the keyboard has to open after that.
  let next = null;
  const jump = button("Jump to live conversation", { hidden: "" }, () => {
    next = () => onLive(busyRun);
    dialog.close();
  });
  const history = el("div", { class: "continue-history" });
  const close = button("", { class: "icon-button", "aria-label": "Close" }, () => dialog.close());
  close.append(icon(CROSS, 12, 1.6, ROUND));
  const play = el("button", { type: "submit", class: "launch-send", "aria-label": "Play: continue with the new agent", title: "Play", disabled: "" }, icon(PLAY, 14, 1.9, ROUND));

  const from = [source.model, source.effort].filter(Boolean).join(" · ");
  const form = el("form", {},
    el("div", { class: "launch-strip" },
      el("h2", { id: "launch-title" }, "Change agent"),
      el("span", { class: "launch-id mono" }, card.id),
      el("span", { id: "launch-card", title: card.title }, card.title),
      el("span", { class: "launch-key mono", "aria-hidden": "true" }, "esc"),
      close),
    el("div", { class: "launch-body" },
      el("div", { class: "continue-source" },
        el("span", { class: "eyebrow" }, "Continuing from"),
        el("p", {}, el("strong", {}, NAMES[source.runtime] ?? source.runtime), from ? ` · ${from}` : "", ` · ${runTimes(source.createdAt, source.endedAt)}`),
        el("p", { class: "mono continue-folder", title: folder }, folder)),
      el("div", { class: "launch-composer continue-target" },
        el("div", { class: "launch-controls" },
          ...[runtime, model, effort].flatMap((menu) => [menu.trigger, menu.list]),
          el("div", { class: "launch-submit" }, el("span", { class: "launch-key mono" }, "↵ play"), play))),
      history,
      el("div", { class: "launch-status" }, mode, hint, retry, error, jump)),
  );

  const showChoice = ({ trigger }, label, value, text, ...content) => {
    trigger.dataset.value = value;
    trigger.setAttribute("aria-label", `${label}: ${text}`);
    const next = [...content, icon(CHEVRON, 10, 1.8, { class: "chevron" })];
    if (next.length === trigger.childNodes.length && next.every((n, i) => n.isEqualNode(trigger.childNodes[i]))) return;
    trigger.replaceChildren(...next);
  };
  const name = (text) => el("span", { class: "launch-value", title: text }, text);

  function paint() {
    let text = "";
    if (rows) {
      chosen = targets(rows, source, wanted);
      if (!chosen.runtime) text = catalogError || (onSSH
        ? "No other runtime is ready on the original SSH machine."
        : `No other runtime is ready. Open Settings to install, update or log in to one besides ${NAMES[source.runtime] ?? source.runtime}.`);
      else if (!chosen.model) text = "Couldn’t list this runtime’s models.";
    } else {
      if (onSSH) chosen = null;
      text = "Checking runtimes…";
    }
    mode.hidden = !onSSH || !rows || !catalogPermission || Boolean(catalogError);
    mode.textContent = catalogPermission === "yolo" ? "Permission mode is YOLO." : "Permission mode is Auto.";
    const current = chosen?.runtimes.find((r) => r.id === chosen.runtime);
    const label = current?.name ?? (rows ? "None ready" : "Checking…");
    showChoice(runtime, "Runtime", current?.id ?? "", label, ...(current ? [el("span", { class: "launch-dot" })] : []), name(label));
    runtime.trigger.classList.toggle("ready", Boolean(current));
    runtime.update([{ items: (chosen?.runtimes ?? []).map((r) => {
      const note = r.ready ? "" : r.status;
      return { value: r.id, label: r.name, note, wrap: Boolean(note), disabled: !r.ready, selected: r === current };
    }) }]);
    const groups = chosen?.groups ?? [];
    const shown = groups.flatMap((g) => g.models).find((m) => m.key === chosen?.model)?.name ?? "";
    showChoice(model, "Model", chosen?.model ?? "", shown, name(shown));
    model.update(groups.map((g) => ({ label: g.provider || current?.name, items: g.models.map((m) => ({ value: m.key, label: m.name, selected: m.key === chosen.model })) })));
    const efforts = chosen?.efforts ?? [];
    const level = efforts.indexOf(chosen?.effort) + 1;
    showChoice(effort, "Effort", chosen?.effort ?? "", chosen?.effort ?? "",
      el("span", { class: "launch-meter" }, ...Array.from({ length: level }, () => el("i"))), name(chosen?.effort ?? ""));
    effort.update([{ items: efforts.map((e) => ({ value: e, label: e, selected: e === chosen.effort })) }]);
    effort.hide(!efforts.length, chosen?.model ? model.trigger : play);
    model.hide(!chosen?.model, play);
    hint.textContent = text;
    const retryable = (rows && !chosen?.runtime) || (chosen && !chosen.model);
    if (!retryable && document.activeElement === retry) play.focus();
    retry.hidden = !retryable;
    for (const menu of [runtime, model, effort]) menu.trigger.disabled = saving || !rows;
    close.disabled = saving;
    play.disabled = !canPlay(chosen, saving || refused === chosen?.runtime);
    briefing();
  }

  // Shows which history this agent would be given, built by the server for it.
  async function briefing() {
    const target = chosen?.runtime ?? "";
    if (!target) {
      briefed = "";
      history.replaceChildren();
      return;
    }
    if (target === briefed) return;
    briefed = target;
    history.replaceChildren(el("p", { class: "launch-hint" }, "Checking the history it would receive…"));
    try {
      const shownFor = target;
      const info = describeBriefing(await loadBriefing(card.id, source.id, target), NAMES);
      if (shownFor !== briefed) return;
      history.replaceChildren(
        el("span", { class: "eyebrow" }, `History ${NAMES[target] ?? target} will receive`),
        el("ul", {}, ...info.lines.map((line) => el("li", {}, line))),
        ...(info.omitted ? [el("p", { class: "launch-hint" }, `${info.omitted} older item${info.omitted === 1 ? "" : "s"} won’t fit and are marked as omitted. The full transcript stays readable.`)] : []),
        el("p", { class: "launch-hint" }, "Only this card’s conversation is shared. Nothing is sent until you write your first message."));
    } catch (failure) {
      console.warn(failure);
      if (target !== briefed) return;
      history.replaceChildren(el("p", { class: "notice" }, RESUME_ERRORS[failure.code] ?? "Couldn’t read the history to carry over."));
      // A history that cannot be built, however often it is asked, keeps Play off.
      if (["no_context", "run_not_found", "lineage_broken"].includes(failure.code)) {
        refused = target;
        play.disabled = true;
      }
    }
  }

  function choose(change) {
    selectionEdited = true;
    wanted = { ...wanted, ...change };
    paint();
    remember();
  }
  function chooseModel(change) {
    choose({ runtime: chosen.runtime, models: keepShown(wanted.models, chosen, change) });
  }
  function remember() {
    if (chosen?.model) remembered?.keep(keepShown(wanted.models, chosen));
  }

  async function loadRows(refresh) {
    const read = ++reads;
    try {
      const catalog = onSSH
        ? await loadContinuationCatalog(card.id, source.id)
        : await runtimes.load({ refresh });
      if (read !== reads) return !onSSH;
      catalogError = "";
      if (onSSH) catalogPermission = catalog.permission;
      show(onSSH ? remoteRows(catalog, NAMES) : catalog.runtimes);
      return true;
    } catch (failure) {
      console.error(failure);
      if (!onSSH) rows ??= [];
      else if (read === reads) {
        rows = [];
        catalogError = RESUME_ERRORS[failure.code] ?? RESUME_ERRORS.remote_unreachable;
      }
      return false;
    }
  }

  function show(next) {
    const before = chosen;
    if (before?.model) wanted = { ...wanted, runtime: before.runtime, models: keepShown(wanted.models, before) };
    rows = next;
    paint();
    if (before?.model && !sameChoice(before, chosen)) {
      error.textContent = "What this runtime offers has changed. Review the selection before continuing.";
    }
  }

  async function load(refresh = false) {
    if (refresh) rows = null;
    if (onSSH) {
      paint();
      await loadRows(refresh);
      paint();
      return;
    }
    // A warm runtime source paints a default or remembered selection at once;
    // the settings and runtime reads below reconcile with it.
    remembered ??= savedModels();
    if (remembered && !selectionEdited) wanted = { runtime: "", models: remembered.models() };
    rows ??= runtimes.peek?.() ?? null;
    paint();
    try {
      remembered ??= await modelMemory();
      // The target's own last choices, never the source's.
      if (!selectionEdited) wanted = { runtime: "", models: remembered.models() };
      else wanted = { ...wanted, models: { ...remembered.models(), ...wanted.models } };
    } catch (failure) {
      console.error(failure);
      remembered ??= { models: () => ({}), keep() {} };
    }
    if (selectionEdited) remember();
    await loadRows(refresh);
    paint();
  }

  function stay(message) {
    saving = false;
    error.textContent = message;
    paint();
    play.focus();
  }

  form.addEventListener("keydown", (event) => {
    // Enter on a menu, the close button or Retry does what that control does.
    if (event.key !== "Enter" || event.isComposing || event.keyCode === 229 || event.target.closest?.("button:not(.launch-send), [role=listbox]")) return;
    event.preventDefault();
    if (!event.repeat) form.requestSubmit();
  });

  form.addEventListener("submit", async (event) => {
    event.preventDefault();
    if (saving || !canPlay(chosen, refused === chosen?.runtime)) return;
    const request = { runtime: chosen.runtime, model: chosen.model, effort: chosen.effort };
    error.textContent = "";
    jump.hidden = true;
    saving = true;
    paint();
    // The runtimes may have changed since the picker opened: what is played is
    // what is offered now.
    const shownPermission = catalogPermission;
    let timer;
    const late = new Promise((resolve) => { timer = setTimeout(resolve, CHECK_MS, false); });
    const checked = onSSH ? await loadRows(true) : await Promise.race([loadRows(true), late]);
    clearTimeout(timer);
    if (!checked) return stay(catalogError || "Couldn’t check your runtimes. Try again.");
    if (shownPermission !== catalogPermission) return stay(RESUME_ERRORS.mode_changed);
    chosen = targets(rows, source, wanted);
    if (!sameChoice(chosen, request)) {
      briefed = "";
      saving = false;
      error.textContent = "What this runtime offers has changed. Review the selection before continuing.";
      paint();
      return play.focus();
    }
    // One key per selection, so that a retry never starts a second run.
    if (!key || !keyed || !sameChoice(keyed, request)) {
      key = crypto.randomUUID();
      keyed = request;
    }
    try {
      const run = await resumeRun(card.id, source.id, { key, mode: "handoff", ...request, permission: catalogPermission, ...(onSSH ? { targetId: source.remote.target } : {}) });
      next = () => onStarted(run);
      dialog.close();
    } catch (failure) {
      console.error(failure);
      if (failure.code === "card_busy" && failure.run) {
        busyRun = failure.run;
        jump.hidden = false;
      }
      // Another launch or resume holds the card; this attempt reserved nothing.
      if (failure.run?.state === "ended" || (failure.code !== "timeout" && failure.status < 500)) key = null;
      stay(RESUME_ERRORS[failure.code] ?? RESUME_ERRORS.launch_failed);
    }
  });

  const dialog = openDialog({ class: "launcher", "aria-labelledby": "launch-title launch-card" }, form);
  const guard = (event) => { if (saving) event.preventDefault(); };
  dialog.addEventListener("keydown", (event) => {
    if (event.key === "Escape" && (saving || event.repeat)) event.preventDefault();
  });
  dialog.addEventListener("cancel", guard);
  const refresh = () => { if (!saving) loadRows(true).then(paint); };
  window.addEventListener("focus", refresh);
  dialog.addEventListener("close", () => {
    window.removeEventListener("focus", refresh);
    (next ?? onDismissed)();
  });
  load();
}

import { liveRemote } from "./adapter.js";
import { ARROW, button, dismissOutside, el, icon } from "./dom.js";
import { holdBusy, switchActive } from "./platform.js";
import { completion, directoryCompletion } from "./remote-add-model.js";
import { createRemoteRuntimes, machineName } from "./remote-runtimes.js";
import { createRemoteTargets } from "./remote-targets.js";

const STEPS = {
  resolve: "Resolve SSH target",
  connect: "Connect over SSH",
  relay: "Check Linux and CPU",
  directory: "Check working directory",
  install: "Connect Lunar relay",
  save: "Register directory",
};
const STATUS = { pending: "Waiting", running: "Checking…", ok: "Passed", failed: "Failed", skipped: "Skipped" };
const CHECK = "M3.5 8.5l3 3 6-7";
const SERVER = "M3 2.5h10a1 1 0 0 1 1 1V6a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V3.5a1 1 0 0 1 1-1ZM3 9h10a1 1 0 0 1 1 1v2.5a1 1 0 0 1-1 1H3a1 1 0 0 1-1-1V10a1 1 0 0 1 1-1ZM4 4.75h1M4 11.25h1";
const TERMINAL = ["done", "failed", "cancelled", "expired"];
const composing = (event) => event.isComposing || event.keyCode === 229;

function field(id, label, placeholder, value, onAccept) {
  const ghost = el("span", { class: "remote-ghost", "aria-hidden": "true" });
  const input = el("input", { id, class: "text-field", placeholder, required: "", autocomplete: "off", autocapitalize: "off", spellcheck: "false" });
  input.value = value;
  const node = el("label", { for: id }, label, el("span", { class: "remote-input" }, ghost, input));
  let suggestion = "";
  function show(next = "") {
    suggestion = next;
    ghost.replaceChildren();
    if (next) ghost.append(el("span", {}, input.value), next.slice(input.value.length));
    ghost.scrollLeft = input.scrollLeft;
  }
  const atEnd = () => input.selectionStart === input.value.length && input.selectionEnd === input.value.length;
  input.addEventListener("scroll", () => { ghost.scrollLeft = input.scrollLeft; });
  input.addEventListener("blur", () => show());
  input.addEventListener("keydown", (event) => {
    if (composing(event) || event.key !== "Tab" || event.shiftKey || !suggestion || !atEnd()) return;
    event.preventDefault();
    input.value = suggestion;
    show();
    onAccept();
  });
  return { node, input, show, atEnd };
}

function checkMark() {
  return icon(CHECK, 10, 2.4, { "stroke-linecap": "round", "stroke-linejoin": "round" });
}

function connectionChecks(steps, arch, confirming) {
  return el("ol", { class: "remote-steps", "aria-label": "Connection checks" }, ...steps.map(({ id, status }) => {
    const needsApproval = confirming && id === "install" && status === "pending";
    if (needsApproval) status = "running";
    const mark = el("span", { class: "remote-check-mark", "data-status": status, role: "img", "aria-label": STATUS[status] ?? status });
    if (status === "ok") mark.append(checkMark());
    if (status === "failed") mark.textContent = "!";
    if (status === "skipped") mark.textContent = "–";
    const detail = needsApproval ? "needs your OK" : id === "relay" ? arch : "";
    return el("li", {}, mark, el("span", {}, STEPS[id] ?? id), el("span", { class: "remote-check-detail" }, detail));
  }));
}

function targetBox(view, destination, directory) {
  return el("div", { class: "remote-target-box" },
    el("span", { class: "remote-target-icon" }, icon(SERVER, 16, 1.4, { "stroke-linejoin": "round" })),
    el("div", {}, el("p", { class: "mono remote-machine" }, machineName(view, view?.destination ?? destination)),
      el("p", { class: "mono remote-target-directory" }, view?.target?.path ?? view?.directory ?? directory)));
}

// One controller per page. open() is shared by the launcher and Settings.
// A caller can receive the persisted target once for its own selection.
export function createRemoteAdd({ client = liveRemote, runtimes = createRemoteRuntimes({ client }), onSaved = () => {} } = {}) {
  const draft = { destination: "", directory: "" };
  let active = null;

  function open(returnTo = document.activeElement, machine = null, savedTarget = onSaved) {
    if (active || switchActive()) return;
    const release = holdBusy("Add remote target");
    const returnDialog = returnTo?.closest("dialog");
    const returnKey = returnTo?.dataset.focus;
    const lifetime = new AbortController();
    const ssh = field("remote-destination", "SSH target", "SSH alias or user@hostname", machine?.destination ?? draft.destination, acceptCompletion);
    const dir = field("remote-directory", "Working directory", "/path/to/project or ~/project", machine ? "" : draft.directory, acceptCompletion);
    if (machine) ssh.input.readOnly = true;
    const guide = el("div", { class: "remote-guide", hidden: "", tabindex: "-1" });
    const runtimeSlot = el("div");
    const live = el("p", { class: "visually-hidden", role: "status" });
    const test = el("button", { type: "submit", class: "primary" }, "Add");
    const allow = button("Allow and add", { class: "primary", hidden: "" }, confirm);
    const close = button("Cancel", { class: "remote-cancel" }, dismiss);
    const closeIcon = button("", { class: "close", "aria-label": "Close" }, dismiss);
    closeIcon.append(icon("M4.5 4.5l7 7m0-7-7 7", 12, 1.6, { "stroke-linecap": "round" }));
    const footerStatus = el("p", { class: "remote-footer-status", hidden: "" });
    const fields = el("div", { class: "remote-fields" }, ssh.node, dir.node);
    const boardSwitch = button("", { class: "switch", role: "switch", "aria-labelledby": "remote-board-label",
      "aria-describedby": "remote-board-help", "aria-checked": "true" }, () => {
      boardAllowed = !boardAllowed;
      boardSwitch.setAttribute("aria-checked", String(boardAllowed));
    });
    const body = el("div", { class: "dialog-body" }, fields, guide, runtimeSlot, live);
    const form = el("form", { class: "remote-add-form", novalidate: "" }, body,
      el("div", { class: "remote-actions" }, footerStatus, close, test, allow));
    const dialog = el("dialog", { class: "remote-add remote-add-target", "aria-labelledby": "remote-add-title" },
      el("div", { class: "dialog-strip" }, el("h2", { id: "remote-add-title" },
        machine ? "Add folder on this machine" : "Add remote target"), closeIcon), form);
    const targets = createRemoteTargets({ client, onChange: paint });
    let aliases = [];
    let pending = null;
    let attempt = null;
    let saved = false;
    let closing = false;
    let focusGuide = false;
    let announced = "";
    let ime = false;
    let rendered = "";
    let boardDeclined = false;
    let boardAllowed = true;
    let arch = "";
    let checksExpanded = false;
    const unsubscribe = runtimes.subscribe(paintRuntimes);

    function paintRuntimes() {
      if (!saved || closing) return;
      const view = attempt.state().view;
      const next = runtimes.panel({ id: view.machine, destination: view.destination, canonical: view.canonical });
      if (runtimeSlot.firstChild?.outerHTML === next.outerHTML) return;
      const focused = runtimeSlot.contains(document.activeElement) && document.activeElement.dataset.focus;
      runtimeSlot.replaceChildren(next);
      if (focused) (next.querySelector(`[data-focus="${CSS.escape(focused)}"]`) ??
        next.querySelector(`[data-focus="remote:${CSS.escape(view.machine)}:check"]`))?.focus({ preventScroll: true });
    }
    active = dialog;

    function abortSuggestion() {
      pending?.abort();
      pending = null;
      dir.show();
    }

    function alias() {
      ssh.show(document.activeElement === ssh.input && ssh.atEnd() && !ime
        ? completion(ssh.input.value, aliases) : "");
    }

    async function directory(typedAt) {
      abortSuggestion();
      const prefix = dir.input.value;
      const machine = targets.snapshot().machines.find((row) =>
        row.destination === ssh.input.value && row.connected && row.availability === "online");
      if (!prefix || !machine || !dir.atEnd() || ime) return;
      const remaining = 200 - (performance.now() - typedAt);
      if (remaining <= 0) return;
      const controller = new AbortController();
      pending = controller;
      const timer = setTimeout(() => controller.abort(), remaining);
      try {
        const names = await client.suggestDirectories(machine.id, prefix, { signal: controller.signal });
        if (pending === controller && !controller.signal.aborted && dir.atEnd()
          && document.activeElement === dir.input && dir.input.value === prefix) {
          const match = directoryCompletion(prefix, names, performance.now() - typedAt);
          if (match && performance.now() - typedAt < 200) dir.show(match);
        }
      } catch {
        // Completion is optional. Manual paths use the same validation as any suggestion.
      } finally {
        clearTimeout(timer);
        if (pending === controller) pending = null;
      }
    }

    function report(value) {
      if (announced !== value) live.textContent = announced = value;
    }

    function canTestAgain({ phase, error }) {
      return TERMINAL.includes(phase) || (phase === "lost" && error?.code === "setup_not_found");
    }

    function confirm() {
      const { phase, view, busy } = attempt.state();
      if (phase !== "confirm" || !view?.confirm || busy) return;
      const { relay, board } = view.confirm;
      boardDeclined = Boolean(relay && board && !boardAllowed);
      attempt.confirm(board && !boardDeclined ? { relay: Boolean(relay), board: true } : { relay: true });
    }

    function accessCard({ relay, board }) {
      const card = el("section", { class: "remote-access" });
      if (relay) card.append(el("h3", {}, "Lunar needs to run a small relay on this machine"),
        el("p", {}, "This allows relaying agent information (conversations, prompts) to and from Lunar."));
      if (board) {
        const label = el(relay ? "p" : "h3", { id: "remote-board-label" }, "Let agents use the board");
        const help = el("p", { id: "remote-board-help" }, "Agents can read, edit and delete any card in this profile.");
        if (relay) card.append(el("div", { class: "remote-board-choice" }, el("div", {}, label, help), boardSwitch));
        else card.append(label, help);
      }
      return card;
    }

    function paint() {
      if (!attempt) return;
      const state = attempt.state();
      const { view, phase, error, busy } = state;
      if (phase === "done" && view?.target && !saved) {
        saved = true;
        if (!machine) Object.assign(draft, { destination: "", directory: "" });
        savedTarget(view.target, view.destination);
        if (!closing) {
          paintRuntimes();
          runtimes.load().then(() => runtimes.check(view.machine));
        }
      }
      if (!dialog.open || closing) return;
      const key = JSON.stringify([view, phase, error, busy]);
      if (key === rendered) return;
      rendered = key;
      const focused = document.activeElement;
      const inGuide = guide.contains(focused);
      const editing = canTestAgain(state) && !saved;
      const confirming = phase === "confirm" && Boolean(view?.confirm);
      const checking = ["starting", "testing", "connecting"].includes(phase);
      const relayArch = view?.confirm?.relay?.arch;
      if (relayArch) arch = relayArch === "amd64" ? "x86_64" : relayArch;
      fields.hidden = !editing;
      test.hidden = !editing;
      test.textContent = "Try again";
      allow.hidden = !confirming;
      allow.disabled = Boolean(busy);
      boardSwitch.disabled = Boolean(busy);
      close.className = saved ? "primary" : "remote-cancel";
      close.textContent = saved ? "Done" : "Cancel";
      footerStatus.hidden = !checking && !busy;
      footerStatus.textContent = busy === "confirm" ? "Applying your choice…" : "Checking the machine…";
      guide.hidden = false;
      const problem = view?.problem ?? view?.steps?.find((step) => step.problem)?.problem ?? error;
      ssh.input.setAttribute("aria-invalid", String(problem?.code === "invalid_destination"));
      dir.input.setAttribute("aria-invalid", String(problem?.code === "invalid_directory" || problem?.remedy === "edit_directory"));
      const status = saved ? `Registered ${view.target.path}.`
        : phase === "lost" ? "Lunar couldn’t read the setup result."
        : phase === "expired" ? "This setup expired. Try again."
        : phase === "cancelled" ? "Setup cancelled."
        : busy === "confirm" ? "Applying your choice…"
        : confirming ? "Review access before saving."
        : phase === "connecting" ? "Connecting the Lunar relay…"
        : phase === "failed" ? "Remote target couldn’t be saved."
        : "Checking the machine…";
      const nodes = [];
      if (saved) {
        nodes.push(el("div", { class: "remote-added" },
          el("span", { class: "remote-check-mark", "data-status": "ok", "aria-hidden": "true" }, checkMark()),
          el("div", {}, el("h3", {}, "Remote target added"), el("p", {},
            boardDeclined ? "Saved " : "Agents can now work in ", el("span", { class: "mono" }, view.target.path),
            boardDeclined ? ". Grant board access before launching agents here." : ` on ${view.destination}`))));
      }
      if (!editing) nodes.push(targetBox(view, ssh.input.value, dir.input.value));
      const steps = view?.steps ?? (checking ? Object.keys(STEPS).map((id) =>
        ({ id, status: id === "resolve" ? "running" : "pending" })) : []);
      if (steps.length || saved) {
        const checks = connectionChecks(steps, arch, confirming);
        if (saved) {
          const passed = steps.filter(({ status }) => status === "ok").length;
          checks.id = "remote-connection-checks";
          checks.hidden = !checksExpanded;
          const summary = button("", { class: "remote-check-summary", "aria-expanded": String(checksExpanded),
            "aria-controls": checks.id }, () => {
            checksExpanded = !checksExpanded;
            checks.hidden = !checksExpanded;
            summary.setAttribute("aria-expanded", String(checksExpanded));
          });
          summary.append(icon(ARROW, 9, 1.8), `${passed} connection ${passed === 1 ? "check" : "checks"} passed`);
          nodes.push(el("div", {}, summary, checks));
        } else nodes.push(checks);
      }
      if (editing || phase === "lost") nodes.push(el("p", {}, status));
      if (problem) {
        nodes.push(el("p", { class: "notice" }, problem.message));
        if (problem.remedy === "edit_directory") nodes.push(el("p", {}, "Choose an existing directory before saving or launching."));
        if (problem.command) {
          const guidance = problem.code === "changed_host_key"
            ? "Verify the change with the machine administrator before connecting."
            : "In Terminal on this computer, verify the host key and complete any sign-in or MFA prompts. Then test again.";
          nodes.push(el("p", {}, guidance), el("code", { class: "remote-command" }, problem.command));
        }
      }
      if (confirming) nodes.push(accessCard(view.confirm));
      if (phase === "lost" && attempt.canResume()) nodes.push(button("Check setup status", {}, () => attempt.resume()));
      guide.replaceChildren(...nodes);
      if (phase === "starting" || editing || saved) body.scrollTop = 0;
      report(problem?.message ?? status);
      if (focused === boardSwitch && confirming && !busy) boardSwitch.focus({ preventScroll: true });
      else if (focusGuide || (inGuide && focused !== guide) || (focused === allow && (busy || !confirming))) {
        guide.focus({ preventScroll: true });
      }
      focusGuide = false;
    }

    function changed() {
      if (attempt && canTestAgain(attempt.state()) && !saved) {
        attempt = null;
        guide.hidden = true;
        test.textContent = "Add";
        for (const { input } of [ssh, dir]) input.removeAttribute("aria-invalid");
        report("");
      }
      if (!machine) {
        draft.destination = ssh.input.value;
        draft.directory = dir.input.value;
      }
    }

    function acceptCompletion() {
      changed();
      abortSuggestion();
    }

    ssh.input.addEventListener("input", (event) => {
      changed();
      abortSuggestion();
      if (!composing(event)) alias();
    });
    dir.input.addEventListener("input", (event) => {
      changed();
      if (!composing(event)) directory(event.timeStamp);
    });
    dir.input.addEventListener("blur", abortSuggestion);
    for (const field of [ssh, dir]) {
      field.input.addEventListener("compositionstart", () => {
        ime = true;
        field.show();
        abortSuggestion();
      });
      field.input.addEventListener("compositionend", (event) => {
        ime = false;
        changed();
        if (field === ssh) alias();
        else directory(event.timeStamp);
      });
      field.input.addEventListener("select", () => { if (!field.atEnd()) field.show(); });
    }
    form.addEventListener("submit", (event) => {
      event.preventDefault();
      if (ime || saved || attempt && !canTestAgain(attempt.state())) return;
      abortSuggestion();
      ssh.show();
      focusGuide = true;
      boardDeclined = false;
      boardAllowed = true;
      boardSwitch.setAttribute("aria-checked", "true");
      arch = "";
      checksExpanded = false;
      rendered = "";
      attempt = targets.add(ssh.input.value, dir.input.value);
      paint();
    });

    function dismiss() {
      if (!closing) dialog.close();
    }
    dialog.addEventListener("keydown", (event) => {
      if (event.key === "Escape" && (ime || composing(event))) event.preventDefault();
    });
    dialog.addEventListener("cancel", (event) => { if (ime) event.preventDefault(); });
    dialog.addEventListener("close", async () => {
      closing = true;
      unsubscribe();
      lifetime.abort();
      abortSuggestion();
      dialog.remove();
      const focus = returnTo?.isConnected ? returnTo : [...(returnDialog?.querySelectorAll("[data-focus]") ?? [])]
        .find((node) => node.dataset.focus === returnKey);
      focus?.focus({ preventScroll: true });
      try {
        await attempt?.cancel();
      } finally {
        targets.dispose();
        active = null;
        release();
      }
    });
    dismissOutside(dialog);
    document.body.append(dialog);
    dialog.showModal();
    (machine ? dir : ssh).input.focus();
    targets.load();
    if (machine) return;
    client.aliases({ signal: lifetime.signal }).then((values) => {
      if (!lifetime.signal.aborted) {
        aliases = values ?? [];
        alias();
      }
    }).catch(() => {});
  }

  return { open };
}

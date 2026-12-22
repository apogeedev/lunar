import { liveRemote } from "./adapter.js";
import { button, dismissOutside, el } from "./dom.js";
import { holdBusy, switchActive } from "./platform.js";
import { completion, directoryCompletion } from "./remote-add-model.js";
import { createRemoteRuntimes, machineName } from "./remote-runtimes.js";
import { createRemoteTargets } from "./remote-targets.js";

const STEPS = {
  resolve: "Resolve SSH target",
  connect: "Connect over SSH",
  relay: "Check Linux and CPU compatibility",
  directory: "Check working directory",
  install: "Connect Lunar relay",
  save: "Register directory",
};
const STATUS = { pending: "Waiting", running: "Checking…", ok: "Passed", failed: "Failed", skipped: "Skipped" };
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
    const test = el("button", { type: "submit", class: "primary" }, "Test connection");
    const close = button("Cancel", {}, dismiss);
    const form = el("form", { class: "dialog-body", novalidate: "" }, ssh.node, dir.node, guide, runtimeSlot, live,
      el("div", { class: "remote-actions" }, close, test));
    const dialog = el("dialog", { class: "remote-add", "aria-labelledby": "remote-add-title" },
      el("div", { class: "dialog-strip" }, el("h2", { id: "remote-add-title" }, machine ? "Add folder on this machine" : "Add remote target")), form);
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

    function confirmButtons(asked) {
      const actions = [];
      if (asked.board) {
        actions.push(button("Grant full board access and save", { class: "primary" }, () => {
          boardDeclined = false;
          attempt.confirm({ relay: Boolean(asked.relay), board: true });
        }));
      }
      if (asked.relay) {
        actions.push(button(asked.board ? "Allow relay and save without board access" : "Allow relay and save",
          asked.board ? {} : { class: "primary" }, () => {
            boardDeclined = asked.board === true;
            attempt.confirm({ relay: true });
          }));
      }
      return actions;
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
      dir.input.readOnly = !editing;
      ssh.input.readOnly = Boolean(machine) || !editing;
      test.hidden = saved;
      test.disabled = !editing;
      test.textContent = editing ? "Test again" : "Test connection";
      close.textContent = saved ? "Done" : "Cancel";
      guide.hidden = false;
      const problem = view?.problem ?? view?.steps?.find((step) => step.problem)?.problem ?? error;
      ssh.input.setAttribute("aria-invalid", String(problem?.code === "invalid_destination"));
      dir.input.setAttribute("aria-invalid", String(problem?.code === "invalid_directory" || problem?.remedy === "edit_directory"));
      const status = saved ? `Registered ${view.target.path}.`
        : phase === "lost" ? "Lunar couldn’t read the setup result."
        : phase === "expired" ? "This setup expired. Test again."
        : phase === "cancelled" ? "Setup cancelled."
        : phase === "confirm" && !busy ? "Review access before saving."
        : busy ? "Applying your choice…"
        : phase === "connecting" ? "Connecting the Lunar relay…"
        : phase === "failed" ? "Remote target couldn’t be saved."
        : "Testing the connection…";
      const name = machineName(view, ssh.input.value);
      const nodes = [el("p", { class: "mono remote-machine" }, name), el("p", {}, status)];
      if (view?.steps?.length) {
        nodes.push(el("ol", { class: "remote-steps", "aria-label": "Connection checks" }, ...view.steps.map((step) =>
          el("li", {}, STEPS[step.id] ?? step.id, el("span", {}, STATUS[step.status] ?? step.status)))));
      }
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
      if (phase === "confirm" && view.confirm) {
        const { relay, board } = view.confirm;
        if (relay) nodes.push(el("p", {}, `Allow Lunar to install, start and upgrade its ${relay.arch} relay on this machine for this profile.`));
        if (board) nodes.push(el("p", { class: "remote-warning" }, el("strong", {}, "Full delegated bdd access."),
          " Agents and other programs running under this account can read and change any card in this profile, including deleting cards."));
        if (!busy) nodes.push(el("div", { class: "remote-actions" }, ...confirmButtons(view.confirm)));
      }
      if (phase === "lost" && attempt.canResume()) nodes.push(button("Check setup status", {}, () => attempt.resume()));
      if (saved && boardDeclined) nodes.push(el("p", {}, "Grant board access before launching agents here."));
      guide.replaceChildren(...nodes);
      report(problem?.message ?? status);
      if (focusGuide || inGuide && focused !== guide) guide.focus({ preventScroll: true });
      focusGuide = false;
    }

    function changed() {
      if (attempt && canTestAgain(attempt.state()) && !saved) {
        attempt = null;
        guide.hidden = true;
        test.textContent = "Test connection";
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

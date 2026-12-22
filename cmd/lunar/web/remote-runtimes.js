import { liveRemote, pageSignal } from "./adapter.js";
import { button, el } from "./dom.js";
import { host, profile, switchActive } from "./platform.js";
import { describeError, describeReadiness } from "./remote-model.js";
import { createAttempt, createRemoteTargets } from "./remote-targets.js";

const TITLES = { install: "Install", update: "Update", sign_in: "Sign in", check: "Check again" };
const ACTIVE = ["starting", "confirm", "running", "cancelling", "lost"];
const STATUS = {
  starting: "Preparing…", running: "Working on the machine…", cancelling: "Cancelling…",
  failed: "Couldn’t finish.", cancelled: "Cancelled.", expired: "Confirmation expired. Start again.",
  lost: "Lunar couldn’t read the result.", current: "Already up to date.",
  unverified: "The result needs a fresh check.", manual: "Continue in a terminal.",
};

export function machineName(view, destination = view?.destination) {
  const { user, host, port } = view?.canonical ?? {};
  if (!host) return destination;
  const address = !port || port === 22 ? host : `${host.includes(":") ? `[${host}]` : host}:${port}`;
  return `${destination} → ${user}@${address}`;
}

function commands(lines) {
  return lines.filter(Boolean).map((line) => el("code", { class: "remote-command" }, line));
}

function terminalSteps(terminal) {
  return [
    el("p", {}, "Connect from a terminal on this computer."), ...commands([terminal.connect]),
    el("p", {}, "Then run the following on the machine."), ...commands(terminal.commands ?? [terminal.run]),
  ];
}

function changeDetails(plan) {
  const info = [
    ["Package", plan.package], ["Method", plan.method],
    ["Scope", { user: "Remote account", system: "System-wide" }[plan.scope]],
    ["Source", plan.source], ["npm prefix", plan.prefix], ["Target version", plan.target],
    ["Remote system", [plan.system?.name, plan.system?.host, plan.system?.user].filter(Boolean).join(" · ")],
  ];
  return [
    el("dl", { class: "remote-plan" }, ...info.filter(([, value]) => value)
      .flatMap(([label, value]) => [el("dt", {}, label), el("dd", {}, value)])),
    ...(plan.packages?.length ? [
      el("p", {}, "Packages that would change"),
      el("ul", {}, ...plan.packages.map((pkg) => el("li", {},
        `${pkg.name} (${pkg.arch}) · ${pkg.before ? `${pkg.before} → ` : ""}${pkg.version}`))),
    ] : []),
  ];
}

// A page has one readiness entry and at most one visible action per machine.
// The two entry points render from this same store, including after an action
// that keeps running while its dialog is closed.
export function createRemoteRuntimes({ client = liveRemote, signal = pageSignal, platform = host } = {}) {
  const listeners = new Set();
  const operations = new Map();
  const needsCheck = new Set();
  const refreshing = new Set();
  const notify = () => { for (const listener of listeners) listener(); };
  const targets = createRemoteTargets({ client, profile, onChange: notify });
  const machine = (id) => targets.snapshot().machines.find((entry) => entry.id === id);
  let active = null;

  signal.addEventListener("abort", () => {
    targets.dispose();
    for (const op of operations.values()) op.attempt?.stop();
    operations.clear();
    active?.dialog.close();
    notify();
  }, { once: true });

  async function check(id) {
    const result = await targets.check(id);
    if (result.status === "done" && machine(id)?.readiness.current && !machine(id)?.readiness.problem) {
      needsCheck.delete(id);
      notify();
    }
    return result;
  }

  async function refresh(id) {
    if (refreshing.has(id)) return;
    refreshing.add(id);
    try {
      const result = await targets.refresh(id, { watch: false });
      if (result.status === "done" && machine(id)?.availability === "online") await check(id);
    } finally {
      refreshing.delete(id);
      notify();
    }
  }

  function panel(entry, { showCheck = true } = {}) {
    const { id } = entry;
    const blank = describeReadiness(id, null);
    const { readiness = blank } = machine(id) ?? {};
    const rows = [blank.tools[0], ...blank.runtimes].map((base) =>
      [...readiness.tools, ...readiness.runtimes].find((row) => row.id === base.id) ?? base);
    const op = operations.get(id);
    const checking = readiness.checking;
    const canChange = readiness.current && !checking && !readiness.problem && !needsCheck.has(id) && !op;
    const action = (kind, row) => button(TITLES[kind], {
      "aria-label": `${TITLES[kind]} ${row.name}`, "data-focus": `remote:${id}:${row.id}:${kind}`,
      "data-focus-fallback": `settings-remote-${id}`,
    }, (event) => open(entry, { ...row, kind }, event.currentTarget));
    return el("div", { class: "remote-readiness" },
      el("h3", {}, "tmux and runtimes"),
      el("p", { role: "status" }, checking ? "Checking the remote environment…"
        : needsCheck.has(id) ? "Check the machine to verify the last change."
        : readiness.problem?.message ?? (readiness.state === "known" && !readiness.current
          ? (showCheck ? "Last known results. Check again for current readiness." : "Last known results. Refresh the machine for current readiness.") : "")),
      ...commands([readiness.problem?.command]),
      el("ul", {}, ...rows.map((row) => {
        const actions = [];
        const guidance = [];
        if (canChange) {
          const kind = row.action?.kind;
          if (["install", "update", "sign_in"].includes(kind)) actions.push(action(kind, row));
          if (row.version && ["ready", "signed_out"].includes(row.state)) actions.push(action("update", row));
          if (row.reason === "interpreter_missing" || row.reason === "environment" || row.state === "missing") {
            guidance.push(el("p", {}, "If it is already installed, check the executable and its interpreter on the remote account’s PATH, then check again."),
              ...commands([`ssh ${entry.destination}`]));
          }
        }
        return el("li", { "data-id": row.id },
          el("div", { class: "runtime-line" }, el("strong", {}, row.name),
            el("span", { class: "mono runtime-version" }, row.version || "—"),
            el("span", { class: "runtime-status" }, needsCheck.has(id) && row.state === "ready" ? "Last known ready" : row.status),
            ...actions),
          ...(row.message ? [el("p", {}, row.message)] : []),
          ...guidance);
      })),
      el("div", { class: "remote-actions" },
        ...(op ? [button(`View ${op.row.name} setup`, { "data-focus": `remote:${id}:operation` },
          (event) => show(op, event.currentTarget))] : []),
        ...(showCheck ? [button("Check readiness again", { "data-focus": `remote:${id}:check`, ...(checking ? { "aria-disabled": "true" } : {}) },
          () => { if (!checking) check(id); })] : [])));
  }

  function open(entry, row, trigger) {
    const { id } = entry;
    if (switchActive() || signal.aborted || active || operations.has(id) || !machine(id)?.readiness.current) return;
    const op = { id, entry, row, signIn: row.kind === "sign_in", opened: new Set(), answered: new Set() };
    operations.set(id, op);
    show(op, trigger);
    notify();
    if (op.signIn) {
      op.loading = true;
      render(op);
      client.signInMethods(id, row.id, { signal: op.lifetime.signal }).then((methods) => {
        if (methods.machine === id && methods.runtime === row.id) op.methods = methods;
        else op.error = describeError({ code: "machine_changed" });
      }).catch((error) => { op.error = describeError(error, entry.destination); }).finally(() => {
        op.loading = false;
        render(op);
      });
    } else start(op);
  }

  function start(op, method) {
    if (signal.aborted || active?.op !== op || op.attempt && ACTIVE.includes(op.attempt.state().phase)) return;
    const { id, row, signIn } = op;
    let nonce;
    op.error = null;
    op.notice = "";
    op.opened.clear();
    op.answered.clear();
    op.attempt = createAttempt({
      start: async () => {
        const view = signIn ? await client.startSignIn(id, row.id, method) : await client.planChange(id, row.id);
        if (view.machine !== id || (signIn ? view.runtime : view.plan?.tool) !== row.id) throw new Error("Unexpected machine or tool");
        nonce = view.nonce;
        return view;
      },
      read: signIn ? client.signIn : client.change,
      confirm: signIn ? (flow) => client.confirmSignIn(flow, nonce)
        : (change, token) => client.confirmChange(change, { token }),
      cancel: signIn ? (flow) => client.cancelSignIn(flow, nonce) : client.cancelChange,
      working: ["running"], every: signIn ? 1000 : 2000,
      explain: (error) => describeError(error, op.entry.destination),
      onChange: () => render(op),
      onEnd: (view) => {
        if (signal.aborted) return;
        if (!signIn && (op.attempt.state().phase === "lost" || ["change_unknown", "change_unverified"].includes(view?.problem?.code))) needsCheck.add(id);
        if (view) targets.reread(id);
        notify();
      },
    });
    op.sendAnswer = (flow, question, value) => client.answerSignIn(flow, nonce, question, value);
    op.openNative = (flow) => client.openSignIn(flow, nonce);
    render(op);
    op.attempt.begin();
  }

  function remove(op) {
    if (operations.get(op.id) === op) operations.delete(op.id);
    op.attempt?.stop();
    notify();
  }

  function show(op, trigger) {
    if (active || switchActive() || signal.aborted) return;
    const parent = trigger.closest("dialog");
    const key = trigger.dataset.focus;
    const content = el("div", { class: "dialog-body remote-setup-body" });
    const title = el("h2", { id: "remote-setup-title", tabindex: "-1" }, `${TITLES[op.row.kind]} ${op.row.name}`);
    const dialog = el("dialog", { class: "remote-add remote-setup", "aria-labelledby": title.id },
      el("div", { class: "dialog-strip" }, title), content);
    op.lifetime = new AbortController();
    active = { op, dialog, content, title, rendered: "" };
    dialog.addEventListener("close", async () => {
      active = null;
      op.lifetime.abort();
      content.replaceChildren(); // drop any codes and inputs immediately
      dialog.remove();
      function restoreFocus() {
        const fallback = parent?.querySelector(`[data-focus="remote:${CSS.escape(op.id)}:check"]`);
        (parent?.querySelector(`[data-focus="${CSS.escape(key)}"]`) ?? fallback)?.focus({ preventScroll: true });
      }
      restoreFocus();
      const { phase, busy } = op.attempt?.state() ?? {};
      if (!op.signIn && (phase === "running" || phase === "lost" && op.attempt.canResume() || busy === "confirm")) return;
      if (op.signIn || phase === "starting" || phase === "confirm") await op.attempt?.cancel();
      const after = op.attempt?.state();
      if (op.signIn && !signal.aborted && (["confirm", "running"].includes(after?.phase) || op.attempt?.canResume())) return;
      const focused = document.activeElement;
      remove(op);
      if (!focused?.isConnected || focused?.dataset.focus === `remote:${op.id}:check`) restoreFocus();
    });
    dialog.addEventListener("keydown", (event) => {
      if (event.key === "Escape" && (event.isComposing || event.keyCode === 229)) event.preventDefault();
    });
    document.body.append(dialog);
    dialog.showModal();
    render(op);
    title.focus();
  }

  function browserPage(op, view, url) {
    const openError = () => {
      if (active?.op !== op || op.attempt.state().phase !== "running") return;
      op.notice = "The browser couldn’t open that page. Try opening it again.";
      render(op);
    };
    const native = () => op.openNative(view.id).catch(openError);
    if (!op.opened.has(url)) {
      op.opened.add(url);
      if (platform === "mac") native();
      else {
        try { window.open(url, "_blank", "noopener,noreferrer"); } catch { /* The provider link remains available. */ }
      }
    }
    return platform === "mac" ? button("Open provider page", { "data-focus": "provider" }, native)
      : el("a", { class: "button-link", "data-focus": "provider", href: url, target: "_blank", rel: "noopener noreferrer" }, "Open provider page");
  }

  function signInStep(op, view) {
    const event = view.event ?? {};
    const question = event.question ?? "";
    const key = question || JSON.stringify(event);
    const waiting = op.answered.has(key);
    const box = el("div", { class: "login-step" });
    if (event.detail) box.append(el("p", {}, event.detail));
    if (/^https:\/\//.test(event.url ?? "")) box.append(browserPage(op, view, event.url));
    if (event.code) box.append(el("p", {}, "Enter this code on the provider page ", el("code", {}, event.code)));
    async function answer(value) {
      if (active?.op !== op || !value.trim() || op.answered.has(key)) return;
      op.answered.add(key);
      op.notice = "";
      render(op);
      try {
        await op.sendAnswer(view.id, question, value);
      } catch {
        if (active?.op !== op || op.attempt.state().view?.event?.question !== event.question) return;
        op.answered.delete(key);
        op.notice = "Couldn’t send your answer. Try again.";
        render(op);
      }
    }
    if (waiting) box.append(el("p", { role: "status" }, "Waiting for the next sign-in step…"));
    else if (event.kind === "input") {
      const input = el("input", { id: "remote-signin-value", class: "login-input text-field", "data-focus": "answer",
        type: event.masked ? "password" : "text", autocomplete: "off", spellcheck: "false" });
      const send = () => {
        const value = input.value;
        input.value = "";
        answer(value);
      };
      input.addEventListener("keydown", (e) => {
        if (e.key === "Enter" && !e.isComposing && e.keyCode !== 229) { e.preventDefault(); send(); }
      });
      box.append(el("label", { for: input.id }, event.label || "Enter the requested value"), input,
        button("Submit", { class: "primary", "data-focus": "submit" }, send));
    } else if (event.kind === "choice") {
      box.append(el("p", {}, event.label || "Choose how to continue"),
        el("div", { class: "actions" }, ...(event.choices ?? []).map((choice) =>
          button(choice.label, { "data-focus": `choice:${choice.action}` }, () => answer(choice.action)))));
    }
    return box;
  }

  function render(op) {
    if (active?.op !== op || !active.dialog.open || signal.aborted) return;
    const { content, dialog, title } = active;
    const { phase, view, error, busy } = op.attempt?.state() ?? {};
    const signature = JSON.stringify([phase, view, error, busy, op.methods, op.loading, op.error, op.notice, [...op.answered]]);
    if (active.rendered === signature) return;
    active.rendered = signature;
    const focus = content.contains(document.activeElement) && document.activeElement.dataset.focus;
    const identity = view ?? op.methods ?? op.entry;
    const nodes = [el("p", { class: "mono remote-machine" }, machineName(identity, op.entry.destination))];
    const actions = [];
    const problem = error ?? view?.problem ?? op.error;
    if (problem) nodes.push(el("p", { role: "status", class: "notice" }, problem.message), ...commands([problem.command]));
    if (op.notice) nodes.push(el("p", { role: "status", class: "notice" }, op.notice));
    if (busy) nodes.push(el("p", { role: "status" }, busy === "cancel" ? "Cancelling…" : "Sending confirmation…"));
    else if (phase === "done") nodes.push(el("p", { role: "status" }, op.signIn ? "Signed in on the machine."
      : view?.result?.outcome === "current" ? STATUS.current : "Tool change verified on the machine."));
    else if (STATUS[phase]) nodes.push(el("p", { role: "status" }, STATUS[phase]));
    if (op.loading) nodes.push(el("p", { role: "status" }, "Loading sign-in methods…"));
    if (view?.disclosure || op.methods?.disclosure) nodes.push(el("p", {}, view?.disclosure ?? op.methods.disclosure));

    if (op.signIn && (!phase || !ACTIVE.includes(phase) && phase !== "done")) {
      const methods = view?.event?.choices?.length ? view.event.choices : op.methods?.methods ?? [];
      if (methods.length) nodes.push(el("div", { class: "actions" }, ...methods.map((method) =>
        button(method.label, { "data-focus": `method:${method.action}` }, () => start(op, method.action)))));
    }
    if (phase === "confirm") {
      if (!op.signIn && view.plan) nodes.push(...changeDetails(view.plan));
      const label = op.signIn ? "Confirm sign-in" : `Confirm ${view.plan.action === "install" ? "installation" : "update"}`;
      actions.push(button(label, { class: "primary", "data-focus": "confirm", ...(busy ? { disabled: "" } : {}) },
        () => { if (!switchActive() && !signal.aborted) op.attempt.confirm(); }));
    }
    if (phase === "running" && op.signIn && !busy) nodes.push(signInStep(op, view));
    if (phase === "failed" && view?.event?.detail) nodes.push(el("p", { role: "status" }, view.event.detail));
    if (view?.terminal) nodes.push(...terminalSteps(view.terminal));
    if (view?.guidance) nodes.push(el("p", {}, view.guidance));
    if (view?.plan?.commands?.length && (phase === "manual" || phase === "failed" && view.problem?.remedy === "fix_machine")) {
      nodes.push(...terminalSteps({ connect: `ssh ${identity.destination}`, commands: view.plan.commands }));
    }
    if (phase === "lost" && op.attempt.canResume()) {
      actions.push(button("Check action status", { "data-focus": "resume" }, () => op.attempt.resume()));
    }
    if (["manual", "failed", "unverified"].includes(phase) || phase === "lost" && !op.attempt.canResume()) {
      actions.push(button("Check readiness again", { "data-focus": "recheck" }, () => {
        dialog.close();
        check(op.id);
      }));
    }
    const cancellable = ["starting", "confirm", "running", "lost"].includes(phase) && (op.signIn || phase === "confirm" && !busy);
    actions.push(button(cancellable ? "Cancel" : "Close", { "data-focus": "close" }, () => dialog.close()));
    content.replaceChildren(...nodes, el("div", { class: "remote-actions" }, ...actions));
    if (focus) {
      (content.querySelector(`[data-focus="${CSS.escape(focus)}"]:not(:disabled)`) ??
        content.querySelector("[data-focus='answer'], [data-focus^='choice:'], [data-focus='confirm']:not(:disabled)") ??
        title).focus({ preventScroll: true });
    }
  }

  return {
    panel, check, load: targets.load, read: (id) => targets.read(id, { watch: false }), refresh, refreshing: (id) => refreshing.has(id), snapshot: targets.snapshot,
    subscribe(listener) { listeners.add(listener); return () => listeners.delete(listener); },
  };
}

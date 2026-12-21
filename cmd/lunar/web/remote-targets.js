// The state of the SSH machines of one profile, for the launcher, the Add dialog
// and Settings. No DOM, so it is unit tested in node. docs/SSH_PAGE_CLIENT.md
// describes the interface, and remote-model.js the views.
//
// Answers are kept by machine ID and are dropped if a later request, a removal
// or dispose() has overtaken them, so a slow one never shows as another
// target's, and never as another profile's: a store is for one profile.
import { describeError, describeMachine, describeProblem, describeReadiness, launchBlock, normalizeTarget } from "./remote-model.js";

const sleep = (ms) => new Promise((resolve) => setTimeout(resolve, ms));
const DONE = Object.freeze({ status: "done" });
const CANCELLED = Object.freeze({ status: "cancelled" });
const failed = (error) => ({ status: "failed", error });
const aborted = (signal) => new Promise((resolve) => {
  if (signal.aborted) resolve();
  else signal.addEventListener("abort", () => resolve(), { once: true });
});

// `client` is liveRemote of adapter.js, and `profile` the ID of the board shown.
// `actions` are the handlers of extensions by kind, as register() takes them.
// `onChange` runs after every change; read snapshot() then.
export function createRemoteTargets({ client, profile = null, onChange = () => {}, actions = {}, wait = sleep }) {
  const entries = new Map(); // machine ID -> entry, in the order of the list
  const removed = new Map(); // machine ID -> when this page removed it
  const handlers = new Map(Object.entries(actions));
  const attempts = new Set();
  let clock = 0; // orders requests and answers
  let listed = false;
  let listError = null;
  let loading = null; // the newest read of the list
  let selection = null;
  let selections = 0;
  let setup = null; // the one attempt to add or authorize a machine
  let gone = false;

  const changed = () => { if (!gone) onChange(); };
  const newEntry = (machine) => ({
    machine, settled: 0, // when an answer about this machine alone was taken
    view: null, viewed: 0, // the answer of /runtimes, and when it was taken
    outdated: 0, // when the machine may last have changed: see outdate()
    ops: new Map(), errors: {}, // by kind of operation
    following: new Set(), // operations that are over but for their follow-up
    checkFailed: 0, // when the last check of this page failed
  });

  // The error to show. A page whose board is no longer shown has no more state.
  function explain(error, id) {
    if (error?.code === "stale_profile") dispose();
    else if (error?.name !== "AbortError") console.error(`SSH machine: ${error?.code ?? error?.name ?? "error"}`);
    return describeError(error, entries.get(id)?.machine.destination);
  }

  // Reads the list, which contacts no machine. The newest read wins, and an
  // older one resolves with it. A failed read leaves what is shown.
  function load() {
    if (gone) return Promise.resolve(CANCELLED);
    loading?.controller.abort();
    const mine = { controller: new AbortController(), began: ++clock };
    loading = mine;
    mine.promise = (async () => {
      let machines;
      try {
        machines = await client.machines({ signal: mine.controller.signal });
      } catch (error) {
        if (gone) return CANCELLED;
        if (loading !== mine) return loading?.promise ?? CANCELLED;
        loading = null;
        listError = explain(error);
        changed();
        return listError ? failed(listError) : CANCELLED;
      }
      if (gone) return CANCELLED;
      if (loading !== mine) return loading?.promise ?? DONE;
      loading = null;
      listed = true;
      listError = null;
      take(machines, mine.began);
      changed();
      const at = selection?.kind === "remote" && entries.get(selection.machine);
      if (at && !at.view) read(selection.machine);
      return DONE;
    })();
    changed();
    return mine.promise;
  }

  function take(machines, began) {
    const before = new Map(entries);
    entries.clear();
    for (const machine of machines) {
      if (removed.get(machine.id) > began) continue; // read before it was removed
      const entry = before.get(machine.id) ?? newEntry(machine);
      // An answer of the machine's own that came meanwhile is newer.
      if (entry.settled < began) entry.machine = machine;
      entries.set(machine.id, entry);
      before.delete(machine.id);
    }
    for (const entry of before.values()) abort(entry);
  }

  function abort(entry) {
    dropRefresh(entry);
    for (const op of entry.ops.values()) op.controller.abort();
    entry.ops.clear();
    for (const op of entry.following) op.controller.abort();
    unwatch(entry);
  }

  // A check that goes on at the server is no longer followed here, so that it
  // must not show as one that will still be answered.
  function unwatch(entry) {
    if (entry.view?.checking) entry.view = { ...entry.view, checking: false };
  }

  // Something may have changed on the machine. What is known is no longer current,
  // nor is any answer to a request that began before now.
  function outdate(entry) {
    entry.outdated = ++clock;
    if (entry.view) entry.view = { ...entry.view, current: false };
  }
  // Nor is any answer that comes during a refresh, which reads again at its end.
  const asOf = (entry, view, began) => (began > entry.outdated && !entry.ops.has("refresh") ? view : { ...view, current: false });

  // The server may have begun a refresh that is given up here.
  function dropRefresh(entry) {
    const op = entry.ops.get("refresh");
    if (!op) return;
    op.controller.abort();
    entry.ops.delete("refresh");
    outdate(entry);
  }

  // One request about a machine. A second of its kind joins it, unless `again`:
  // then the first is given up, and its callers get the result of the second.
  // `apply` runs only if nothing has overtaken the request. `after` runs once for
  // all who joined, unless it was cancelled, and they wait for it. They stop
  // waiting if it is cancelled then: what was done or found stays, and a failure
  // is still told. With `hold`, others can join until the follow-up is over too.
  function operate(id, kind, send, apply, { again = false, after, hold = false } = {}) {
    const entry = entries.get(id);
    if (gone) return Promise.resolve(CANCELLED);
    if (!entry) return Promise.resolve(failed(describeError({ code: "machine_not_found" })));
    const held = entry.ops.get(kind);
    if (held && !again) return held.promise;
    held?.controller.abort();
    const op = { controller: new AbortController(), began: ++clock, next: null };
    if (held) held.next = op;
    const lost = () => gone || entries.get(id) !== entry || entry.ops.get(kind) !== op;
    const overtaken = () => op.next?.promise ?? CANCELLED;
    const finish = async (result) => {
      if (!hold) entry.ops.delete(kind);
      entry.following.add(op);
      const { signal } = op.controller;
      const rest = after?.(entry, result, op.began); // first, as it can outdate what is shown
      changed();
      if (rest) await Promise.race([rest, aborted(signal)]);
      entry.following.delete(op);
      if (entry.ops.get(kind) === op) entry.ops.delete(kind);
      return signal.aborted && result === DONE ? CANCELLED : result;
    };
    entry.ops.set(kind, op);
    delete entry.errors[kind];
    op.promise = (async () => {
      let value;
      try {
        value = await send(op.controller.signal);
      } catch (error) {
        if (lost()) return overtaken();
        const words = explain(error, id);
        if (words) entry.errors[kind] = words;
        if (kind === "check") {
          entry.checkFailed = ++clock;
          unwatch(entry);
        }
        if (words) return finish(failed(words));
        entry.ops.delete(kind);
        changed();
        return CANCELLED;
      }
      if (lost()) return overtaken();
      apply(entry, value, op.began);
      return finish(DONE);
    })();
    changed();
    return op.promise;
  }

  // What is known of the machine's runtimes. Contacts nothing, except that it
  // joins a check already at work there when watch is enabled.
  async function read(id, { watch = true, ...options } = {}) {
    const result = await operate(id, "read", (signal) => client.runtimes(id, { signal }), (entry, view, began) => {
      if (entry.viewed > began) return; // a check answered meanwhile
      entry.view = asOf(entry, view, began);
      entry.viewed = ++clock;
      // The server knows of later checks, such as the one after a change.
      if (entry.checkFailed < began) delete entry.errors.check;
    }, options);
    if (watch && result === DONE && entries.get(id)?.view?.checking) check(id);
    return result;
  }

  // Asks the machine for its tools and runtimes, connecting if needed. All its
  // directories share the check.
  function check(id, { again = false } = {}) {
    return operate(id, "check", (signal) => client.checkRuntimes(id, { signal }), (entry, view, began) => {
      entry.view = asOf(entry, view, began);
      entry.viewed = ++clock;
      delete entry.errors.read;
      unwatch(entry);
    }, {
      again,
      after: (entry, result, began) => Promise.all([
        load(), // the check may have connected, or failed to
        // Only the server knows whether an answer that was overtaken still counts.
        // A refresh at work reads that itself.
        result === DONE && began < entry.outdated && !entry.ops.has("refresh") && read(id, { again: true }),
      ]),
    });
  }

  // Asks whether the machine can be reached. What was found before is no longer
  // current from some moment in it, whether or not it succeeds, so that only a
  // read that begins after it tells.
  function refresh(id, { watch = true } = {}) {
    const entry = entries.get(id);
    if (entry && !entry.ops.has("refresh")) outdate(entry);
    return operate(id, "refresh", (signal) => client.refresh(id, { signal }), (entry, machine) => {
      entry.machine = machine;
      entry.settled = ++clock;
    }, { after: (entry) => reread(id, entry, watch) });
  }
  function reread(id, entry, watch = true) {
    outdate(entry);
    return read(id, { again: true, watch });
  }
  const rereadMachine = (id) => entries.has(id) && reread(id, entries.get(id));

  // Gives up waiting for the machine, also in the reads and the check that follow
  // an operation. The machine may still finish, or have finished, what it was asked.
  function cancel(id) {
    const entry = entries.get(id);
    if (!entry) return;
    abort(entry);
    changed();
  }

  // Chooses where to launch, or null for nowhere. Contacts nothing. Resolves to
  // "cancelled" if another choice was made meanwhile.
  async function select(target) {
    if (gone) return CANCELLED;
    const mine = ++selections;
    const before = selection;
    selection = normalizeTarget(target);
    if (before?.kind === "remote" && before.machine !== selection?.machine) {
      const op = entries.get(before.machine)?.ops;
      op?.get("read")?.controller.abort();
      op?.delete("read");
    }
    changed();
    const remote = selection?.kind === "remote" && entries.has(selection.machine);
    const result = remote ? await read(selection.machine) : DONE;
    return !gone && mine === selections ? result : CANCELLED;
  }

  // A change that is sent once and never given up, as its outcome would then be
  // unknown. It overtakes a refresh, whose answer may be of before.
  async function mutate(id, send, apply) {
    const entry = entries.get(id);
    if (gone) return CANCELLED;
    if (!entry) return failed(describeError({ code: "machine_not_found" }));
    dropRefresh(entry);
    try {
      const value = await send();
      if (gone) return CANCELLED;
      dropRefresh(entry);
      apply(entry, value);
      changed();
      return DONE;
    } catch (error) {
      if (gone) return CANCELLED;
      const words = explain(error, id);
      if (!gone) await load();
      return failed(words);
    }
  }
  const revokeTrust = (id) => mutate(id, () => client.revokeTrust(id), (entry, machine) => {
    entry.machine = machine;
    entry.settled = ++clock;
  });
  // The selection stays, and cannot be launched on: nothing is chosen instead.
  const remove = (id) => mutate(id, () => client.remove(id), (entry) => {
    abort(entry);
    entries.delete(id);
    removed.set(id, ++clock);
  });

  function begin(options) {
    const attempt = createAttempt({
      ...options, wait, onChange: changed,
      explain: (error, view) => explain(error, view?.machine),
      onEnd: (view) => { attempts.delete(attempt); options.onEnd?.(view); },
    });
    attempts.add(attempt);
    if (gone) attempt.stop(); // sends nothing for a board no longer shown
    attempt.begin();
    return attempt;
  }

  // Adds a directory, or asks for the consent a machine lacks. A new one cancels
  // the last. The list is read again however it ends, as a machine is saved
  // before its directory is.
  function beginSetup(start) {
    setup?.cancel();
    setup = begin({
      start, read: client.setup, cancel: client.cancelSetup,
      confirm: (id, token, answer) => client.confirmSetup(id, { token, relay: answer?.relay === true, board: answer?.board === true }),
      working: ["testing", "connecting"], every: 300, onEnd: () => { load(); },
    });
    return setup;
  }
  const add = (destination, directory) => beginSetup(() => client.startSetup({ destination, directory }));
  const authorize = (id) => beginSetup(() => client.authorize(id));

  // Plans an installation or update of a tool, for the user to confirm. The
  // server checks the machine after a change, so what it found is read again.
  const changeTool = (id, tool) => begin({
    start: () => client.planChange(id, tool), read: client.change, cancel: client.cancelChange,
    confirm: (change, token) => client.confirmChange(change, { token }),
    working: ["running"], every: 2000,
    onEnd: () => {
      load();
      const entry = entries.get(id);
      if (entry) reread(id, entry);
    },
  });

  // Extensions. A handler is async ({ kind, machine, tool, signal, targets }) for
  // one kind of action, such as "install", "update" or "sign_in". The machine is
  // checked again after it, for all its directories.
  function register(kind, handler) {
    handlers.set(kind, handler);
    return () => { if (handlers.get(kind) === handler) handlers.delete(kind); };
  }
  const can = (action) => action?.kind === "check" || action?.kind === "refresh" || handlers.has(action?.kind);
  async function act(action) {
    const { kind, machine: id, tool = "" } = action ?? {};
    if (kind === "check") return check(id);
    if (kind === "refresh") return refresh(id);
    const handler = handlers.get(kind);
    if (!handler) return failed(describeError({ code: "unknown" }));
    return operate(id, `act:${kind}:${tool}`, async (signal) => {
      await handler({ kind, machine: describeMachine(entries.get(id).machine), tool, signal, targets: store });
    }, () => {}, {
      hold: true,
      // A failed one may have changed the machine too. A check under way began before.
      after: (entry) => { outdate(entry); return check(id, { again: true }); },
    });
  }

  function machineView(entry) {
    return describeMachine(entry.machine, { refreshing: entry.ops.has("refresh"), error: entry.errors.refresh ?? null });
  }
  const readinessView = (id, entry) => describeReadiness(id, entry.view, {
    checking: entry.ops.has("check"), error: entry.errors.check ?? entry.errors.read ?? null, destination: entry.machine.destination,
  });

  // { profile, status, error, machines, selection, selected }. `status` is
  // "loading" before the list was first read, "failed" if it could not be, and
  // then "ready"; `error` is of the last read, also when an older list is shown.
  // Each machine has its `readiness`. `selected` is { machine, folder } of a
  // remote selection, each null if it is no longer in Lunar.
  function snapshot() {
    const machines = [...entries].map(([id, entry]) => ({ ...machineView(entry), readiness: readinessView(id, entry) }));
    let selected = null;
    if (selection?.kind === "remote") {
      const machine = machines.find((m) => m.id === selection.machine) ?? null;
      selected = { machine, folder: machine?.folders.find((f) => f.id === selection.target) ?? null };
    }
    const status = listed ? "ready" : listError && !loading ? "failed" : "loading";
    return { profile, status, error: listError, machines, selection, selected };
  }

  // Why an agent cannot be started on the selection with { runtime, model,
  // effort }, or null.
  function blocked(choice) {
    const { selected } = snapshot();
    return launchBlock(selection, selected?.machine ?? null, selected?.machine?.readiness ?? null, choice);
  }

  // The selection to launch on, exactly as chosen. Throws, with the failure to
  // show as `block`, if it cannot be: a caller must not choose another instead.
  function launchTarget(choice) {
    const block = gone ? describeError({ code: "stale_profile" }) : blocked(choice);
    if (block) throw Object.assign(new Error(block.code), { code: block.code, block });
    return { ...selection };
  }

  // Ends the store with its page or profile: nothing that answers later counts.
  function dispose() {
    if (gone) return;
    gone = true;
    loading?.controller.abort();
    loading = null;
    for (const entry of entries.values()) abort(entry);
    entries.clear();
    for (const attempt of attempts) attempt.stop();
    attempts.clear();
    selection = null;
  }

  const store = {
    load, select, read, check, reread: rereadMachine, refresh, cancel, revokeTrust, remove, add, authorize, changeTool,
    register, can, act, snapshot, blocked, launchTarget, dispose,
  };
  return store;
}

const MISSES = 5; // failed reads in a row before an attempt counts as lost

// Something the server does in the background under an ID: a setup or a change of
// a tool. It is read while its state is one of `working`, and waits for the user
// in the state "confirm". state() is
//   { phase, view, error, busy }
// `phase` is "starting", "cancelling", then the state the server gives; "failed"
// also if it could not begin; or "lost" when it cannot be read, so that its
// outcome is unknown: resume() reads it again. `view` is the server's, with every
// problem in words, and `busy` is "confirm" or "cancel" while that is sent.
export function createAttempt({
  start, read, confirm: sendConfirm, cancel: sendCancel, working, every,
  wait = sleep, onChange = () => {}, onEnd = () => {}, explain = (error) => describeError(error),
}) {
  let phase = "starting";
  let view = null;
  let error = null;
  let busy = null;
  let turn = 0; // an answer counts only in the turn that asked for it
  let cancelled = false;
  let stopped = false;
  let ended = false;
  let started = null;
  const controller = new AbortController();
  const waits = () => phase === "confirm" || phase === "lost" || working.includes(phase);
  const stale = (mine) => stopped || mine !== turn;

  function end() {
    if (ended) return;
    ended = true;
    onEnd(view);
  }

  function take(next) {
    view = next;
    phase = next.state;
    busy = null;
    onChange();
    if (!waits()) end();
  }

  // A server that no longer knows the ID ends the attempt.
  function lose(thrown) {
    error = explain(thrown, view);
    if (stopped) return; // the board is no longer shown
    phase = "lost";
    busy = null;
    if (thrown.status === 404) end();
    onChange();
  }

  async function follow() {
    const mine = ++turn;
    let misses = 0;
    while (!stale(mine) && working.includes(phase)) {
      await wait(every);
      if (stale(mine)) return;
      try {
        const next = await read(view.id, { signal: controller.signal });
        if (stale(mine)) return;
        misses = 0;
        take(next);
      } catch (thrown) {
        if (stale(mine)) return;
        if (thrown.status === 404 || thrown.code === "stale_profile" || ++misses >= MISSES) return lose(thrown);
      }
    }
  }

  // Reads the state once, after an answer that leaves it open.
  async function reread(mine) {
    try {
      const next = await read(view.id, { signal: controller.signal });
      if (stale(mine)) return;
      take(next);
    } catch (thrown) {
      if (!stale(mine)) lose(thrown);
      return;
    }
    await follow();
  }

  // Sends a confirmation or a cancellation. It is not repeated if it fails: what
  // became of it is read instead.
  async function send(kind, work) {
    const mine = ++turn;
    busy = kind;
    error = null;
    onChange();
    try {
      const next = await work();
      if (stale(mine)) return;
      take(next);
    } catch (thrown) {
      if (stale(mine)) return;
      error = explain(thrown, view);
      if (!stopped) await reread(mine);
      return;
    }
    follow();
  }

  function begin() {
    if (stopped) return Promise.resolve();
    started ??= (async () => {
      let next;
      try {
        next = await start();
      } catch (thrown) {
        if (stopped) return;
        phase = cancelled ? "cancelled" : "failed";
        error = cancelled ? null : explain(thrown, view);
        if (stopped) return;
        onChange();
        end();
        return;
      }
      if (stopped) return;
      if (cancelled) {
        // Only now is there something to cancel.
        view = next;
        await send("cancel", () => sendCancel(next.id));
        return;
      }
      take(next);
      follow();
    })();
    return started;
  }

  // Agrees to what is shown, once. `answer` is { relay, board } for a setup.
  async function confirm(answer) {
    if (phase !== "confirm" || busy || stopped) return;
    const { id, confirm: asked } = view;
    await send("confirm", () => sendConfirm(id, asked?.token, answer));
  }

  // Ends the attempt. One that is not answered yet is cancelled once it is, and
  // one that is already carried out goes on, with the reason in `error`.
  async function cancel() {
    if (stopped || ended || busy === "cancel") return;
    if (!view) {
      cancelled = true;
      phase = "cancelling";
      onChange();
      return started;
    }
    await send("cancel", () => sendCancel(view.id));
  }

  async function resume() {
    if (phase !== "lost" || ended || stopped || busy) return;
    error = null;
    await reread(++turn);
  }

  return {
    begin, confirm, cancel, resume,
    canResume: () => phase === "lost" && !ended && !stopped && !busy,
    state: () => ({ phase, view: describeAttempt(view), error, busy }),
    // Stops following it. The server is not told.
    stop: () => { stopped = true; controller.abort(); },
  };
}

// The server's view with its problems in words. Their `detail`, which can quote
// ssh, is left out. `guidance` of a change stays: it is Lunar's own text.
function describeAttempt(view) {
  if (!view) return null;
  const words = (problem) => describeProblem(problem, view.destination);
  const out = { ...view, problem: words(view.problem) };
  if (view.steps) out.steps = view.steps.map((step) => ({ ...step, problem: words(step.problem) }));
  return out;
}

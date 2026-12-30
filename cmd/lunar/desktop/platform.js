// The Mac app's version of cmd/lunar/web/platform.js.
export const host = "mac";

// What this page is bound to: the board and activation generation it was served
// for, as a capability the app signed. It is read once, here, from the page's
// own head, and sent as X-Lunar-Binding with every request (adapter.js), so a
// switch of board cannot move a page's pending requests, timers or retries to
// another board. It is not a path and holds nothing to choose a directory by.
export const binding = globalThis.document?.querySelector('meta[name="lunar-binding"]')?.content || null;

const meta = (name) => globalThis.document?.querySelector(`meta[name="${name}"]`)?.content || null;

// The stable ID of the board this page shows, as the app served it, and the
// activation generation it was served for. Both are fixed for the life of the
// page: a switch of board loads a new one. Neither holds a path.
export const profile = meta("lunar-profile");
const generation = meta("lunar-generation");

// Puts the profile in front of the name of a storage key, a lock or a similar
// name that two boards could otherwise share: two boards may have a card or a
// run of the same ID, and the window outlives the switch from one to the other.
export const scoped = (name) => (profile ? `${profile}|${name}` : name);

// What the history entries of this page are stamped with. An entry of an
// earlier page of this window, of this or of another board, never has it.
const epoch = `${profile}.${generation}`;

// The window is one, and so is its history, which a switch does not clear. So
// that Back and Forward cannot bring a board the address and state of another,
// every entry made here carries the epoch, and a page that finds itself on an
// entry of another starts again at the Overview.
if (globalThis.history) {
  const stamp = (state) => ({ ...(state && typeof state === "object" ? state : {}), lunar: epoch });
  // An entry that is not of this page: one of another page carries its epoch,
  // and one a browser restored without state carries none. Neither may bring
  // its card or run: both have the Overview of this page instead.
  const unbound = () => history.state?.lunar !== epoch && (Boolean(history.state?.lunar) || location.hash.startsWith("#conversation="));
  if (unbound()) history.replaceState(null, "", new URL("/", location.href));
  for (const method of ["pushState", "replaceState"]) {
    const native = history[method].bind(history);
    history[method] = (state, title, url) => native(stamp(state), title, url);
  }
  history.replaceState(history.state, "");
  // Traversal can land on an entry of an earlier page of this window while this
  // page is live, and the page's routers read the address and state in their own
  // listeners. This runs first (platform.js is the first module evaluated) and
  // makes the entry an Overview of this page, so none of them acts on a foreign
  // card or run, even one whose ID this board shares.
  const foreign = unbound;
  const clean = () => history.replaceState(null, "", new URL("/", location.href));
  addEventListener("popstate", () => { if (foreign()) clean(); }, true);
  addEventListener("hashchange", () => { if (foreign()) clean(); }, true);
  // A page restored from the page cache is of an earlier generation.
  addEventListener("pageshow", (event) => { if (event.persisted) location.reload(); });
}

const PENDING = "lunar.pending-open";
// What internal/desktop takes for "call again once the page is ready".
const NOT_READY = "lunar:not-ready";

const commands = {};
const saves = new Set();
// The last "open" that came before the page could take it. A click that came
// with a switch of board is kept for the page that board gets, and is taken here.
let waiting = null;
try {
  const pending = JSON.parse(sessionStorage.getItem(PENDING));
  sessionStorage.removeItem(PENDING);
  if (pending && pending.profile === profile && Number(generation) > Number(pending.after)) waiting = [pending.card, pending.run || null];
} catch (error) {
  console.warn(error);
}

// Keeps an "open" for the page of `target`, which is about to be loaded.
// Throws if it cannot be kept, so the switch is refused before it commits and
// the conversation is never lost silently. Returns what takes it back.
export function openAfterSwitch(target, card, run) {
  sessionStorage.setItem(PENDING, JSON.stringify({ profile: target, card, run: run || null, after: Number(generation) }));
  return () => {
    try { sessionStorage.removeItem(PENDING); } catch (error) { console.warn(error); }
  };
}

// Registers what a command of the app does: "settings" for Settings…, and
// "open" for a click on a notification, which is given the card and the run, or
// null for the card's conversation. An "open" that came before is run now.
export function onCommand(name, run) {
  commands[name] = run;
  if (name === "open" && waiting) {
    const args = waiting;
    waiting = null;
    run(...args);
  }
}

// Registers `save`, which may return a promise, to run when the app is asked to
// quit, while the page and its requests still work. If it fails, or all of them
// together take more than a few seconds, the person is told its message and may
// stay in the app. So it may run again, and must leave the page usable. Returns a
// function that takes it back.
export function beforeQuit(save) {
  saves.add(save);
  return () => saves.delete(save);
}

// Runs every registered save, all of them even if one fails, and fails with what
// went wrong. It is what Quit and a switch of board both wait for.
export function saveAll() {
  saving ??= runSaves().finally(() => { saving = null; });
  return saving;
}

// One run of the saves at a time: Quit asking while a switch saves joins it,
// and no save callback runs twice at once.
let saving = null;

async function runSaves() {
  const results = await Promise.allSettled([...saves].map(async (save) => save()));
  const failed = results.filter(({ status }) => status === "rejected").map(({ reason }) => reason?.message ?? String(reason));
  if (failed.length) throw new Error(failed.join("\n"));
}

// Flows that continue on their own after the dialog that started them closed: a
// folder chooser, a runtime sign-in. A switch is refused while one is held, so
// none of them finishes against another board.
const busy = new Set();
export function holdBusy(reason) {
  const hold = { reason };
  busy.add(hold);
  return () => busy.delete(hold);
}
// Whether a switch is under way or has committed: nothing may open a dialog.
export const switchActive = () => transition !== null;
// Whether Quit has begun to save: no switch is admitted then, so the app never
// exits with an activation pending. Cleared if Quit fails (the person stays).
let quitting = false;
export const quitStarted = () => quitting;
export const busyReason = () => [...busy][0]?.reason ?? null;

// The switch in flight, if any: { committed, done }. A Quit or a menu command
// that arrives meanwhile waits for it, so the two never interleave.
let transition = null;
export function beginSwitch() {
  const t = { committed: false };
  t.done = new Promise((resolve) => { t.end = resolve; });
  transition = t;
  return {
    commit() { t.committed = true; },
    end() { t.end(); if (!t.committed && transition === t) transition = null; },
  };
}

// What the page does for a switch of board, set by profiles.js:
// (id, { card, run }) -> a promise. The app's menu and a click on a notification
// of another board come here, as Settings does through profiles.js itself.
let switcher = null;
export function registerSwitch(fn) { switcher = fn; }

// Call synchronously from the Install button's click listener. Native code
// consumes this gesture once, then waits for the response before starting Quit.
let update = null;
export async function installUpdate(event, token, post) {
  if (!(event instanceof Event) || !event.isTrusted || event.type !== "click" || !event.eventPhase) throw new Error("gesture_required");
  if (update || transition || quitting) throw new Error("busy");
  const action = { token, expires: performance.now() + 5000 };
  update = action;
  const cancelled = new Promise((resolve) => { action.cancel = resolve; });
  const timer = setTimeout(action.cancel, 80000);
  try {
    action.response = post({ token });
    await action.response;
    await cancelled;
    throw new Error("cancelled");
  } finally {
    clearTimeout(timer);
    if (action.saving) quitting = false;
    update = null;
  }
}

function currentUpdate(token) {
  if (!update || update.token !== token || transition || quitting) throw new Error("stale_update");
  return update;
}

// What internal/desktop calls, by name.
globalThis.lunarHost = {
  consumeUpdateClick(token) {
    const action = currentUpdate(token);
    if (action.consumed || performance.now() > action.expires) throw new Error("gesture_required");
    action.consumed = true;
  },
  async updateReceived(token) {
    const action = currentUpdate(token);
    if (!action.consumed) throw new Error("gesture_required");
    await action.response;
    if (currentUpdate(token) !== action) throw new Error("stale_update");
    action.received = true;
  },
  async saveUpdate(token) {
    const action = currentUpdate(token);
    if (!action.received) throw new Error("stale_update");
    action.saving = quitting = true;
    await saveAll();
    if (update !== action || transition) throw new Error("stale_update");
  },
  cancelUpdate(token) {
    if (update?.token === token) update.cancel();
  },
  // Quit's saves. During a switch they wait for it: a committed switch saved
  // everything and blocked edits since, and this page is going away.
  async save() {
    update?.cancel();
    while (transition) {
      const t = transition;
      await t.done;
      if (t.committed) return;
    }
    quitting = true;
    try {
      await saveAll();
    } catch (error) {
      quitting = false;
      throw error;
    }
  },
  switchProfile: (id, open) => switcher ? switcher(id, open) : Promise.reject(new Error(NOT_READY)),
  // A click on a notification of the board `id`: its run, or the card's
  // conversation with no run. On this page's board it opens here; on another it
  // goes through the same switch as the menu and Settings, which saves first and
  // keeps the conversation for the page that board gets. Nothing of the card is
  // ever looked for in another board. NOT_READY tells the app to call again: the
  // page is still loading, or is going away for a switch that has committed, and
  // the next page takes the click.
  async notification(id, card, run) {
    if (typeof id !== "string" || !id || typeof card !== "string" || !card) throw new Error("lunar:invalid-notification");
    while (transition) {
      const t = transition;
      await t.done;
      if (t.committed) throw new Error(NOT_READY);
    }
    if (!switcher) throw new Error(NOT_READY);
    if (id === profile) return this.open(card, run);
    try {
      await switcher(id, { card, run: run || null });
    } catch (error) {
      // This page is being replaced; the next one is asked again.
      if (error?.code === "switching" || error?.reloading) throw new Error(NOT_READY);
      throw error;
    }
  },
  settings() {
    if (transition) return; // the board it would show is changing
    return commands.settings?.();
  },
  open(card, run) {
    const args = [card, run || null];
    const t = transition;
    if (t) {
      // After a failed switch, for this board; after a committed one, never.
      return t.done.then(() => { if (!t.committed) this.open(card, run); });
    }
    if (commands.open) return commands.open(...args);
    waiting = args;
  },
  back: () => history.back(),
  forward: () => history.forward(),
};

// No dialog is presented once a switch has begun, whichever path asks: a delayed
// read, an ownership query or a Settings landing that finishes meanwhile. The
// dialog is taken out again, since its close handler would never run.
if (globalThis.HTMLDialogElement) {
  const showModal = HTMLDialogElement.prototype.showModal;
  HTMLDialogElement.prototype.showModal = function (...args) {
    if (transition) {
      this.remove();
      throw new DOMException("A switch of profile is under way.", "InvalidStateError");
    }
    return showModal.apply(this, args);
  };
}

// Lets the app run scripts in this page, which Wails holds back until then.
window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");

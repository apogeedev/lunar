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
  if (history.state?.lunar && history.state.lunar !== epoch) history.replaceState(null, "", new URL("/", location.href));
  for (const method of ["pushState", "replaceState"]) {
    const native = history[method].bind(history);
    history[method] = (state, title, url) => native(stamp(state), title, url);
  }
  history.replaceState(history.state, "");
  // A page restored from the page cache is of an earlier generation.
  addEventListener("pageshow", (event) => { if (event.persisted) location.reload(); });
}

const PENDING = "lunar.pending-open";
const PENDING_MS = 60000;

const commands = {};
const saves = new Set();
// The last "open" that came before the page could take it. A click that came
// with a switch of board is kept for the page that board gets, and is taken here.
let waiting = null;
try {
  const pending = JSON.parse(sessionStorage.getItem(PENDING));
  sessionStorage.removeItem(PENDING);
  if (pending && pending.profile === profile && Date.now() - pending.at < PENDING_MS) waiting = [pending.card, pending.run || null];
} catch (error) {
  console.warn(error);
}

// Keeps an "open" for the page of `target`, which is about to be loaded.
export function openAfterSwitch(target, card, run) {
  try {
    sessionStorage.setItem(PENDING, JSON.stringify({ profile: target, card, run: run || null, at: Date.now() }));
  } catch (error) {
    console.warn(error);
  }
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
export async function saveAll() {
  const results = await Promise.allSettled([...saves].map(async (save) => save()));
  const failed = results.filter(({ status }) => status === "rejected").map(({ reason }) => reason?.message ?? String(reason));
  if (failed.length) throw new Error(failed.join("\n"));
}

// What the page does for a switch of board, set by profiles.js:
// (id, { card, run }) -> a promise. The app's menu and a click on a notification
// of another board come here, as Settings does through profiles.js itself.
let switcher = null;
export function registerSwitch(fn) { switcher = fn; }

// What internal/desktop calls, by name.
globalThis.lunarHost = {
  save: saveAll,
  switchProfile: (id, open) => switcher ? switcher(id, open) : Promise.reject(new Error("The page is not ready.")),
  settings: () => commands.settings?.(),
  open(card, run) {
    const args = [card, run || null];
    if (commands.open) return commands.open(...args);
    waiting = args;
  },
  back: () => history.back(),
  forward: () => history.forward(),
};

// Lets the app run scripts in this page, which Wails holds back until then.
window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");

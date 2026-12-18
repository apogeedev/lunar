// The Mac app's version of cmd/lunar/web/platform.js.
export const host = "mac";

// What this page is bound to: the board and activation generation it was served
// for, as a capability the app signed. It is read once, here, from the page's
// own head, and sent as X-Lunar-Binding with every request (adapter.js), so a
// switch of board cannot move a page's pending requests, timers or retries to
// another board. It is not a path and holds nothing to choose a directory by.
export const binding = globalThis.document?.querySelector('meta[name="lunar-binding"]')?.content || null;

const commands = {};
const saves = new Set();
// The last "open" that came before the page could take it.
let waiting = null;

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

// What internal/desktop calls, by name.
globalThis.lunarHost = {
  async save() {
    const results = await Promise.allSettled([...saves].map(async (save) => save()));
    const failed = results.filter(({ status }) => status === "rejected").map(({ reason }) => reason?.message ?? String(reason));
    if (failed.length) throw new Error(failed.join("\n"));
  },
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

// The Mac app's version of cmd/lunar/web/platform.js.
export const host = "mac";

const commands = {};
const saves = new Set();

// Registers what a menu command does: "settings" for Settings….
export function onCommand(name, run) {
  commands[name] = run;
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
  back: () => history.back(),
  forward: () => history.forward(),
};

// Lets the app run scripts in this page, which Wails holds back until then.
window.webkit.messageHandlers.external.postMessage("wails:runtime:ready");

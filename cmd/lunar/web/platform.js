// What the page gets from the program that shows it. This is the browser's
// version. The Mac app serves cmd/lunar/desktop/platform.js in its place, which
// exports the same names.
export const host = "browser";

// The capability this page was served with, for the X-Lunar-Binding header of
// every request. A browser has none: its server serves one board.
export const binding = null;

// The stable ID of the board this page shows. A browser serves one board, so it
// has none, and keeps its storage keys as they are. The Mac app's platform.js
// returns the ID, and scoped() puts it in front of a key.
export const profile = null;
export const scoped = (name) => name;

// Flows that go on after their dialog closed, held while the Mac app must not
// switch boards. A browser never switches.
export const holdBusy = () => () => {};
export const busyReason = () => null;
export const switchActive = () => false;
export const quitStarted = () => false;
export const beginSwitch = () => ({ commit() {}, end() {} });

// Runs the saves registered with beforeQuit, which a browser has none of.
export const saveAll = async () => {};

// Only the Mac host can authorize a local update.
export async function installUpdate() { throw new Error("unavailable"); }

// The Mac app's switch of board, which a browser has none of.
export const registerSwitch = () => {};

// Registers what a menu command of the app does. A browser has no such menu.
export function onCommand(name, run) {}

// Registers something to finish before the app quits. A browser tab cannot wait.
export function beforeQuit(save) {
  return () => {};
}

// Keeps a click on a notification for the page of the board a switch loads. A
// browser has no switch.
export function openAfterSwitch() { return () => {}; }

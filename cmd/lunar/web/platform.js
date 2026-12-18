// What the page gets from the program that shows it. This is the browser's
// version. The Mac app serves cmd/lunar/desktop/platform.js in its place, which
// exports the same names.
export const host = "browser";

// The capability this page was served with, for the X-Lunar-Binding header of
// every request. A browser has none: its server serves one board.
export const binding = null;

// Registers what a menu command of the app does. A browser has no such menu.
export function onCommand(name, run) {}

// Registers something to finish before the app quits. A browser tab cannot wait.
export function beforeQuit(save) {
  return () => {};
}

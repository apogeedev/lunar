// The page a switch loads, or the first page of an app a click launched, takes
// the conversation the click kept for it (desktop/platform.js), and only if it
// is the page of that profile, served after the switch. Each import below is a
// new page.
import test from "node:test";
import assert from "node:assert/strict";

const metas = {};
const store = new Map();
globalThis.window = { webkit: { messageHandlers: { external: { postMessage() {} } } } };
globalThis.document = {
  documentElement: { dataset: {} },
  querySelector: (selector) => {
    const m = /meta\[name="([^"]+)"\]/.exec(selector);
    return m && metas[m[1]] ? { content: metas[m[1]] } : null;
  },
  querySelectorAll: () => [],
};
globalThis.sessionStorage = {
  getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: (k) => store.delete(k),
};
globalThis.location = { href: "http://app/", hash: "", replace() {}, reload() {} };
globalThis.history = { state: null, replaceState() {}, pushState() {} };
globalThis.addEventListener = () => {};

let version = 0;
async function page(profile, generation, pending) {
  Object.assign(metas, { "lunar-profile": profile, "lunar-generation": String(generation) });
  if (pending) store.set("lunar.pending-open", JSON.stringify(pending));
  const platform = await import(`../../cmd/lunar/desktop/platform.js?v=${++version}`);
  const opened = [];
  platform.onCommand("open", (card, run) => opened.push([card, run]));
  return opened;
}

test("the page of the clicked profile opens the conversation once the board is ready", async () => {
  const opened = await page("board-b", 2, { profile: "board-b", card: "c1", run: "r1", after: 1 });
  assert.deepEqual(opened, [["c1", "r1"]]);
  assert.equal(store.has("lunar.pending-open"), false, "taken once");
  assert.deepEqual(await page("board-b", 3), [], "not again on the next page");
});

test("a page of another profile drops it, and never opens a card of the same ID", async () => {
  const opened = await page("board-a", 2, { profile: "board-b", card: "c1", run: "r1", after: 1 });
  assert.deepEqual(opened, []);
  assert.equal(store.has("lunar.pending-open"), false);
});

test("a page of the same generation as the one that kept it, as a failed switch leaves, drops it", async () => {
  const opened = await page("board-b", 1, { profile: "board-b", card: "c1", run: null, after: 1 });
  assert.deepEqual(opened, []);
});

test("a click before the board was ready is opened once it is", async () => {
  const opened = await page("board-a", 4);
  // The app asks before board.js registers "open", as on a cold launch.
  Object.assign(metas, { "lunar-profile": "board-a", "lunar-generation": "5" });
  const platform = await import(`../../cmd/lunar/desktop/platform.js?v=${++version}`);
  await globalThis.lunarHost.open("c7", "r7");
  const late = [];
  platform.onCommand("open", (card, run) => late.push([card, run]));
  assert.deepEqual(late, [["c7", "r7"]]);
  assert.deepEqual(opened, []);
});

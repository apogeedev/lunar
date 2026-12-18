// A click on a notification, as the Mac app hands it to the page
// (lunarHost.notification of desktop/platform.js): on the page's own profile it
// opens there; on another it goes through the switch of profiles.js, which saves
// first and keeps the conversation for that profile's page. A refused switch
// changes nothing, and a page that is going away tells the app to ask the next.
import test from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";

registerHooks({
  resolve: (specifier, context, next) => {
    if (specifier === "./platform.js") return next(new URL("../../cmd/lunar/desktop/platform.js", import.meta.url).href, context);
    return next(specifier, context);
  },
});

const metas = { "lunar-binding": "g1.board-a.sig", "lunar-profile": "board-a", "lunar-generation": "1" };
const store = new Map();
const root = { dataset: {}, inert: false };
let dialogs = [];
const navigations = [];
let historyState = null;
globalThis.window = { webkit: { messageHandlers: { external: { postMessage() {} } } } };
globalThis.CustomEvent = class { constructor(type, init) { this.type = type; this.detail = init?.detail; } };
globalThis.document = {
  documentElement: root,
  querySelector: (selector) => {
    const m = /meta\[name="([^"]+)"\]/.exec(selector);
    return m && metas[m[1]] ? { content: metas[m[1]] } : null;
  },
  querySelectorAll: () => dialogs,
  dispatchEvent() {},
};
globalThis.sessionStorage = {
  getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: (k) => store.delete(k),
};
globalThis.location = { href: "http://app/", hash: "", replace: (url) => navigations.push(String(url)), reload() {} };
globalThis.history = {
  get state() { return historyState; },
  replaceState: (s) => { historyState = s; }, pushState: (s) => { historyState = s; },
};
globalThis.addEventListener = () => {};

const sent = [];
let reply = () => null; // (path, options) -> [status, body]
globalThis.fetch = async (path, options = {}) => {
  sent.push({ path, method: options.method ?? "GET", body: options.body });
  const [status, value] = reply(path, options) ?? (path === "/api/session" ? [200, { token: "t" }] : [200, {}]);
  return { ok: status < 400, status, json: async () => value };
};

const platform = await import("../../cmd/lunar/desktop/platform.js");
const profiles = await import("../../cmd/lunar/web/profiles.js");
const host = globalThis.lunarHost;
const switches = () => sent.filter((s) => s.path.endsWith("/commands/switch"));
const reset = () => { sent.length = 0; navigations.length = 0; dialogs = []; root.inert = false; reply = () => null; };

const opened = [];
platform.onCommand("open", (card, run) => { opened.push([card, run]); });

test("a click of the page's own profile opens there, without a switch", async () => {
  reset();
  await host.notification("board-a", "c1", "r1");
  await host.notification("board-a", "c2", "");
  assert.deepEqual(opened, [["c1", "r1"], ["c2", null]]);
  assert.equal(switches().length, 0);
  assert.equal(navigations.length, 0);
  assert.equal(store.has("lunar.pending-open"), false);
});

test("a click without a profile or card is refused, and opens nothing", async () => {
  reset();
  opened.length = 0;
  await assert.rejects(host.notification("", "c1", "r1"), /invalid-notification/);
  await assert.rejects(host.notification("board-a", "", "r1"), /invalid-notification/);
  assert.equal(opened.length, 0);
});

test("a click of another profile whose switch is refused changes nothing and keeps nothing", async () => {
  reset();
  opened.length = 0;
  const seen = [];
  const off = profiles.onSwitch((e) => seen.push(e));
  // The profile was deleted meanwhile.
  reply = (path) => path.endsWith("/commands/switch") ? [404, { error: "profile_not_found" }] : null;
  await assert.rejects(host.notification("board-b", "c1", "r1"), { code: "invalid_selection" });
  assert.equal(store.has("lunar.pending-open"), false, "the conversation is taken back");
  assert.equal(navigations.length, 0);
  assert.equal(opened.length, 0, "nothing of the click opens on this profile");
  assert.equal(seen.at(-1)?.phase, "failed");
  assert.equal(seen.at(-1)?.native, true, "the board shows why");
  // A dialog is open: refused before anything is saved or asked.
  reset();
  dialogs = [{}];
  await assert.rejects(host.notification("board-b", "c1", "r1"), { code: "busy" });
  assert.equal(switches().length, 0);
  // A save that fails.
  reset();
  const undo = platform.beforeQuit(() => { throw new Error("disk full"); });
  await assert.rejects(host.notification("board-b", "c1", "r1"), { code: "save_failed" });
  undo();
  assert.equal(switches().length, 0);
  assert.equal(root.inert, false);
  off();
});

test("a click of another profile switches as the menu does and keeps the conversation for its page", async () => {
  reset();
  opened.length = 0;
  let saved = 0;
  const undo = platform.beforeQuit(() => { saved++; });
  reply = (path) => path.endsWith("/commands/switch") ? [200, { id: "board-b", changed: true, generation: 2 }] : null;
  await host.notification("board-b", "c1", "r1");
  undo();
  assert.equal(saved, 1, "saved before the switch");
  assert.deepEqual(switches().map((s) => JSON.parse(s.body).id), ["board-b"]);
  const pending = JSON.parse(store.get("lunar.pending-open"));
  assert.deepEqual([pending.profile, pending.card, pending.run, pending.after], ["board-b", "c1", "r1", 1]);
  assert.equal(navigations.length, 1, "the window loads the page of board-b");
  assert.equal(opened.length, 0, "nothing opens on the old page");
});

test("once a switch has committed, the page tells the app to ask the next page", async () => {
  reset();
  await assert.rejects(host.notification("board-a", "c1", "r1"), /lunar:not-ready/);
  await assert.rejects(host.notification("board-c", "c1", "r1"), /lunar:not-ready/);
  assert.equal(switches().length, 0);
  assert.equal(opened.length, 0);
});

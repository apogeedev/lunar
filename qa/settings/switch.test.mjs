// The Mac app's controller of the board the window shows (web/profiles.js), with
// the app's own platform.js: what it saves and asks, in what order, what a
// failure leaves, and what the next page is given.
import test from "node:test";
import assert from "node:assert/strict";
import { registerHooks } from "node:module";

// Each page of the app has its own adapter.js and profiles.js; a test that wants
// another page imports them again, under a new version.
let version = 0;
registerHooks({
  resolve: (specifier, context, next) => {
    if (specifier === "./platform.js") return next(new URL("../../cmd/lunar/desktop/platform.js", import.meta.url).href, context);
    if (specifier === "./adapter.js") return next(new URL(`../../cmd/lunar/web/adapter.js?v=${version}`, import.meta.url).href, context);
    return next(specifier, context);
  },
});

const metas = { "lunar-binding": "g1.board-a.sig", "lunar-profile": "board-a", "lunar-generation": "1" };
const store = new Map();
const root = { dataset: {}, inert: false };
let dialogs = [];
const events = [];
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
  dispatchEvent: (event) => events.push(event.type),
};
globalThis.sessionStorage = {
  getItem: (k) => store.get(k) ?? null, setItem: (k, v) => store.set(k, String(v)), removeItem: (k) => store.delete(k),
};
globalThis.location = { href: "http://app/#x", hash: "", replace: (url) => navigations.push(String(url)), reload() {} };
globalThis.history = {
  get state() { return historyState; },
  replaceState: (s) => { historyState = s; }, pushState: (s) => { historyState = s; },
};
const listeners = [];
globalThis.addEventListener = (type, fn, capture) => listeners.push({ type, fn, capture });

const sent = [];
let reply = () => null; // (path, options) -> [status, body]
globalThis.fetch = async (path, options = {}) => {
  sent.push({ path, method: options.method ?? "GET", body: options.body, binding: options.headers?.["X-Lunar-Binding"] });
  const [status, value] = reply(path, options) ?? (path === "/api/session" ? [200, { token: "t" }] : [200, {}]);
  return { ok: status < 400, status, json: async () => value };
};

const platform = await import("../../cmd/lunar/desktop/platform.js");
const profiles = await import("../../cmd/lunar/web/profiles.js");
const { switchProfile, createAndSwitch, onSwitch } = profiles;

const switchCalls = () => sent.filter((s) => s.path.endsWith("/commands/switch"));
const reset = () => { sent.length = 0; navigations.length = 0; events.length = 0; dialogs = []; root.inert = false; };

test("storage names are scoped by profile and history entries are stamped", () => {
  assert.equal(platform.scoped("lunar.followup.r1"), "board-a|lunar.followup.r1");
  historyState = { reopen: { card: "c1" } };
  history.pushState(historyState, "");
  assert.deepEqual(historyState, { reopen: { card: "c1" }, lunar: "board-a.1" });
});

test("selecting the shown profile does nothing", async () => {
  reset();
  assert.deepEqual(await switchProfile("board-a"), { ok: true, changed: false, id: "board-a" });
  assert.equal(sent.length, 0);
  assert.equal(navigations.length, 0);
});

test("Quit that began saving first refuses a new switch, and a failed Quit allows it again", async () => {
  reset();
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  let fail = true;
  const undo = platform.beforeQuit(async () => { await gate; if (fail) throw new Error("disk full"); });
  const quit = globalThis.lunarHost.save();
  await new Promise((resolve) => setTimeout(resolve, 5));
  assert.equal(platform.quitStarted(), true);
  await assert.rejects(switchProfile("board-b"), { code: "quitting" });
  assert.equal(switchCalls().length, 0, "no activation was asked of the app");
  release();
  await assert.rejects(quit, /disk full/);
  assert.equal(platform.quitStarted(), false, "the person stayed in the app");
  fail = false;
  undo();
});

test("an open dialog refuses the switch before anything is saved or sent", async () => {
  reset();
  let saved = 0;
  platform.beforeQuit(() => { saved++; });
  dialogs = [{}];
  await assert.rejects(switchProfile("board-b"), { code: "busy" });
  assert.equal(saved, 0);
  assert.equal(sent.length, 0);
  // The dialog that asks for it does not count.
  const from = dialogs[0];
  reply = () => [200, { id: "board-b", changed: true, generation: 2 }];
  const result = await switchProfile("board-b", { from });
  assert.equal(result.changed, true);
  assert.equal(navigations.length, 1);
});

// A fresh controller: the committed one above has ended its page.
const fresh = async () => { version++; return import(`../../cmd/lunar/web/profiles.js?v=${version}`); };

test("a failed save keeps the page, unblocks edits and can be retried", async () => {
  const p = await fresh();
  reset();
  let full = true;
  let saved = 0;
  const undo = platform.beforeQuit(() => { saved++; if (full) throw new Error("disk full"); });
  reply = () => [200, { id: "board-b", changed: true, generation: 2 }];
  const seen = [];
  const off = p.onSwitch((e) => seen.push(e.phase));
  await assert.rejects(p.switchProfile("board-b"), (e) => e.code === "save_failed" && /disk full/.test(e.message));
  assert.equal(switchCalls().length, 0, "nothing was asked of the app");
  assert.equal(navigations.length, 0);
  assert.equal(root.inert, false);
  assert.deepEqual(seen, ["started", "failed"]);
  full = false;
  assert.equal((await p.switchProfile("board-b")).changed, true);
  assert.equal(switchCalls().length, 1);
  assert.equal(root.inert, true, "the page stays blocked while it is replaced");
  off(); undo();
  root.inert = false;
});

test("a refusal by the app is named and leaves the page usable", async () => {
  for (const [status, code, want] of [[409, "profile_unavailable", "unavailable"], [404, "profile_not_found", "invalid_selection"], [503, "shutting_down", "quitting"], [503, "maintenance", "unavailable"]]) {
    const p = await fresh();
    reset();
    reply = (path) => (path.endsWith("/switch") ? [status, { error: code }] : null);
    await assert.rejects(p.switchProfile("board-b"), { code: want });
    assert.equal(navigations.length, 0);
    assert.equal(root.inert, false);
  }
});

test("a stale page reloads once and never repeats the request", async () => {
  const p = await fresh();
  reset();
  reply = (path) => (path.endsWith("/switch") ? [409, { error: "stale_profile" }] : null);
  await assert.rejects(p.switchProfile("board-b"), { code: "stale", reloading: true });
  assert.equal(navigations.length, 1);
  assert.equal(switchCalls().length, 1);
  await assert.rejects(p.switchProfile("board-c"), { code: "switching" });
  assert.equal(switchCalls().length, 1);
});

test("overlapping selections run one after the other, and none after a commit", async () => {
  const p = await fresh();
  reset();
  let release;
  const gate = new Promise((r) => { release = r; });
  const undo = platform.beforeQuit(() => gate);
  reply = () => [200, { id: "board-b", changed: true, generation: 2 }];
  const first = p.switchProfile("board-b");
  const second = p.switchProfile("board-c");
  await new Promise((r) => setTimeout(r, 10));
  assert.equal(switchCalls().length, 0, "the first still saves, the second waits");
  release();
  await first;
  await assert.rejects(second, { code: "switching" });
  assert.equal(switchCalls().length, 1);
  assert.deepEqual(JSON.parse(switchCalls()[0].body), { id: "board-b" });
  assert.equal(switchCalls()[0].binding, "g1.board-a.sig");
  undo();
});

test("a lost answer is checked against the app before the page gives up", async (t) => {
  const p = await fresh();
  reset();
  let listed = 0;
  const baseFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = baseFetch; });
  globalThis.fetch = async (path, options = {}) => {
    sent.push({ path, method: options.method ?? "GET", body: options.body });
    if (path === "/api/session") return { ok: true, status: 200, json: async () => ({ token: "t" }) };
    if (path.endsWith("/switch")) throw new TypeError("network down");
    listed++;
    return { ok: false, status: 409, json: async () => ({ error: "stale_profile" }) };
  };
  const result = await p.switchProfile("board-b");
  assert.equal(result.changed, true);
  assert.ok(listed >= 1);
  assert.equal(navigations.length, 1);
});

test("a click on a notification is kept for the page of the board it opens", async (t) => {
  const baseFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = baseFetch; });
  globalThis.fetch = async (path) => ({ ok: true, status: 200, json: async () => (path === "/api/session" ? { token: "t" } : { id: "board-b", changed: true, generation: 2 }) });
  const p = await fresh();
  reset();
  await globalThis.lunarHost.switchProfile("board-b", { card: "c9", run: "r9" });
  const pending = JSON.parse(store.get("lunar.pending-open"));
  assert.deepEqual([pending.profile, pending.card, pending.run], ["board-b", "c9", "r9"]);
});

test("create then switch: a failed switch reports the profile and a repeat creates no other", async (t) => {
  const baseFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = baseFetch; });
  globalThis.fetch = async (path, options = {}) => {
    sent.push({ path, method: options.method ?? "GET", body: options.body });
    const out = (status, value) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return out(200, { token: "t" });
    if (path === "/api/desktop/profiles" && options.method === "POST") return out(201, { id: "board-n", name: "New", active: false, available: true, reason: "" });
    if (path === "/api/desktop/profiles") return out(200, { active: "board-a", profiles: [{ id: "board-a" }, { id: "board-n" }] });
    if (path.endsWith("/switch")) return sent.filter((s) => s.path.endsWith("/switch")).length === 1 ? out(409, { error: "profile_unavailable" }) : out(200, { id: "board-n", changed: true, generation: 2 });
    return out(404, {});
  };
  const p = await fresh();
  reset();
  await assert.rejects(p.createAndSwitch("New"), (e) => e.code === "unavailable" && e.created?.id === "board-n" && /“New” was created/.test(e.message));
  assert.equal(root.inert, false);
  const result = await p.createAndSwitch("New");
  assert.equal(result.changed, true);
  assert.equal(sent.filter((s) => s.method === "POST" && s.path === "/api/desktop/profiles").length, 1, "created once");
  assert.equal(navigations.length, 1);
});

test("traversal to an entry of another page is cleaned before any router reads it", () => {
  const first = listeners.filter((l) => l.type === "popstate" && l.capture);
  assert.ok(first.length, "a capturing popstate guard is registered");
  const replaced = [];
  const real = history.replaceState;
  history.replaceState = (state, title, url) => { replaced.push(url ? String(url) : null); historyState = state; };
  // An entry of the other board, with a card and run this board shares.
  historyState = { lunar: "board-b.2", reopen: { card: "c1", run: "r1" } };
  for (const l of first) l.fn();
  assert.equal(historyState, null, "foreign state is dropped");
  assert.equal(replaced.length, 1);
  // An entry of this page is left alone.
  historyState = { lunar: "board-a.1", reopen: { card: "c1" } };
  for (const l of first) l.fn();
  assert.deepEqual(historyState, { lunar: "board-a.1", reopen: { card: "c1" } });
  history.replaceState = real;
});

test("an unstamped entry with a conversation address is cleaned, as is a foreign one", () => {
  const first = listeners.filter((l) => l.type === "popstate" && l.capture);
  const real = history.replaceState;
  const realLocation = globalThis.location;
  let replaced = 0;
  history.replaceState = (state) => { replaced++; historyState = state; };
  globalThis.location = { ...realLocation, hash: "#conversation=same&run=same" };
  historyState = null; // what WebKit gave on Forward
  for (const l of first) l.fn();
  assert.equal(replaced, 1, "an unbound conversation route is dropped");
  globalThis.location = { ...realLocation, hash: "" };
  historyState = null;
  for (const l of first) l.fn();
  assert.equal(replaced, 1, "an unstamped Overview is left alone");
  globalThis.location = realLocation;
  history.replaceState = real;
});

test("a conversation to open that cannot be kept refuses the switch before it commits", async () => {
  const p = await fresh();
  reset();
  const real = sessionStorage.setItem;
  sessionStorage.setItem = () => { throw new Error("QuotaExceededError"); };
  await assert.rejects(p.switchProfile("board-b", { open: { card: "c1", run: "r1" } }), (e) => e.code === "handoff_failed");
  sessionStorage.setItem = real;
  assert.equal(switchCalls().length, 0, "nothing was committed");
  assert.equal(root.inert, false);
  assert.equal(navigations.length, 0);
});

test("a kept conversation is taken back when the switch fails", async (t) => {
  const baseFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = baseFetch; });
  globalThis.fetch = async (path, options = {}) => {
    sent.push({ path, method: options.method ?? "GET", body: options.body });
    const [status, value] = reply(path, options) ?? (path === "/api/session" ? [200, { token: "t" }] : [200, {}]);
    return { ok: status < 400, status, json: async () => value };
  };
  const p = await fresh();
  reset();
  reply = (path) => path.endsWith("/commands/switch") ? [409, { error: "profile_unavailable" }] : null;
  await assert.rejects(p.switchProfile("board-b", { open: { card: "c1" } }), (e) => e.code === "unavailable");
  assert.equal(store.has("lunar.pending-open"), false);
});

test("saves run once at a time, and Quit during a switch joins it", async () => {
  const p = await fresh();
  reset();
  let calls = 0;
  let release;
  const gate = new Promise((resolve) => { release = resolve; });
  const undo = platform.beforeQuit(async () => { calls++; await gate; });
  reply = () => [200, { id: "board-b", changed: true, generation: 2 }];
  const dialog = { inert: false };
  dialogs = [dialog];
  const run = p.switchProfile("board-b", { from: dialog });
  await new Promise((resolve) => setTimeout(resolve, 5));
  assert.equal(dialog.inert, true, "the initiating dialog is fenced");
  const quit = globalThis.lunarHost.save();
  release();
  await run;
  await quit;
  undo();
  assert.equal(calls, 1, "the save callback ran once");
  assert.equal(globalThis.lunarHost.settings(), undefined, "commands are dropped while switching");
});

test("a held chooser or sign-in refuses the switch, visibly for the app's own command", async () => {
  const p = await fresh();
  reset();
  const release = platform.holdBusy("The folder chooser");
  const seen = [];
  p.onSwitch((e) => seen.push(e));
  await assert.rejects(globalThis.lunarHost.switchProfile("board-b"), { code: "busy" });
  assert.equal(seen.length, 1);
  assert.equal(seen[0].phase, "failed");
  assert.equal(seen[0].native, true, "the failure of the native path is flagged for the board to show");
  assert.equal(sent.length, 0);
  release();
  await assert.rejects(p.switchProfile(""), { code: "invalid_selection" });
  assert.equal(seen.at(-1).phase, "failed", "an invalid selection reaches the hooks too");
});

test("a page whose board failed to load is not ready", async () => {
  const p = await fresh();
  reset();
  p.pageFailed();
  assert.equal(root.dataset.profileReady, "failed");
  assert.ok(events.includes("lunar:profile-failed"));
});

test("the fence is up before the started listeners run and through the saves", async () => {
  const p = await fresh();
  reset();
  reply = () => [200, { id: "board-b", changed: true, generation: 2 }];
  let atStart = null;
  let atSave = null;
  const off = p.onSwitch((e) => { if (e.phase === "started") atStart = platform.switchActive(); });
  const undo = platform.beforeQuit(() => { atSave = platform.switchActive(); });
  await p.switchProfile("board-b");
  assert.equal(atStart, true);
  assert.equal(atSave, true);
  assert.equal(platform.switchActive(), true, "and after the commit");
  off(); undo();
  root.inert = false;
});

test("a conversation to open is bound to the activation, not to a clock", async (t) => {
  const p = await fresh();
  reset();
  // The save and the app's answer both outlast any former expiry.
  const realNow = Date.now;
  const baseFetch = globalThis.fetch;
  t.after(() => { globalThis.fetch = baseFetch; });
  let skew = 0;
  Date.now = () => realNow() + skew;
  const undo = platform.beforeQuit(() => { skew += 61500; });
  globalThis.fetch = async (path, options = {}) => {
    sent.push({ path, method: options.method ?? "GET", body: options.body });
    if (path.endsWith("/switch")) skew += 61500;
    return { ok: true, status: 200, json: async () => (path === "/api/session" ? { token: "t" } : { id: "board-b", changed: true, generation: 2 }) };
  };
  try {
    await p.switchProfile("board-b", { open: { card: "c7", run: "r7" } });
    const pending = JSON.parse(store.get("lunar.pending-open"));
    assert.deepEqual([pending.profile, pending.card, pending.run, pending.after], ["board-b", "c7", "r7", 1]);
    assert.equal("at" in pending, false, "no expiry; the page served for a later generation takes it");
  } finally {
    Date.now = realNow;
    undo();
    root.inert = false;
  }
});

// A sign-in as the Settings row starts one; `started` counts the flows asked for.
async function signIns() {
  const { runtimeActions } = await import(`../../cmd/lunar/web/adapter.js?v=${version}`);
  const started = () => sent.filter((s) => s.path.endsWith("/start")).length;
  return { runtimeActions, started };
}
const signedIn = (path) => (path.endsWith("/start") ? [201, { flow: "f", nonce: "n", done: true, event: { kind: "success" } }] : null);
const creations = () => sent.filter((s) => s.path === "/api/desktop/profiles" && s.method === "POST").length;

test("create is refused before anything is made while a sign-in runs", async () => {
  const p = await fresh();
  reset();
  reply = (path) => {
    if (path === "/api/desktop/profiles") return [201, { id: "board-n", name: "new", available: true }];
    return path.endsWith("/switch") ? [200, { id: "board-n", changed: true, generation: 2 }] : null;
  };
  const release = platform.holdBusy("A runtime sign-in");
  await assert.rejects(p.createAndSwitch("new"), (e) => e.code === "busy" && !e.created
    && e.message === "A runtime sign-in is still open. Finish or cancel it, then try again. No profile was created.");
  assert.equal(creations(), 0);
  release();
  assert.equal((await p.createAndSwitch("new")).changed, true);
  assert.equal(creations(), 1);
  root.inert = false;
});

test("a sign-in asked for while a profile is made starts once that settles, or never if cancelled", async (t) => {
  t.mock.method(console, "warn", () => {});
  const p = await fresh();
  reset();
  const { runtimeActions, started } = await signIns();
  let kept, dropped, cancelled;
  const events = [];
  reply = (path) => {
    if (path === "/api/desktop/profiles") {
      // Asked while the profile is being made.
      kept = runtimeActions.login("codex", { onEvent: (event) => events.push(event) });
      dropped = assert.rejects(runtimeActions.login("claude"), { code: "cancelled" });
      cancelled = runtimeActions.cancelLogin("claude");
      return [201, { id: "board-n", name: "new", available: true }];
    }
    if (path.endsWith("/switch")) {
      assert.equal(started(), 0, "no flow while the switch is asked");
      return [409, { error: "profile_unavailable" }];
    }
    return signedIn(path);
  };
  await assert.rejects(p.createAndSwitch("new"), (e) => e.code === "unavailable" && e.created.id === "board-n");
  await cancelled;
  await dropped;
  await kept;
  assert.equal(started(), 1);
  assert.equal(events[0].detail, "Sign-in starts once the new profile is ready.");
  assert.equal(platform.busyReason(), null);
});

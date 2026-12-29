import assert from "node:assert/strict";
import { test } from "node:test";
import { baseline, prefsKey, readPrefs, transitions, writePrefs } from "../../cmd/lunar/web/notify-model.js";

const both = { input: true, finish: true };
const run = (activity, id = "r1") => ({ id, cardId: `card-${id}`, activity });
const between = (was, now, prefs = both, background = true) => transitions(baseline(null, was), now, prefs, background);
const input = { kind: "input", runId: "r1", cardId: "card-r1" };
const finish = { kind: "finish", runId: "r1", cardId: "card-r1" };

test("the first read only sets the baseline", () => {
  assert.deepEqual(transitions(null, [run("attention"), run("idle", "r2")], both, true), []);
});

test("coming to need input notifies once", () => {
  for (const was of ["starting", "idle", "working", "disconnected"]) {
    assert.deepEqual(between([run(was)], [run("attention")]), [input], was);
  }
  assert.deepEqual(between([run("attention")], [run("attention")]), []);
  assert.deepEqual(between([], [run("attention")]), [input], "a run that appeared since");
});

test("working to idle is a finished turn", () => {
  assert.deepEqual(between([run("working")], [run("idle")]), [finish]);
  for (const was of ["starting", "idle", "attention", "disconnected"]) {
    assert.deepEqual(between([run(was)], [run("idle")]), [], was);
  }
});

test("only a working run finishes by vanishing", () => {
  assert.deepEqual(between([run("working")], []), [finish]);
  for (const was of ["starting", "idle", "attention", "disconnected"]) {
    assert.deepEqual(between([run(was)], []), [], was);
  }
});

test("a disconnected run has not finished", () => {
  assert.deepEqual(between([run("working")], [run("disconnected")]), []);
});

test("a failed read notifies of nothing and keeps the baseline", () => {
  const before = baseline(null, [run("working")]);
  assert.deepEqual(transitions(before, null, both, true), []);
  const after = baseline(before, null);
  assert.equal(after, before);
  assert.deepEqual(transitions(after, [run("idle")], both, true), [finish]);
  assert.equal(baseline(null, null), null);
});

test("each kind follows its own preference", () => {
  const was = [run("working"), run("working", "r2")];
  const now = [run("attention"), run("idle", "r2")];
  const kinds = (prefs) => between(was, now, prefs).map((found) => found.kind);
  assert.deepEqual(kinds(both), ["input", "finish"]);
  assert.deepEqual(kinds({ input: true, finish: false }), ["input"]);
  assert.deepEqual(kinds({ input: false, finish: true }), ["finish"]);
  assert.deepEqual(kinds({ input: false, finish: false }), []);
});

test("nothing notifies in the foreground", () => {
  assert.deepEqual(between([run("working")], [run("attention")], both, false), []);
  assert.deepEqual(between([run("working")], [run("idle")], both, false), []);
  assert.deepEqual(between([run("working")], [], both, false), []);
});

test("preferences are kept by Lunar instance and default to off", () => {
  const held = new Map();
  const storage = () => ({ getItem: (key) => held.get(key) ?? null, setItem: (key, value) => held.set(key, value) });
  const off = { input: false, finish: false };
  assert.deepEqual(readPrefs(storage, "a"), off);
  writePrefs(storage, "a", { input: true, finish: false });
  assert.deepEqual(readPrefs(storage, "a"), { input: true, finish: false });
  assert.deepEqual(readPrefs(storage, "b"), off);
  for (const bad of ["{", "null", "1", '{"input":"yes","finish":1}']) {
    held.set(prefsKey("a"), bad);
    assert.deepEqual(readPrefs(storage, "a"), off, bad);
  }
});

test("storage that throws reads as off", () => {
  const storage = () => { throw new Error("denied"); };
  writePrefs(storage, "a", both);
  assert.deepEqual(readPrefs(storage, "a"), { input: false, finish: false });
});

const remote = (activity, machine, { paused, prompt } = {}) => ({
  ...run(activity), cardId: `card-${machine}`,
  notification: { machine, label: machine, paused, prompt },
});

test("a multi-batch replay reports only the reconciled result", () => {
  let before = baseline(null, [remote("working", "lab"), remote("idle", "spare")]);
  for (const activity of ["disconnected", "attention", "idle", "working"]) {
    const next = [remote(activity, "lab", { paused: true }), remote(activity, "spare", { paused: true })];
    assert.deepEqual(transitions(before, next, both, true), []);
    before = baseline(before, next);
  }
  const current = [remote("idle", "lab"), remote("idle", "spare")];
  assert.deepEqual(transitions(before, current, both, true), [{
    ...finish, cardId: "card-lab", key: "remote:lab:r1", remote: current[0].notification, verifyEnd: false,
  }]);
  assert.deepEqual(transitions(baseline(before, current), current, both, true), []);
});

test("only the outstanding question on each machine can notify across replay", () => {
  const last = [remote("attention", "lab", { prompt: "q1" }), remote("working", "spare")];
  const paused = last.map((entry) => remote("attention", entry.notification.machine, { paused: true, prompt: "already resolved" }));
  const before = baseline(baseline(null, last), paused);
  const current = [last[0], remote("attention", "spare", { prompt: "q2" })];
  const got = transitions(before, current, both, true);
  assert.equal(got.length, 1);
  assert.equal(got[0].key, "remote:spare:r1");
  assert.equal(got[0].cardId, "card-spare");
  assert.deepEqual(transitions(before, current, both, false), []);
  assert.deepEqual(transitions(baseline(before, current), current, both, true), []);
});

test("browser notices name the target and open the original card and run", async (t) => {
  const notices = [];
  const clicks = [];
  class TestNotification {
    static permission = "granted";
    constructor(title, options) {
      Object.assign(this, { title, ...options });
      notices.push(this);
    }
    close() {}
  }
  for (const [key, value] of Object.entries({
    Notification: TestNotification,
    addEventListener() {},
    window: { Notification: TestNotification, addEventListener() {}, focus() {} },
    document: { hidden: false, hasFocus: () => false, addEventListener() {} },
    localStorage: { getItem: () => JSON.stringify(both) },
    fetch: async (path) => {
      if (path === "/api/session") return { ok: true, json: async () => ({ token: "test" }) };
      const ends = {
        "/api/cards/card-lab/runs/r1": { machine: "lab", reason: "exited" },
        "/api/cards/card-spare/runs/r1": { machine: "spare", reason: "orphaned" },
      };
      assert.ok(ends[path], path);
      const { machine, reason } = ends[path];
      return { ok: true, json: async () => ({ run: { state: "ended", endReason: reason, remote: { machine } } }) };
    },
  })) {
    const descriptor = Object.getOwnPropertyDescriptor(globalThis, key);
    Object.defineProperty(globalThis, key, { configurable: true, value });
    t.after(() => {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor);
      else delete globalThis[key];
    });
  }
  const { createNotifications } = await import("../../cmd/lunar/web/notify.js");
  const notify = createNotifications({
    loadSettings: async () => ({ instance: "board" }),
    cardTitle: async (cardId) => `Title for ${cardId}`,
    open: (cardId, runId) => clicks.push([cardId, runId]),
  });
  await new Promise(setImmediate);
  notify.observe([remote("working", "lab"), remote("working", "spare")]);
  notify.observe([remote("attention", "lab", { prompt: "q" }), remote("idle", "spare")]);
  await new Promise(setImmediate);
  assert.deepEqual(notices.map(({ title, body, tag }) => [title, body, tag]), [
    ["Needs your input", "Title for card-lab · lab", "board:remote:lab:r1"],
    ["Agent finished", "Title for card-spare · spare", "board:remote:spare:r1"],
  ]);
  for (const notice of notices) notice.onclick();
  assert.deepEqual(clicks, [["card-lab", "r1"], ["card-spare", "r1"]]);

  notify.observe([remote("working", "lab"), remote("working", "spare")]);
  notify.observe([]);
  await new Promise(setImmediate);
  assert.equal(notices.length, 3);
  assert.equal(notices[2].tag, "board:remote:lab:r1");
  assert.equal(notices[2].title, "Agent finished");
  notices[2].onclick();
  assert.deepEqual(clicks[2], ["card-lab", "r1"]);
});

test("async requests notify once each while working, including after remote catch-up", () => {
  for (const remote of [false, true]) {
    const open = (questionIds, paused = false) => ({
      ...run("working"), questionIds,
      ...(remote && { notification: { machine: "m1", paused } }),
    });
    const was = [open(["old"])];
    const now = [open(["old", "q1", "q2"])];
    const ids = (found) => found.map(({ kind, questionId }) => [kind, questionId]);
    assert.deepEqual(ids(between(was, now, both, false)), [["input", "q1"], ["input", "q2"]]);
    assert.deepEqual(between(now, now), []);
    assert.deepEqual(between(was, now, { input: false, finish: true }), []);
    assert.deepEqual(transitions(null, now, both, true), []);
    if (remote) {
      const paused = [open([], true)];
      assert.deepEqual(between(was, paused), []);
      const held = baseline(baseline(null, was), paused);
      assert.deepEqual(transitions(held, was, both, true), []);
      assert.deepEqual(ids(transitions(held, now, both, true)), [["input", "q1"], ["input", "q2"]]);
    }
  }
});

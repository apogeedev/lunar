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

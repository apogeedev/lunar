// What the Mac app's page keeps in the profile, and when it counts as stored.
import assert from "node:assert/strict";
import { test } from "node:test";
import { desktopRecords, unsavedText } from "../../cmd/lunar/web/desktop-state.js";
import { claim, edit, launchDestination, launcherPrefs, memoryOn, remoteSelection } from "../../cmd/lunar/web/launch-model.js";

console.warn = () => {};
const tick = () => new Promise((resolve) => setImmediate(resolve));

// A profile whose answers the test can hold back or turn into failures.
function profile(initial = []) {
  const stored = new Map(initial.map((record) => [`${record.kind}/${record.id}`, record]));
  const held = [];
  const sent = [];
  const timers = [];
  const self = {
    stored, sent, timers, hold: false, fail: null,
    async save(change) {
      sent.push(change);
      if (self.hold) await new Promise((resolve) => held.push(resolve));
      if (self.fail?.(change)) throw Object.assign(new Error("disk full"), { code: self.code });
      if (change.value) stored.set(`${change.kind}/${change.id}`, structuredClone(change));
      else stored.delete(`${change.kind}/${change.id}`);
    },
    async release() { held.shift()(); await tick(); },
    memory: () => memoryOn(desktopRecords([...stored.values()], (change) => self.save(change),
      { later: (run) => timers.push(run), cancel: () => { timers.length = 0; } })),
  };
  return self;
}

test("what was typed right before saving is found by the next page", async () => {
  const app = profile();
  const memory = app.memory();
  memory.saveCardText("", "for Unassigned");
  memory.saveCardText("atlas", "for Atlas");
  memory.saveBugReportText("it broke");
  memory.savePrefs({ folderId: 2, runtime: "codex", models: { codex: { model: "m", effort: "low" } } });
  memory.saveDraft("c1", { text: "prompt", rev: "1", pending: [{ key: "k", rev: "1" }] });
  assert.equal(memory.cardText("atlas"), "for Atlas"); // at once
  await memory.allSaved();
  const next = app.memory();
  assert.deepEqual([next.cardText(""), next.cardText("atlas"), next.bugReportText()], ["for Unassigned", "for Atlas", "it broke"]);
  assert.deepEqual(next.prefs(), { folderId: 2, runtime: "codex", models: { codex: { model: "m", effort: "low" } } });
  assert.deepEqual(next.draft("c1"), { text: "prompt", rev: "1", pending: [{ key: "k", rev: "1" }] });
  assert.deepEqual(next.pending(), ["c1"]);
});

test("local and SSH destination edits save their own preferences across reopened pages", async () => {
  const app = profile();
  const local = { folderId: 2, runtime: "codex", models: { codex: { model: "local", effort: "low" } } };
  const first = { runtime: "claude", models: { claude: { model: "first", effort: "high" } } };
  const second = { runtime: "codex", models: { codex: { model: "second", effort: "medium" } } };
  const remote1 = remoteSelection("m1", "t1");
  const remote2 = remoteSelection("m2", "t2");
  const save = async (change, machineChoice, expected) => {
    const memory = app.memory();
    const prefs = memory.prefs();
    memory.savePrefs(launcherPrefs(prefs, { ...prefs, ...change }, machineChoice));
    await memory.allSaved();
    assert.deepEqual(JSON.parse(JSON.stringify(app.sent.at(-1))), { kind: "launch", id: "", value: expected });
  };
  await save({ folderId: 1, remote: null }, undefined, { folderId: 1, runtime: "", models: {}, remote: null });
  await save({ ...local, remote: null }, undefined, { ...local, remote: null });
  await save({ remote: remote1 }, first, { ...local, remote: remote1, machines: { m1: first } });
  const machines = { m1: first, m2: second };
  await save({ remote: remote2 }, second, { ...local, remote: remote2, machines });
  assert.deepEqual(launchDestination(app.memory().prefs()), { targetId: "t2" });
  await save({ remote: null }, undefined, { ...local, remote: null, machines });
  assert.deepEqual(app.memory().prefs(), { ...local, machines });
  assert.deepEqual(launchDestination(app.memory().prefs()), { folderId: 2 });
  await save({ remote: remote1 }, app.memory().prefs().machines.m1, { ...local, remote: remote1, machines });
});

test("a cleared text does not come back, also if its last save is still under way", async () => {
  const app = profile();
  const memory = app.memory();
  app.hold = true;
  memory.saveCardText("atlas", "typed");
  await tick();
  memory.saveCardText("atlas", ""); // cancelled, or sent
  let done = false;
  const saved = memory.allSaved().then(() => { done = true; });
  await app.release();
  assert.equal(app.stored.size, 1); // only now is the typed text there
  assert.equal(done, false);
  await app.release();
  await saved;
  assert.equal(app.stored.size, 0);
  assert.equal(app.memory().cardText("atlas"), "");
});

test("an answer after newer edits leaves them, and only the latest is sent", async () => {
  const app = profile();
  const memory = app.memory();
  app.hold = true;
  memory.saveBugReportText("a");
  await tick();
  for (const text of ["ab", "abc", "abcd"]) memory.saveBugReportText(text);
  await app.release();
  assert.equal(memory.bugReportText(), "abcd");
  assert.equal(app.sent.length, 2); // one at a time
  await app.release();
  await memory.allSaved();
  assert.deepEqual(app.sent.map(({ value }) => value.text), ["a", "abcd"]);
  assert.equal(app.memory().bugReportText(), "abcd");
});

test("a failed save is reported, keeps the text and can be repeated", async () => {
  const app = profile();
  const memory = app.memory();
  app.fail = ({ kind }) => kind === "card";
  memory.saveCardText("atlas", "kept");
  memory.saveDraft("c1", { text: "prompt", rev: "1" });
  await assert.rejects(memory.allSaved(), { message: "disk full" });
  await memory.draftSaved("c1"); // another record's failure is not its own
  assert.equal(app.memory().draft("c1").text, "prompt");
  assert.equal(memory.cardText("atlas"), "kept");
  assert.equal(app.timers.length, 1);
  app.fail = null;
  await app.timers[0](); // by itself, later
  assert.equal(app.memory().cardText("atlas"), "kept");
  await memory.allSaved();
  assert.equal(app.timers.length, 0);
});

test("a claimed launch key is stored before the launch, and found for the retry", async () => {
  const app = profile();
  const memory = app.memory();
  memory.update("c1", (draft) => edit(draft, "go", "r1"));
  const first = claim(memory.draft("c1"), "go", "r1", () => "key-1");
  memory.saveDraft("c1", first.draft);
  app.fail = () => true;
  await assert.rejects(memory.draftSaved("c1")); // so nothing is launched
  app.fail = null;
  await memory.draftSaved("c1");
  // The answer is lost and the app quits.
  const next = app.memory();
  assert.equal(claim(next.draft("c1"), "go", "r1", () => "key-2").key, "key-1");
});

test("saving with nothing to save ends, again and again", async () => {
  const memory = profile().memory();
  await memory.allSaved();
  await memory.draftSaved("none");
  memory.saveCardText("", "x");
  await memory.allSaved();
});

test("the person is told when a text is too long", () => {
  assert.match(unsavedText({ code: "too_large" }), /too long/);
  assert.match(unsavedText(new Error("500")), /couldn’t save/);
});

// What the Mac app's page keeps in the profile, and when it counts as stored.
import assert from "node:assert/strict";
import { test } from "node:test";
import { desktopRecords, unsavedText } from "../../cmd/lunar/web/desktop-state.js";
import { claim, createMemory, edit, launchDestination, launcherPrefs, memoryOn, remoteSelection } from "../../cmd/lunar/web/launch-model.js";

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

test("collapsed lanes survive a profile page change and expanding deletes the record", async () => {
  const app = profile();
  const other = profile();
  const memory = app.memory();
  memory.saveLaneCollapsed("atlas", true);
  memory.saveLaneCollapsed("", true);
  await memory.allSaved();
  assert.deepEqual(other.memory().collapsedLanes(), []);
  const next = app.memory();
  assert.deepEqual(next.collapsedLanes().sort(), ["", "atlas"]);
  next.saveLaneCollapsed("atlas", false);
  await next.allSaved();
  assert.deepEqual(app.sent.at(-1), { kind: "lane", id: "atlas", value: null });
  assert.deepEqual(app.memory().collapsedLanes(), [""]);
});

test("browser tabs save individual lanes under their board instance", () => {
  const keys = new Map();
  const storage = {
    get length() { return keys.size; },
    key: (i) => [...keys.keys()][i],
    getItem: (key) => keys.get(key),
    setItem: (key, value) => keys.set(key, value),
    removeItem: (key) => keys.delete(key),
  };
  const page = (instance = "one") => createMemory(() => storage, instance);
  const first = page(), second = page();
  first.saveLaneCollapsed("atlas", true);
  second.saveLaneCollapsed("", true);
  assert.deepEqual(page().collapsedLanes().sort(), ["", "atlas"]);
  assert.deepEqual(page("two").collapsedLanes(), []);
  second.saveLaneCollapsed("atlas", false);
  assert.deepEqual(page().collapsedLanes(), [""]);
  assert.deepEqual([...keys], [["lunar.lane.one.", '{"collapsed":true}']]);
});

test("local and SSH destinations share agent preferences across reopened pages", async () => {
  const remote1 = remoteSelection("m1", "t1");
  const remote2 = remoteSelection("m2", "t2");
  const initial = { folderId: 2, runtime: "codex", models: { codex: { model: "initial", effort: "low" } } };
  const app = profile([{ kind: "launch", id: "", value: {
    ...initial, machines: { m1: { runtime: "claude", models: { claude: { model: "old" } } } },
  } }]);
  assert.deepEqual(app.memory().prefs(), initial);
  const save = async (change, expected) => {
    const memory = app.memory();
    const prefs = memory.prefs();
    memory.savePrefs(launcherPrefs(prefs, { ...prefs, ...change }));
    await memory.allSaved();
    assert.deepEqual(JSON.parse(JSON.stringify(app.sent.at(-1))), { kind: "launch", id: "", value: expected });
  };
  await save({ remote: remote1 }, { ...initial, remote: remote1 });
  const claude = { claude: { model: "shared", effort: "high" } };
  const shared = { ...initial, runtime: "claude", models: { ...initial.models, ...claude } };
  await save({ runtime: "claude", models: claude }, { ...shared, remote: remote1 });
  await save({ remote: remote2 }, { ...shared, remote: remote2 });
  assert.deepEqual(launchDestination(app.memory().prefs()), { targetId: "t2" });
  await save({ remote: null }, { ...shared, remote: null });
  assert.deepEqual(app.memory().prefs(), shared);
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

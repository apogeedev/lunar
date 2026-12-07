import assert from "node:assert/strict";
import { test } from "node:test";
import { createMemory, isBlank, modelGroups, select, settle } from "../../cmd/lunar/web/launch-model.js";

const row = (id, models, extra = {}) => ({
  id, name: id, install: { state: "installed" }, version: { state: "supported" }, auth: { state: "signed_in" },
  models: { state: "listed", groups: [{ provider: "", models }] }, ...extra,
});
const rows = [
  row("claude", [{ key: "a", name: "A", efforts: ["low", "medium", "high"] }, { key: "b", name: "B", efforts: [] }]),
  row("codex", [{ key: "c", name: "C", efforts: ["minimal", "xhigh"], defaultEffort: "xhigh" }, { key: "d", name: "D", efforts: ["low"] }]),
  row("opencode", [{ key: "e", name: "E" }], { auth: { state: "signed_out" } }),
];

const fakeStorage = () => {
  const values = new Map();
  return {
    getItem: (k) => values.get(k) ?? null,
    setItem: (k, v) => values.set(k, v),
    removeItem: (k) => values.delete(k),
    key: (i) => [...values.keys()][i],
    get length() { return values.size; },
    values,
  };
};

test("a missing or outdated selection gets a valid default", () => {
  const first = select(rows, { runtime: "", models: {} });
  assert.deepEqual([first.runtime, first.model, first.effort], ["claude", "a", "medium"]);
  const gone = select(rows, { runtime: "opencode", models: { claude: { model: "retired", effort: "max" } } });
  assert.deepEqual([gone.runtime, gone.model, gone.effort], ["claude", "a", "medium"]);
  assert.equal(select(rows, { runtime: "codex", models: {} }).effort, "xhigh");
});

test("each runtime keeps its own model, and each model validates the effort", () => {
  const models = { claude: { model: "a", effort: "high" }, codex: { model: "d", effort: "high" } };
  const claude = select(rows, { runtime: "claude", models });
  assert.deepEqual([claude.model, claude.effort], ["a", "high"]);
  const codex = select(rows, { runtime: "codex", models });
  assert.deepEqual([codex.model, codex.effort], ["d", "low"]);
  const plain = select(rows, { runtime: "claude", models: { claude: { model: "b", effort: "high" } } });
  assert.deepEqual([plain.efforts, plain.effort], [[], ""]);
});

test("only a ready runtime can be chosen", () => {
  assert.deepEqual(select(rows, { models: {} }).runtimes.map((r) => r.ready), [true, true, false]);
  const none = select([rows[2]], { runtime: "opencode", models: {} });
  assert.deepEqual([none.runtime, none.model], ["", ""]);
});

test("every model is offered, past the nine Settings shows first", () => {
  const many = Array.from({ length: 12 }, (_, i) => ({ key: `m${i}`, name: `M${i}` }));
  const split = { models: { groups: [{ id: "p", provider: "P", models: many.slice(0, 9) }, { id: "p", provider: "P", models: many.slice(9) }] } };
  const groups = modelGroups(split);
  assert.equal(groups.length, 1);
  assert.equal(groups[0].models.length, 12);
});

test("drafts are kept apart by card and instance, and bad JSON is ignored", () => {
  const storage = fakeStorage();
  const one = createMemory(() => storage, "one");
  one.saveDraft("x", { text: "for x" });
  one.saveDraft("y", { text: "for y" });
  assert.equal(one.draft("x").text, "for x");
  assert.equal(createMemory(() => storage, "two").draft("x").text, "");
  storage.values.set("lunar.draft.one.x", "{nonsense");
  storage.values.set("lunar.launch.one", "[1]");
  assert.equal(one.draft("x").text, "");
  assert.deepEqual(one.prefs(), { folderId: null, runtime: "", models: {} });
  assert.equal(one.draft("y").text, "for y");
});

test("unavailable storage keeps values for the page", () => {
  const memory = createMemory(() => { throw new Error("denied"); }, "i");
  memory.saveDraft("x", { text: "kept", sent: { run: "r", text: "kept" } });
  memory.savePrefs({ folderId: 1, runtime: "codex", models: {} });
  assert.equal(memory.draft("x").text, "kept");
  assert.equal(memory.prefs().runtime, "codex");
  assert.deepEqual(memory.pending(), ["x"]);
  memory.saveDraft("x", null);
  assert.equal(memory.draft("x").text, "");
});

test("only the delivered prompt is cleared", () => {
  const draft = { text: "go", sent: { run: "r", text: "go" } };
  const view = (kickoff, state = "ready", id = "r") => ({ run: { id, state }, kickoff: { state: kickoff } });
  assert.equal(settle(draft, view("delivered")), null);
  assert.deepEqual(settle({ ...draft, text: "go on" }, view("delivered")), { text: "go on" });
  for (const waiting of ["queued", "sending", "unknown"]) assert.equal(settle(draft, view(waiting)), draft);
  assert.equal(settle(draft, view("sending", "ended")), draft);
  assert.deepEqual(settle(draft, view("unknown", "ended")), { text: "go" });
  assert.deepEqual(settle(draft, view("cancelled")), { text: "go" });
  assert.equal(settle(draft, view("delivered", "ready", "other")), draft);
});

test("blankness matches the server", () => {
  assert.ok(isBlank(" \n\t\u0085"));
  assert.ok(!isBlank("﻿"));
});

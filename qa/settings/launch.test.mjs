import assert from "node:assert/strict";
import { test } from "node:test";
import { claim, createMemory, edit, follow, isBlank, keepShown, launchDestination, modelGroups, remoteSelection, select, selectRemote, settle } from "../../cmd/lunar/web/launch-model.js";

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

test("a model change keeps the effort on screen, chosen or defaulted", () => {
  const offered = [row("claude", [
    { key: "a", efforts: ["low", "medium", "high"] },
    { key: "b", efforts: ["low", "medium", "max"], defaultEffort: "max" },
    { key: "none", efforts: [] },
    { key: "c", efforts: ["tiny", "low"], defaultEffort: "low" },
  ])];
  let models = { codex: { model: "d", effort: "low" } };
  const change = (value) => {
    models = keepShown(models, select(offered, { runtime: "claude", models }), value);
    const { model, effort } = select(offered, { runtime: "claude", models });
    return [model, effort];
  };
  assert.deepEqual(change({ model: "b" }), ["b", "medium"]);
  assert.deepEqual(change({ model: "none" }), ["none", ""]);
  assert.deepEqual(change({ model: "a" }), ["a", "medium"]);
  assert.deepEqual(change({ effort: "high" }), ["a", "high"]);
  // Not supported, so the model's default.
  assert.deepEqual(change({ model: "c" }), ["c", "low"]);
  assert.deepEqual(models.codex, { model: "d", effort: "low" });
});

test("only a ready runtime can be chosen", () => {
  assert.deepEqual(select(rows, { models: {} }).runtimes.map((r) => r.ready), [true, true, false]);
  const none = select([rows[2]], { runtime: "opencode", models: {} });
  assert.deepEqual([none.runtime, none.model], ["", ""]);
});

test("strict local selection keeps an unavailable runtime, model or effort", () => {
  const strict = (runtime, model, effort) => select(rows, { runtime, models: { [runtime]: { model, effort } } }, undefined, true);
  const unready = strict("opencode", "e", "");
  assert.deepEqual([unready.runtime, unready.model], ["opencode", ""]);
  assert.equal(unready.runtimes.find((r) => r.id === "opencode").status, "Signed out");
  const absent = strict("missing", "e", "");
  assert.deepEqual([absent.runtime, absent.model], ["missing", ""]);
  assert.equal(absent.runtimes.find((r) => r.id === "missing").ready, false);
  const missingModel = strict("claude", "retired", "high");
  assert.deepEqual([missingModel.runtime, missingModel.model], ["claude", ""]);
  const badEffort = strict("claude", "a", "max");
  assert.deepEqual([badEffort.model, badEffort.effort, badEffort.incompatibleEffort], ["a", "", true]);
  const fixed = strict("claude", "a", "high");
  assert.deepEqual([fixed.model, fixed.effort, fixed.incompatibleEffort], ["a", "high", false]);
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

test("malformed draft metadata is left out, and valid launch keys stay", () => {
  const storage = fakeStorage();
  const memory = createMemory(() => storage, "i");
  const read = (saved) => {
    storage.values.set("lunar.draft.i.x", JSON.stringify(saved));
    return memory.draft("x");
  };
  for (const pending of [{}, [null], "k", 1, [{ key: 2, rev: "1" }], [{ key: "k" }]]) {
    assert.deepEqual(read({ text: "kept", rev: "1", pending }), { text: "kept", rev: "1" });
  }
  assert.deepEqual(read({ text: "kept", rev: 5 }), { text: "kept" });
  assert.deepEqual(read({ text: "kept", rev: "1", pending: [null, { key: "k", rev: "1", run: {} }] }),
    { text: "kept", rev: "1", pending: [{ key: "k", rev: "1" }] });
  assert.deepEqual(read({ text: 3, pending: [{ key: "k", rev: "1", run: "r" }] }),
    { text: "", pending: [{ key: "k", rev: "1", run: "r" }] });
});

test("unavailable storage keeps values for the page", () => {
  const memory = createMemory(() => { throw new Error("denied"); }, "i");
  memory.saveDraft("x", { text: "kept", pending: [{ key: "k", rev: "1", run: "r" }] });
  memory.savePrefs({ folderId: 1, runtime: "codex", models: {} });
  assert.equal(memory.draft("x").text, "kept");
  assert.equal(memory.prefs().runtime, "codex");
  assert.deepEqual(memory.pending(), ["x"]);
  memory.saveDraft("x", null);
  assert.equal(memory.draft("x").text, "");
});

test("New card texts are kept per project and instance until cleared", () => {
  const storage = fakeStorage();
  const memory = createMemory(() => storage, "i");
  memory.saveCardText("alpha", "for alpha\n  indented");
  memory.saveCardText("", "for Unassigned");
  const later = createMemory(() => storage, "i"); // as after a reload
  assert.equal(later.cardText("alpha"), "for alpha\n  indented");
  assert.equal(later.cardText(""), "for Unassigned");
  assert.equal(later.cardText("beta"), "");
  assert.equal(createMemory(() => storage, "j").cardText("alpha"), "");
  memory.saveCardText("alpha", "");
  assert.equal(later.cardText("alpha"), "");
  assert.equal(later.cardText(""), "for Unassigned");
  assert.equal(storage.values.size, 1);
  storage.values.set("lunar.card.i.alpha", '{"text":3}');
  assert.equal(later.cardText("alpha"), "");
});

test("New card texts never mix with the prompts of cards", () => {
  for (const storage of [fakeStorage(), null]) {
    const memory = createMemory(() => storage, "i");
    const draft = { text: "prompt", rev: "1", pending: [{ key: "k", rev: "1" }] };
    memory.saveDraft("same", draft);
    memory.saveCardText("same", "card text");
    memory.saveCardText("other", "card text");
    assert.deepEqual(memory.draft("same"), draft);
    assert.equal(memory.draft("other").text, "");
    assert.deepEqual(memory.pending(), ["same"]);
    memory.saveCardText("same", "");
    assert.deepEqual(memory.draft("same"), draft);
    memory.saveDraft("other", null);
    assert.equal(memory.cardText("other"), "card text");
  }
});

test("unavailable storage keeps New card texts for the page", () => {
  const memory = createMemory(() => { throw new Error("denied"); }, "i");
  memory.saveCardText("alpha", "kept");
  assert.equal(memory.cardText("alpha"), "kept");
  assert.equal(memory.cardText(""), "");
  memory.saveCardText("alpha", "");
  assert.equal(memory.cardText("alpha"), "");
});

test("the bug report text is kept per instance until cleared", () => {
  const storage = fakeStorage();
  const memory = createMemory(() => storage, "i");
  assert.equal(memory.bugReportText(), "");
  memory.saveBugReportText("It broke\n  twice\n");
  const later = createMemory(() => storage, "i"); // as after a reload
  assert.equal(later.bugReportText(), "It broke\n  twice\n");
  assert.equal(createMemory(() => storage, "j").bugReportText(), "");
  memory.saveBugReportText("");
  assert.equal(later.bugReportText(), "");
  assert.equal(storage.values.size, 0);
  storage.values.set("lunar.bug-report.i", '{"text":3}');
  assert.equal(later.bugReportText(), "");
});

test("the bug report text never mixes with prompts or New card texts", () => {
  for (const storage of [fakeStorage(), null]) {
    const memory = createMemory(() => storage, "i");
    const draft = { text: "prompt", rev: "1", pending: [{ key: "k", rev: "1" }] };
    memory.saveDraft("", draft);
    memory.saveCardText("", "card text");
    memory.saveBugReportText("report");
    assert.deepEqual(memory.draft(""), draft);
    assert.equal(memory.cardText(""), "card text");
    assert.deepEqual(memory.pending(), [""]);
    memory.saveDraft("", null);
    memory.saveCardText("", "");
    assert.equal(memory.bugReportText(), "report");
    memory.saveCardText("", "card text");
    memory.saveBugReportText("");
    assert.equal(memory.cardText(""), "card text");
  }
});

test("unavailable storage keeps the bug report text for the page", () => {
  const memory = createMemory(() => { throw new Error("denied"); }, "i");
  memory.saveBugReportText("kept");
  assert.equal(memory.bugReportText(), "kept");
  memory.saveBugReportText("");
  assert.equal(memory.bugReportText(), "");
});

const view = (kickoff, state = "ready") => ({ run: { id: "r", state }, kickoff: { state: kickoff } });
const submitted = (text = "go") => claim(edit({ text: "" }, text, "1"), text, "1", () => "k").draft;

test("only the delivered revision is cleared", () => {
  const draft = follow(submitted(), "k", "r");
  assert.deepEqual(settle(draft, "k", view("delivered")), { text: "", rev: "1", pending: [] });
  assert.equal(settle(edit(draft, "go on", "2"), "k", view("delivered")).text, "go on");
  // Typed again, even alike, it is a new unsent prompt.
  assert.equal(settle(edit(draft, "go", "3"), "k", view("delivered")).text, "go");
  assert.equal(settle(draft, "other", view("delivered")), draft);
});

test("a revision has one launch key, and a newer one its own", () => {
  const draft = submitted();
  assert.equal(claim(draft, "go", "1", () => "other").key, "k");
  assert.equal(claim(draft, "older", "1", () => "other"), null);
  // A replacement with the same words is not the revision that was shown.
  assert.equal(claim(edit(draft, "go", "2"), "go", "1", () => "other"), null);
  // Edited away and back, it is a new revision; the first stays unsent text.
  const newer = claim(edit(edit(draft, "g", "2"), "go", "3"), "go", "3", () => "next");
  assert.deepEqual([newer.key, newer.rev, newer.draft.pending.length], ["next", "3", 1]);
  assert.equal(settle(edit(draft, "go", "3"), "k", view("delivered")).text, "go");
});

test("a submission is followed until its delivery is known", () => {
  const draft = submitted();
  for (const waiting of ["queued", "sending", "unknown"]) assert.equal(settle(draft, "k", view(waiting)), draft);
  assert.equal(settle(draft, "k", view("sending", "ended")), draft);
  for (const failed of [view("unknown", "ended"), view("cancelled")]) {
    assert.deepEqual(settle(draft, "k", failed), { text: "go", rev: "1", pending: [] });
  }
});

test("blankness matches the server", () => {
  assert.ok(isBlank(" \n\t\u0085"));
  assert.ok(!isBlank("﻿"));
});

test("remote choices use the last catalog and respect definite tool failures", () => {
  const target = remoteSelection("m1", "t1");
  const readiness = { machine: "m1", state: "known", current: true,
    tools: [{ id: "tmux", state: "ready" }],
    runtimes: [
      { id: "claude", state: "signed_out", message: "Sign-in required.", action: { kind: "sign_in" } },
      { ...rows[1], state: "ready", models: { ...rows[1].models, state: "ready" } },
      { ...rows[2], state: "ready", models: { ...rows[2].models, state: "not_checked" } },
    ] };
  const machine = { id: "m1", folders: [{ id: "t1" }], availability: "online",
    launch: { allowed: true }, readiness };
  const selected = selectRemote(target, machine, {});
  assert.deepEqual(selected.runtimes.map((r) => r.ready), [false, true, false]);
  assert.match(selected.runtimes[0].guidance, /sign in/);
  assert.deepEqual([selected.runtime, selected.model, selected.effort], ["codex", "c", "xhigh"]);

  const wanted = { runtime: "codex", models: { codex: { model: "c", effort: "xhigh" } } };
  const old = selectRemote(target, { ...machine, readiness: { ...readiness, current: false } }, wanted);
  assert.equal(old.model, "c");
  const offline = selectRemote(target, { ...machine, availability: "offline", readiness: { ...readiness, current: false } }, wanted);
  assert.equal(offline.model, "c");
  assert.equal(selectRemote(target, machine, { runtime: "claude", models: { claude: { model: "c" } } }).model, "");

  const incompatible = selectRemote(target, machine, { ...wanted, models: { codex: { model: "d", effort: "xhigh" } } });
  assert.equal(incompatible.incompatibleEffort, true);
  assert.equal(incompatible.effort, "");
  const removed = selectRemote(target, machine, { ...wanted, models: { codex: { model: "gone" } } });
  assert.equal(removed.model, "");
  assert.equal(removed.groups[0].models.length, 2);
  assert.equal(selectRemote(target, machine, { runtime: "claude" }).runtime, "claude");
});

test("remote choices reuse a remembered model and effort before the first catalog", () => {
  const target = remoteSelection("m1", "t1");
  const machine = { id: "m1", folders: [{ id: "t1" }], availability: "never_checked", launch: { allowed: true } };
  const wanted = { runtime: "codex", models: { codex: { model: "remembered", effort: "high" } } };
  const selected = selectRemote(target, machine, wanted);
  assert.deepEqual([selected.runtime, selected.model, selected.effort], ["codex", "remembered", "high"]);
  assert.equal(selected.groups[0].models[0].name, "remembered");
  assert.equal(selectRemote(target, machine, { runtime: "codex" }).model, "");
  assert.equal(selectRemote(target, { ...machine, folders: [] }, wanted).model, "");
  assert.equal(selectRemote(target, { ...machine, launch: { allowed: false, reason: "relay_consent_required" } }, wanted).model, "");
});

test("legacy machine choices are ignored and shared launcher preferences are scoped by instance", () => {
  const storage = fakeStorage();
  const memory = createMemory(() => storage, "one");
  const remote = remoteSelection("m1", "t1");
  const prefs = { folderId: 42, runtime: "claude", models: { claude: { model: "shared" } }, remote };
  memory.savePrefs({ ...prefs, machines: { m1: { runtime: "codex", models: { codex: { model: "old", effort: "high" } } } } });
  assert.deepEqual(memory.prefs(), prefs);
  assert.deepEqual(launchDestination(memory.prefs()), { targetId: "t1" });
  memory.savePrefs({ ...prefs, remote: null });
  assert.deepEqual(launchDestination(memory.prefs()), { folderId: 42 });
  assert.deepEqual(createMemory(() => storage, "two").prefs(), { folderId: null, runtime: "", models: {} });
});

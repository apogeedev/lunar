import assert from "node:assert/strict";
import test from "node:test";
import { deleteError, importFacts, rowState, transferError } from "../../cmd/lunar/web/profile-settings-model.js";

const board = (id, extra = {}) => ({ id, name: id, available: true, reason: "", ...extra });

test("the current profile can be exported, not switched to or deleted", () => {
  const profiles = [board("a"), board("b")];
  const state = rowState(profiles[0], profiles, "a");
  assert.equal(state.current, true);
  assert.equal(state.export, "");
  assert.ok(state.switch);
  assert.match(state.delete, /Switch to another profile/);
  assert.equal(state.hint, "To delete, switch to another profile first.");
});

test("another idle profile offers everything", () => {
  const profiles = [board("a"), board("b")];
  assert.deepEqual(rowState(profiles[1], profiles, "a"), { current: false, switch: "", export: "", delete: "", hint: "" });
});

test("live agents, idle ones included, turn off Delete and Export but not Switch", () => {
  const profiles = [board("a", { liveAgents: true }), board("b", { liveAgents: true })];
  const other = rowState(profiles[1], profiles, "a");
  assert.equal(other.switch, "");
  assert.match(other.export, /idle ones included/);
  assert.match(other.delete, /idle ones included/);
  assert.match(other.hint, /Switch to it and end them/);
  const current = rowState(profiles[0], profiles, "a");
  assert.match(current.export, /idle ones included/);
  assert.match(current.delete, /Switch to another profile/);
  assert.equal(current.hint, "End all agents before exporting. To delete, switch to another profile first.");
});

test("maintenance turns the current profile's export off and says so", () => {
  const profiles = [board("a", { available: false, reason: "maintenance" }), board("b")];
  const state = rowState(profiles[0], profiles, "a");
  assert.match(state.export, /maintenance/);
  assert.match(state.hint, /maintenance.*can’t be exported/);
});

test("an unavailable profile offers nothing and says why", () => {
  const profiles = [board("a"), board("b", { available: false, reason: "busy" })];
  const state = rowState(profiles[1], profiles, "a");
  for (const action of ["switch", "export", "delete"]) assert.match(state[action], /In use by another app/);
  assert.match(state.hint, /In use by another app/);
});

test("the only usable profile is kept", () => {
  const profiles = [board("a", { available: false, reason: "damaged" }), board("b")];
  assert.match(rowState(profiles[1], profiles, "x").delete, /at least one/);
});

test("Default is deleted like any other", () => {
  const profiles = [board("default", { name: "Default" }), board("b")];
  assert.equal(rowState(profiles[0], profiles, "b").delete, "");
});

test("delete refusals name the profile, and a lost answer claims nothing", () => {
  assert.match(deleteError("profile_busy", "Work"), /“Work”.*idle/);
  assert.match(deleteError("confirmation_invalid", "Work"), /Nothing was deleted/);
  assert.match(deleteError("something_new", "Work"), /couldn’t finish deleting “Work”/);
  assert.doesNotMatch(deleteError("delete_failed", "Work"), /Nothing was/);
  assert.match(deleteError(undefined, "Work", false), /couldn’t tell whether “Work” was deleted/);
});

test("transfer refusals prefer the app's words", () => {
  assert.equal(transferError({ code: "source_in_use", detail: "Quit it." }, "import"), "Quit it.");
  assert.match(transferError({ code: "name_exists" }, "import"), /already exists/);
  assert.match(transferError({}, "export"), /export didn’t finish/);
});

test("import facts give the mode and counts", () => {
  const facts = importFacts({ yolo: true, folders: 1, projects: 2, cards: 1, runs: 0, desktopData: false });
  assert.deepEqual(facts, [
    ["Permission mode", "YOLO"],
    ["Contents", "2 projects, 1 card, 0 conversations, 1 saved folder path"],
    ["Unsent text and choices", "None"],
  ]);
});

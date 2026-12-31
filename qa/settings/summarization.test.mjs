import assert from "node:assert/strict";
import { test } from "node:test";
import { missingModel, summaryChoices, summaryModelGroups, summaryModelName, summaryModelView, summaryRuntimes } from "../../cmd/lunar/web/summarization-model.js";

test("each runtime offers the same four backends and OpenCode requires a model", () => {
  assert.deepEqual(summaryChoices, [["disabled", "Disabled"], ["codex", "Codex"], ["claude", "Claude"], ["opencode", "OpenCode"]]);
  const defaults = { codex: "codex", claude: "claude", opencode: "disabled", openCodeModel: "" };
  assert.equal(missingModel(defaults), false);
  for (const [runtime] of summaryRuntimes) {
    const draft = { ...defaults, [runtime]: "opencode" };
    assert.equal(missingModel(draft), true);
    assert.equal(missingModel({ ...draft, openCodeModel: "example/org/model" }), false);
  }
});

test("captions follow the selected backend", () => {
  assert.equal(summaryModelName("codex", "Example"), "Luna");
  assert.equal(summaryModelName("claude", "Example"), "Haiku");
  assert.equal(summaryModelName("disabled", "Example"), "");
  assert.equal(summaryModelName("opencode", ""), "");
  assert.equal(summaryModelName("opencode", "Example"), "Example");
});

test("the full local OpenCode catalog is available and a missing selection keeps its key", () => {
  const models = Array.from({ length: 11 }, (_, i) => ({ key: `p/m${i}`, name: `Model ${i}` }));
  const groups = summaryModelGroups({ runtimes: [
    { id: "codex", models: { groups: [{ provider: "Codex", models: ["other"] }] } },
    { id: "opencode", models: { groups: [{ provider: "Example", models }] } },
  ] });
  const current = summaryModelView(groups, "p/m10");
  assert.equal(current.name, "Model 10");
  assert.equal(current.unavailable, false);
  assert.equal(current.menuGroups[0].label, "Example");
  assert.equal(current.menuGroups[0].items.length, 11);
  assert.deepEqual(current.menuGroups[0].items.at(-1), { value: "p/m10", label: "Model 10", selected: true });
  const missing = summaryModelView(groups, "gone/org/model");
  assert.equal(missing.name, "gone/org/model");
  assert.equal(missing.unavailable, true);
  assert.ok(missing.menuGroups[0].items.every((item) => !item.selected));
  assert.deepEqual(summaryModelView(summaryModelGroups(null), ""), { name: "", unavailable: false, menuGroups: [] });
});

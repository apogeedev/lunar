import assert from "node:assert/strict";
import { test } from "node:test";
import { FIXTURES } from "../../cmd/lunar/web/fixtures.js";
import { autoOpens, bannerText, classify, describeRow, modelPills } from "../../cmd/lunar/web/runtimes-model.js";

const summary = (name) => classify(FIXTURES[name]());
const count = (groups) => groups.reduce((n, g) => n + g.models.length, 0);

test("none installed offers install links for all three and auto-opens", () => {
  const s = summary("noneInstalled");
  assert.equal(s.state, "none_installed");
  assert.deepEqual(s.rows.map((r) => r.action.kind), ["install", "install", "install"]);
  assert.ok(s.rows.every((r) => r.action.href.startsWith("https://")));
  assert.equal(s.affected.length, 0);
  assert.equal(autoOpens(s), true);
  assert.equal(autoOpens(classify({ runtimes: [] })), false);
});

test("zero signed in asks for login; outdated shows Update required first", () => {
  assert.equal(summary("zeroLoggedIn").state, "none_ready");
  assert.equal(summary("zeroLoggedIn").rows[0].action.label, "Sign in");
  const old = summary("allOutdated");
  assert.equal(old.rows[0].status, "Update required");
  assert.equal(old.rows[0].action.kind, "update");
});

test("check failures and timeouts are distinct from signed out", () => {
  const [a, b] = summary("checkFailed").rows;
  assert.equal(a.status, "Sign-in check failed");
  assert.equal(b.status, "Sign-in check timed out");
  assert.notEqual(a.status, "Signed out");
  assert.equal(a.action.kind, "check");
});

test("one healthy and one unhealthy leaves the board with a banner naming the runtime", () => {
  const s = summary("oneHealthyOneUnhealthy");
  assert.equal(s.state, "attention");
  assert.equal(bannerText(s), "Codex needs attention.");
  assert.equal(bannerText(summary("twoUnhealthy")), "Codex and OpenCode need attention.");
});

test("an uninstalled optional CLI alone raises no warning", () => {
  const s = summary("missingOptional");
  assert.equal(s.state, "ready");
  assert.equal(s.affected.length, 0);
  assert.equal(bannerText(s), "");
});

test("model catalog timeout has its own Retry and is not an attention state", () => {
  const s = summary("modelTimeout");
  assert.equal(s.state, "ready");
  assert.equal(s.rows[0].action.label, "Retry");
  assert.equal(s.rows[0].note, "Model list timed out.");
  assert.equal(s.rows[0].pills.total, 0);
});

test("all ready shows Ready with no action", () => {
  const s = summary("allReady");
  assert.ok(s.rows.every((r) => r.status === "Ready" && r.action === null));
});

test("pills: nine shows all, no disclosure", () => {
  const p = describeRow(FIXTURES.models9().runtimes[0]).pills;
  assert.equal(p.total, 9);
  assert.equal(count(p.visible), 9);
  assert.equal(count(p.hidden), 0);
});

test("pills: ten and twelve show exactly nine, the rest hidden in order", () => {
  for (const [name, total] of [["models10", 10], ["models12", 12]]) {
    const p = describeRow(FIXTURES[name]().runtimes[0]).pills;
    assert.equal(p.total, total);
    assert.equal(count(p.visible), 9);
    assert.equal(count(p.hidden), total - 9);
    assert.deepEqual([...p.visible, ...p.hidden].flatMap((g) => g.models.map((m) => m.index)), [...Array(total).keys()]);
  }
});

test("pills: provider groups count across the row and stay grouped", () => {
  const p = describeRow(FIXTURES.multiProvider().runtimes[2]).pills;
  assert.equal(p.total, 11);
  assert.equal(count(p.visible), 9);
  assert.deepEqual(p.visible.map((g) => [g.provider, g.models.length]), [["OpenRouter", 6], ["Anthropic", 3]]);
  assert.deepEqual(p.hidden.map((g) => [g.provider, g.models.length]), [["Anthropic", 2]]);
});

test("pills: repeated models are counted once", () => {
  const p = modelPills({ groups: [{ provider: "a", models: ["x", "x", "y"] }, { provider: "b", models: ["x"] }] });
  assert.equal(p.total, 3);
});

test("models with the same label but different keys stay distinct and count toward the cutoff", async () => {
  const { modelPills } = await import("../../cmd/lunar/web/runtimes-model.js");
  const same = Array.from({ length: 10 }, (_, i) => ({ key: `p/m${i}`, name: "Same" }));
  const pills = modelPills({ groups: [{ provider: "P", models: same }] });
  assert.equal(pills.total, 10);
  assert.equal(pills.visible[0].models.length, 9);
  assert.equal(pills.hidden[0].models.length, 1);
  assert.equal(modelPills({ groups: [{ provider: "", models: ["a", "a", { key: "a", name: "A" }] }] }).total, 1);
});

test("pills: providers sharing a label stay separate groups across the cut", () => {
  const group = (id, n) => ({ id, provider: "Shared Gateway", models: Array.from({ length: n }, (_, i) => ({ key: `${id}/${i}`, name: `${i}` })) });
  const pills = modelPills({ groups: [group("first", 6), group("second", 6)] });
  assert.equal(pills.total, 12);
  assert.deepEqual(pills.visible.map((g) => [g.id, g.models.length]), [["first", 6], ["second", 3]]);
  assert.deepEqual(pills.hidden.map((g) => [g.id, g.models.length]), [["second", 3]]);
});

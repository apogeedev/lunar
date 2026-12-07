import test from "node:test";
import assert from "node:assert/strict";
import { answered, decisions, deliveryState, emptyEntry, questionSpec, reply, resolvedHeading } from "../../cmd/lunar/web/decision-model.js";

const options = [{ label: "A" }, { label: "B" }, { label: "C" }];
const entry = (more) => ({ ...emptyEntry(), ...more });

test("single choice: custom text replaces the choice, blank text does not", () => {
  const spec = questionSpec("opencode", { options, custom: true });
  assert.deepEqual(reply(spec, entry({ selected: ["B"], other: true, text: "mine, A" })), { selected: [], text: "mine, A" });
  assert.deepEqual(reply(spec, entry({ selected: ["B"], other: true, text: " \n " })), { selected: ["B"], text: "" });
  assert.equal(answered(spec, entry({ other: true, text: "  " })), false);
});

test("multiple choices keep the offered order and any custom text", () => {
  const spec = questionSpec("claude", { options, multiSelect: true });
  assert.deepEqual(reply(spec, entry({ selected: ["C", "A"], other: true, text: "x, B" })), { selected: ["A", "C"], text: "x, B" });
  assert.deepEqual(reply(spec, entry({ selected: ["A"], other: false, text: "kept, unused" })), { selected: ["A"], text: "" });
  assert.deepEqual(reply(spec, entry({ other: true, text: "only" })), { selected: [], text: "only" });
});

test("only what a runtime takes is offered", () => {
  assert.equal(questionSpec("opencode", { options, custom: false }).custom, "none");
  const preview = questionSpec("claude", { options: [{ label: "A", preview: "p" }] });
  assert.deepEqual([preview.custom, preview.multiline, Boolean(preview.limit)], ["none", false, true]);
  const codex = questionSpec("codex", { options });
  assert.deepEqual(reply(codex, entry({ selected: ["A"], text: "note" })), { selected: ["A"], text: "note" });
});

test("each kind of request has its own choices and answer", () => {
  const list = [{ id: "once", label: "Allow once" }, { id: "reject", label: "Reject" }];
  assert.deepEqual(decisions("opencode", { type: "permission", options: list }).map((d) => d.answer), [{ outcome: "once" }, { outcome: "reject" }]);
  assert.deepEqual(decisions("claude", { type: "permission", options: [{ label: "Yes" }] })[0].answer, { outcome: "Yes" });
  assert.deepEqual(decisions("codex", { type: "selection", options: [{ label: "Fast" }] })[0].answer, { answers: [{ selected: ["Fast"] }] });
  assert.deepEqual(decisions("claude", { type: "plan" }).map((d) => d.answer.outcome), ["approved", "declined"]);
  assert.deepEqual(decisions("claude", { type: "permission" }), []);
});

test("delivery and resolution never claim more than was confirmed", () => {
  assert.deepEqual(["", "failed", "sending", "unknown"].map((a) => deliveryState(a).locked), [false, false, true, true]);
  assert.equal(resolvedHeading({ type: "question" }, { error: "x" }), "Question · not confirmed");
  assert.equal(resolvedHeading({ type: "question" }, { outcome: "rejected" }), "Question · rejected");
  assert.equal(resolvedHeading({ type: "question" }, { answers: [] }), "Answered question");
  assert.equal(resolvedHeading({ type: "plan" }, { outcome: "declined" }), "Plan declined");
});

import test from "node:test";
import assert from "node:assert/strict";
import { accepted, attemptFor, canQueue, emptyDraft, escapeAction, reconcile, restore } from "../../cmd/lunar/web/followup.js";

const draft = (more) => ({ ...emptyDraft, ...more });
const attempt = { id: "a", text: "hello" };

test("an unconfirmed send keeps its id while the text is unchanged", () => {
  assert.equal(attemptFor(draft({ attempt }), "hello", () => "b").id, "a");
  assert.equal(attemptFor(draft({ attempt }), "hello!", () => "b").id, "b");
});

test("a send that Lunar holds is cleared, keeping what was typed since", () => {
  assert.deepEqual(accepted(draft({ text: "hello", attempt }), "a"), emptyDraft);
  assert.deepEqual(accepted(draft({ text: "more", attempt }), "a"), draft({ text: "more" }));
  assert.deepEqual(reconcile(draft({ text: "hello", attempt }), { queue: { id: "a", state: "delivered" } }), emptyDraft);
  const other = draft({ text: "hello", attempt });
  assert.equal(reconcile(other, { queue: { id: "z", state: "queued" } }), other);
});

test("a lost cancel returns the text once the input is cancelled", () => {
  const waiting = draft({ cancelling: "q" });
  const slot = (state) => ({ queue: { id: "q", state, text: "take me back" } });
  assert.equal(reconcile(waiting, slot("queued")), waiting);
  assert.deepEqual(reconcile(waiting, slot("cancelled")), draft({ text: "take me back" }));
  assert.deepEqual(reconcile(waiting, slot("delivered")), emptyDraft);
  assert.equal(reconcile(waiting, slot("unknown")).cancelling, "q");
});

test("restored text goes ahead of newer typing, once", () => {
  assert.equal(restore("", "old"), "old");
  assert.equal(restore("old", "old"), "old");
  assert.equal(restore("new", "old"), "old\n\nnew");
});

test("an unresolved or in-flight input blocks the queue", () => {
  assert.equal(canQueue(null), false);
  assert.equal(canQueue({ queue: { state: "queued" } }), true);
  for (const state of ["sending", "unknown", "failed"]) assert.equal(canQueue({ queue: { state } }), false);
  assert.equal(canQueue({ kickoff: { state: "unknown" } }), false);
});

test("Escape takes back the queue before it stops the turn", () => {
  const run = { state: "ready" };
  assert.equal(escapeAction({ queue: { state: "queued" } }, run, "working"), "cancel");
  assert.equal(escapeAction({ queue: { state: "cancelled" } }, run, "working"), "interrupt");
  assert.equal(escapeAction({}, run, "attention"), "interrupt");
  assert.equal(escapeAction({}, run, "idle"), null);
  assert.equal(escapeAction({}, run, "disconnected"), null);
  assert.equal(escapeAction({}, { state: "starting" }, "attention"), null);
});

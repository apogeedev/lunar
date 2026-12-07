import test from "node:test";
import assert from "node:assert/strict";
import { accepted, attemptFor, cancelFor, cancelled, cancelling, canQueue, emptyDraft, escapeAction, hold, maySend, reconcile, refused, rejected, restore } from "../../cmd/lunar/web/followup.js";

const draft = (more) => ({ ...emptyDraft, ...more });
const attempt = { id: "a", text: "hello" };

test("an unconfirmed send blocks any other until it is resolved", () => {
  const open = draft({ attempt });
  assert.equal(maySend(open, "hello!"), false);
  assert.equal(maySend(open, "hello"), true);
  assert.equal(attemptFor(open, { text: "hello" }, () => "b"), attempt);
  assert.equal(attemptFor(emptyDraft, { text: "x" }, () => "b").id, "b");
  assert.equal(refused({ status: 409 }), true);
  for (const status of [undefined, 403, 500, 503]) assert.equal(refused({ status }), false);
});

test("a send that Lunar holds is cleared, keeping what was typed since", () => {
  assert.deepEqual(accepted(draft({ text: "hello", attempt }), "a"), emptyDraft);
  assert.deepEqual(accepted(draft({ text: "more", attempt }), "a"), draft({ text: "more" }));
  assert.deepEqual(reconcile(draft({ text: "hello", attempt }), { queue: { id: "a", state: "delivered" } }), emptyDraft);
  const other = draft({ text: "hello", attempt });
  assert.equal(reconcile(other, { queue: { id: "z", state: "queued" } }), other);
});

test("a refused send gives its text back beside what was typed since", () => {
  assert.deepEqual(rejected(draft({ text: "hello", attempt }), "a"), draft({ text: "hello" }));
  assert.deepEqual(rejected(draft({ attempt }), "a"), draft({ text: "hello" }));
  assert.deepEqual(rejected(draft({ text: "more", attempt }), "a"), draft({ text: "hello\n\nmore" }));
  const other = draft({ text: "more", attempt });
  assert.equal(rejected(other, "z"), other);
});

test("each withdrawal is kept until answered, and answered once", () => {
  const first = cancelFor(emptyDraft, "q", () => "op1");
  let waiting = cancelling(emptyDraft, first);
  assert.equal(cancelFor(waiting, "q", () => "op2"), first);
  waiting = cancelling(waiting, cancelFor(waiting, "r", () => "op2"));
  const back = cancelled(waiting, "op1", "take me back");
  assert.deepEqual(back, draft({ text: "take me back", cancels: [{ input: "r", op: "op2" }] }));
  assert.equal(cancelled(back, "op1", "take me back"), back);
  assert.deepEqual(cancelled(back, "op2"), draft({ text: "take me back" }));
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

test("a held withdrawal is released by asking for it again", () => {
  const held = hold(cancelling(emptyDraft, { input: "q", op: "op1" }));
  assert.deepEqual(held.cancels, [{ input: "q", op: "op1", held: true }]);
  assert.deepEqual(cancelling(held, held.cancels[0]).cancels, [{ input: "q", op: "op1" }]);
});

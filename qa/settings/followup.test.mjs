import test from "node:test";
import assert from "node:assert/strict";
import { accepted, attemptFor, cancelFor, cancelled, cancelling, canQueue, emptyDraft, escapeAction, hold, HOLD_MS, isEmpty, maySend, nothingPlaced, place, reconcile, refused, rejected, restore } from "../../cmd/lunar/web/followup.js";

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
  // Text that already left the composer is not there to be cleared again.
  assert.deepEqual(accepted(draft({ text: "hello", attempt: { ...attempt, emptied: true } }), "a"), draft({ text: "hello" }));
  // When it was sent is kept only while it may be about to be delivered.
  const sent = draft({ attempt: { ...attempt, emptied: true, sentAt: 100 } });
  const view = (state, activity, id = "a") => ({ activity, queue: { id, state } });
  const recent = reconcile(sent, view("queued", "idle"));
  assert.deepEqual(recent, draft({ sent: { id: "a", at: 100 } }));
  assert.equal(isEmpty(recent), false);
  assert.equal(reconcile(recent, view("queued", "idle")), recent);
  for (const next of [view("queued", "working"), view("sending", "idle"), view("queued", "idle", "b"), { queue: null }]) {
    assert.deepEqual(reconcile(recent, next), emptyDraft);
  }
  const other = draft({ text: "hello", attempt });
  assert.equal(reconcile(other, { queue: { id: "z", state: "queued" } }), other);
});

test("a refused send gives its text back beside what was typed since", () => {
  assert.deepEqual(rejected(draft({ text: "hello", attempt }), "a"), draft({ text: "hello" }));
  assert.deepEqual(rejected(draft({ attempt }), "a"), draft({ text: "hello" }));
  assert.deepEqual(rejected(draft({ text: "more", attempt }), "a"), draft({ text: "hello\n\nmore" }));
  assert.deepEqual(rejected(draft({ text: "hello", attempt: { ...attempt, emptied: true } }), "a"), draft({ text: "hello\n\nhello" }));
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

// --- Where a message shows ---

const events = (last, users = [], more) => ({ loaded: true, last, begun: 1, done: 1, users, ...more });
const said = (seq, text) => ({ seq, text });
const queue = (state, more) => ({ id: "a", text: "hello", state, ...more });
const sending = { id: "a", text: "hello", after: 5, emptied: true };
// Places messages through the given steps, keeping what `place` keeps, and gives
// where they showed after each: "a" for a bubble, "[queue]" for a box.
const through = (...steps) => {
  let placed = nothingPlaced;
  return steps.map((step) => {
    placed = place(placed, { now: 0, record: events(5), seen: 5, ...step });
    return [...placed.bubbles.map(({ id }) => id), ...[...placed.boxes].map((slot) => `[${slot}]`)].join(" ");
  });
};

test("a message to an idle agent is a bubble until its round is there", () => {
  const acked = { activity: "working", queue: queue("delivered", { afterSeq: 5, ackSeq: 6 }) };
  const round = events(6, [said(6, "hello")]);
  // The interaction view first: an acknowledgment alone leaves no gap.
  assert.deepEqual(through({ attempt: sending }, { view: { activity: "idle", queue: queue("sending", { afterSeq: 5 }) } },
    { view: acked }, { view: acked, record: round }), ["a", "a", "a", ""]);
  // The events first, before the view or even the answer to the send.
  assert.deepEqual(through({ attempt: sending }, { attempt: sending, record: round }, { view: acked, record: round }), ["a", "", ""]);
  assert.deepEqual(through({ view: { activity: "idle", queue: queue("sending", { afterSeq: 5 }) }, record: round }), [""]);
});

test("white space at the ends does not matter, and an altered text goes by its acknowledgment", () => {
  const view = (more) => ({ activity: "working", queue: { ...queue("sending", { afterSeq: 5 }), text: " hello\n", ...more } });
  assert.deepEqual(through({ view: view(), record: events(6, [said(6, "hello")]) }), [""]);
  const altered = events(6, [said(6, "HELLO")]);
  assert.deepEqual(through({ view: view(), record: altered }, { view: view({ state: "delivered", ackSeq: 6 }), record: altered }), ["a", ""]);
});

test("a round that may be an altered message is left out until that is known", () => {
  const hiddenAfter = (...steps) => {
    let placed = nothingPlaced;
    return steps.map((step) => {
      placed = place(placed, { now: 0, record: events(5), seen: 5, ...step });
      return placed.hidden;
    });
  };
  const altered = events(7, [said(3, "older"), said(7, "HELLO")]);
  const view = (state, more) => ({ activity: "working", queue: queue(state, { afterSeq: 5, ...more }) });
  // Events first, before the answer to the send and before the acknowledgment.
  assert.deepEqual(hiddenAfter({ attempt: sending }, { attempt: sending, record: altered }, { view: view("sending"), record: altered },
    { view: view("delivered", { ackSeq: 7 }), record: altered }), [Infinity, 7, 7, Infinity]);
  // Not this message's after all: both show.
  const other = { view: view("delivered", { ackSeq: 9 }), record: altered };
  assert.deepEqual([hiddenAfter(other), through(other)], [[Infinity], ["a"]]);
  // Never acknowledged: the box and the round both show.
  assert.deepEqual(hiddenAfter({ view: view("unknown"), record: altered }), [Infinity]);
  // While it is queued, what came before the last view cannot be its round.
  const queued = { activity: "working", queue: queue("queued") };
  assert.deepEqual(hiddenAfter({ view: queued, record: altered }, { view: queued, seen: 7, record: altered }), [7, Infinity]);
  // A first prompt still waiting does not hold back the round of another message.
  const kickoff = { id: "kickoff", text: "go", state: "queued" };
  const exact = { attempt: sending, view: { activity: "idle", kickoff }, record: events(6, [said(6, "hello")]) };
  assert.deepEqual([hiddenAfter(exact), through(exact)], [[Infinity], ["kickoff"]]);
  // A round behind one that is left out is not shown yet, so its message stays.
  const both = { view: { activity: "idle", kickoff: { ...kickoff, state: "sending", afterSeq: 0 } }, attempt: sending,
    record: events(8, [said(6, "GO"), said(8, "hello")]) };
  assert.deepEqual([hiddenAfter(both), through(both)], [[6], ["kickoff a"]]);
});

test("an older round of the same text does not stand in for a newer message", () => {
  const old = events(5, [said(3, "hello")]);
  const again = { ...sending, id: "b" };
  assert.deepEqual(through({ attempt: sending, record: old }), ["a"]);
  // The first is acknowledged but not loaded as the second is sent.
  const first = { activity: "idle", queue: queue("delivered", { afterSeq: 5, ackSeq: 7 }) };
  const second = { activity: "idle", queue: { ...queue("queued"), id: "b" } };
  const one = events(7, [said(7, "hello")]);
  assert.deepEqual(through({ attempt: sending }, { view: first }, { view: first, attempt: again },
    { view: first, attempt: again, record: one }, { view: second, record: one },
    { view: second, record: events(9, [said(7, "hello"), said(9, "hello")]) }), ["a", "a", "a b", "b", "b", ""]);
  // The slot passes on before the page hears of the acknowledgment.
  assert.deepEqual(through({ attempt: sending, view: { activity: "idle", queue: null } }, { view: second }, { view: second, record: one }, { view: second, record: one }),
    ["a", "a b", "b", "b"]);
});

test("a message that left its slot unseen goes after the next whole read", () => {
  const other = { activity: "working", queue: { ...queue("cancelled"), id: "b" } };
  assert.deepEqual(through({ attempt: sending }, { view: other }, { view: other, record: events(6, [], { begun: 2 }) },
    { view: other, record: events(6, [], { begun: 2, done: 2 }) }), ["a", "a", "a", ""]);
});

test("a busy agent's message waits in a box, until it is sent", () => {
  for (const activity of ["working", "attention", "starting", "disconnected"]) {
    assert.deepEqual(through({ attempt: sending }, { view: { activity, queue: queue("queued") } }), ["a", "[queue]"]);
  }
  const at = (activity, state, more) => ({ view: { activity, queue: queue(state, more) } });
  assert.deepEqual(through(at("working", "queued"), at("idle", "queued"), at("idle", "sending", { afterSeq: 5 })), ["[queue]", "[queue]", "a"]);
  assert.deepEqual(through({ ...at("working", "queued"), record: events(6, [said(6, "hello")]) }), [""]);
});

test("a message held for an idle agent moves to a box after a while", () => {
  const view = { activity: "idle", queue: queue("queued") };
  const empty = { view: { activity: "idle", queue: null }, now: 0 };
  assert.equal(place(place(nothingPlaced, empty), { view, now: 100 }).wait, HOLD_MS);
  assert.deepEqual(through(empty, { view, now: 100 }, { view, now: 99 + HOLD_MS }, { view, now: 100 + HOLD_MS }, { view, now: 101 + HOLD_MS }),
    ["", "a", "a", "[queue]", "[queue]"]);
});

test("a reload does not hold a queued message afresh", () => {
  const view = { activity: "idle", queue: queue("queued") };
  assert.deepEqual(through({ now: 100 }, { view, now: 100 }, { view, now: 200 }), ["", "[queue]", "[queue]"]);
  // One sent a moment before goes on until its own two seconds are over.
  const sent = { id: "a", at: 100 };
  assert.deepEqual(through({ view, sent, now: 600 }, { view, sent, now: 100 + HOLD_MS }), ["a", "[queue]"]);
  assert.equal(place(nothingPlaced, { view, sent, now: 600 }).wait, HOLD_MS - 500);
  assert.deepEqual(through({ view, sent, now: 100 + HOLD_MS }), ["[queue]"]);
  assert.deepEqual(through({ view, sent: { id: "b", at: 100 }, now: 200 }), ["[queue]"]);
});

test("the hold of a message counts from when it was sent, not from Lunar's answer", () => {
  const view = { activity: "idle", queue: queue("queued") };
  const attempt = { ...sending, sentAt: 100 };
  assert.deepEqual(through({ attempt, now: 100 }, { view, now: 99 + HOLD_MS }, { view, now: 100 + HOLD_MS }), ["a", "a", "[queue]"]);
  assert.deepEqual(through({ attempt, now: 100 }, { attempt, now: 600 + HOLD_MS }, { view, now: 600 + HOLD_MS }), ["a", "a", "[queue]"]);
  // Nor from when a send without an answer is found to be held.
  assert.deepEqual(through({ attempt, now: 100 }, { lost: "a", now: 200 }, { view, now: 600 + HOLD_MS }), ["a", "", "[queue]"]);
});

test("a first prompt is a bubble from the start, however long it waits", () => {
  const view = (state, more) => ({ activity: "starting", kickoff: { id: "kickoff", text: "go", state, ...more } });
  assert.deepEqual(through({ view: view("queued"), record: undefined }, { view: view("queued"), now: 10 * HOLD_MS },
    { view: view("sending", { afterSeq: 0 }) }, { view: view("failed") }, { view: view("unknown", { afterSeq: 0 }) }),
  ["kickoff", "kickoff", "kickoff", "[kickoff]", "[kickoff]"]);
  assert.deepEqual(through({ view: view("sending", { afterSeq: 1 }), record: events(2, [said(2, "go")]) }), [""]);
});

test("a message that failed, is in doubt or was never delivered is in a box only", () => {
  for (const state of ["failed", "unknown"]) {
    assert.deepEqual(through({ attempt: sending }, { view: { activity: "idle", queue: queue(state) } }), ["a", "[queue]"]);
  }
  for (const state of ["queued", "sending"]) {
    assert.deepEqual(through({ attempt: sending }, { ended: true, view: { queue: queue(state) } }), ["a", "[queue]"]);
  }
  assert.deepEqual(through({ attempt: sending }, { lost: "a" }), ["a", ""]);
  assert.deepEqual(through({ attempt: sending }, { view: { activity: "idle", queue: queue("cancelled") } }), ["a", ""]);
});

test("after a reload an acknowledged message shows only until its event is read", () => {
  const view = { activity: "working", queue: queue("delivered", { afterSeq: 5, ackSeq: 6 }) };
  assert.deepEqual(through({ view, record: undefined }, { view, record: events(5) }, { view, record: events(6) }), ["", "a", ""]);
  // The round may be on an older page.
  assert.deepEqual(through({ view, record: events(400) }), [""]);
});

// The rules of the follow-up composer, without a page.
//
// A draft belongs to one run in one tab: { text, attempt, cancels }. `attempt`
// is a send that was not confirmed, { id, text, replaces, request, after,
// sentAt, emptied }: until its fate is known only that request may be repeated,
// which Lunar accepts once. `after` is the last event the page knew of when it was
// made, `sentAt` the time then, and `emptied` means that its text has left the
// composer, so that whatever is there was typed since. A `sent`, { id, at }, is the
// last such send Lunar holds and when it was made, for as long as it may only be
// waiting for the next moment Lunar delivers: it lets a reload go on showing it.
// `cancels` are the withdrawals, { input, op }, whose text has not come back yet;
// repeating one returns the same answer. One marked `held` is not repeated until
// asked for and confirmed, because this tab may only hold a copy of it.

export const emptyDraft = { text: "", attempt: null, cancels: [] };

export const isEmpty = (draft) => !draft.text && !draft.attempt && !draft.sent && !draft.cancels.length;

// Whether `text` may be sent: not while another message's fate is open.
export const maySend = (draft, text) => !draft.attempt || draft.attempt.text === text;

export const attemptFor = (draft, request, newID) => draft.attempt ?? { id: newID(), ...request };

// Why a runtime cannot be given a text as it is, by Lunar's error code.
export const UNSUPPORTED = {
  unsupported_tabs: "The runtime would turn its tabs into spaces. Replace them to send it.",
  unsupported_start: "The runtime would run it as a shell command, as it starts with “!”. Start it with a space or a word to send it.",
  unsupported_exit: "The runtime would take it as a command to quit. Use End session to end a conversation, or reword it to send it.",
  unsupported_command: "The runtime may take it as one of its own commands, as it starts with “/”. Start it with a word to send it, or name a skill in a sentence to have it used.",
  unsupported_end: "The runtime would change how it ends. Remove any space, line break or backslash at its end to send it.",
  unsupported_characters: "The runtime would drop or replace invisible or decomposed characters in it. Retype accented or pasted parts to send it.",
  unsupported_input: "The runtime can’t receive it unchanged. Edit it to send it.",
};

// A refusal that proves Lunar does not hold what was asked; other failures leave
// its fate open.
export const refused = (error) => [400, 404, 409].includes(error.status);

export const cancelFor = (draft, input, newID) =>
  draft.cancels.find((cancel) => cancel.input === input) ?? { input, op: newID() };

// Adds a withdrawal being asked for, which also releases it if it was held.
export function cancelling(draft, wanted) {
  const { held, ...cancel } = wanted;
  return { ...draft, cancels: [...draft.cancels.filter(({ op }) => op !== cancel.op), held ? cancel : wanted] };
}

export const hold = (draft) => ({ ...draft, cancels: draft.cancels.map((cancel) => ({ ...cancel, held: true })) });

// Settles a withdrawal, taking back `text` if it succeeded. Only the first answer
// to an operation counts.
export function cancelled(draft, op, text) {
  const cancels = draft.cancels.filter((cancel) => cancel.op !== op);
  if (cancels.length === draft.cancels.length) return draft;
  return { ...draft, cancels, text: text === undefined ? draft.text : restore(draft.text, text) };
}

// Puts withdrawn text back, ahead of anything typed since.
export const restore = (typed, withdrawn) =>
  !typed.trim() || typed === withdrawn ? withdrawn : `${withdrawn}\n\n${typed}`;

// Lunar holds, or has held, the input `id`: its send needs no further proof.
export function accepted(draft, id) {
  if (draft.attempt?.id !== id) return draft;
  const { sent, ...rest } = draft;
  const { text, emptied, sentAt } = draft.attempt;
  if (emptied) return { ...rest, attempt: null, ...(sentAt !== undefined && { sent: { id, at: sentAt } }) };
  return { ...rest, attempt: null, text: draft.text === text ? "" : draft.text };
}

// Lunar refused the input `id`: its text goes back to the composer, ahead of
// anything typed since it was first sent.
export function rejected(draft, id) {
  if (draft.attempt?.id !== id) return draft;
  const { text, emptied } = draft.attempt;
  // The same text typed again after the first left the composer is a second message.
  const again = emptied && draft.text === text;
  return { ...draft, attempt: null, text: again ? `${text}\n\n${text}` : restore(draft.text, text) };
}

// Brings a draft up to what the run's interaction view shows, which may settle
// a send whose answer was lost. One that has to wait for a busy agent, or that is
// no longer queued, is not `sent` any more.
export function reconcile(draft, view) {
  const { queue } = view;
  const next = queue ? accepted(draft, queue.id) : draft;
  if (!next.sent || (queue?.id === next.sent.id && queue.state === "queued" && !waiting(view))) return next;
  const { sent, ...rest } = next;
  return rest;
}

const unresolved = (input) => input?.state === "unknown" || input?.state === "failed";

// Whether a message may be put in the queue. An unresolved one has to be dealt
// with first, so that its uncertainty is never silently replaced.
export const canQueue = (view) =>
  Boolean(view) && view.run?.state !== "ended" && !view.run?.remote?.stop && !unresolved(view.kickoff) && !unresolved(view.queue) && view.queue?.state !== "sending";

const waiting = (view) => view.activity !== "idle" || view.run?.disconnected;

// Acknowledgement and termination supersede any earlier offer for this run.
export function remoteEndState(run) {
  if (run.state === "ended") return "ended";
  if (run.remote?.stop?.acknowledged) return "acknowledged";
  if (run.remote?.stop?.orphanOffered) return "offered";
  return "available";
}

export const turnActive = (run, activity) =>
  run.state === "ready" && !(run.remote && (run.disconnected || run.remote.stop)) && (activity === "working" || activity === "attention");

// What Escape does: a queued message comes back first, then the turn stops.
export function escapeAction(view, run, activity) {
  if (!view) return null;
  if (view.queue?.state === "queued") return "cancel";
  return turnActive(run, activity) ? "interrupt" : null;
}

// --- Where a message shows ---
//
// A message that does not have to wait shows as a bubble: drawn as a user
// message at the end of the transcript until its recorded round is there. One
// that waits, or whose delivery failed or is in doubt, shows in a box above the
// composer. `place` decides this anew at every change, from what it kept before:
// { marks, floor, viewed }, where `marks` holds by input id { text, after, ack, at,
// since, boxed, shown, gone }, `since` being when its hold began, and no later
// message has its round at or before event `floor`. `viewed` is whether it was
// given an interaction view yet.

// How long a message may be held for an idle agent before it counts as waiting.
export const HOLD_MS = 2000;

export const nothingPlaced = { marks: new Map(), floor: 0, viewed: false };

const NONE = { loaded: false, last: 0, begun: 0, done: 0, users: [] };

// The event recording a message: the one Lunar says acknowledged it, or before
// that is known, the first user message of the same text after `floor` and what
// preceded the send. An acknowledged one need only be within what was read, as it
// can be on an older page.
function roundOf({ text, after, ack }, record, floor = 0) {
  if (ack !== undefined) return record.loaded && record.last >= ack ? ack : undefined;
  if (after === undefined) return undefined;
  return record.users.find((user) => user.seq > Math.max(after, floor) && user.text.trim() === text.trim())?.seq;
}

// Decides where each message shows, as { bubbles: [{ id, text }], boxes: Set of
// "kickoff" and "queue", hidden, wait }, along with what to keep for the next time.
// `wait` is when time alone will change that, in ms, or null.
//
// A runtime may record a message with its text altered, and only Lunar's
// acknowledgment tells then that the round is that message's. Until it does, the
// first user message that could be it is not shown beside it: the transcript is to
// leave out everything from event `hidden` on, which is Infinity for nothing. That
// lasts until the next view at most while the message is queued, and until Lunar
// settles the delivery once it is being sent.
//
//   view     the interaction view last read, and `seen` the last event from before
//            it was
//   ended    whether the run has
//   attempt  a send drawn as a bubble whose request is under way
//   sent     the draft's record of the last one Lunar took, { id, at }
//   lost     the id of a send whose request was not answered
//   record   the events the page holds: { loaded, last, users: [{ seq, text }] },
//            with how many reads for new ones have `begun`, and the latest `done`
export function place(before, { view = null, seen, ended = false, attempt = null, sent, lost, record = NONE, now }) {
  const { kickoff, queue } = view ?? {};
  const marks = new Map();
  const bubbles = [];
  const boxes = new Set();
  let wait = null;
  let floor = Math.max(before.floor, kickoff?.ackSeq ?? 0);
  let hidden = Infinity;
  // The round of a message, if the transcript shows it.
  const find = (mark, above) => {
    const at = roundOf(mark, record, above);
    return at < hidden ? at : undefined;
  };
  // A round with the very text of another message on its way is that one's.
  const pending = [kickoff, queue].filter((item) => item && item.ackSeq === undefined && !["cancelled", "delivered"].includes(item.state));
  const texts = new Set([...pending, attempt].filter(Boolean).map(({ text }) => text.trim()));
  const conceal = ({ after, ack }, above) => {
    if (ack !== undefined || after === undefined) return;
    const round = record.users.find((user) => user.seq > Math.max(after, above) && !texts.has(user.text.trim()));
    if (round) hidden = Math.min(hidden, round.seq);
  };
  const bubble = (id, mark) => {
    marks.set(id, { ...mark, shown: true });
    bubbles.push({ id, text: mark.text });
  };

  // One that has left its slot was delivered, so its round is on its way: the
  // acknowledged event, or else one that any later read brings.
  for (const [id, was] of before.marks) {
    if ([kickoff?.id, queue?.id, attempt?.id].includes(id)) continue;
    if (id === lost) {
      // Lunar may turn out to hold it, and has then held it since it was sent.
      marks.set(id, { ...was, shown: false });
      continue;
    }
    const at = was.shown ? find(was, floor) : was.at;
    floor = Math.max(floor, was.ack ?? at ?? 0);
    if (!was.shown || at !== undefined) continue;
    const gone = was.gone ?? record.begun;
    if (was.ack !== undefined || record.done <= gone) {
      conceal(was, floor);
      bubble(id, { ...was, gone });
    }
  }

  let above = floor; // the last event that belongs to an earlier message
  for (const [slot, item] of [["kickoff", kickoff], ["queue", queue]]) {
    if (!item) continue;
    const { shown = false, ...was } = before.marks.get(item.id) ?? {};
    const first = slot === "kickoff";
    const waits = item.state === "queued";
    // While it was still waiting, nothing the page held could be its round.
    const known = [was.after, waits ? seen : undefined].filter((seq) => seq !== undefined);
    const after = item.afterSeq ?? (known.length ? Math.max(...known) : first ? 0 : undefined);
    const mark = { ...was, text: item.text, after, ack: item.ackSeq };
    const from = first ? 0 : above;
    mark.at = find(mark, from);
    marks.set(item.id, mark);
    if (item.state === "cancelled") continue;
    above = Math.max(above, mark.ack ?? mark.at ?? 0);
    if (item.state === "delivered") {
      // Before any event was read, the round is simply not loaded yet.
      if (mark.ack !== undefined && mark.at === undefined && (record.loaded || shown)) bubble(item.id, mark);
      continue;
    }
    if (item.state === "failed" || item.state === "unknown" || ended) {
      boxes.add(slot);
      continue;
    }
    if (mark.at !== undefined) continue;
    conceal(mark, from);
    // Nothing can come before the first prompt, so it never counts as waiting.
    if (waits && !first) {
      // One already queued as the page opens has waited for an unknown time, and
      // may have been in its box: only a send known to be recent is held.
      if (!waiting(view)) mark.since ??= sent?.id === item.id ? sent.at : before.viewed ? now : -Infinity;
      const left = mark.since + HOLD_MS - now;
      if (mark.boxed || waiting(view) || left <= 0) {
        mark.boxed = true;
        boxes.add(slot);
        continue;
      }
      wait = left;
    }
    bubble(item.id, mark);
  }

  if (attempt && attempt.id !== queue?.id) {
    const after = attempt.after === undefined ? undefined : Math.max(attempt.after, above);
    const mark = before.marks.get(attempt.id) ?? { text: attempt.text, after, since: attempt.sentAt ?? now };
    const at = find(mark, 0);
    if (at === undefined) {
      conceal(mark, 0);
      bubble(attempt.id, mark);
    } else marks.set(attempt.id, { ...mark, at, shown: false });
  }
  return { marks, floor, viewed: before.viewed || Boolean(view), bubbles, boxes, hidden, wait };
}

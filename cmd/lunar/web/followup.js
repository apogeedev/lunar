// The rules of the follow-up composer, without a page.
//
// A draft belongs to one run: { text, attempt, cancelling }. `attempt` is a send
// that was not confirmed, { id, text }: sending the same text again repeats its
// id, which Lunar accepts once. `cancelling` is the id of an input this page
// asked to withdraw and has not yet got back.

export const emptyDraft = { text: "", attempt: null, cancelling: null };

export const isEmpty = (draft) => !draft.text && !draft.attempt && !draft.cancelling;

export const attemptFor = (draft, text, newID) =>
  draft.attempt?.text === text ? draft.attempt : { id: newID(), text };

// Puts withdrawn text back, ahead of anything typed since.
export const restore = (typed, withdrawn) =>
  !typed.trim() || typed === withdrawn ? withdrawn : `${withdrawn}\n\n${typed}`;

// Lunar holds, or has held, the input `id`: its send needs no further proof.
export function accepted(draft, id) {
  if (draft.attempt?.id !== id) return draft;
  return { ...draft, attempt: null, text: draft.text === draft.attempt.text ? "" : draft.text };
}

// Brings a draft up to what the run's interaction view shows, which settles
// requests whose answers were lost.
export function reconcile(draft, view) {
  const slot = view.queue;
  let next = slot ? accepted(draft, slot.id) : draft;
  for (const input of [view.kickoff, slot]) {
    if (!input || input.id !== next.cancelling || input.state === "queued") continue;
    if (input.state === "cancelled") next = { ...next, text: restore(next.text, input.text) };
    // An unresolved input is still there to be withdrawn.
    if (input.state !== "unknown" && input.state !== "failed") next = { ...next, cancelling: null };
  }
  return next;
}

const unresolved = (input) => input?.state === "unknown" || input?.state === "failed";

// Whether a message may be put in the queue. An unresolved one has to be dealt
// with first, so that its uncertainty is never silently replaced.
export const canQueue = (view) =>
  Boolean(view) && !unresolved(view.kickoff) && !unresolved(view.queue) && view.queue?.state !== "sending";

export const turnActive = (run, activity) =>
  run.state === "ready" && (activity === "working" || activity === "attention");

// What Escape does: a queued message comes back first, then the turn stops.
export function escapeAction(view, run, activity) {
  if (!view) return null;
  if (view.queue?.state === "queued") return "cancel";
  return turnActive(run, activity) ? "interrupt" : null;
}

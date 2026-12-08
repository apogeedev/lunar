// The rules of the follow-up composer, without a page.
//
// A draft belongs to one run in one tab: { text, attempt, cancels }. `attempt`
// is a send that was not confirmed, { id, text, replaces, request }: until its
// fate is known only that request may be repeated, which Lunar accepts once.
// `cancels` are the withdrawals, { input, op }, whose text has not come back yet;
// repeating one returns the same answer. One marked `held` is not repeated until
// asked for and confirmed, because this tab may only hold a copy of it.

export const emptyDraft = { text: "", attempt: null, cancels: [] };

export const isEmpty = (draft) => !draft.text && !draft.attempt && !draft.cancels.length;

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
  return { ...draft, attempt: null, text: draft.text === draft.attempt.text ? "" : draft.text };
}

// Lunar refused the input `id`: its text goes back to the composer, ahead of
// anything typed since it was first sent.
export function rejected(draft, id) {
  if (draft.attempt?.id !== id) return draft;
  return { ...draft, attempt: null, text: restore(draft.text, draft.attempt.text) };
}

// Brings a draft up to what the run's interaction view shows, which may settle
// a send whose answer was lost.
export const reconcile = (draft, view) => view.queue ? accepted(draft, view.queue.id) : draft;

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

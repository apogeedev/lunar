// What to notify about, and the preferences kept in the browser. No DOM, so it
// is unit tested in node.

export const prefsKey = (instance) => `lunar.notify.${instance}`;

// Reads { input, finish }. `storage` returns localStorage; it may throw, as may
// each of its calls. What cannot be read is off.
export function readPrefs(storage, instance) {
  let saved = null;
  try {
    saved = JSON.parse(storage().getItem(prefsKey(instance)));
  } catch {
    // unavailable, or not what Lunar wrote
  }
  return { input: saved?.input === true, finish: saved?.finish === true };
}

// What cannot be stored holds only for as long as the page lives.
export function writePrefs(storage, instance, { input, finish }) {
  try {
    storage().setItem(prefsKey(instance), JSON.stringify({ input, finish }));
  } catch {
    // unavailable or full
  }
}

const runKey = (run) => run.notification ? `remote:${run.notification.machine}:${run.id}` : run.id;

// A paused remote run keeps its last reconciled activity. A failed read keeps
// the whole baseline.
export function baseline(prev, runs) {
  if (!runs) return prev;
  return new Map(runs.map((run) => {
    const key = runKey(run);
    const saved = run.notification?.paused ? prev?.get(key) ?? { ...run, activity: "" } : run;
    return [key, saved];
  }));
}

// Report current changes and each new async question. A vanished remote run needs confirmation
// from its stored record before it can notify.
export function transitions(prev, next, prefs, background) {
  if (!prev || !next) return [];
  const found = [];
  const add = (kind, run, vanished = false, questionId) => {
    if (!prefs[kind]) return;
    const event = { kind, runId: run.id, cardId: run.cardId };
    if (questionId) event.questionId = questionId;
    if (run.notification) {
      Object.assign(event, { key: runKey(run), remote: run.notification, verifyEnd: vanished });
    }
    found.push(event);
  };
  const listed = new Set();
  for (const run of next) {
    const key = runKey(run);
    listed.add(key);
    if (run.notification?.paused) continue;
    const was = prev.get(key);
    if (background && run.activity === "attention" && (was?.activity !== "attention" || run.notification?.prompt !== was.notification?.prompt)) add("input", run);
    for (const id of run.questionIds ?? []) {
      if (!was?.questionIds?.includes(id)) add("input", run, false, id);
    }
    if (background && run.activity === "idle" && was?.activity === "working") add("finish", run);
  }
  for (const [key, run] of prev) {
    if (background && run.activity === "working" && !listed.has(key)) add("finish", run, true);
  }
  return found;
}

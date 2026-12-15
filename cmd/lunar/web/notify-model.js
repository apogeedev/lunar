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

// The runs by id to compare the next read with. `runs` is null for a failed
// read, which tells nothing and so changes nothing.
export const baseline = (prev, runs) => runs ? new Map(runs.map((run) => [run.id, run])) : prev;

// What happened between two reads of the live runs, as [{ kind, runId, cardId }]:
// "input" for an agent that came to need input, "finish" for one whose turn, or
// whole run, ended. `prev` is the last baseline(), null before the first read.
export function transitions(prev, next, prefs, background) {
  if (!prev || !next || !background) return [];
  const found = [];
  const add = (kind, run) => { if (prefs[kind]) found.push({ kind, runId: run.id, cardId: run.cardId }); };
  const listed = new Set();
  for (const run of next) {
    listed.add(run.id);
    const was = prev.get(run.id)?.activity;
    if (run.activity === "attention" && was !== "attention") add("input", run);
    if (run.activity === "idle" && was === "working") add("finish", run);
  }
  for (const run of prev.values()) {
    if (run.activity === "working" && !listed.has(run.id)) add("finish", run);
  }
  return found;
}

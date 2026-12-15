// The launcher's rules and what it keeps in the browser. No DOM, so it is unit
// tested in node.
import { describeRow } from "./runtimes-model.js";

// Blank as the server defines it. trim() differs: it keeps U+0085 and drops U+FEFF.
export const isBlank = (text) => !/\P{White_Space}/u.test(text);

const isObject = (value) => value !== null && typeof value === "object" && !Array.isArray(value);
const string = (value) => typeof value === "string" ? value : "";

// A stored draft with what is not of its shape left out. A launch key outlasts a
// bad run id, as the run can be found by the key again.
function normalize(saved) {
  const draft = { text: string(saved?.text) };
  if (typeof saved?.rev === "string") draft.rev = saved.rev;
  const pending = (Array.isArray(saved?.pending) ? saved.pending : [])
    .filter((entry) => string(entry?.key) && typeof entry.rev === "string")
    .map(({ key, rev, run }) => string(run) ? { key, rev, run } : { key, rev });
  if (pending.length) draft.pending = pending;
  return draft;
}

// Selections, unsent prompts, unsent New card texts and the unsent bug report of
// one Lunar instance.
// `storage` returns localStorage; it may throw, as may each of its calls. What
// cannot be stored is kept for as long as the page lives.
export function createMemory(storage, instance) {
  const prefsKey = `lunar.launch.${instance}`;
  const draftPrefix = `lunar.draft.${instance}.`;
  const cardTextPrefix = `lunar.card.${instance}.`;
  const bugReportKey = `lunar.bug-report.${instance}`;
  const unsaved = new Map(); // key -> value that storage does not hold

  function read(key) {
    if (unsaved.has(key)) return unsaved.get(key);
    try {
      const value = JSON.parse(storage().getItem(key));
      return isObject(value) ? value : null;
    } catch {
      return null; // unavailable, or not what Lunar wrote
    }
  }

  function write(key, value) {
    try {
      if (value) storage().setItem(key, JSON.stringify(value));
      else storage().removeItem(key);
      unsaved.delete(key);
    } catch {
      unsaved.set(key, value);
    }
  }

  // { folderId, runtime, models: { runtime: { model, effort } } }
  function prefs() {
    const saved = read(prefsKey) ?? {};
    return {
      folderId: Number.isInteger(saved.folderId) ? saved.folderId : null,
      runtime: string(saved.runtime),
      models: isObject(saved.models) ? saved.models : {},
    };
  }

  // { text, rev?, pending?: [{ key, rev, run? }] }
  // `rev` names one edit of the text. `pending` are the launch keys claimed for
  // revisions whose delivery is not yet known, by this tab or another.
  function draft(card) {
    return normalize(read(draftPrefix + card));
  }

  function saveDraft(card, value) {
    write(draftPrefix + card, value && (value.text || value.pending?.length) ? value : null);
  }

  // Applies a change to the draft as it is now, not as it was before a wait.
  function update(card, change) {
    saveDraft(card, change(draft(card)));
  }

  // The cards with a submission not yet known to be delivered.
  function pending() {
    const keys = new Set(unsaved.keys());
    try {
      const held = storage();
      for (let i = 0; i < held.length; i++) keys.add(held.key(i));
    } catch {
      // only what the page holds can be listed
    }
    return [...keys].filter((key) => key?.startsWith(draftPrefix))
      .map((key) => key.slice(draftPrefix.length))
      .filter((card) => draft(card).pending?.length);
  }

  // The unsent New card text of a project, by slug. Unassigned has the empty one.
  const cardText = (project) => string(read(cardTextPrefix + project)?.text);
  const saveCardText = (project, text) => write(cardTextPrefix + project, text ? { text } : null);

  const bugReportText = () => string(read(bugReportKey)?.text);
  const saveBugReportText = (text) => write(bugReportKey, text ? { text } : null);

  return {
    prefs, savePrefs: (value) => write(prefsKey, value), draft, saveDraft, update, pending,
    cardText, saveCardText, bugReportText, saveBugReportText,
  };
}

// A draft's text and what was submitted from it are changed separately, so that
// a submission or its outcome never writes over newer text.
export const edit = (draft, text, rev) => ({ ...draft, text, rev });

const without = (draft, key) => (draft.pending ?? []).filter((entry) => entry.key !== key);

// Claims the launch key of revision `rev`, which holds `prompt`, making one with
// `newKey` if it has none. Every tab that sends this revision sends this key, so
// Lunar starts at most one run for it. Only a run that ended without the prompt
// retires it. Null if the draft is no longer that revision, even with its words.
export function claim(draft, prompt, rev, newKey) {
  if (draft.text !== prompt || (draft.rev ?? "") !== rev) return null;
  const held = (draft.pending ?? []).find((entry) => entry.rev === rev);
  const entry = held ?? { key: newKey(), rev };
  // Entries of older revisions can no longer clear anything.
  return { key: entry.key, rev, draft: { ...draft, pending: [entry] } };
}

// Notes the run a submission made.
export const follow = (draft, key, run) => ({
  ...draft, pending: (draft.pending ?? []).map((entry) => entry.key === key ? { ...entry, run } : entry),
});

// Retires a submission; the text stays.
export const drop = (draft, key) => ({ ...draft, pending: without(draft, key) });

// Whether a run's first prompt arrived: "delivered", "failed", or "waiting"
// while that may still change.
export function outcome(view) {
  const state = view.kickoff?.state;
  if (state === "delivered") return "delivered";
  // A run that has ended may still be reading its last records while sending.
  if (state === "cancelled" || (view.run.state === "ended" && state !== "sending")) return "failed";
  return "waiting";
}

// What a draft becomes given the interaction of a submission's run. Only the
// revision the worker received is ever cleared.
export function settle(draft, key, view) {
  const entry = draft.pending?.find((e) => e.key === key);
  const result = outcome(view);
  if (!entry || result === "waiting") return draft;
  const next = drop(draft, key);
  if (result === "delivered" && entry.rev === (draft.rev ?? "")) next.text = "";
  return next;
}

// The models a runtime row offers, in its order and grouped by provider. All of
// them are offered, whatever Settings folds away.
export function modelGroups(row) {
  const groups = new Map();
  const seen = new Set();
  for (const group of row?.models?.groups ?? []) {
    const id = group.id ?? group.provider ?? "";
    for (const model of group.models ?? []) {
      const item = typeof model === "string" ? { key: model, name: model } : model;
      if (seen.has(item.key)) continue;
      seen.add(item.key);
      if (!groups.has(id)) groups.set(id, { provider: group.provider ?? "", models: [] });
      groups.get(id).models.push({ ...item, efforts: item.efforts ?? [] });
    }
  }
  return [...groups.values()];
}

// Makes a valid selection from what was wanted and what the runtimes offer now.
// Only an installed, supported and signed-in runtime can be chosen. `effort` is
// empty for a model without an effort choice.
export function select(rows, wanted) {
  const runtimes = rows.map((row) => {
    const { id, name, configured, status } = describeRow(row);
    return { id, name, ready: configured, status };
  });
  const ready = runtimes.filter((r) => r.ready);
  const runtime = (ready.find((r) => r.id === wanted.runtime) ?? ready[0])?.id ?? "";
  const groups = modelGroups(rows.find((row) => row.id === runtime));
  const models = groups.flatMap((group) => group.models);
  const last = wanted.models?.[runtime] ?? {};
  const model = models.find((m) => m.key === last.model) ?? models[0];
  const efforts = model?.efforts ?? [];
  const effort = [last.effort, model?.defaultEffort, "medium", efforts[0]].find((e) => efforts.includes(e)) ?? "";
  return { runtimes, runtime, groups, model: model?.key ?? "", efforts, effort };
}

// The remembered `models` with the selection on screen, `chosen` by select(), and
// then a `change` to its model or effort. The effort shown is kept for the next
// model even if it was a default, and a model without efforts keeps the last one.
export function keepShown(models, chosen, change = {}) {
  const shown = { model: chosen.model, ...(chosen.effort ? { effort: chosen.effort } : {}) };
  return { ...models, [chosen.runtime]: { ...models[chosen.runtime], ...shown, ...change } };
}

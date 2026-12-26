// The launcher's rules and what it keeps in the browser. No DOM, so it is unit
// tested in node.
import { conversationLaunchBlock, describeReadiness, normalizeTarget } from "./remote-model.js";
import { launchRuntime } from "./runtimes-model.js";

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

// The records of one Lunar instance in the browser, by kind and ID. `storage`
// returns localStorage; it may throw, as may each of its calls. What cannot be
// stored is kept for as long as the page lives, which is no failure here: the
// browser has no better place. desktopRecords() is the Mac app's counterpart.
function browserRecords(storage, instance) {
  const prefixes = {
    draft: `lunar.draft.${instance}.`,
    card: `lunar.card.${instance}.`,
    lane: `lunar.lane.${instance}.`,
  };
  const keyOf = (kind, id) => kind in prefixes ? prefixes[kind] + id : `lunar.${kind}.${instance}`;
  const unsaved = new Map(); // key -> value that storage does not hold

  return {
    read(kind, id) {
      const key = keyOf(kind, id);
      if (unsaved.has(key)) return unsaved.get(key);
      try {
        return JSON.parse(storage().getItem(key));
      } catch {
        return null; // unavailable, or not what Lunar wrote
      }
    },
    write(kind, id, value) {
      const key = keyOf(kind, id);
      try {
        if (value) storage().setItem(key, JSON.stringify(value));
        else storage().removeItem(key);
        unsaved.delete(key);
      } catch {
        unsaved.set(key, value);
      }
    },
    // The IDs of records of a kind with a per-ID prefix.
    ids(kind) {
      const keys = new Set(unsaved.keys());
      try {
        const held = storage();
        for (let i = 0; i < held.length; i++) keys.add(held.key(i));
      } catch {
        // only what the page holds can be listed
      }
      return [...keys].filter((key) => key?.startsWith(prefixes[kind])).map((key) => key.slice(prefixes[kind].length));
    },
    saved: async () => {},
  };
}

// The memory of one Lunar instance in the browser.
export const createMemory = (storage, instance) => memoryOn(browserRecords(storage, instance));

// Selections, unsent text and collapsed project lanes, kept in `records`.
export function memoryOn(records) {
  const { write } = records;
  function read(kind, id) {
    const value = records.read(kind, id);
    return isObject(value) ? value : null;
  }

  // The last destination and shared agent preferences. Legacy machine choices
  // are ignored. See internal/desktopstate for the Mac record schema.
  function prefs() {
    const saved = read("launch", "") ?? {};
    const remote = normalizeTarget(saved.remote);
    return {
      folderId: Number.isInteger(saved.folderId) ? saved.folderId : null,
      runtime: string(saved.runtime),
      models: isObject(saved.models) ? saved.models : {},
      ...(remote?.kind === "remote" ? { remote } : {}),
    };
  }

  // { text, rev?, pending?: [{ key, rev, run? }] }
  // `rev` names one edit of the text. `pending` are the launch keys claimed for
  // revisions whose delivery is not yet known, by this tab or another.
  function draft(card) {
    return normalize(read("draft", card));
  }

  function saveDraft(card, value) {
    write("draft", card, value && (value.text || value.pending?.length) ? value : null);
  }

  // Applies a change to the draft as it is now, not as it was before a wait.
  function update(card, change) {
    saveDraft(card, change(draft(card)));
  }

  // The cards with a submission not yet known to be delivered.
  const pending = () => records.ids("draft").filter((card) => draft(card).pending?.length);

  // The unsent New card text of a project, by slug. Unassigned has the empty one.
  const cardText = (project) => string(read("card", project)?.text);
  const saveCardText = (project, text) => write("card", project, text ? { text } : null);

  const bugReportText = () => string(read("bug-report", "")?.text);
  const saveBugReportText = (text) => write("bug-report", "", text ? { text } : null);

  const collapsedLanes = () => records.ids("lane").filter((slug) => read("lane", slug)?.collapsed === true);
  const saveLaneCollapsed = (slug, collapsed) => write("lane", slug, collapsed ? { collapsed: true } : null);

  return {
    prefs, savePrefs: (value) => write("launch", "", value), draft, saveDraft, update, pending,
    cardText, saveCardText, bugReportText, saveBugReportText,
    collapsedLanes, saveLaneCollapsed,
    // Resolve once the card's draft, or everything, will outlast the page, and
    // reject if the Mac app could not store it.
    draftSaved: (card) => records.saved("draft", card),
    allSaved: () => records.saved(),
  };
}

export function launcherPrefs(prefs, { folderId, remote, runtime, models }) {
  return { folderId, remote, runtime: runtime || prefs.runtime, models: { ...prefs.models, ...models } };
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
// Strict selection keeps an unavailable runtime selected and requires an
// available model and effort. By default, selection falls back to ready choices.
export function select(rows, wanted, describe = launchRuntime, strict = false) {
  const runtimes = rows.map(describe);
  if (strict && wanted.runtime && !runtimes.some((r) => r.id === wanted.runtime)) {
    runtimes.push({ id: wanted.runtime, name: wanted.runtime, ready: false, status: "This runtime is unavailable locally." });
  }
  return selectAgent(runtimes, rows, wanted, strict);
}

const ACTION_TEXT = {
  install: "Install in Settings → Targets.",
  update: "Update in Settings → Targets.",
  sign_in: "Open Settings → Targets to sign in.",
  check: "Check again.",
  refresh: "Check again.",
  authorize: "Review access in Settings → Targets.",
  open_terminal: "Review connection guidance in Settings → Targets.",
  update_lunar: "Update Lunar.",
};

// Every runtime is visible even when the machine or its catalog is unavailable.
export function selectRemote(target, machine, wanted = {}) {
  const readiness = machine?.readiness;
  const rows = readiness?.state === "known" ? readiness.runtimes : [];
  const remembered = wanted.models?.[wanted.runtime];
  const offered = rows.slice();
  if (readiness?.state !== "known" && remembered?.model) {
    offered.push({ id: wanted.runtime, models: { state: "ready", groups: [{ models: [{
      key: remembered.model, name: remembered.model, efforts: remembered.effort ? [remembered.effort] : [],
    }] }] } });
  }
  const runtimes = describeReadiness(target.machine, null).runtimes.map(({ id, name }) => {
    const row = offered.find((row) => row.id === id);
    const block = conversationLaunchBlock(target, machine, id)
      ?? (row?.models?.state !== "ready" || !modelGroups(row).length
        ? { message: "No confirmed models are available.", remedy: "check" } : null);
    return { id, name, ready: !block, status: block?.message, guidance: ACTION_TEXT[block?.remedy] };
  });
  return selectAgent(runtimes, offered, wanted, true);
}

export const remoteSelection = (machine, folder) => normalizeTarget({ kind: "remote", machine, target: folder });

export function launchDestination({ folderId, remote }) {
  return remote ? { targetId: remote.target } : { folderId };
}

function selectAgent(runtimes, rows, wanted, strict = false) {
  const ready = runtimes.filter((r) => r.ready);
  const runtime = strict && wanted.runtime ? wanted.runtime
    : (ready.find((r) => r.id === wanted.runtime) ?? ready[0])?.id ?? "";
  const usable = ready.some((r) => r.id === runtime);
  const groups = usable ? modelGroups(rows.find((row) => row.id === runtime)) : [];
  const models = groups.flatMap((group) => group.models);
  const last = wanted.models?.[runtime] ?? {};
  const model = models.find((m) => m.key === last.model) ?? (strict && last.model ? undefined : models[0]);
  const efforts = model?.efforts ?? [];
  const incompatibleEffort = Boolean(strict && model && last.effort && !efforts.includes(last.effort));
  const effort = incompatibleEffort ? ""
    : [last.effort, model?.defaultEffort, "medium", efforts[0]].find((e) => efforts.includes(e)) ?? "";
  return { runtimes, runtime, groups, model: model?.key ?? "", efforts, effort,
    ...(strict ? { incompatibleEffort } : {}) };
}

// The remembered `models` with the selection on screen, `chosen` by select(), and
// then a `change` to its model or effort. The effort shown is kept for the next
// model even if it was a default, and a model without efforts keeps the last one.
export function keepShown(models, chosen, change = {}) {
  const shown = { model: chosen.model, ...(chosen.effort ? { effort: chosen.effort } : {}) };
  return { ...models, [chosen.runtime]: { ...models[chosen.runtime], ...shown, ...change } };
}

// The rules of resuming an ended conversation and of choosing its new agent. No
// DOM, so it is unit tested in node.
import { select } from "./launch-model.js";

export const LIVE_NOTE = "End the live session to resume an earlier conversation.";

export function resumeLoadFailure(run, error) {
  if (run.remote) return { remoteBlocked: error.code ?? "remote_unreachable" };
  return { native: false, nativeReason: "no_session" };
}

// What the actions of one ended entry are, from what the server says it can be
// continued with (see /api/cards/{id}/runs/{run}/resume). Without that answer
// yet, nothing is promised except Change agent, which every ended entry has.
//   resume: Resume (native) is offered
//   change: Change agent is offered, and whether it shows without hover or focus
//   note: why Resume is missing, if it is
export function entryActions(entry, options) {
  if (entry.state !== "ended") return { resume: false, change: false, always: false, note: "" };
  if (options?.live) return { resume: false, change: false, always: false, note: LIVE_NOTE };
  if (options?.remoteBlocked) {
    return { resume: false, change: true, always: true, note: RESUME_ERRORS[options.remoteBlocked] ?? RESUME_ERRORS.remote_unreachable };
  }
  const native = Boolean(options?.native);
  const known = Boolean(options);
  return {
    resume: native,
    change: true,
    // Where Resume is missing, Change agent is the way on, so it stays in view.
    always: known && !native,
    note: known && !native ? NATIVE_NOTES[options.nativeReason] ?? NATIVE_NOTES.no_session : "",
  };
}

const NATIVE_NOTES = {
  no_fork: "This runtime can’t resume a session. Change agent continues from the transcript.",
  no_session: "The original session is gone or has changed. Change agent continues from the transcript.",
  pending_context: "This conversation never received its earlier history. Change agent continues from the transcript.",
};

// The destinations of a continuation: the other ready runtimes, each with its
// own last model and effort from `wanted` ({ runtime, models }) and never the
// source's. Valid for the rows now offered, or empty if none is.
export function remoteRows(catalog, names) {
  const toolsReady = (catalog.tools ?? []).every((tool) => tool.state === "ready");
  return (catalog.runtimes ?? []).map((row) => {
    const groups = new Map();
    const providers = new Map((row.auth?.providers ?? []).map((p) => [p.id, p.name]));
    const items = row.models?.state === "ready" ? row.models.items ?? [] : [];
    for (const model of items) {
      const id = model.provider ?? "";
      if (!groups.has(id)) groups.set(id, { id, provider: providers.get(id) ?? id, models: [] });
      groups.get(id).models.push({ key: model.id, name: model.name || model.id,
        efforts: model.efforts ?? [], defaultEffort: model.defaultEffort });
    }
    return {
      id: row.id, name: names[row.id] ?? row.id,
      ready: toolsReady && row.served && row.state === "ready",
      status: row.state === "ready" && !toolsReady ? "Machine setup required" : REMOTE_STATES[row.state] ?? "Unavailable",
      models: { groups: [...groups.values()] },
    };
  });
}

const REMOTE_STATES = {
  unsupported: "Unsupported on this relay", missing: "Not installed",
  outdated: "Update required", signed_out: "Signed out",
};

export function targets(rows, source, wanted) {
  const others = rows.filter((row) => row.id !== source.runtime);
  const chosen = select(others, { runtime: wanted?.runtime ?? "", models: wanted?.models ?? {} },
    source.remote ? ({ id, name, ready, status }) => ({ id, name, ready, status }) : undefined);
  return { ...chosen, runtimes: chosen.runtimes.filter((r) => r.id !== source.runtime) };
}

// Whether Play may be pressed with this selection.
export const canPlay = (chosen, busy) => Boolean(!busy && chosen?.runtime && chosen.model);

// Whether the selection is still what the person was shown.
export const sameChoice = (a, b) => ["runtime", "model", "effort"].every((k) => a?.[k] === b?.[k]);

// What the history made available is, in words: from a briefing the server built.
export function describeBriefing(briefing, names) {
  const parts = briefing.segments ?? [];
  const lines = parts.map((s) => `${names[s.runtime] ?? s.runtime}${s.model ? ` · ${s.model}` : ""}: ${s.items} item${s.items === 1 ? "" : "s"}${s.omitted ? `, ${s.omitted} left out to fit` : ""}`);
  return { lines, omitted: briefing.omitted ?? 0, bytes: briefing.bytes ?? 0 };
}

export const RESUME_ERRORS = {
  target_not_found: "The original SSH target was removed. Its transcript is still available.",
  machine_not_found: "The original SSH machine was removed. Its transcript is still available.",
  remote_unreachable: "Couldn’t reach the original SSH machine. The transcript is still available.",
  remote_machine_changed: "This SSH target now points to a different machine or account.",
  identity_changed: "This SSH target now points to a different machine or account.",
  remote_relay_unsupported: "The relay on the original machine does not support continuation.",
  remote_directory_unavailable: "The original SSH directory is missing or has changed.",
  relay_consent_required: "Authorize the relay on the original machine before continuing.",
  board_trust_required: "Allow the original SSH machine to use the board before continuing.",
  remote_authorization_required: "Authorize the relay and allow the original SSH machine to use the board before continuing.",
  continuation_target_changed: "A continuation must stay on its original target.",
  no_fork: NATIVE_NOTES.no_fork,
  no_session: NATIVE_NOTES.no_session,
  pending_context: NATIVE_NOTES.pending_context,
  tool_not_ready: "The original SSH machine needs setup before it can start an agent.",
  runtime_not_ready: "This runtime is unavailable on the original SSH machine.",
  model_not_offered: "This model or effort is unavailable on the original SSH machine.",
  card_busy: "Another conversation is live on this card.",
  native_unavailable: "The original session can’t be resumed. Use Change agent to continue from the transcript.",
  no_context: "This conversation has no readable history to continue from.",
  lineage_broken: "This conversation’s earlier history can’t be read, so it can’t be continued.",
  folder_unavailable: "The folder this conversation ran in is missing or has changed.",
  folder_not_found: "The folder this conversation ran in is no longer registered.",
  runtime_unsupported: "Lunar can’t start this runtime yet.",
  runtime_missing: "Lunar can’t find this runtime on its PATH. Install it, restart Lunar if needed, and try again.",
  tmux_missing: "Lunar runs agents in tmux, which isn’t installed or isn’t on its PATH.",
  mode_changed: "The permission mode has changed. Review it before continuing.",
  run_not_found: "This conversation no longer exists on this card.",
  conflict: "The conversation changed while this was prepared. Try again.",
  invalid: "That choice can’t be used. Review the agent, model and effort.",
  launch_failed: "The agent couldn’t start. The earlier conversation is unchanged.",
  timeout: "Couldn’t confirm the start. Try again; it won’t start twice.",
};

import assert from "node:assert/strict";
import { test } from "node:test";
import { canPlay, describeBriefing, entryActions, LIVE_NOTE, remoteRows, RESUME_ERRORS, resumeLoadFailure, sameChoice, targets } from "../../cmd/lunar/web/resume-model.js";

const row = (id, models, extra = {}) => ({
  id, name: id, install: { state: "installed" }, version: { state: "supported" }, auth: { state: "signed_in" },
  models: { state: "listed", groups: [{ provider: "", models }] }, ...extra,
});
const rows = [
  row("claude", [{ key: "sonnet", name: "Sonnet", efforts: ["low", "medium"] }]),
  row("codex", [{ key: "luna", name: "Luna", efforts: ["low", "high"], defaultEffort: "high" }]),
  row("opencode", [{ key: "glm", name: "GLM" }]),
];
const ended = { state: "ended" };

test("a live run takes both resume actions away and says why once", () => {
  const a = entryActions(ended, { live: { id: "r" }, native: true });
  assert.deepEqual([a.resume, a.change, a.note], [false, false, LIVE_NOTE]);
  assert.equal(entryActions({ state: "working" }, null).change, false);
});

test("Resume shows only where the session can be forked, and Change agent stays reachable", () => {
  const ok = entryActions(ended, { native: true });
  assert.deepEqual([ok.resume, ok.change, ok.always, ok.note], [true, true, false, ""]);
  const gone = entryActions(ended, { native: false, nativeReason: "no_session" });
  assert.deepEqual([gone.resume, gone.change, gone.always], [false, true, true]);
  assert.match(gone.note, /Change agent/);
  const unknown = entryActions(ended, null);
  assert.deepEqual([unknown.resume, unknown.change, unknown.always], [false, true, false]);
});

test("targets are the other ready runtimes with their own remembered model", () => {
  const chosen = targets(rows, { runtime: "claude", model: "sonnet" }, { runtime: "", models: { codex: { model: "luna", effort: "low" } } });
  assert.deepEqual(chosen.runtimes.map((r) => r.id), ["codex", "opencode"]);
  assert.deepEqual([chosen.runtime, chosen.model, chosen.effort], ["codex", "luna", "low"]);
});

test("the source's model names never become a target's selection", () => {
  const chosen = targets(rows, { runtime: "claude", model: "sonnet" }, { runtime: "codex", models: { claude: { model: "sonnet", effort: "low" }, codex: { model: "sonnet", effort: "low" } } });
  assert.equal(chosen.runtime, "codex");
  assert.equal(chosen.model, "luna");
  assert.equal(chosen.groups.flatMap((g) => g.models).some((m) => m.key === "sonnet"), false);
});

test("a source with no other ready runtime offers nothing to play", () => {
  const alone = [rows[0], row("codex", [], { auth: { state: "signed_out" } })];
  const chosen = targets(alone, { runtime: "claude" }, {});
  assert.equal(chosen.runtime, "");
  assert.equal(canPlay(chosen, false), false);
});

test("Play needs a valid choice and is off while one is under way", () => {
  const chosen = targets(rows, { runtime: "claude" }, {});
  assert.equal(canPlay(chosen, false), true);
  assert.equal(canPlay(chosen, true), false);
  assert.equal(sameChoice(chosen, { ...chosen }), true);
  assert.equal(sameChoice(chosen, { ...chosen, effort: "other" }), false);
});

test("a briefing is described without its text", () => {
  const out = describeBriefing({ bytes: 10, omitted: 2, segments: [{ runtime: "claude", model: "sonnet", items: 1, omitted: 0 }, { runtime: "codex", model: "", items: 4, omitted: 2 }] },
    { claude: "Claude Code", codex: "Codex" });
  assert.deepEqual(out.lines, ["Claude Code · sonnet: 1 item", "Codex: 4 items, 2 left out to fit"]);
  assert.equal(out.omitted, 2);
});

test("remote continuation offers served models from the original machine", () => {
  const snapshot = {
    tools: [{ state: "ready" }],
    runtimes: [
      { id: "claude", state: "ready", served: true, models: { state: "ready", items: [{ id: "original" }] } },
      { id: "codex", state: "ready", served: false, models: { state: "ready", items: [{ id: "unserved" }] } },
      { id: "opencode", state: "ready", served: true, auth: { providers: [{ id: "lab", name: "Remote Lab" }] },
        models: { state: "ready", items: [{ id: "lab/m", name: "Remote Model", provider: "lab",
          efforts: ["low", "high"], defaultEffort: "high" }] } },
    ],
  };
  const source = { ...ended, runtime: "claude", remote: { target: "original" } };
  const chosen = targets(remoteRows(snapshot, {}), source, { runtime: "codex", models: { opencode: { model: "local" } } });
  assert.deepEqual([chosen.runtime, chosen.model, chosen.effort], ["opencode", "lab/m", "high"]);
  assert.equal(chosen.groups[0].provider, "Remote Lab");
  assert.equal(chosen.runtimes.find((row) => row.id === "codex").ready, false);
  snapshot.runtimes[2].models.state = "timeout";
  assert.equal(canPlay(targets(remoteRows(snapshot, {}), source, {}), false), false);
});

test("offline or removed SSH targets give history a reason with a retry path", () => {
  for (const code of ["target_not_found", "remote_unreachable", "remote_relay_unsupported"]) {
    const shown = entryActions({ ...ended, remote: { target: "original" } }, { remoteBlocked: code });
    assert.equal(shown.resume, false);
    assert.equal(shown.change, true);
    assert.match(shown.note, /SSH|relay/);
  }
});

test("failed resume reads keep the SSH reason and preserve the local fallback", () => {
  const source = { ...ended, remote: { target: "original" } };
  for (const error of [new Error("network failure"), new Error("timeout"), { status: 500, code: "internal" }]) {
    assert.deepEqual(entryActions(source, resumeLoadFailure(source, error)), {
      resume: false, change: true, always: true, note: RESUME_ERRORS.remote_unreachable,
    });
  }
  const removed = resumeLoadFailure(source, { code: "target_not_found" });
  assert.equal(entryActions(source, removed).note, RESUME_ERRORS.target_not_found);
  const local = resumeLoadFailure(ended, new Error("network failure"));
  assert.equal(entryActions(ended, local).note, RESUME_ERRORS.no_session);
});

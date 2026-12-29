import assert from "node:assert/strict";
import test from "node:test";
import { agentRows, fallbackNotice, isInterrupted, keepRecoveryKey } from "../../cmd/lunar/web/recovery-model.js";

test("interrupted rows use the exact run and yield to a live replacement", () => {
  const old = { id: "original", cardId: "card", state: "ended" };
  const starting = { id: "replacement", cardId: "card", state: "starting" };
  const other = { id: "elsewhere", cardId: "other-card", state: "ended" };
  assert.deepEqual(agentRows([], [old, other]), [old, other]);
  assert.deepEqual(agentRows([starting], [old, other]), [starting, other]);
  assert.equal(isInterrupted(old, [old]), true);
  assert.equal(isInterrupted(starting, [old]), false);
  assert.equal(isInterrupted(old, []), false);
});

test("only automatic fallback adds an informational line", () => {
  for (const run of [{}, { lineage: { kind: "native" } }, { lineage: { kind: "handoff" } }]) {
    assert.equal(fallbackNotice(run), "");
  }
  assert.equal(fallbackNotice({ lineage: { kind: "handoff", automaticFallback: true } }),
    "This conversation couldn’t be resumed natively, so Lunar resumed it from the transcript.");
});

test("a lost or uncertain reply keeps the original recovery key", () => {
  for (const error of [{ code: "timeout" }, {}, { status: 502, run: { state: "starting" } },
    { code: "transcript_unsettled", status: 503 }]) assert.equal(keepRecoveryKey(error), true);
  for (const error of [{ status: 409, code: "card_busy" }, { status: 502, run: { state: "ended" } }]) {
    assert.equal(keepRecoveryKey(error), false);
  }
});

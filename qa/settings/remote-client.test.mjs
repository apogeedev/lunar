// The SSH requests of adapter.js: their routes, session renewal, cancellation
// and errors. Nothing here contacts a machine.
import test from "node:test";
import assert from "node:assert/strict";
import { liveRemote } from "../../cmd/lunar/web/adapter.js";
import { describeError } from "../../cmd/lunar/web/remote-model.js";

const sent = [];
let answer = () => [200, {}]; // (path, options) -> [status, body], or a promise of it
let tokens = 0;
globalThis.fetch = async (path, options = {}) => {
  options.signal?.throwIfAborted();
  sent.push({ path, method: options.method ?? "GET", body: options.body && JSON.parse(options.body), token: options.headers?.["X-Lunar-Session"] });
  const gaveUp = new Promise((_, reject) => options.signal?.addEventListener("abort", () => reject(options.signal.reason)));
  const [status, value] = await Promise.race([gaveUp, (path === "/api/session" ? null : answer(path, options)) ?? [200, { token: `t${++tokens}` }]]);
  return { ok: status < 400, status, json: async () => value };
};
const calls = () => sent.filter((r) => r.path !== "/api/session");
const reset = (next) => { sent.length = 0; answer = next; };

test("each operation is its route, with only the fields that the route takes", async () => {
  reset(() => [200, { aliases: ["lab"], machines: [], changes: [], names: ["app"] }]);
  assert.deepEqual(await liveRemote.aliases(), ["lab"]);
  assert.deepEqual(await liveRemote.machines(), []);
  assert.deepEqual(await liveRemote.suggestDirectories("m1", "~/a"), ["app"]);
  await liveRemote.refresh("m1");
  await liveRemote.runtimes("m1");
  await liveRemote.checkRuntimes("m1");
  await liveRemote.startSetup({ destination: "lab", directory: "~/a", extra: 1 });
  await liveRemote.authorize("m1");
  await liveRemote.setup("s1");
  await liveRemote.confirmSetup("s1", { token: "k", relay: true, board: false });
  await liveRemote.cancelSetup("s1");
  await liveRemote.planChange("m1", "tmux");
  await liveRemote.changes("m1");
  await liveRemote.change("c1");
  await liveRemote.confirmChange("c1", { token: "k" });
  await liveRemote.cancelChange("c1");
  await liveRemote.signInMethods("m1", "codex");
  await liveRemote.startSignIn("m1", "codex", "codex.device");
  await liveRemote.signIn("s2");
  await liveRemote.confirmSignIn("s2", "n");
  await liveRemote.answerSignIn("s2", "n", "q", "fixture");
  await liveRemote.openSignIn("s2", "n");
  await liveRemote.cancelSignIn("s2", "n");
  await liveRemote.revokeTrust("m1");
  answer = () => [204];
  assert.equal(await liveRemote.remove("m/1"), null);
  assert.deepEqual(calls().map((r) => [r.method, r.path.replace("/api/ssh", ""), r.body]), [
    ["GET", "/aliases", undefined], ["GET", "/machines", undefined],
    ["POST", "/machines/m1/directories/suggest", { prefix: "~/a" }],
    ["POST", "/machines/m1/refresh", {}], ["GET", "/machines/m1/runtimes", undefined],
    ["POST", "/machines/m1/runtimes/check", {}],
    ["POST", "/setups", { destination: "lab", directory: "~/a" }], ["POST", "/machines/m1/authorize", {}],
    ["GET", "/setups/s1", undefined], ["POST", "/setups/s1/confirm", { token: "k", relay: true, board: false }],
    ["POST", "/setups/s1/cancel", {}],
    ["POST", "/machines/m1/changes", { tool: "tmux" }], ["GET", "/machines/m1/changes", undefined],
    ["GET", "/changes/c1", undefined], ["POST", "/changes/c1/confirm", { token: "k" }], ["POST", "/changes/c1/cancel", {}],
    ["GET", "/machines/m1/runtimes/codex/signin", undefined],
    ["POST", "/machines/m1/runtimes/codex/signin", { action: "codex.device" }],
    ["GET", "/signins/s2", undefined], ["POST", "/signins/s2/confirm", { nonce: "n" }],
    ["POST", "/signins/s2/input", { nonce: "n", question: "q", value: "fixture" }],
    ["POST", "/signins/s2/open", { nonce: "n" }], ["POST", "/signins/s2/cancel", { nonce: "n" }],
    ["DELETE", "/machines/m1/trust", undefined], ["DELETE", "/machines/m%2F1", undefined],
  ]);
  assert.ok(calls().every((r) => r.token), "every one has the session");
});

test("directory suggestions time out at 200 ms", async (t) => {
  t.mock.timers.enable({ apis: ["setTimeout"] });
  reset(() => new Promise(() => {}));
  const pending = liveRemote.suggestDirectories("m1", "~/a").catch((error) => error);
  const waiting = Symbol("waiting");
  const result = () => Promise.race([pending, new Promise((resolve) => setImmediate(() => resolve(waiting)))]);
  t.mock.timers.tick(199);
  assert.equal(await result(), waiting);
  t.mock.timers.tick(1);
  assert.equal((await result()).code, "timeout");
  assert.equal(calls().length, 1);
});

test("a refused session is renewed once and the request sent once more", async () => {
  let refusals = 1;
  reset(() => (refusals-- > 0 ? [403, { error: "no_session" }] : [200, { machine: "m1" }]));
  assert.deepEqual(await liveRemote.checkRuntimes("m1"), { machine: "m1" });
  assert.equal(calls().length, 2);
  assert.notEqual(calls()[0].token, calls()[1].token);
});

test("a request cancelled while the session is renewed is not sent again", async () => {
  const controller = new AbortController();
  reset(() => [403, { error: "no_session" }]);
  const real = globalThis.fetch;
  globalThis.fetch = async (path, options) => {
    if (path === "/api/session") controller.abort();
    return real(path, options);
  };
  try {
    await assert.rejects(liveRemote.checkRuntimes("m1", { signal: controller.signal }), { name: "AbortError" });
  } finally { globalThis.fetch = real; }
  assert.equal(calls().length, 1);
});

test("a request cancelled during a renewal ends before it, and the renewal serves the others", async () => {
  const controller = new AbortController();
  let refuse = true;
  reset(() => (refuse ? [403, { error: "no_session" }] : [200, { machine: "m2" }]));
  const real = globalThis.fetch;
  let release;
  let renewals = 0;
  const held = new Promise((resolve) => { release = resolve; });
  globalThis.fetch = async (path, options) => {
    if (path === "/api/session") { renewals++; await held; }
    return real(path, options);
  };
  const settle = () => new Promise((resolve) => setTimeout(resolve, 5));
  try {
    const cancelled = liveRemote.checkRuntimes("m1", { signal: controller.signal });
    await settle();
    assert.deepEqual([calls().length, renewals], [1, 1]);
    refuse = false;
    const other = liveRemote.checkRuntimes("m2");
    const late = liveRemote.checkRuntimes("m3", { limit: 5 });
    controller.abort();
    await assert.rejects(cancelled, { name: "AbortError" }); // the renewal is still held
    await assert.rejects(late, { code: "timeout" });
    release();
    assert.deepEqual(await other, { machine: "m2" });
    await settle();
    assert.equal(renewals, 1);
    assert.deepEqual(calls().map((r) => r.path), ["/api/ssh/machines/m1/runtimes/check", "/api/ssh/machines/m2/runtimes/check"]);
  } finally { release(); globalThis.fetch = real; }
});

test("a cancelled request ends at once, and one cancelled before is never sent", async () => {
  const controller = new AbortController();
  reset(() => new Promise(() => {}));
  const pending = liveRemote.runtimes("m1", { signal: controller.signal });
  await new Promise((resolve) => setTimeout(resolve, 5));
  assert.equal(calls().length, 1);
  controller.abort();
  await assert.rejects(pending, { name: "AbortError" });
  await assert.rejects(liveRemote.runtimes("m1", { signal: controller.signal }), { name: "AbortError" });
  assert.equal(calls().length, 1);
});

test("a request without an answer is a timeout, not a cancellation, and is not repeated", async () => {
  reset(() => new Promise(() => {}));
  const error = await liveRemote.checkRuntimes("m1", { limit: 5 }).catch((e) => e);
  assert.equal(error.code, "timeout");
  assert.equal(describeError(error).code, "timeout");
  assert.equal(calls().length, 1);
});

test("the reason for bad input and the problem of a plan reach the words shown", async () => {
  reset(() => [400, { error: "invalid_destination", reason: "whitespace" }]);
  assert.match(describeError(await liveRemote.startSetup({ destination: "a b" }).catch((e) => e)).message, /spaces/);
  reset(() => [502, { error: "plan_failed", problem: { code: "unreachable", detail: "ssh: secret", remedy: "check_network", retry: true } }]);
  const words = describeError(await liveRemote.planChange("m1", "tmux").catch((e) => e));
  assert.equal(words.code, "unreachable");
  assert.ok(!JSON.stringify(words).includes("secret"));
});

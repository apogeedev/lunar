import test from "node:test";
import assert from "node:assert/strict";

// The adapter talks to the API with fetch; stub it with a scripted server.
function server({ signinOk }) {
  const calls = [];
  globalThis.fetch = async (path) => {
    calls.push(path);
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/runtimes") {
      return body({ runtimes: [{
        id: "opencode", name: "OpenCode",
        install: { state: "installed", path: "/bin/opencode" },
        version: { state: "supported", value: "1.0.0" },
        auth: { state: "signed_in" }, models: { state: "not_probed" },
      }] });
    }
    if (path === "/api/runtimes/opencode/signin") {
      if (!signinOk()) return body({ error: "internal" }, 500);
      return body({ signedIn: true, models: { groups: [{ name: "Acme", models: [{ key: "a/x", name: "X" }] }], more: [] } });
    }
    throw new Error(`unexpected ${path}`);
  };
  return calls;
}

test("a failed refresh evicts the older successful inspection", async () => {
  let ok = true;
  const calls = server({ signinOk: () => ok });
  const { loadRuntimes } = await import("../../cmd/lunar/web/adapter.js");
  const first = await loadRuntimes();
  assert.equal(first.runtimes[0].auth.state, "signed_in");
  ok = false;
  const failed = await loadRuntimes({ refresh: true });
  assert.equal(failed.runtimes[0].auth.state, "failed");
  // A passive poll inside the old TTL must inspect again, not reuse the success.
  const before = calls.filter((c) => c.endsWith("/signin")).length;
  const passive = await loadRuntimes();
  assert.equal(calls.filter((c) => c.endsWith("/signin")).length, before + 1);
  assert.equal(passive.runtimes[0].auth.state, "failed");
});

// A failed flow-status read must not strand a running sign-in: the attempt stays
// cancellable, the cancel carries the nonce, and the runtime can start again.
test("a failed status read keeps the sign-in recoverable", async () => {
  const posts = [];
  let statusReads = 0;
  let starts = 0;
  let flowActive = false;
  globalThis.window = { open() {} };
  globalThis.fetch = async (path, options = {}) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/onboarding/claude/start") {
      if (flowActive) return body({ error: "conflict" }, 409);
      flowActive = true;
      starts++;
      return body({ flow: `f${starts}`, nonce: `n${starts}`, event: { kind: "input", question: "q1", label: "Code", masked: true } });
    }
    if (path.startsWith("/api/onboarding/flows/") && path.endsWith("/cancel")) {
      posts.push({ path, body: JSON.parse(options.body) });
      flowActive = false;
      return body({});
    }
    if (path.startsWith("/api/onboarding/flows/")) {
      statusReads++;
      return statusReads === 1 ? body({ error: "unavailable" }, 503)
        : body({ flow: "f1", event: { kind: "input", question: "q1", label: "Code", masked: true } });
    }
    throw new Error(`unexpected ${path}`);
  };
  const { runtimeActions } = await import("../../cmd/lunar/web/adapter.js");
  const events = [];
  const first = runtimeActions.login("claude", { action: "claude.subscription", onEvent: (e) => events.push(e) });
  const settled = first.then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 2500)); // past the failed read and one good one
  assert.ok(statusReads >= 2, "the poll retried after the failed read");
  // Still answerable and cancellable after the failure.
  await runtimeActions.cancelLogin("claude");
  assert.equal(await settled, "cancelled");
  assert.deepEqual(posts.map((p) => p.body), [{ nonce: "n1" }]);
  // The runtime can start again: the server-side flow was released.
  const second = runtimeActions.login("claude", { action: "claude.subscription" });
  const secondSettled = second.then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 100));
  await runtimeActions.cancelLogin("claude");
  assert.equal(await secondSettled, "cancelled");
  assert.equal(starts, 2);
});

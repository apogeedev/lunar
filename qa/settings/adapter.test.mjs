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

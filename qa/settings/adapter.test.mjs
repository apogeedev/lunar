import test from "node:test";
import assert from "node:assert/strict";

// The dialogs' first paint reads the warm snapshot instead of waiting for a
// read, and a failed read never takes the last good one away. First in this
// file, so no other test has read anything yet.
test("peek serves the last good read and keeps it through a failed one", async () => {
  let ok = true;
  globalThis.fetch = async (path) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (!ok) return body({ error: "internal" }, 500);
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/runtimes") {
      return body({ runtimes: [{
        id: "codex", name: "Codex",
        install: { state: "installed", path: "/bin/warm" },
        version: { state: "supported", value: "9.9.9" },
        auth: { state: "signed_in", method: "chatgpt" }, models: { state: "not_probed" },
      }] });
    }
    if (path === "/api/onboarding/runtimes/codex/models") return body({ models: [{ id: "m", name: "M" }] });
    throw new Error(`unexpected ${path}`);
  };
  const { loadRuntimes, liveRuntimes } = await import("../../cmd/lunar/web/adapter.js");
  assert.equal(liveRuntimes.peek(), null); // cold start: nothing read yet
  await loadRuntimes();
  assert.deepEqual(liveRuntimes.peek()?.map((r) => r.id), ["codex"]); // synchronous
  ok = false;
  await assert.rejects(loadRuntimes({ refresh: true }));
  assert.deepEqual(liveRuntimes.peek()?.map((r) => r.id), ["codex"]); // the last good one stands
});

test("peek keeps its catalog through a failed catalog refresh", async () => {
  let catalogFails = false;
  const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
  globalThis.fetch = async (path) => {
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/runtimes") return body({ runtimes: [{
      id: "codex", name: "Codex", install: { state: "installed", path: "/bin/warm" },
      version: { state: "supported", value: "9.9.9" }, auth: { state: "signed_in", method: "chatgpt" },
    }] });
    if (path === "/api/onboarding/runtimes/codex/models") return catalogFails
      ? body({ error: "internal" }, 500) : body({ models: [{ id: "m", name: "M" }] });
    throw new Error(`unexpected ${path}`);
  };
  const { loadRuntimes, liveRuntimes } = await import("../../cmd/lunar/web/adapter.js");
  await loadRuntimes({ refresh: true });
  const good = liveRuntimes.peek();
  catalogFails = true;
  const failed = await loadRuntimes({ refresh: true });
  assert.equal(failed.runtimes[0].models.state, "timeout");
  assert.equal(liveRuntimes.peek(), good);
});

test("an older read cannot publish over a newer snapshot", async () => {
  let release;
  let catalogStarted;
  let firstCatalog = true;
  let signedIn = true;
  const held = new Promise((resolve) => { release = resolve; });
  const started = new Promise((resolve) => { catalogStarted = resolve; });
  const body = (value) => ({ ok: true, status: 200, json: async () => value });
  globalThis.fetch = async (path) => {
    if (path === "/api/runtimes") return body({ runtimes: [{
      id: "codex", name: "Codex", install: { state: "installed", path: "/bin/warm" },
      version: { state: "supported", value: "9.9.9" },
      auth: { state: signedIn ? "signed_in" : "signed_out", method: "chatgpt" },
    }] });
    if (path === "/api/onboarding/runtimes/codex/models") {
      if (firstCatalog) { firstCatalog = false; catalogStarted(); await held; }
      return body({ models: [{ id: "old", name: "Old" }] });
    }
    throw new Error(`unexpected ${path}`);
  };
  const { loadRuntimes, liveRuntimes } = await import("../../cmd/lunar/web/adapter.js");
  const older = loadRuntimes({ refresh: true });
  await started;
  signedIn = false;
  await loadRuntimes({ refresh: true });
  assert.equal(liveRuntimes.peek()[0].auth.state, "signed_out");
  release();
  await older;
  assert.equal(liveRuntimes.peek()[0].auth.state, "signed_out");
});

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

// A cancel the server never acknowledged must not strand the flow: it is
// retried, stays cancellable, and the runtime can start again afterwards.
test("a failed cancel is retried and never strands the flow", async () => {
  const cancels = [];
  let failCancels = 6; // two full rounds of retries
  let flowActive = false;
  let starts = 0;
  globalThis.window = { open() {} };
  globalThis.fetch = async (path, options = {}) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/onboarding/claude/start") {
      if (flowActive) return body({ error: "conflict" }, 409);
      flowActive = true;
      starts++;
      return body({ flow: `g${starts}`, nonce: `m${starts}`, event: { kind: "input", question: "q", label: "Code", masked: true } });
    }
    if (path.endsWith("/cancel")) {
      cancels.push(JSON.parse(options.body));
      if (failCancels-- > 0) return body({ error: "unavailable" }, 503);
      flowActive = false;
      return body({});
    }
    if (path.startsWith("/api/onboarding/flows/")) return body({ flow: "g1", event: { kind: "input", question: "q", label: "Code", masked: true } });
    throw new Error(`unexpected ${path}`);
  };
  const { runtimeActions } = await import("../../cmd/lunar/web/adapter.js");
  const first = runtimeActions.login("claude", { action: "claude.subscription" }).then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 100));
  await runtimeActions.cancelLogin("claude"); // all three tries fail
  assert.equal(await first, "cancelled");
  assert.equal(cancels.length, 3);
  // Start is refused while the cancel is still unacknowledged (tries 4-6 fail).
  const refused = await runtimeActions.login("claude", { action: "claude.subscription" }).then(() => "started", (e) => e.code);
  assert.equal(refused, "conflict");
  await runtimeActions.cancelLogin("claude"); // explicit Cancel retries the stranded flow
  assert.equal(flowActive, false);
  assert.ok(cancels.every((c) => c.nonce === "m1"));
  const again = runtimeActions.login("claude", { action: "claude.subscription" }).then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 100));
  await runtimeActions.cancelLogin("claude");
  assert.equal(await again, "cancelled");
  assert.equal(starts, 2);
});

// Cancelling a replacement sign-in while the old flow's cancel is still pending
// must not let the replacement start or open a provider page afterwards.
test("a replacement cancelled during old-flow cleanup never starts", async () => {
  let starts = 0;
  let opened = 0;
  let failCancels = 3; // the first Cancel exhausts its tries
  let release = null;
  const gate = new Promise((resolve) => { release = resolve; });
  let held = false;
  const cancels = [];
  globalThis.window = { open() { opened++; } };
  globalThis.fetch = async (path, options = {}) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/onboarding/codex/start") {
      starts++;
      return body({ flow: `c${starts}`, nonce: `n${starts}`, event: { kind: "link", url: "https://example.test/login" } });
    }
    if (path.endsWith("/cancel")) {
      cancels.push(path);
      if (failCancels > 0) { failCancels--; return body({ error: "unavailable" }, 503); }
      if (!held) { held = true; await gate; }
      return body({});
    }
    if (path.startsWith("/api/onboarding/flows/")) return body({ flow: "c1", event: { kind: "link", url: "https://example.test/login" } });
    throw new Error(`unexpected ${path}`);
  };
  const { runtimeActions } = await import("../../cmd/lunar/web/adapter.js");
  const first = runtimeActions.login("codex", { action: "codex.browser" }).then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 50));
  await runtimeActions.cancelLogin("codex"); // fails three times: the flow is stranded
  assert.equal(await first, "cancelled");
  const startsBefore = starts;
  const openedBefore = opened;
  // The replacement waits on the old flow's cleanup, which is held open.
  const second = runtimeActions.login("codex", { action: "codex.browser" }).then(() => "done", (e) => e.code);
  await new Promise((resolve) => setTimeout(resolve, 20));
  const cancelled = runtimeActions.cancelLogin("codex"); // Cancel on the replacement panel
  release();
  await cancelled;
  assert.equal(await second, "cancelled");
  assert.equal(starts, startsBefore, "no new Start after the replacement was cancelled");
  assert.equal(opened, openedBefore, "no provider page opened");
});

// The runtime stays unavailable until a cancel under way is acknowledged, even
// when the in-flight status read settles first.
test("login stays busy until its cancellation is acknowledged", async () => {
  let starts = 0;
  let releaseStatus = null;
  let releaseCancel = null;
  const statusGate = new Promise((r) => { releaseStatus = r; });
  const cancelGate = new Promise((r) => { releaseCancel = r; });
  let flowActive = false;
  let statusHeld = false;
  globalThis.window = { open() {} };
  globalThis.fetch = async (path) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/onboarding/codex/start") {
      if (flowActive) return body({ error: "conflict" }, 409);
      flowActive = true; starts++;
      return body({ flow: `d${starts}`, nonce: "n", event: { kind: "wait" } });
    }
    if (path.endsWith("/cancel")) { await cancelGate; flowActive = false; return body({}); }
    if (path.startsWith("/api/onboarding/flows/")) {
      if (!statusHeld) { statusHeld = true; await statusGate; }
      return body({ flow: "d1", event: { kind: "wait" } });
    }
    throw new Error(`unexpected ${path}`);
  };
  const { runtimeActions } = await import("../../cmd/lunar/web/adapter.js");
  let settled = false;
  const first = runtimeActions.login("codex", { action: "codex.browser" }).then(() => "done", (e) => e.code).then((v) => { settled = true; return v; });
  await new Promise((r) => setTimeout(r, 1100)); // first status read now held
  const cancelled = runtimeActions.cancelLogin("codex");
  releaseStatus();
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(settled, false, "login must not settle before the cancel is acknowledged");
  await assert.rejects(runtimeActions.login("codex", { action: "codex.browser" }), (e) => e.code === "conflict");
  releaseCancel();
  await cancelled;
  assert.equal(await first, "cancelled");
  const replacement = runtimeActions.login("codex", { action: "codex.browser" }).then(() => "done", (e) => e.code);
  await new Promise((r) => setTimeout(r, 50));
  assert.equal(starts, 2, "a replacement starts once cleanup finished");
  await runtimeActions.cancelLogin("codex");
  await replacement;
});

// A routine poll during an explicit refresh joins it instead of using the cache.
test("a passive check joins an in-flight explicit refresh", async () => {
  let catalog = "Old catalog";
  let gate = null;
  globalThis.fetch = async (path) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") return body({ token: "t" });
    if (path === "/api/runtimes") {
      return body({ runtimes: [{
        id: "codex", name: "Codex",
        install: { state: "installed", path: "/bin/codex" },
        version: { state: "supported", value: "1.0.0" },
        auth: { state: "signed_in", method: "chatgpt" }, models: { state: "not_probed" },
      }] });
    }
    if (path === "/api/onboarding/runtimes/codex/models") {
      const name = catalog;
      if (gate) await gate;
      return body({ models: [{ id: "m", name }] });
    }
    throw new Error(`unexpected ${path}`);
  };
  const { loadRuntimes } = await import("../../cmd/lunar/web/adapter.js");
  const name = (s) => s.runtimes[0].models.groups[0].models[0].name;
  assert.equal(name(await loadRuntimes()), "Old catalog");
  catalog = "New catalog";
  let release;
  gate = new Promise((r) => { release = r; });
  const explicit = loadRuntimes({ refresh: true });
  await new Promise((r) => setTimeout(r, 20));
  const passive = loadRuntimes();
  release();
  assert.equal(name(await explicit), "New catalog");
  assert.equal(name(await passive), "New catalog");
});

// A scripted Lunar that can restart: protected paths refuse any token but the
// current process's, before doing anything, as the real server does. Each test
// takes a fresh module so no cached token or attempt leaks between them.
let copies = 0;
async function restartable(handle) {
  const lunar = { generation: 1, sessions: 0, calls: [], restart() { this.generation++; } };
  globalThis.window = { open() {} };
  globalThis.fetch = async (path, options = {}) => {
    const body = (value, status = 200) => ({ ok: status < 400, status, json: async () => value });
    if (path === "/api/session") {
      lunar.sessions++;
      await lunar.onSession?.();
      return body({ token: `t${lunar.generation}` });
    }
    if (path === "/api/runtimes") {
      return body({ runtimes: ["codex", "opencode"].map((id) => ({
        id, name: id,
        install: { state: "installed", path: `/bin/${id}` },
        version: { state: "supported", value: "1.0.0" },
        auth: { state: "signed_in" }, models: { state: "not_probed" },
      })) });
    }
    const token = options.headers["X-Lunar-Session"];
    const ok = token === `t${lunar.generation}`;
    lunar.calls.push({ path, ok, body: options.body });
    if (!ok) return body({ error: "no_session" }, 403);
    return handle(path, body);
  };
  lunar.sent = (suffix) => lunar.calls.filter((c) => c.path.endsWith(suffix));
  lunar.adapter = await import(`../../cmd/lunar/web/adapter.js?restart=${++copies}`);
  return lunar;
}
const catalogs = (path, body) => path.endsWith("/signin")
  ? body({ signedIn: true, models: { groups: [{ name: "Acme", models: [{ key: "a/x", name: "X" }] }] } })
  : body({ models: [{ id: "m", name: "M" }] });
const states = (snapshot) => snapshot.runtimes.map((r) => `${r.auth.state}/${r.models.state}`);
const READY = ["signed_in/listed", "signed_in/listed"];
const tick = (ms) => new Promise((resolve) => setTimeout(resolve, ms));

test("simultaneous reads refused after a restart share one renewal", async () => {
  const lunar = await restartable(catalogs);
  assert.deepEqual(states(await lunar.adapter.loadRuntimes()), READY);
  assert.equal(lunar.sessions, 1);
  lunar.restart();
  assert.deepEqual(states(await lunar.adapter.loadRuntimes({ refresh: true })), READY);
  assert.equal(lunar.sessions, 2);
  assert.equal(lunar.calls.filter((c) => !c.ok).length, 2);
});

test("a session still refused after renewal fails the check, not the providers", async () => {
  const lunar = await restartable((path, body) => body({ error: "no_session" }, 403));
  await assert.rejects(lunar.adapter.loadRuntimes(), (e) => e.code === "no_session");
  await tick(20);
  assert.equal(lunar.calls.length, 4, "each read is sent at most twice");
});

test("other refusals never renew the session or repeat a request", async () => {
  for (const [error, status] of [["wrong_attempt", 403], [undefined, 403], ["no_session", 500]]) {
    const lunar = await restartable((path, body) => body({ error }, status));
    await assert.rejects(lunar.adapter.runtimeActions.update("claude"), (e) => e.status === status);
    assert.equal(lunar.sessions, 1);
    assert.equal(lunar.calls.length, 1);
  }
});

test("an action after a restart takes effect exactly once", async () => {
  const lunar = await restartable((path, body) => path.endsWith("/update") ? body({ state: "updated" }) : catalogs(path, body));
  await lunar.adapter.loadRuntimes();
  lunar.restart();
  await lunar.adapter.runtimeActions.update("claude");
  assert.deepEqual(lunar.sent("/update").map((c) => c.ok), [false, true]);
});

const signIn = (path, body) => path.endsWith("/start")
  ? body({ flow: "f", nonce: "n", event: { kind: "input", question: "q", masked: true } })
  : body({ flow: "f", event: { kind: "input", question: "q", masked: true } });

test("a restart ends a sign-in without replaying its secret", async () => {
  const lunar = await restartable((path, body) => path.endsWith("/signin") || path.endsWith("/models") ? catalogs(path, body) : signIn(path, body));
  const { runtimeActions, loadRuntimes } = lunar.adapter;
  const ended = runtimeActions.login("claude", { action: "claude.console" }).then(() => null, (e) => e);
  await tick(20);
  lunar.restart();
  await loadRuntimes(); // renews the shared token; the old attempt must not borrow it
  await assert.rejects(runtimeActions.answerLogin("claude", "secret"), (e) => e.code === "restarted");
  const error = await ended;
  assert.equal(error.code, "restarted");
  assert.match(error.notice, /Start it again/);
  assert.deepEqual(lunar.sent("/input").map((c) => c.ok), [false]);
  assert.equal(lunar.sent("/start").length, 1, "the login is not replayed");
  assert.equal(lunar.sent("/cancel").length, 0);
  // The user's own retry works.
  const again = runtimeActions.login("claude", { action: "claude.console" }).then(() => "done", (e) => e.code);
  await tick(20);
  await runtimeActions.cancelLogin("claude");
  assert.equal(await again, "cancelled");
  assert.equal(lunar.sent("/start").filter((c) => c.ok).length, 2);
});

test("cancelling a sign-in of the old process releases it at once", async () => {
  const lunar = await restartable(signIn);
  const { runtimeActions } = lunar.adapter;
  const ended = runtimeActions.login("claude", { action: "claude.console" }).then(() => "done", (e) => e.code);
  await tick(20);
  lunar.restart();
  await runtimeActions.cancelLogin("claude");
  assert.equal(await ended, "cancelled");
  assert.deepEqual(lunar.sent("/cancel").map((c) => c.ok), [false]);
});

test("a failed renewal fails the check, not the providers, and a later check recovers", async () => {
  let signedIn = true;
  const lunar = await restartable((path, body) => path.endsWith("/signin") && !signedIn
    ? body({ signedIn: false })
    : catalogs(path, body));
  const { loadRuntimes } = lunar.adapter;
  await loadRuntimes();
  lunar.restart();
  signedIn = false; // the new process answers differently behind an unchanged row
  lunar.onSession = () => { throw new TypeError("fetch failed"); };
  await assert.rejects(loadRuntimes({ refresh: true }), /fetch failed/);
  await tick(20);
  lunar.onSession = null;
  // A passive poll must read again, not answer from before the restart.
  assert.deepEqual(states(await loadRuntimes()), ["signed_in/listed", "signed_out/not_probed"]);
  assert.equal(lunar.sent("/models").filter((c) => c.ok).length, 2);
});

test("a sign-in cancelled during renewal never starts on the new process", async () => {
  const lunar = await restartable((path, body) => path.endsWith("/update") ? body({ state: "updated" }) : signIn(path, body));
  const { runtimeActions } = lunar.adapter;
  await runtimeActions.update("claude"); // warms the token
  lunar.restart();
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  lunar.onSession = () => held;
  const ended = runtimeActions.login("claude", { action: "claude.console" }).then(() => "done", (e) => e.code);
  await tick(20);
  const cancelled = runtimeActions.cancelLogin("claude");
  release();
  await cancelled;
  assert.equal(await ended, "cancelled");
  assert.deepEqual(lunar.sent("/start").map((c) => c.ok), [false]);
  assert.equal(lunar.sent("/cancel").length, 0);
});

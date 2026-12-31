// The state of SSH machines (remote-targets.js) and its words (remote-model.js),
// against a client whose answers each test releases.
import test from "node:test";
import assert from "node:assert/strict";
import { createRemoteTargets } from "../../cmd/lunar/web/remote-targets.js";
import { compareVersions, conversationLaunchBlock, describeError, describeMachine, describeProblem, describeReadiness, launchBlock, normalizeTarget, remoteUpdateLabel, sameTarget } from "../../cmd/lunar/web/remote-model.js";

console.error = () => {}; // the failures here are meant

const tick = () => new Promise((resolve) => setImmediate(resolve));
const machine = (id, extra = {}) => ({
  id, destination: `host-${id}`, label: "", state: "reachable", connected: true, lastCheck: "2026-01-02T03:04:05Z", problem: null,
  canonical: { user: "dev", host: id, port: 22 },
  consent: { relay: { granted: true }, board: { granted: true } }, launch: { allowed: true },
  targets: [{ id: `${id}-t1`, machine: id, path: "/a", original: "~/a", label: "" }, { id: `${id}-t2`, machine: id, path: "/b", original: "/b", label: "B" }],
  ...extra,
});
const row = (id, state = "ready", extra = {}) => ({ id, name: id, state, version: "1", auth: { state: "signed_in" }, models: { state: "ready", items: [{ id: `${id}-m`, name: "M", efforts: ["low"] }] }, ...extra });
const found = (...runtimes) => ({ tools: [{ id: "tmux", state: "ready" }, { id: "ps", state: "ready" }], runtimes: runtimes.length ? runtimes : [row("claude")] });
const view = (id, extra = {}) => ({ machine: id, checking: false, current: true, checkedAt: "2026-01-02T03:04:05Z", found: found(), problem: null, ...extra });
const unread = (id) => view(id, { current: false, checkedAt: null, found: null });
const at = (id, n = 1) => ({ kind: "remote", machine: id, target: `${id}-t${n}` });
const httpError = (status, code, extra) => Object.assign(new Error(code), { status, code, ...extra });

test("remote versions use the runtime version probe's ordering and token rules", () => {
  assert.equal(compareVersions("2.10.0", "2.9.0"), 1);
  assert.equal(compareVersions("2.9.0-beta.1", "2.9.0"), -1);
  assert.equal(compareVersions("2.9.0-beta.2", "2.9.0-beta.10"), -1);
  assert.equal(compareVersions("2.9.0-1", "2.9.0-beta"), -1);
  assert.equal(compareVersions("2.9.0-beta", "2.9.0-beta.1"), -1);
  assert.equal(compareVersions("codex-cli v2.9.0+linux", "2.9.0+mac"), 0);
  assert.equal(compareVersions("2.9.0-rc", "2.9.0-beta"), 1);
  assert.equal(compareVersions("2.9.0", "2.9.1"), -1);
  assert.equal(compareVersions("3.0.0", "2.9.1"), 1);
  assert.equal(compareVersions("18446744073709551615.0.0", "18446744073709551614.0.0"), 1);
  for (const invalid of ["", "unknown", "2.9", "2.09.0", "2.9.0-beta.01", "2.9 2.9.0", "18446744073709551616.0.0"]) {
    assert.equal(compareVersions(invalid, "2.9.0"), null, invalid);
  }
});

test("remote updates depend on readiness and accepted local versions", () => {
  const versions = new Map([["claude", "2.9.0"], ["tmux", "9.0.0"]]);
  for (const state of ["ready", "signed_out"]) {
    const tool = (version) => row("claude", state, { version });
    assert.equal(remoteUpdateLabel(tool("2.8.0"), versions), "Update");
    assert.equal(remoteUpdateLabel(tool("2.9.0"), versions), "");
    assert.equal(remoteUpdateLabel(tool("2.10.0"), versions), "");
    assert.equal(remoteUpdateLabel(tool("2.8.0"), null), "");
    assert.equal(remoteUpdateLabel(tool("2.8.0"), new Map()), "Check and update");
    assert.equal(remoteUpdateLabel(tool("2.8.0"), new Map([["claude", "unknown"]])), "Check and update");
    assert.equal(remoteUpdateLabel(tool("unreadable"), versions), "Check and update");
  }
  assert.equal(remoteUpdateLabel(row("tmux", "ready", { version: "3.4" }), versions), "");
  assert.equal(remoteUpdateLabel(row("tmux", "ready", { version: "3.4" }), new Map()), "");
  assert.equal(remoteUpdateLabel(row("tmux", "outdated"), null), "Update");
  assert.equal(remoteUpdateLabel(row("claude", "outdated"), versions), "Update");
  assert.equal(remoteUpdateLabel(row("claude", "missing"), versions), "");
});

// Every call waits in `calls` until the test answers it. An aborted one is not
// rejected, so that late answers are tried too.
function setup(options = {}) {
  const calls = [];
  const client = new Proxy({}, { get: (_, name) => (...args) => new Promise((resolve, reject) => {
    calls.push({ name, args, resolve, reject, signal: args.at(-1)?.signal, done: false });
  }) });
  const open = (name, id) => calls.filter((c) => !c.done && c.name === name && (id === undefined || c.args[0] === id));
  const settle = (how) => async (name, value, id) => {
    const call = open(name, id)[0];
    assert.ok(call, `no open ${name} ${id ?? ""}`);
    call.done = true;
    call[how](value);
    await tick();
    await tick(); // for an attempt, which waits before it reads
    return call;
  };
  let changes = 0;
  const store = createRemoteTargets({ client, profile: "p1", onChange: () => { changes++; }, wait: tick, ...options });
  const one = (id) => store.snapshot().machines.find((m) => m.id === id);
  return { store, calls, open, one, answer: settle("resolve"), refuse: settle("reject"), changes: () => changes };
}
async function loaded(machines, options) {
  const s = setup(options);
  const done = s.store.load();
  await s.answer("machines", machines);
  assert.deepEqual(await done, { status: "done" });
  return s;
}

test("targets keep their kind, and other values are none", () => {
  assert.deepEqual(normalizeTarget({ kind: "local", folderId: 3, x: 1 }), { kind: "local", folderId: 3 });
  assert.deepEqual(normalizeTarget({ ...at("m1"), folderId: 3 }), at("m1"));
  for (const bad of [null, 3, {}, { kind: "remote", machine: "m1" }, { kind: "remote", target: "t" }, { kind: "local", folderId: "3" }]) assert.equal(normalizeTarget(bad), null);
  assert.ok(sameTarget(at("m1"), at("m1")));
  assert.ok(!sameTarget(at("m1"), at("m1", 2)));
});

test("rapid changes of target: a late answer stays with its own machine", async () => {
  const s = await loaded([machine("m1"), machine("m2")]);
  const first = s.store.select(at("m1"));
  const second = s.store.select(at("m2"));
  assert.equal(s.open("runtimes", "m1")[0].signal.aborted, true, "the first read is given up");
  await s.answer("runtimes", view("m2", { found: found(row("codex")) }), "m2");
  await s.answer("runtimes", view("m1"), "m1");
  assert.deepEqual(await first, { status: "cancelled" });
  assert.deepEqual(await second, { status: "done" });
  const { selected, selection } = s.store.snapshot();
  assert.deepEqual(selection, at("m2"));
  assert.deepEqual(selected.machine.readiness.runtimes.map((r) => r.id), ["codex"]);
  assert.equal(s.one("m1").readiness.state, "never_checked");
});

test("there and back again: only the last selection's answer counts", async () => {
  const s = await loaded([machine("m1"), machine("m2")]);
  const first = s.store.select(at("m1"));
  s.store.select(at("m2"));
  const last = s.store.select(at("m1"));
  assert.equal(s.open("runtimes", "m1").length, 2);
  await s.answer("runtimes", view("m1", { found: found(row("old")) }), "m1");
  assert.equal(s.one("m1").readiness.state, "never_checked");
  await s.answer("runtimes", view("m1", { found: found(row("new")) }), "m1");
  assert.equal(s.one("m1").readiness.runtimes[0].id, "new");
  assert.deepEqual([(await first).status, (await last).status], ["cancelled", "done"]);
});

test("the directories of a machine share its state and its check", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1", 1));
  s.store.select(at("m1", 2));
  assert.equal(s.open("runtimes").length, 1);
  await s.answer("runtimes", unread("m1"));
  const checks = [s.store.check("m1"), s.store.check("m1")];
  assert.equal(s.open("checkRuntimes").length, 1);
  await s.answer("checkRuntimes", view("m1"));
  await s.answer("machines", [machine("m1")]);
  assert.deepEqual((await Promise.all(checks)).map((r) => r.status), ["done", "done"]);
  assert.equal(s.store.blocked({ runtime: "claude" }), null);
  s.store.select(at("m1", 1));
  assert.equal(s.store.blocked({ runtime: "claude" }), null);
  assert.equal(s.store.snapshot().selected.folder.label, "/a");
});

test("a read of before a check does not replace what the check found", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  s.store.check("m1");
  await s.answer("checkRuntimes", view("m1"));
  await s.answer("runtimes", unread("m1"));
  assert.equal(s.one("m1").readiness.state, "known");
});

test("a check under way at the server is joined", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", { ...unread("m1"), checking: true });
  assert.equal(s.one("m1").readiness.state, "checking");
  assert.equal(s.open("checkRuntimes").length, 1);
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(s.one("m1").readiness.checking, false);
});

test("a cancelled check ends as cancelled, shows no spinner, and its answer is dropped", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", { ...unread("m1"), checking: true });
  const check = s.store.check("m1");
  s.store.cancel("m1");
  assert.equal(s.open("checkRuntimes")[0].signal.aborted, true);
  assert.equal(s.one("m1").readiness.state, "never_checked");
  assert.equal(s.one("m1").readiness.problem, null);
  await s.answer("checkRuntimes", view("m1"));
  assert.deepEqual(await check, { status: "cancelled" });
  assert.equal(s.one("m1").readiness.state, "never_checked");
});

test("a failed check keeps what was known, does not spin, and a newer good read clears it", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", view("m1", { checking: true }));
  const check = s.store.check("m1");
  await s.refuse("checkRuntimes", httpError(undefined, "timeout"));
  await s.answer("machines", [machine("m1")]);
  assert.equal((await check).error.code, "timeout");
  let r = s.one("m1").readiness;
  assert.deepEqual([r.state, r.checking, r.problem.code, r.runtimes[0].state], ["known", false, "timeout", "ready"]);
  assert.equal(s.store.blocked({ runtime: "claude" }).code, "timeout");
  s.store.read("m1");
  await s.answer("runtimes", view("m1"));
  r = s.one("m1").readiness;
  assert.equal(r.problem, null);
  assert.equal(s.store.blocked({ runtime: "claude" }), null);
});

test("lists: the newest read wins, and a failed one keeps the machines shown", async () => {
  const s = setup();
  assert.equal(s.store.snapshot().status, "loading");
  const first = s.store.load();
  const second = s.store.load();
  const [older, newer] = s.open("machines");
  newer.resolve([machine("m2")]); newer.done = true;
  await tick();
  older.resolve([machine("m1")]); older.done = true;
  assert.deepEqual([(await first).status, (await second).status], ["done", "done"]);
  assert.deepEqual(s.store.snapshot().machines.map((m) => m.id), ["m2"]);
  const third = s.store.load();
  await s.refuse("machines", new TypeError("network"));
  assert.equal((await third).status, "failed");
  const shown = s.store.snapshot();
  assert.deepEqual([shown.status, shown.error.code, shown.machines.length], ["ready", "unknown", 1]);
});

test("a list that was never read is failed, not empty", async () => {
  const s = setup();
  s.store.load();
  await s.refuse("machines", new TypeError("network"));
  assert.equal(s.store.snapshot().status, "failed");
});

test("offline machines stay in the list with their directories and last check", async () => {
  const offline = machine("m1", { state: "disconnected", connected: false, problem: { code: "unreachable", detail: "ssh: secret", remedy: "check_network", retry: true } });
  const s = await loaded([offline, machine("m2", { state: "never_checked", lastCheck: undefined }), machine("m3", { state: "unsupported" }), machine("m4", { state: "probing" }), machine("m5")]);
  assert.deepEqual(s.store.snapshot().machines.map((m) => m.availability), ["offline", "never_checked", "unavailable", "checking", "online"]);
  const m = s.one("m1");
  assert.equal(m.folders.length, 2);
  assert.equal(m.lastCheck, Date.parse("2026-01-02T03:04:05Z"));
  assert.equal(s.one("m2").lastCheck, null);
  assert.ok(!JSON.stringify(s.store.snapshot()).includes("secret"));
  const codes = [];
  for (const id of ["m1", "m2", "m3", "m4"]) { s.store.select(at(id)); codes.push(s.store.blocked().code); }
  assert.deepEqual(codes, ["unreachable", "never_checked", "unavailable", "checking"]);
});

test("a refresh shows as checking, and an older list does not undo its answer", async () => {
  const s = await loaded([machine("m1", { state: "disconnected" })]);
  const list = s.store.load();
  const refresh = s.store.refresh("m1");
  assert.equal(s.one("m1").availability, "checking");
  await s.answer("refresh", machine("m1"));
  await s.answer("machines", [machine("m1", { state: "disconnected" })]);
  await list;
  assert.equal(s.one("m1").availability, "online");
  await s.answer("runtimes", unread("m1"));
  assert.equal((await refresh).status, "done");
});

const code = (s) => s.store.blocked({ runtime: "claude" })?.code ?? null;
async function ready() {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), null);
  return s;
}

test("a read that a refresh overtook does not count, and one that begins after it does", async () => {
  const s = await ready();
  const old = s.store.read("m1");
  const refreshes = [s.store.refresh("m1"), s.store.refresh("m1")];
  assert.equal(s.one("m1").readiness.current, false);
  await s.answer("refresh", machine("m1"));
  const [before, after, ...more] = s.open("runtimes", "m1");
  assert.deepEqual([before.signal.aborted, after.signal.aborted, more.length], [true, false, 0]);
  assert.equal(code(s), "not_current");
  await s.answer("runtimes", view("m1")); // the old one
  assert.equal(code(s), "not_current");
  await s.answer("runtimes", view("m1", { current: false }));
  assert.equal(code(s), "not_current");
  assert.deepEqual((await Promise.all([old, ...refreshes])).map((r) => r.status), ["done", "done", "done"]);
  s.store.check("m1");
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(code(s), null);
});

test("a read answered during a refresh is not current either", async () => {
  const s = await ready();
  s.store.read("m1");
  s.store.refresh("m1");
  await s.answer("runtimes", view("m1"));
  assert.equal(s.one("m1").readiness.current, false);
  await s.answer("refresh", machine("m1"));
  assert.equal(code(s), "not_current");
});

test("nothing asked and answered while a refresh is at work is current", async () => {
  const s = await ready();
  s.store.refresh("m1");
  s.store.read("m1");
  await s.answer("runtimes", view("m1"));
  assert.equal(s.one("m1").readiness.current, false);
  s.store.check("m1");
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(s.one("m1").readiness.current, false);
  assert.equal(s.open("runtimes").length, 0, "the refresh reads again itself");
  await s.answer("refresh", machine("m1"));
  assert.equal(s.one("m1").readiness.current, false);
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), null);
});

test("no change shown at the end of a refresh allows a launch on what a check found during it", async () => {
  const shown = [];
  const s = setup({ onChange: () => shown.push(code(s)) });
  s.store.load();
  await s.answer("machines", [machine("m1")]);
  s.store.select(at("m1"));
  s.store.refresh("m1");
  s.store.check("m1");
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(s.one("m1").readiness.current, false);
  await s.answer("refresh", machine("m1"));
  assert.ok(!shown.includes(null));
  assert.equal(code(s), "not_current");
});

test("a refresh that fails or is cancelled leaves nothing current", async () => {
  const s = await ready();
  s.store.refresh("m1");
  await s.refuse("refresh", httpError(undefined, "timeout"));
  assert.equal(code(s), "not_current");
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), null);
  s.store.refresh("m1");
  s.store.cancel("m1");
  assert.equal(code(s), "not_current");
});

test("a refresh cancelled while it reads again ends as cancelled, and keeps its answer", async () => {
  const s = await loaded([machine("m1", { state: "disconnected" })]);
  s.store.select(at("m1"));
  await s.answer("runtimes", view("m1"));
  const joined = [s.store.refresh("m1"), s.store.refresh("m1")];
  await s.answer("refresh", machine("m1"));
  s.store.cancel("m1");
  assert.equal(s.open("runtimes")[0].signal.aborted, true);
  // The read is not answered yet.
  assert.deepEqual(await Promise.all(joined), [{ status: "cancelled" }, { status: "cancelled" }]);
  assert.deepEqual([s.one("m1").availability, code(s)], ["online", "not_current"]);
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), "not_current");
});

test("a refresh that failed is still told as failed if its last read is cancelled", async () => {
  const s = await ready();
  const refresh = s.store.refresh("m1");
  await s.refuse("refresh", httpError(undefined, "timeout"));
  s.store.cancel("m1");
  assert.equal((await refresh).error.code, "timeout");
});

test("a check cancelled while the list is read keeps what it found, and the list goes on", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", unread("m1"));
  const check = s.store.check("m1");
  await s.answer("checkRuntimes", view("m1"));
  s.store.cancel("m1");
  assert.deepEqual(await check, { status: "cancelled" });
  assert.equal(code(s), null);
  assert.equal(s.open("machines")[0].signal.aborted, false);
});

test("a check that a refresh overtook is confirmed by one read before it counts", async () => {
  const s = await ready();
  const checks = [s.store.check("m1"), s.store.check("m1")];
  s.store.refresh("m1");
  await s.answer("refresh", machine("m1"));
  await s.answer("runtimes", view("m1", { current: false }));
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(code(s), "not_current");
  assert.equal(s.open("runtimes").length, 1);
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), null);
  await s.answer("machines", [machine("m1")]);
  assert.deepEqual((await Promise.all(checks)).map((r) => r.status), ["done", "done"]);
});

test("a read of before a change of a tool ended does not count", async () => {
  const s = await ready();
  const change = s.store.changeTool("m1", "tmux");
  s.store.read("m1");
  await s.answer("planChange", { id: "c1", state: "done", machine: "m1", problem: null });
  assert.equal(change.state().phase, "done");
  await s.answer("runtimes", view("m1")); // the old one
  assert.equal(code(s), "not_current");
  await s.answer("runtimes", view("m1"));
  assert.equal(code(s), null);
});

test("relay diagnostics tolerate legacy responses and distinguish same-version builds", () => {
  const legacy = machine("m1");
  assert.deepEqual(describeMachine(legacy).relay, { running: "", expected: "", state: "", notice: "" });
  assert.deepEqual(describeMachine({ ...legacy, relayVersion: "2.0.0" }).relay,
    { running: "2.0.0", expected: "", state: "", notice: "" });

  const pending = { ...legacy, connected: true, relayVersion: "2.0.0", expectedRelayVersion: "2.0.0",
    relayBuild: "a".repeat(64), expectedRelayBuild: "a".repeat(12) + "b".repeat(52), upgradePending: true,
    upgradeReason: "future_reason" };
  assert.deepEqual(describeMachine(pending).relay, {
    running: "2.0.0 · aaaaaaaaaaaaa", expected: "2.0.0 · aaaaaaaaaaaab",
    state: "deferred",
    notice: "Relay upgrade pending. New sessions on this connection use the running relay build.",
  });
  assert.match(describeMachine({ ...pending, connected: false }).relay.notice, /at the last successful connection/);
  const legacyBusy = describeMachine({ ...pending, upgradeReason: "handover_legacy_busy" });
  assert.match(legacyBusy.relay.notice, /after its conversations finish\. Let them finish, then refresh\./);
  assert.match(legacyBusy.relay.notice, /New sessions on this connection use the running relay build\./);
  assert.equal(launchBlock(at("m1"), legacyBusy), null);
  assert.equal(describeMachine({ ...pending, upgradePending: false }).relay.notice, "");
});

test("relay progress blocks launch while ownership is unsettled and clears when ready", () => {
  const base = machine("m1");
  for (const [upgradeState, reason, notice] of [
    ["updating", "relay_updating", /updating the relay/],
    ["recovery_required", "recovery_required", /confirm the relay’s recovery/],
  ]) {
    const m = describeMachine({ ...base, upgradeState, launch: { allowed: false, reason } });
    assert.match(m.relay.notice, notice);
    assert.equal(launchBlock(at("m1"), m).code, reason);
  }
  const incompatible = describeMachine({ ...base, connected: true, upgradeState: "deferred",
    upgradePending: true, upgradeReason: "handover_incompatible" });
  assert.equal(incompatible.availability, "online");
  assert.match(incompatible.relay.notice, /state format can’t be safely transferred/);
  assert.equal(launchBlock(at("m1"), incompatible), null);
  const restored = describeMachine({ ...base, connected: true, upgradeState: "restored" });
  assert.match(restored.relay.notice, /previous relay was restored/);
  const ready = describeMachine({ ...base, upgradeState: "ready" });
  assert.equal(ready.relay.notice, "");
  assert.equal(launchBlock(at("m1"), ready), null);
});

test("new conversations block access, relay maintenance and definite tool failures", () => {
  const target = at("m1");
  const entry = describeMachine(machine("m1"));
  const block = (m, id = "claude") => conversationLaunchBlock(target, m, id)?.code ?? null;
  assert.equal(block({ ...entry, availability: "never_checked" }), null);
  assert.equal(block({ ...entry, availability: "offline" }), null);
  assert.equal(block({ ...entry, folders: [] }), "target_not_found");
  for (const reason of ["relay_consent_required", "board_trust_required"]) {
    assert.equal(block({ ...entry, launch: { allowed: false, reason } }), reason);
  }
  assert.equal(block({ ...entry, relay: { state: "updating" } }), "relay_updating");
  assert.equal(block({ ...entry, relay: { state: "recovery_required" } }), "recovery_required");
  const readiness = describeReadiness("m1", view("m1", { current: false }));
  const missing = { ...readiness, tools: [{ id: "tmux", state: "missing", message: "tmux is missing" }] };
  assert.equal(block({ ...entry, readiness: missing }), "missing");
});

test("partial readiness: each runtime stands by itself, signed out apart from missing", () => {
  const r = describeReadiness("m1", view("m1", { found: found(row("claude"), row("codex", "signed_out"), row("opencode", "missing"), row("x", "timeout")) }));
  assert.deepEqual(r.runtimes.map((x) => [x.state, x.action?.kind ?? null]), [["ready", null], ["signed_out", "sign_in"], ["missing", "install"], ["timeout", "check"]]);
  const m = describeMachine(machine("m1"));
  const block = (runtime, model, effort) => launchBlock(at("m1"), m, r, { runtime, model, effort })?.code ?? null;
  assert.deepEqual([block("claude"), block("codex"), block("opencode")], [null, "signed_out", "missing"]);
  assert.deepEqual([block("claude", "claude-m", "low"), block("claude", "claude-m", "max"), block("claude", "other")], [null, "model_not_offered", "model_not_offered"]);
});

test("an effort needs a model, also when the models are not known", () => {
  const m = describeMachine(machine("m1"));
  for (const models of [undefined, { state: "unavailable" }]) {
    const r = describeReadiness("m1", view("m1", { found: found(row("claude", "ready", models && { models })) }));
    const block = (choice) => launchBlock(at("m1"), m, r, { runtime: "claude", ...choice });
    assert.equal(block({}), null);
    assert.deepEqual([block({ effort: "high" }).code, block({ effort: "high" }).remedy], ["model_not_offered", "choose_model"]);
  }
});

test("a missing tool or an old finding blocks every runtime", () => {
  const m = describeMachine(machine("m1"));
  const noTmux = describeReadiness("m1", view("m1", { found: { ...found(), tools: [{ id: "tmux", state: "missing" }] } }));
  const block = launchBlock(at("m1"), m, noTmux, { runtime: "claude" });
  assert.deepEqual([block.code, block.action], ["missing", { kind: "install", machine: "m1", tool: "tmux" }]);
  assert.equal(launchBlock(at("m1"), m, describeReadiness("m1", view("m1", { current: false })), { runtime: "claude" }).code, "not_current");
  assert.equal(launchBlock(at("m1"), m, describeReadiness("m2", view("m2")), { runtime: "claude" }).code, "never_checked", "another machine's readiness is not used");
});

test("a remote selection is launched as chosen or not at all", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", view("m1"));
  assert.deepEqual(s.store.launchTarget({ runtime: "claude" }), at("m1"));
  const removal = s.store.remove("m1");
  await s.answer("remove", null);
  assert.equal((await removal).status, "done");
  assert.deepEqual(s.store.snapshot().selection, at("m1"), "nothing is chosen instead");
  assert.throws(() => s.store.launchTarget({ runtime: "claude" }), { code: "machine_not_found" });
  s.store.select(null);
  assert.throws(() => s.store.launchTarget({}), { code: "no_target" });
  s.store.select({ kind: "local", folderId: 2 });
  assert.deepEqual(s.store.launchTarget({}), { kind: "local", folderId: 2 });
});

test("a machine removed here does not return with a list read before", async () => {
  const s = await loaded([machine("m1")]);
  const list = s.store.load();
  s.store.remove("m1");
  await s.answer("remove", null);
  await s.answer("machines", [machine("m1")]);
  await list;
  assert.equal(s.store.snapshot().machines.length, 0);
});

test("revoked trust blocks launches, and outlives a refresh of before", async () => {
  const s = await loaded([machine("m1")]);
  s.store.select(at("m1"));
  await s.answer("runtimes", view("m1"));
  s.store.refresh("m1");
  s.store.revokeTrust("m1");
  await s.answer("revokeTrust", machine("m1", { launch: { allowed: false, reason: "board_trust_required" } }));
  await s.answer("refresh", machine("m1"));
  assert.deepEqual([s.store.blocked().code, s.store.blocked().remedy], ["board_trust_required", "authorize"]);
});

test("nothing that answers after the profile's store ended counts", async () => {
  const s = await loaded([machine("m1")]);
  const pending = [s.store.select(at("m1")), s.store.refresh("m1"), s.store.load()];
  const before = s.changes();
  s.store.dispose();
  assert.ok(s.calls.filter((c) => c.signal && !c.done).every((c) => c.signal.aborted));
  await s.answer("runtimes", view("m1"));
  await s.answer("refresh", machine("m1"));
  await s.answer("machines", [machine("m1")]);
  assert.deepEqual((await Promise.all(pending)).map((r) => r.status), ["cancelled", "cancelled", "cancelled"]);
  assert.equal(s.changes(), before);
  assert.equal(s.store.snapshot().machines.length, 0);
  assert.throws(() => s.store.launchTarget({}), { code: "stale_profile" });
  const sentBefore = s.calls.length;
  s.store.add("lab", "~/a");
  await tick();
  assert.equal(s.calls.length, sentBefore, "nothing is sent afterwards");
});

test("a page whose board was replaced ends its store", async () => {
  const s = await loaded([machine("m1")]);
  s.store.refresh("m1");
  await s.refuse("refresh", httpError(409, "stale_profile"));
  assert.equal(s.store.snapshot().machines.length, 0);
});

const attempt = (state, extra = {}) => ({ id: "s1", state, machine: "", destination: "lab", steps: [], confirm: null, target: null, problem: null, ...extra });
const asking = attempt("confirm", { confirm: { token: "k", relay: {}, board: true } });

test("a setup is followed, asks once, sends only what was agreed to, and reads the list again", async () => {
  const s = await loaded([]);
  const add = s.store.add("lab", "~/a");
  assert.equal(add.state().phase, "starting");
  await s.answer("startSetup", attempt("testing"));
  await s.answer("setup", asking);
  assert.equal(add.state().phase, "confirm");
  add.confirm({ relay: true });
  add.confirm({ relay: true });
  assert.equal(s.open("confirmSetup").length, 1);
  assert.deepEqual(s.open("confirmSetup")[0].args, ["s1", { token: "k", relay: true, board: false }]);
  await s.answer("confirmSetup", attempt("connecting"));
  await tick();
  await s.answer("setup", attempt("done", { target: { id: "m1-t1", machine: "m1" } }));
  assert.equal(add.state().phase, "done");
  await s.answer("machines", [machine("m1")]);
  assert.equal(s.one("m1").folders.length, 2);
});

test("a setup cancelled before it is answered is cancelled once it is", async () => {
  const s = await loaded([]);
  const add = s.store.add("lab", "~/a");
  add.cancel();
  assert.equal(add.state().phase, "cancelling");
  await s.answer("startSetup", attempt("testing"));
  assert.deepEqual(s.open("cancelSetup")[0].args, ["s1"]);
  await s.answer("cancelSetup", attempt("cancelled"));
  assert.equal(add.state().phase, "cancelled");
});

test("a confirmation without an answer is read, not repeated", async () => {
  const s = await loaded([machine("m1")]);
  const change = s.store.changeTool("m1", "tmux");
  await s.answer("planChange", { ...asking, machine: "m1", confirm: { token: "k" } });
  change.confirm();
  await s.refuse("confirmChange", httpError(undefined, "timeout"));
  assert.equal(s.calls.filter((c) => c.name === "confirmChange").length, 1);
  assert.equal(change.state().error.code, "timeout");
  await s.answer("change", attempt("done"));
  assert.equal(change.state().phase, "done");
  assert.equal(s.open("runtimes", "m1").length, 1, "the machine's runtimes are read again");
});

test("an attempt that cannot be read is lost, not failed, and can be taken up again", async () => {
  const s = await loaded([]);
  const add = s.store.add("lab", "~/a");
  await s.answer("startSetup", attempt("connecting"));
  for (let i = 0; i < 5; i++) { await tick(); await s.refuse("setup", new TypeError("network")); }
  assert.equal(add.state().phase, "lost");
  add.resume();
  await s.answer("setup", attempt("failed", { problem: { code: "authentication", detail: "secret", remedy: "open_terminal" } }));
  const { phase, view: shown } = add.state();
  assert.equal(phase, "failed");
  assert.equal(shown.problem.command, "ssh lab");
  assert.ok(!JSON.stringify(shown).includes("secret"));
});

test("a registered action runs for its machine, which is then checked again", async () => {
  const s = await loaded([machine("m1")]);
  const action = { kind: "sign_in", machine: "m1", tool: "codex" };
  assert.equal(s.store.can(action), false);
  assert.equal((await s.store.act(action)).status, "failed");
  let given;
  const off = s.store.register("sign_in", async (context) => { given = context; });
  assert.equal(s.store.can(action), true);
  const run = s.store.act(action);
  await tick();
  assert.deepEqual([given.machine.id, given.tool, given.signal.aborted, given.targets], ["m1", "codex", false, s.store]);
  await s.answer("checkRuntimes", view("m1"));
  await s.answer("machines", [machine("m1")]);
  assert.equal((await run).status, "done");
  off();
  assert.equal(s.store.can(action), false);
});

test("callers who join an action share its handler and the one check that follows", async () => {
  const s = await loaded([machine("m1")]);
  const action = { kind: "install", machine: "m1", tool: "codex" };
  let runs = 0;
  let release;
  s.store.register("install", () => { runs++; return new Promise((resolve) => { release = resolve; }); });
  const joined = [s.store.act(action), s.store.act(action)];
  await tick();
  release();
  await tick();
  joined.push(s.store.act(action)); // during the check
  await tick();
  const checks = s.calls.filter((c) => c.name === "checkRuntimes");
  assert.deepEqual([runs, checks.length, checks[0].signal.aborted], [1, 1, false]);
  await s.answer("checkRuntimes", view("m1"));
  assert.equal(s.open("machines").length, 1);
  await s.answer("machines", [machine("m1")]);
  assert.deepEqual((await Promise.all(joined)).map((r) => r.status), ["done", "done", "done"]);
  assert.equal(s.calls.filter((c) => c.name === "checkRuntimes").length, 1);
  s.store.act(action);
  assert.equal(runs, 2, "a later one runs again");
});

test("an action cancelled while its handler goes on can be started again", async () => {
  const s = await loaded([machine("m1")]);
  const action = { kind: "install", machine: "m1", tool: "codex" };
  const releases = [];
  s.store.register("install", () => new Promise((resolve) => { releases.push(resolve); }));
  const first = s.store.act(action);
  s.store.cancel("m1");
  const second = s.store.act(action);
  assert.equal(releases.length, 2);
  releases[0]();
  assert.deepEqual(await first, { status: "cancelled" });
  assert.equal(s.open("checkRuntimes").length, 0);
  releases[1]();
  await tick();
  await s.answer("checkRuntimes", view("m1"));
  await s.answer("machines", [machine("m1")]);
  assert.equal((await second).status, "done");
});

test("an action cancelled during the check that follows ends as cancelled for all who joined", async () => {
  const s = await ready();
  const action = { kind: "install", machine: "m1", tool: "codex" };
  let runs = 0;
  s.store.register("install", async () => { runs++; });
  const joined = [s.store.act(action), s.store.act(action)];
  await tick();
  s.store.cancel("m1");
  assert.equal(s.open("checkRuntimes")[0].signal.aborted, true);
  assert.deepEqual(await Promise.all(joined), [{ status: "cancelled" }, { status: "cancelled" }]);
  assert.equal(code(s), "not_current", "the action may have changed the machine");
  s.store.act(action);
  assert.equal(runs, 2, "it can be started again");
});

test("failures are short words, never the server's own", () => {
  const p = describeProblem({ code: "authentication", detail: "secret", guidance: "secret", remedy: "open_terminal", retry: false }, "lab");
  assert.deepEqual([p.command, JSON.stringify(p).includes("secret")], ["ssh lab", false]);
  const recovery = describeProblem({ code: "recovery_required", remedy: "refresh", retry: false });
  assert.deepEqual(recovery, { code: "recovery_required", remedy: "refresh", retry: false,
    message: "Lunar couldn’t confirm the relay’s recovery. Refresh the connection to check again." });
  for (const code of ["constructor", "new_code"]) assert.equal(describeProblem({ code, detail: "secret" }).code, "unknown");
  assert.ok(!JSON.stringify(describeError(Object.assign(new Error("secret"), { code: "new_code", detail: "secret" }))).includes("secret"));
  assert.equal(describeError(new DOMException("x", "AbortError")), null);
  assert.equal(describeError({ code: "identity_changed" }).remedy, "authorize");
});

test("each refusal of a remote launch says what to do", () => {
  const remedies = {
    remote_unreachable: "refresh", remote_machine_changed: "authorize",
    remote_relay_unsupported: "finish_conversations", remote_directory_unavailable: "choose_target",
  };
  for (const [code, remedy] of Object.entries(remedies)) {
    const words = describeError(httpError(409, code, { detail: "secret" }), "lab");
    assert.deepEqual([words.code, words.remedy, JSON.stringify(words).includes("secret")], [code, remedy, false]);
  }
});

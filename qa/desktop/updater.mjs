// Hidden only. The helper requests a launch, and the observed harness owns
// the process so both exits must have native proof.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { copyFileSync, existsSync, lstatSync, mkdirSync, readFileSync, readdirSync, symlinkSync, unlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { reporter, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, Desktop, unsupported } from "./harness.mjs";
import { buildSeed, checkBoardSockets, seedFolder, startFixtureAgent } from "./failure-fixture.mjs";
import { sha } from "./updater-fixture.mjs";

assert.equal(process.argv.length, 2, "Usage: node qa/desktop/updater.mjs");
const obstacle = unsupported();
if (obstacle) {
  console.error("qa/desktop: not run:", obstacle);
  process.exit(2);
}
const { check, finish } = reporter();
const d = Desktop.forHiddenProbe();
const read = file => readFileSync(file, "utf8");
const hash = file => sha(readFileSync(file));
const inode = file => lstatSync(file).ino;
const prefix = join(d.work, "brew");
const opt = join(prefix, "opt/lunar");
const helper = join(prefix, "bin/lunar-install");
const receiptFor = bundle => join(d.home, ".lunar-homebrew", sha(bundle) + ".json");
const helpers = () => readdirSync(d.home).filter(name => /^helper-\d+$/.test(name)).map(name => Number(name.slice(7)));
const launch = join(d.home, "launch");
const agentPath = join(d.work, "agent");

async function waitState(app, description, match) {
  let state;
  const ok = await until(async () => {
    try { state = await app.probe("state"); } catch { return false; }
    return state.ready && match(state);
  }, 20000);
  assert.ok(ok, description + " " + JSON.stringify(state));
  return state;
}

function verifyBundle(version) {
  const plist = join(d.bundle, "Contents/Info.plist");
  for (const [key, expected] of Object.entries({ CFBundleIdentifier: d.id, LSUIElement: "true", CFBundleVersion: version })) {
    assert.equal(execFileSync("/usr/bin/plutil", ["-extract", key, "raw", plist], { timeout: 5000, encoding: "utf8" }).trim(), expected);
  }
  execFileSync("/usr/bin/codesign", ["--verify", "--deep", "--strict", d.bundle], { timeout: 10000 });
  const recorded = JSON.parse(read(receiptFor(d.bundle)));
  assert.equal(recorded.inode, inode(d.bundle));
  assert.equal(recorded.target, d.bundle);
  assert.equal(recorded.build.sha256, hash(d.binary));
  assert.equal(hash(d.binary), hash(join(opt, "libexec/Lunar.app/Contents/MacOS/Lunar")));
  console.log(version, recorded.build.sha256, "fixture helper", hash(helper));
}

async function journey() {
  await d.buildUpdater();
  for (const dir of ["opt", "bin"]) mkdirSync(join(prefix, dir));
  symlinkSync("../Cellar/lunar/2.2.2", opt);
  symlinkSync("../opt/lunar/bin/lunar-install", helper);
  execFileSync(helper, ["--destination-dir", d.work], {
    env: { HOME: d.home, CFFIXED_USER_HOME: d.home, PATH: "/usr/bin:/bin:/usr/sbin:/sbin" }, timeout: 60000,
  });
  verifyBundle("2.2.2");
  const old = inode(d.bundle);
  const original = hash(d.binary);
  const unchanged = () => {
    assert.equal(inode(d.bundle), old);
    assert.equal(hash(d.binary), original);
    assert.ok(!existsSync(launch));
  };
  copyFileSync(d.binary, agentPath);
  const seed = buildSeed(d);
  const work = execFileSync(seed, [d.data, "profile", "Work"], { encoding: "utf8", timeout: 30000 }).trim();
  assert.match(work, /^[a-z0-9-]+$/);
  const root = join(d.catalog, "profiles", work);
  const folder = seedFolder(seed, root, d.folder);
  const app = await d.launch();
  const initial = await waitState(app, "Default", s => s.profile && !s.offer);
  assert.notEqual(initial.profile, work);
  assert.equal(await app.probe("status"), "idle");
  await app.probe("switchWork", work);
  await waitState(app, "Work", s => s.profile === work);
  const agent = await startFixtureAgent(d, app, root, folder, "Keep running", agentPath);
  await agent.kickoff();
  const report = state => execFileSync(seed, [root, "append", agent.id], {
    input: JSON.stringify([["status", { state }]]), timeout: 30000,
  });
  report("working");
  assert.equal(await app.probe("queue", agent.id), "queued");
  await app.probe("openDraft");
  await waitState(app, "editor", s => s.draft === "");
  await app.probe("draft");

  unlinkSync(opt);
  symlinkSync("../Cellar/lunar/2.2.3", opt);
  const plist = join(opt, "libexec/Lunar.app/Contents/Info.plist");
  for (const file of [receiptFor(d.bundle), helper, plist]) {
    const saved = readFileSync(file);
    try {
      writeFileSync(file, Buffer.concat([saved, Buffer.from(" ")]));
      assert.equal(await app.probe("status"), "idle", file);
      unchanged();
    } finally { writeFileSync(file, saved); }
  }
  assert.equal(await app.probe("status"), "ready");
  check("equal version, wrong receipt, stale helper and broken signature stay idle", true);
  await app.probe("focus");
  await waitState(app, "offer", s => s.offer);
  await app.probe("watch");
  await app.probe("offer");
  await waitState(app, "version", s => s.title === "Update to Lunar 2.2.3");
  await app.probe("later");
  await waitState(app, "Later", s => !s.title && s.offer && s.posts === 0);
  unchanged();
  assert.deepEqual(helpers(), []);
  check("Later keeps the installed copy and sends no install request", true);

  await app.probe("offer");
  await app.probe("install");
  await waitState(app, "save cancellation", s => s.posts === 1 && s.error?.includes("stayed open"));
  unchanged();
  assert.ok(agent.live());
  assert.equal(helpers().length, 1);
  assert.ok(await until(() => !alive(helpers()[0]), 5000), "cancelled helper still running");
  check("failed save cancels the prepared helper and leaves Work running", true);
  await app.probe("install");
  await d.finishHidden();
  assert.ok(await until(() => existsSync(launch), 20000), "no helper launch request");
  const [path, pid] = read(launch).split("\n");
  assert.equal(path, d.bundle);
  assert.match(pid, /^[1-9]\d*$/);
  assert.ok(await until(() => !alive(Number(pid)), 5000), "restart helper still running");
  assert.notEqual(inode(d.bundle), old);
  verifyBundle("2.2.3");
  assert.equal(helpers().length, 2);
  assert.ok(helpers().includes(Number(pid)));
  assert.ok(agent.live() && agent.delivered());
  report("idle");
  const next = await d.launch();
  const restored = await waitState(next, "restored Work", s => s.profile === work && !s.offer);
  assert.equal(restored.posts, 2, "one cancelled POST and one successful POST");
  assert.match((await next.probe("overview")).version, /^v2\.2\.3 /);
  assert.equal(await next.probe("status"), "idle");
  await next.probe("openDraft");
  await waitState(next, "restored draft", s => s.draft === "saved across update");
  const token = (await next.request("GET", "/api/session")).body.token;
  assert.ok(await until(async () => {
    const result = await next.request("GET", `/api/runs/${agent.id}/interaction`, { headers: { "X-Lunar-Session": token } });
    return result.status === 200 && result.body.queue?.id === "restart" && result.body.queue.state === "delivered";
  }, 15000), "the surviving agent did not receive the queued message");
  assert.ok(agent.live());
  assert.deepEqual(agent.turns(), ["Keep running", "After restart"]);
  check("signed replacement relaunched at the requested path with Work, draft and the same live run", true);
  await next.quit();
  await d.finishHidden();
  assert.deepEqual(agent.turns(), ["Keep running", "After restart"]);
  assert.equal(helpers().length, 2);
  assert.ok(!existsSync(receiptFor(d.bundle).replace(/\.json$/, ".error")));
}

let stop;
const interrupted = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(signal)));
const timer = setTimeout(() => stop(new Error("updater exceeded eight minutes")), 480000);
try {
  await Promise.race([journey(), interrupted]);
} catch (error) {
  check("hidden updater journey", false, d.sanitized(error.stack));
  console.log(await d.diagnose());
} finally {
  clearTimeout(timer);
  const sockets = d.roots().map(tmuxSocket);
  await d.close(check, { failOnForced: true });
  checkBoardSockets(d, sockets, check);
  check("no fixture processes or files remain", !d.processes().length && !d.leftovers().files.length);
}
finish();

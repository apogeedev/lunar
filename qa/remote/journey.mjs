#!/usr/bin/env node
// The first remote conversation over real SSH, on a disposable host of qa/ssh that it
// starts and removes. See qa/remote/README.md.
//
//   node qa/remote/journey.mjs [--distro debian|ubuntu] [--platform linux/amd64]
//   node qa/remote/journey.mjs --all [--platform P]    two journeys and two cleanup cases in parallel
//
// --fail-at cut fails on purpose in the middle of the turn, with SSH cut; --hang-at cut
// waits there for a signal. Both are for the cleanup cases.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import { createHash } from "node:crypto";
import { gzipSync, gunzipSync } from "node:zlib";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";
import { Lab, Lunar, buildFixtures, isPrefix, run, sameTranscript, settle, turn, until } from "./harness.mjs";

const { values: args } = parseArgs({ options: { distro: { type: "string", default: "debian" }, platform: { type: "string" },
  all: { type: "boolean" }, "fail-at": { type: "string" }, "hang-at": { type: "string" } } });
const testRoot = "/tmp/lunar-journey"; // on the host
const work = "/home/lunar/work";
const step = (text) => console.log(`ok - ${text}`);

async function journey(base) {
  const lab = new Lab(path.join(base, "lab"));
  const lunars = [];
  const cleanup = async () => {
    await settle();
    await Promise.all(lunars.map((l) => l.stop()));
    await lab.down();
    fs.rmSync(base, { recursive: true, force: true });
  };
  try {
    await Promise.race([conversation(base, lab, lunars), interrupted]);
  } catch (err) {
    if (!caught) for (const l of lunars) if (l.log) console.error(`# log of Lunar ${l.name}:\n${l.log}`);
    throw err;
  } finally {
    await cleanup();
  }
}

async function conversation(base, lab, lunars) {
  const building = buildFixtures(base, testRoot);
  building.catch(() => {}); // reported where it is awaited
  await lab.up(args);
  const engine = (await run("docker", ["version", "-f", "{{.Server.Arch}}"])).trim();
  const [machine, release, tmux] = (await lab.ssh("uname -m; . /etc/os-release; echo $PRETTY_NAME; tmux -V")).trim().split("\n");
  const arch = { aarch64: "arm64", x86_64: "amd64" }[machine];
  assert.ok(arch, `unknown architecture ${machine}`);
  if (args.platform) assert.equal(`linux/${arch}`, args.platform);
  console.log(`# host: ${release}, ${tmux}, linux/${arch} (${machine}), ${arch === engine ? "native" : `emulated on a linux/${engine} engine`}; here: ${os.platform()}/${os.arch()}`);

  const before = await lab.listeners();
  assert.ok(before.some((l) => l.endsWith(":22")), "ss must show sshd, or it shows nothing");
  const { lunar: binary, relays } = await building;
  for (const name of ["one", "two"]) lunars.push(new Lunar({ name, binary, relays, dir: path.join(base, name), sshConfig: lab.config }));
  const [one, two] = lunars;
  await Promise.all(lunars.map((l) => l.start()));

  // One machine and one relay for both directories; another profile asks for itself.
  const alpha = await one.addDirectory(lab.alias, `${work}/alpha`);
  const beta = await one.addDirectory(lab.alias, `${work}/beta folder`);
  assert.deepEqual([alpha.asked, beta.asked], [["first_install", "board"], []]);
  assert.equal(alpha.target.machine, beta.target.machine);
  assert.deepEqual((await two.ok("GET", "/api/ssh/machines")).machines, []);
  const other = await two.addDirectory(lab.alias, `${work}/alpha`);
  assert.deepEqual(other.asked, ["first_install", "board"], "a profile's consent is its own");
  const installed = (await lab.look(`find ${testRoot} /home/lunar/.local/share/lunar-relay -name lunar-relay -type f`)).trim().split("\n");
  assert.equal(installed.length, 1, "one installed relay, whatever the profiles");
  const manifest = JSON.parse(fs.readFileSync(path.join(relays, "manifest.json"), "utf8"));
  const digest = (await lab.look(`sha256sum '${installed[0]}'`)).split(" ")[0];
  const payload = manifest.artifacts.find((a) => a.sha256 === digest);
  assert.equal(payload?.target, `linux/${arch}`, "the relay installed is the bundle's for the host");
  step(`over SSH, the relay of linux/${arch} is installed once; two folders of one profile share a consent, a second profile gives its own`);

  // Three conversations at a time: a folder each for profile one, and profile two.
  const count = 500, every = "50ms"; // 25 s, which has to outlast everything up to the resync
  const start = async (lunar, target, name) => {
    const card = await lunar.card(name);
    await lab.ssh(`cat >/tmp/journey-${card}-${lunar.name}.sh`, `pwd >'${testRoot}/cwd-${lunar.name}-${card}'\n"$LUNAR_BDD" show ${card} && "$LUNAR_BDD" create 'made by ${name}'\n`);
    const prompt = `${name} fixture:count=${count} fixture:every=${every} fixture:sh=/tmp/journey-${card}-${lunar.name}.sh`;
    const launch = (key) => lunar.launch(key, card, target.id, prompt);
    const first = await launch("first");
    assert.equal(first.status, 200, JSON.stringify(first.body));
    assert.equal(first.body.remote.cwd, target.path);
    return { lunar, card, name, launch, target, id: first.body.id, want: turn(prompt, count) };
  };
  const a = await start(one, alpha.target, "alpha of one");
  const b = await start(one, beta.target, "beta of one");
  const c = await start(two, other.target, "alpha of two");
  const all = [a, b, c];
  const ids = all.map((r) => r.id).sort();
  assert.equal(new Set(ids).size, 3);

  const again = await a.launch("first");
  assert.deepEqual([again.status, again.body.id], [200, a.id]);
  const refused = await a.launch("second");
  assert.deepEqual([refused.status, refused.body.error, refused.body.run.id], [409, "card_busy", a.id]);
  const agents = await until("three agents", async () => { const l = await lab.agents(); return l.length >= 3 && l; });
  const pids = (list) => Object.fromEntries(list.map((x) => [x.run, x.pid]));
  const onlyLaunch = async () => {
    const now = await lab.agents();
    assert.deepEqual(now.map((x) => x.run).sort(), ids, "one agent for each run");
    assert.deepEqual(pids(now), pids(agents), "the agents of the first launch");
    const records = await lab.records(testRoot);
    assert.deepEqual(Object.keys(records).sort(), ids, "no other agent was ever started");
    return records;
  };
  // An agent starts its record with its first message, a while after it started.
  await until("the agents' records", async () => Object.keys(await lab.records(testRoot)).length >= 3);
  await onlyLaunch();
  for (const r of all) {
    const cwd = await until("the agent's folder", () => lab.look(`cat '${testRoot}/cwd-${r.lunar.name}-${r.card}' 2>/dev/null || true`));
    assert.equal(cwd.trim(), r.target.path);
  }
  step("three launches start three agents in tmux, each in its own folder; repeating one, or launching its card again, starts none");

  // Isolation: a relay and tmux namespace per profile, and a board and history.
  const sockets = (await lab.look(`find ${testRoot} -name tmux.sock -type s`)).trim().split("\n");
  assert.equal(sockets.length, 2, "one tmux namespace for each profile");
  const panes = await Promise.all(sockets.map(async (s) => (await lab.look(`tmux -S '${s}' list-panes -a -F '#{pane_pid} #{pane_current_path}'`)).trim().split("\n")));
  assert.deepEqual(panes.map((p) => p.length).sort(), [1, 2], "profile one's two agents share one, profile two's is alone");
  for (const pane of panes.flat()) {
    const pid = /^([0-9]+) /.exec(pane)?.[1];
    assert.ok(pid, "tmux reported a pane PID");
    await lab.look(`grep -zq '^SSH_AUTH_SOCK=' /proc/${pid}/environ; test "$?" -eq 1`);
  }
  step("the lab's disabled alias leaves SSH_AUTH_SOCK unset in all three panes");
  const supervisors = (await lab.look("ps -eo args= -ww")).split("\n").filter((l) => /lunar-relay: \S+ serve /.test(l));
  assert.equal(new Set(supervisors.map((l) => /--installation (\S+)/.exec(l)[1])).size, 2);
  assert.equal(supervisors.length, 2, "one supervisor for each profile");
  const live = async (l) => (await l.ok("GET", "/api/runs")).runs.map((r) => r.id).sort();
  assert.deepEqual([await live(one), await live(two)], [[a.id, b.id].sort(), [c.id]], "a profile knows its own runs only");
  const titles = async (l) => (await l.ok("GET", `/api/cards/search?q=${encodeURIComponent("made by")}`)).results.map((r) => r.title).sort();
  await until("the agents' cards", async () => (await titles(one)).length + (await titles(two)).length >= 3);
  assert.deepEqual([await titles(one), await titles(two)], [["made by alpha of one", "made by beta of one"], ["made by alpha of two"]]);
  step("each profile has its own supervisor, tmux namespace, runs and board, which its agents write to with bdd");

  const quiet = async (when) => assert.deepEqual(await lab.listeners(), before, `TCP listeners ${when}`);
  await quiet("with three agents at work");
  assert.ok((await lab.look("ss -H -lx")).includes("relay.sock"), "the relays listen on Unix sockets");
  for (const l of lunars) {
    const ssh = await l.ssh();
    assert.ok(ssh.length > 0, "Lunar's connection is an ssh of its own");
    for (const p of ssh) assert.doesNotMatch(p.args, / -[LRDw]/, "no forwarding");
  }
  step(`the relays add no TCP listener on the host (${before.join(", ")} before and after)`);

  // The cut: packets to sshd are dropped and Lunar's ssh processes die. Nothing else
  // on the host is touched.
  for (const r of all) await until("events", async () => (await r.lunar.events(r.id)).length > 20);
  await lab.partition("on");
  for (const l of lunars) for (const { pid } of await l.ssh()) try { process.kill(pid, "SIGKILL"); } catch { /* it has just ended */ }
  for (const r of all) await until("a disconnected run", async () => (await r.lunar.latest(r.card)).disconnected);
  if (args["fail-at"] === "cut") throw new Error("failed on purpose");
  if (args["hang-at"] === "cut") {
    console.log("# hanging");
    await new Promise(() => setInterval(() => {}, 1000));
  }
  const kept = await a.lunar.events(a.id);
  const wrote = await until("more from the agents", async () => {
    const records = await lab.records(testRoot);
    return records[a.id].length > kept.length + 60 && records;
  });
  assert.deepEqual(await a.lunar.events(a.id), kept, "nothing arrives while SSH is cut");
  isPrefix(kept, a.want);
  await one.stop();
  // Change a bundle's executable digest without changing its release or
  // behavior. The appended fixture marker is outside the ELF load segments.
  const upgraded = path.join(base, "upgraded-relays");
  fs.cpSync(relays, upgraded, { recursive: true });
  const sha256 = (bytes) => createHash("sha256").update(bytes).digest("hex");
  const artifactPath = path.join(upgraded, payload.compressed.file);
  const updated = Buffer.concat([gunzipSync(fs.readFileSync(artifactPath)), Buffer.from("lunar journey replacement")]);
  const compressed = gzipSync(updated);
  Object.assign(payload, { size: updated.length, sha256: sha256(updated) });
  Object.assign(payload.compressed, { size: compressed.length, sha256: sha256(compressed) });
  fs.writeFileSync(artifactPath, compressed);
  fs.writeFileSync(path.join(upgraded, "manifest.json"), JSON.stringify(manifest));
  one.env.LUNAR_RELAY_ASSETS = upgraded;
  const atRestart = (await onlyLaunch())[a.id].length;
  await one.start(); // still cut: what is stored is there without the machine
  assert.deepEqual(await one.events(a.id), kept, "the transcript survives the restart");
  const offline = await one.latest(a.card);
  assert.notEqual(offline.state, "ended");
  assert.deepEqual([(await a.launch("first")).body.id, (await a.launch("second")).body.error], [a.id, "card_busy"]);
  step(`SSH cut mid-turn: Lunar keeps ${kept.length} events, the agent writes on to ${wrote[a.id].length} and then ${atRestart}, and a restart of Lunar while cut loses and launches nothing`);

  await lab.partition("off");
  for (const r of all) await until("the connection to be back", async () => !(await r.lunar.latest(r.card)).disconnected, 90);
  const machineURL = `/api/ssh/machines/${alpha.target.machine}`;
  const upgradedMachine = await until("the new relay build to be ready", async () =>
    (await one.ok("GET", "/api/ssh/machines")).machines.find((m) => m.relayBuild === payload.sha256 && m.upgradeState === "ready"));
  assert.equal(upgradedMachine.relayVersion, manifest.version);
  assert.equal(upgradedMachine.consent.relay.granted, true);
  assert.equal(upgradedMachine.upgradePending, undefined);
  const unchanged = await Promise.all([one.ok("POST", `${machineURL}/refresh`), one.ok("POST", `${machineURL}/refresh`)]);
  assert.ok(unchanged.every((m) => m.upgradeState === "ready" && m.relayBuild === payload.sha256));
  step("an offline restart automatically replaces the same-version relay; concurrent refreshes keep the confirmed build and existing consent");
  const behind = (await onlyLaunch())[a.id].length;
  assert.ok(behind < a.want.length, "the turn was over before the resync; make it longer");
  for (const r of all) await until("the whole turn", async () => (await r.lunar.events(r.id)).length >= r.want.length, 120);
  const check = async (runs) => {
    const records = await lab.records(testRoot);
    for (const r of runs) sameTranscript(await r.lunar.events(r.id), records[r.id], r.want);
  };
  await onlyLaunch();
  await check(all);
  step(`resynced at event ${behind} of ${a.want.length}, still mid-turn: every transcript is the agent's own record, no event missing, repeated or out of order`);

  const stop = async (r) => {
    // End acknowledges the stop before the relay has necessarily finished it.
    const ack = await r.lunar.end(r.id);
    assert.equal(ack.id, r.id);
    const ended = await until("the graceful stop", async () => {
      const run = await r.lunar.latest(r.card);
      return run.id === r.id && run.state === "ended" && run;
    });
    assert.equal(ended.endReason, "stopped");
  };
  await stop(a);
  await until("the agent to be gone", async () => !(await lab.agents()).some((x) => x.run === a.id));
  assert.deepEqual((await lab.agents()).map((x) => x.run).sort(), [b.id, c.id].sort(), "the others go on");
  assert.equal((await one.latest(a.card)).state, "ended");
  assert.notEqual((await two.latest(c.card)).state, "ended");

  // The other way to lose a connection: the machine's end closes. It is repaired
  // without a restart.
  await lab.disconnect();
  await until("the connection to be lost", async () => (await two.latest(c.card)).disconnected);
  await until("the connection to be back", async () => !(await two.latest(c.card)).disconnected);
  for (const r of [b, c]) await stop(r);
  await until("no agent", async () => (await lab.agents()).length === 0);
  await check(all);
  await quiet("after the runs ended");
  assert.deepEqual(Object.keys(await lab.records(testRoot)).sort(), ids, "no other agent was ever started");
  step("ended one by one, the others unharmed, with their transcripts; still no TCP listener, and three launches in all");
}

// left lists what a journey left behind: its containers, directory and processes.
async function left(base, id) {
  const found = [];
  if (fs.existsSync(base)) found.push(base);
  if (id) found.push(...(await run("docker", ["ps", "-aq", "--filter", `label=lunar.ssh-lab=${id}`])).split("\n").filter(Boolean));
  found.push(...(await run("ps", ["-axww", "-o", "pid=,args="])).split("\n").filter((l) => l.includes(base) && !/journey\.mjs|ps -axww/.test(l)));
  return found;
}

// child runs this script in a process of its own and checks that it leaves nothing.
async function child(name, extra, code, signal) {
  const argv = [fileURLToPath(import.meta.url), "--distro", args.distro, ...(args.platform ? ["--platform", args.platform] : []), ...extra];
  const p = spawn(process.execPath, argv, { stdio: ["ignore", "pipe", "pipe"] });
  children.add(p);
  let out = "", id = "";
  const read = (b) => {
    out += b;
    const base = /^# base (\S+)$/m.exec(out)?.[1];
    if (!id && base) try { id = fs.readFileSync(path.join(base, "lab/.lunar-ssh-lab"), "utf8").trim(); } catch { /* not yet */ }
    if (signal && out.includes("# hanging\n")) { signal = p.kill(signal) && undefined; }
  };
  p.stdout.on("data", read);
  p.stderr.on("data", read);
  const got = await new Promise((done) => p.once("close", done));
  children.delete(p);
  if (!caught) console.log(out.trimEnd().replace(/^/gm, `[${name}] `));
  const base = /^# base (\S+)$/m.exec(out)?.[1];
  assert.equal(got, code, `${name}: exit status`);
  if (code) assert.match(out, /ok - the relays add no TCP listener/, `${name}: it got as far as the turn`);
  if (extra[0] === "--fail-at") assert.match(out, /failed on purpose/);
  assert.ok(base && id, `${name}: the lab was not seen`);
  assert.deepEqual(await left(base, id), [], `${name}: left behind`);
  step(`${name}: exit ${got}, and no container, directory or process is left`);
}
const children = new Set();

let caught;
const interrupted = new Promise((_, fail) => {
  for (const [signal, code] of [["SIGINT", 130], ["SIGTERM", 143]]) {
    process.on(signal, () => {
      if (caught) return; // cleaning up already
      caught = code;
      for (const p of children) p.kill(signal);
      fail(new Error(signal));
    });
  }
});
interrupted.catch(() => {});

try {
  if (args.all) {
    // Side by side, each on a lab of its own. This also shows that cleaning up one
    // leaves the others alone.
    const cases = await Promise.allSettled([
      child("first journey", [], 0), child("second journey", [], 0),
      child("a failure mid-turn", ["--fail-at", "cut"], 1),
      child("an interrupt mid-turn", ["--hang-at", "cut"], 130, "SIGINT")]);
    for (const { reason } of cases) if (reason) throw reason;
  } else {
    const base = fs.mkdtempSync("/tmp/lunar-journey-");
    console.log(`# base ${base}`);
    await journey(base);
  }
} catch (err) {
  console.error(caught ? `# ${err.message}` : `not ok - ${err.stack}`);
  process.exitCode = 1;
}
process.exit(caught ?? process.exitCode);

#!/usr/bin/env node
// Runs a whole remote conversation through the fixture build of Lunar, as
// docs/SSH_REMOTE_RUNS.md describes. Needs Go, tmux and node, and no packages.
//
//   node qa/remote/check.mjs
//       against a fixture relay on this computer, without SSH
//   node qa/remote/check.mjs --ssh-config FILE --destination ALIAS --dir DIR [--dir DIR]
//       over SSH, installing the fixture relay on a disposable machine. DIR is an
//       absolute path there. FILE is the only ssh configuration used.
//
// Everything on this computer is kept in a temporary directory and removed. On a
// machine, the relay is left installed, with its state in /tmp/lunar-remote-check.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { parseArgs } from "node:util";

const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const { values: args } = parseArgs({ options: {
  "ssh-config": { type: "string" }, destination: { type: "string" }, dir: { type: "string", multiple: true } } });
const ssh = Boolean(args["ssh-config"]);
if (ssh && !(args.destination && args.dir)) throw new Error("--ssh-config needs --destination and --dir");

const sleep = (ms) => new Promise((done) => setTimeout(done, ms));
const step = (text) => console.log(`ok - ${text}`);
const base = fs.realpathSync(fs.mkdtempSync(path.join(os.tmpdir(), "lunar-remote-")));
const relayRoot = fs.mkdtempSync("/tmp/lrq-"); // short, for sockets; used without SSH
const data = path.join(base, "data");
// Nothing is inherited, above all no installed runtime: Lunar would summarize the
// runs that end here with the Codex account of whoever runs this.
const env = { HOME: path.join(base, "home"), PATH: `${path.join(base, "bin")}:/usr/bin:/bin:/usr/sbin:/sbin`,
  TMPDIR: os.tmpdir(), LANG: "en_US.UTF-8", LUNAR_FIXTURE_REMOTE_RETRY: "1s" };
let lunar, address, token;

const go = (...argv) => execFileSync("go", argv, { cwd: repo, stdio: ["ignore", "inherit", "inherit"] });

async function start() {
  lunar = spawn(path.join(base, "lunar"), ["-data", data, "-addr", "127.0.0.1:0"], { env, stdio: ["ignore", "pipe", "inherit"] });
  address = await new Promise((done, fail) => {
    let out = "";
    lunar.stdout.on("data", (chunk) => {
      out += chunk;
      const m = /(http:\/\/\S+?)\/?\s/.exec(out);
      if (m) done(m[1]);
    });
    lunar.once("exit", (code) => fail(new Error(`Lunar exited with ${code}`)));
  });
  const { runtimes } = (await call("GET", "/api/runtimes")).body;
  const found = runtimes.filter((r) => r.install.state !== "missing").map((r) => r.id);
  assert.deepEqual(found, [], "Lunar must not see an installed runtime here");
  token = (await call("GET", "/api/session")).body.token;
}

async function stop() {
  if (!lunar || lunar.exitCode !== null || lunar.signalCode !== null) return;
  const gone = new Promise((done) => lunar.once("exit", done));
  lunar.kill("SIGTERM");
  await gone;
}

async function call(method, route, body) {
  const headers = { "Content-Type": "application/json" };
  if (token) headers["X-Lunar-Session"] = token;
  const res = await fetch(address + route, { method, headers, body: body && JSON.stringify(body) });
  const text = await res.text();
  return { status: res.status, body: text ? JSON.parse(text) : null };
}

async function ok(method, route, body) {
  const res = await call(method, route, body);
  assert.ok(res.status < 300, `${method} ${route}: ${res.status} ${JSON.stringify(res.body)}`);
  return res.body;
}

async function until(what, fn, seconds = 40) {
  for (const end = Date.now() + seconds * 1000; ; await sleep(50)) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
  }
}

async function transcript(run) {
  const lines = [];
  for (let after = 0; ;) {
    const { events } = await ok("GET", `/api/runs/${run}/events?after=${after}`);
    if (!events.length) return lines;
    for (const { seq, payload: p } of events) {
      after = seq;
      lines.push([p.role, p.state, p.delta, p.text].filter(Boolean).join(" "));
    }
  }
}

function whole(prompt, count) {
  const ticks = Array.from({ length: count }, (_, i) => `tick ${i + 1}\n`);
  return [`user ${prompt}`, "working", ...ticks.map((t) => `assistant ${t}`), `assistant ${ticks.join("")}`, "idle"];
}

const latest = (card) => ok("GET", `/api/cards/${card}/run`);

// cut kills what carries Lunar's connection, as a lost network would: its ssh, or
// the attach process that stands in for one.
function cut() {
  const rows = execFileSync("ps", ["-axo", "pid=,ppid="], { encoding: "utf8" }).trim().split("\n").map((l) => l.trim().split(/\s+/).map(Number));
  const children = rows.filter(([, parent]) => parent === lunar.pid).map(([pid]) => pid);
  assert.ok(children.length > 0, "Lunar has no connection to cut");
  for (const pid of children) try { process.kill(pid, "SIGKILL"); } catch { /* it has just ended */ }
}

// agree sees a setup through as the user does, agreeing to what it asks for.
async function agree(setup) {
  const asked = [];
  await until("the setup", async () => {
    setup = await ok("GET", `/api/ssh/setups/${setup.id}`);
    if (setup.state === "confirm") {
      const { token, relay, board } = setup.confirm;
      if (relay) asked.push(relay.reason);
      if (board) asked.push("board");
      await ok("POST", `/api/ssh/setups/${setup.id}/confirm`, { token, relay: Boolean(relay), board });
      return false;
    }
    return !["testing", "connecting"].includes(setup.state);
  }, 300);
  assert.equal(setup.state, "done", JSON.stringify(setup));
  return { setup, asked };
}

// agentScript puts what an agent runs, beside its turn, on the machine, and returns its
// path. It makes a card named title if it can read its own.
let scripts = 0;
function agentScript(title, card) {
  const text = `"$LUNAR_BDD" show ${card} && "$LUNAR_BDD" create '${title}' --description 'read ${card}'\n`;
  const name = `bdd-${++scripts}.sh`;
  if (!ssh) {
    fs.writeFileSync(path.join(base, name), text);
    return path.join(base, name);
  }
  const file = `/tmp/lunar-remote-check-${name}`;
  execFileSync("ssh", ["-F", path.resolve(args["ssh-config"]), args.destination, `cat >${file}`], { input: text });
  return file;
}

async function conversation(dir, name, isFirst) {
  const { setup, asked } = await agree(await ok("POST", "/api/ssh/setups", { destination: args.destination ?? "local", directory: dir }));
  const { target } = setup;
  assert.equal(target.path, dir);
  assert.deepEqual(asked, isFirst ? ["first_install", "board"] : [], "consent is asked for once per machine");
  const card = (await ok("POST", "/api/cards", { project: "", prompt: name })).id;
  const launch = (key, prompt) => call("POST", "/api/fixture/remote/runs", { key, cardId: card, targetId: target.id, runtime: "fixture", prompt });

  if (isFirst) {
    await ok("DELETE", `/api/ssh/machines/${target.machine}/trust`);
    const refused = await launch("k0", "hello");
    assert.equal(refused.status, 409);
    assert.equal(refused.body.error, "board_trust_required");
    const again = await agree(await ok("POST", `/api/ssh/machines/${target.machine}/authorize`));
    assert.deepEqual(again.asked, ["board"]);
    step(`${name}: nothing is launched without the user's trust in the machine`);
  }

  const note = `from the agent in ${name}`;
  const count = 160, prompt = `hello fixture:count=${count} fixture:every=50ms fixture:sh=${agentScript(note, card)}`;
  const first = await launch("k1", prompt);
  assert.equal(first.status, 200, JSON.stringify(first.body));
  const run = first.body.id;
  assert.equal(first.body.remote.cwd, dir);
  assert.equal((await launch("k1", prompt)).body.id, run);
  const second = await launch("k2", prompt);
  assert.equal(second.status, 409);
  assert.equal(second.body.error, "card_busy");
  assert.equal(second.body.run.id, run);
  step(`${name}: launched once in ${dir}, and a second launch is refused`);

  const made = await until("the agent's card", async () =>
    (await ok("GET", `/api/cards/search?q=${encodeURIComponent(note)}`)).results.find((c) => c.title === note));
  assert.match(JSON.stringify(await ok("GET", `/api/cards/${made.id}`)), new RegExp(`read ${card}`));
  step(`${name}: the agent reads its card and makes another with the bdd command it was given`);

  await until("events", async () => (await transcript(run)).length > 8);
  cut();
  await until("a disconnected run", async () => (await latest(card)).disconnected);
  assert.notEqual((await latest(card)).state, "ended");
  await until("the connection to be back", async () => !(await latest(card)).disconnected);
  assert.ok((await transcript(run)).length < count, "the turn was over before the cut was repaired");
  step(`${name}: a connection cut while the agent writes is made again`);

  await stop();
  await sleep(1000);
  await start();
  assert.ok((await transcript(run)).length < count, "the turn was over before the restart");
  const want = whole(prompt, count);
  await until("the whole turn", async () => (await transcript(run)).length >= want.length);
  assert.deepEqual(await transcript(run), want);
  step(`${name}: after a restart in the middle of the turn, every event is there once`);

  cut();
  await until("a disconnected run", async () => (await latest(card)).disconnected);
  await ok("PUT", `/api/runs/${run}/queue`, { id: "q1", text: "not this" });
  await ok("PUT", `/api/runs/${run}/queue`, { id: "q2", replaces: "q1", text: "go on" });
  want.push(...whole("go on", 3));
  await until("the follow-up's turn", async () => (await transcript(run)).length >= want.length);
  await sleep(1500); // for a duplicate to show
  assert.deepEqual(await transcript(run), want);
  assert.equal((await ok("GET", `/api/runs/${run}/interaction`)).queue.state, "delivered");
  step(`${name}: a follow-up edited while the machine is away is delivered once`);

  await ok("POST", `/api/runs/${run}/end`);
  const ended = await until("the graceful stop", async () => {
    const r = await latest(card);
    return r.id === run && r.state === "ended" && r;
  });
  assert.equal(ended.endReason, "stopped");
  assert.deepEqual(await transcript(run), want);
  step(`${name}: ended, with its transcript`);

  const leaving = "bye fixture:count=40 fixture:every=50ms fixture:exit=0";
  const next = await launch("k3", leaving);
  assert.equal(next.status, 200, JSON.stringify(next.body));
  await until("events", async () => (await transcript(next.body.id)).length > 5);
  await stop();
  await sleep(4000); // the agent finishes and exits meanwhile
  await start();
  const over = await until("the end", async () => { const r = await latest(card); return r.state === "ended" && r; });
  assert.equal(over.endReason, "exited");
  assert.deepEqual(await transcript(next.body.id), whole(leaving, 40));
  step(`${name}: an agent that ended while Lunar was away is found ended, with its transcript`);

  const asking = "choose fixture:ask=question";
  const third = await call("POST", "/api/fixture/remote/runs",
    { key: "k4", cardId: card, targetId: target.id, runtime: "fixture", model: "trust", prompt: asking });
  assert.equal(third.status, 200, JSON.stringify(third.body));
  const id = third.body.id;
  const view = () => ok("GET", `/api/runs/${id}/interaction`);
  const trust = await until("folder trust", async () => (await view()).trust);
  assert.equal(trust.dir, dir);
  await ok("POST", `/api/runs/${id}/trust`, { request: trust.id, decision: "trust" });
  const request = await until("the question", async () => (await view()).request);
  assert.deepEqual(request.payload.questions.map((q) => q.options.map((o) => o.label)), [["Red", "Blue"], ["Small", "Large"]]);
  const answer = { answers: [{ selected: ["Blue"] }, { selected: ["Large"], text: "for now" }] };
  cut();
  await until("a disconnected run", async () => (await latest(card)).disconnected);
  const away = await call("POST", `/api/runs/${id}/requests/${request.id}`, answer);
  // The connection can be back by the time that the answer is given.
  if (away.status !== 200) {
    assert.equal(away.body.error, "remote_unreachable");
    const again = await until("the question again", async () => (await view()).request);
    assert.equal(again.id, request.id);
    assert.equal(again.answer, undefined, "nothing was answered meanwhile");
    await ok("POST", `/api/runs/${id}/requests/${request.id}`, answer);
  }
  await until("the end of the turn", async () => (await view()).activity === "idle");
  const { events } = await ok("GET", `/api/runs/${id}/events?after=0`);
  const resolved = events.filter((e) => e.kind === "resolved").map((e) => e.payload.answers);
  assert.deepEqual(resolved, [answer.answers]);
  await ok("POST", `/api/runs/${id}/end`);
  step(`${name}: folder trust and a question reach the user, and one answer the agent, across a cut`);
}

try {
  for (const dir of [data, env.HOME, path.join(base, "bin")]) fs.mkdirSync(dir);
  if (!ssh) fs.symlinkSync(execFileSync("/bin/sh", ["-c", "command -v tmux"], { encoding: "utf8" }).trim(), path.join(base, "bin", "tmux"));
  let dirs = args.dir;
  go("build", "-tags", "fixture", "-o", path.join(base, "lunar"), "./cmd/lunar");
  if (ssh) {
    const bundle = path.join(base, "relays");
    go("run", "./qa/remote/bundle", "-out", bundle, "-test-root", "/tmp/lunar-remote-check");
    Object.assign(env, { LUNAR_FIXTURE_REMOTE: "ssh", LUNAR_FIXTURE_SSH_CONFIG: path.resolve(args["ssh-config"]), LUNAR_RELAY_ASSETS: bundle });
  } else {
    const relay = path.join(base, "lunar-relay");
    go("build", "-tags", "fixture", "-o", relay, "./cmd/lunar-relay");
    Object.assign(env, { LUNAR_FIXTURE_REMOTE: `exec:${relay}`, LUNAR_RELAY_TEST_ROOT: relayRoot });
    // Setups look at the machine through ssh. This one finds a Linux machine here.
    const machine = path.join(base, "machine");
    for (const dir of ["home", "bin"]) fs.mkdirSync(path.join(machine, dir), { recursive: true });
    const script = (file, text) => fs.writeFileSync(file, `#!/bin/sh\n${text}`, { mode: 0o755 });
    script(path.join(machine, "bin", "uname"), "case $1 in -s) echo Linux;; -m) echo x86_64;; -n) echo local;; esac\n");
    script(path.join(base, "bin", "ssh"), `if [ "$1" = -G ]; then printf 'user me\\nhostname local.example\\nport 22\\n'; exit 0; fi
while [ $# -gt 0 ]; do a=$1; shift; [ "$a" = "--" ] && break; done
shift
cd '${machine}/home' || exit 255
HOME='${machine}/home' PATH='${machine}/bin':/usr/bin:/bin exec /bin/sh -c "$*"
`);
    dirs = ["one", "with space"].map((name) => path.join(base, name));
    dirs.forEach((dir) => fs.mkdirSync(dir));
  }
  await start();
  for (const [i, dir] of dirs.entries()) await conversation(dir, `directory ${i + 1}`, i === 0);
  const { machines } = await ok("GET", "/api/ssh/machines");
  assert.equal(machines.length, 1, "one machine, whatever its directories");
  assert.equal(machines[0].targets.length, dirs.length);
  assert.ok(machines[0].canonical && machines[0].consent.board.granted);
  step("one machine and one consent served every directory");
} finally {
  await stop();
  // Without SSH the relay is on this computer: end its supervisor and tmux server.
  const files = fs.readdirSync(relayRoot, { recursive: true }).map((f) => path.join(relayRoot, f));
  for (const file of files.filter((f) => path.basename(f) === "lock")) {
    const pid = Number(fs.readFileSync(file, "utf8").trim());
    if (pid > 1) try { process.kill(pid, "SIGTERM"); } catch { /* it has exited */ }
  }
  for (const socket of files.filter((f) => fs.lstatSync(f, { throwIfNoEntry: false })?.isSocket())) {
    try { execFileSync("tmux", ["-S", socket, "kill-server"], { stdio: "ignore" }); } catch { /* not tmux's, or gone */ }
  }
  await sleep(500);
  fs.rmSync(relayRoot, { recursive: true, force: true });
  fs.rmSync(base, { recursive: true, force: true });
}

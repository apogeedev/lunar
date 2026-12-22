// What checks of remote runs over real SSH share: a disposable host of the lab in
// qa/ssh, fixture builds, and Lunar processes with a data root each. It needs Docker,
// Go and node, and no packages. See qa/remote/README.md.
//
// Nothing here reads the environment of whoever runs it into Lunar: no installed
// runtime, no ssh configuration or agent, no profile.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";

export const repo = path.resolve(path.dirname(fileURLToPath(import.meta.url)), "../..");
const labScript = path.join(repo, "qa/ssh/lab.sh");
export const sleep = (ms) => new Promise((done) => setTimeout(done, ms));

export async function until(what, fn, seconds = 40) {
  for (const end = Date.now() + seconds * 1000; ; await sleep(50)) {
    const value = await fn();
    if (value) return value;
    if (Date.now() > end) throw new Error(`timed out waiting for ${what}`);
  }
}

// Steps in progress, in sessions of their own so that a Ctrl-C in the terminal does
// not also reach them. settle ends them, as the lab asks of its callers.
const steps = new Set();
let settling = false;

// run gives the stdout of a command, or throws with its stderr.
export function run(file, argv, { env = process.env, input, seconds = 60, cleanup = false } = {}) {
  if (settling && !cleanup) return Promise.reject(new Error("interrupted"));
  return new Promise((done, fail) => {
    const child = spawn(file, argv, { cwd: repo, env, detached: true, stdio: ["pipe", "pipe", "pipe"] });
    const timer = setTimeout(() => child.kill("SIGTERM"), seconds * 1000);
    const closed = new Promise((end) => child.once("close", end));
    const step = { child, closed };
    steps.add(step);
    let out = "", err = "";
    child.stdout.on("data", (b) => { out += b; });
    child.stderr.on("data", (b) => { err += b; });
    child.stdin.on("error", () => {});
    child.stdin.end(input);
    child.once("error", fail);
    child.once("close", (code, signal) => {
      clearTimeout(timer);
      steps.delete(step);
      if (code === 0) done(out);
      else fail(new Error(`${path.basename(file)} ${argv.join(" ").slice(0, 200)}: ${signal ?? code}\n${err || out}`));
    });
  });
}

// settle ends the steps in progress and lets none begin but those of a cleanup.
export async function settle() {
  settling = true;
  for (const { child } of steps) child.kill("SIGTERM");
  await Promise.all([...steps].map((s) => s.closed));
}

// buildFixtures puts a fixture Lunar and a bundle of fixture relays in dir. The relays
// keep everything under testRoot on a machine.
export async function buildFixtures(dir, testRoot) {
  const lunar = path.join(dir, "lunar"), relays = path.join(dir, "relays");
  await run("go", ["build", "-tags", "fixture", "-o", lunar, "./cmd/lunar"], { seconds: 600 });
  await run("go", ["run", "./qa/remote/bundle", "-out", relays, "-test-root", testRoot], { seconds: 600 });
  return { lunar, relays };
}

// Lab is one lab directory of qa/ssh with one host in it.
export class Lab {
  constructor(dir, name = "main") {
    Object.assign(this, { dir, name, alias: `lunar-lab-${name}`, config: path.join(dir, "ssh/config") });
  }
  #script(argv, opts) {
    return run(labScript, argv, { ...opts, env: { ...process.env, LUNAR_SSH_LAB_DIR: this.dir } });
  }
  async up({ distro = "debian", platform, port } = {}) {
    // The first build of the image may take minutes.
    const argv = ["up", "--name", this.name, "--distro", distro];
    if (platform) argv.push("--platform", platform);
    if (port) argv.push("--port", String(port));
    await this.#script(argv, { seconds: 1200 });
    this.container = fs.readFileSync(path.join(this.dir, "hosts", this.name), "utf8").trim();
  }
  down() { return this.#script(["down"], { seconds: 180, cleanup: true }); }
  disconnect() { return this.#script(["disconnect", this.name]); }
  partition(state) { return this.#script(["partition", this.name, state]); }
  restart() { return this.#script(["restart", this.name], { seconds: 90 }); }
  ssh(command, input) { return run("/usr/bin/ssh", ["-F", this.config, this.alias, command], { input }); }

  // look runs a shell command as the lab's user without SSH, so that the host can be
  // watched while SSH to it is cut.
  look(command) { return run("docker", ["exec", "-u", "lunar", this.container, "sh", "-c", command]); }

  // agents are the live fixture agents: pid and the run's ID. The tmux server and
  // shells, whose command lines can quote an agent's, are not agents.
  async agents() {
    const rows = (await this.look("ps -eo pid=,comm=,args= -ww")).split("\n");
    return rows.flatMap((row) => {
      const m = /^\s*(\d+)\s+(.*?lunar-relay-fixture-agent (\S+)\.jsonl.*)$/.exec(row);
      return m && !/^(tmux|sh|bash|ps)\b/.test(m[2]) ? [{ pid: Number(m[1]), run: path.posix.basename(m[3]) }] : [];
    });
  }

  // records gives, by run ID, what each agent ever started on the host wrote itself.
  async records(root) {
    const out = await this.look(`find ${root} -path '*/fixture/*.jsonl' -exec sh -c 'for f; do echo "== $f"; cat "$f"; done' _ {} +`);
    const records = {};
    let lines;
    for (const line of out.split("\n").filter(Boolean)) {
      const m = /^== .*\/([^/]+)\.jsonl$/.exec(line);
      if (m) records[m[1]] = lines = [];
      else if (line.endsWith("}")) lines.push(JSON.parse(line)); // not one that is being written
    }
    return records;
  }

  // listeners are the TCP listeners of the host, whoever's they are.
  async listeners() {
    const rows = (await this.look("ss -H -ltn")).split("\n").filter(Boolean);
    return [...new Set(rows.map((row) => row.trim().split(/\s+/)[3]))].sort();
  }
}

// Lunar runs on a data root of its own: a local profile.
export class Lunar {
  constructor({ name, binary, relays, dir, sshConfig, production = false }) {
    Object.assign(this, { name, binary, data: path.join(dir, "data") });
    const home = path.join(dir, "home");
    for (const d of [this.data, home]) fs.mkdirSync(d, { recursive: true });
    this.env = { HOME: home, PATH: "/usr/bin:/bin:/usr/sbin:/sbin", TMPDIR: dir, LANG: "en_US.UTF-8",
      LUNAR_RELAY_ASSETS: relays };
    if (production) {
      const bin = path.join(dir, "bin");
      fs.mkdirSync(bin);
      // Production resolves ssh on PATH. Pin it to the disposable lab config
      // regardless of the invoking user's OpenSSH configuration.
      fs.writeFileSync(path.join(bin, "ssh"), '#!/bin/sh\nexec /usr/bin/ssh -F "$QA_SSH_CONFIG" "$@"\n', { mode: 0o700 });
      this.env.PATH = `${bin}:${this.env.PATH}`;
      this.env.QA_SSH_CONFIG = sshConfig;
    } else {
      Object.assign(this.env, { LUNAR_FIXTURE_REMOTE: "ssh", LUNAR_FIXTURE_SSH_CONFIG: sshConfig, LUNAR_FIXTURE_REMOTE_RETRY: "1s" });
    }
    this.log = "";
  }

  async start() {
    if (settling) throw new Error("interrupted");
    const child = spawn(this.binary, ["-data", this.data, "-addr", "127.0.0.1:0"], { env: this.env, detached: true, stdio: ["ignore", "pipe", "pipe"] });
    this.process = child;
    this.token = undefined;
    child.stderr.on("data", (b) => { this.log += b; });
    this.address = await new Promise((done, fail) => {
      let out = "";
      child.stdout.on("data", (b) => {
        out += b;
        const m = /(http:\/\/\S+?)\/?\s/.exec(out);
        if (m) done(m[1]);
      });
      child.once("error", fail);
      child.once("exit", (code) => fail(new Error(`${this.name}: Lunar exited with ${code}\n${this.log}`)));
    });
    // A fixture launch must work without local runtimes.
    const { runtimes } = (await this.call("GET", "/api/runtimes")).body;
    assert.deepEqual(runtimes.filter((r) => r.install.state !== "missing"), [], "Lunar must not see an installed runtime here");
    this.token = (await this.call("GET", "/api/session")).body.token;
  }

  async stop() {
    const child = this.process;
    if (!child || child.exitCode !== null || child.signalCode !== null) return;
    const gone = new Promise((done) => child.once("exit", done));
    child.kill("SIGTERM");
    const hard = setTimeout(() => child.kill("SIGKILL"), 15_000);
    await gone;
    clearTimeout(hard);
  }

  async call(method, route, body, { timeoutMs = 60_000 } = {}) {
    const headers = { "Content-Type": "application/json", ...(this.token && { "X-Lunar-Session": this.token }) };
    const res = await fetch(this.address + route, { method, headers, body: body && JSON.stringify(body), signal: AbortSignal.timeout(timeoutMs) });
    const text = await res.text();
    return { status: res.status, body: text ? JSON.parse(text) : null };
  }
  async ok(method, route, body, options) {
    const res = await this.call(method, route, body, options);
    assert.ok(res.status < 300, `${this.name}: ${method} ${route}: ${res.status} ${JSON.stringify(res.body)}`);
    return res.body;
  }

  // addDirectory sees a setup through as the user does, agreeing to what it asks.
  async addDirectory(destination, directory) {
    return this.confirmSetup(await this.ok("POST", "/api/ssh/setups", { destination, directory }));
  }

  async confirmSetup(setup) {
    const asked = [];
    await until("the setup", async () => {
      setup = await this.ok("GET", `/api/ssh/setups/${setup.id}`);
      if (setup.state === "confirm") {
        const { token, relay, board } = setup.confirm;
        if (relay) asked.push(relay.reason);
        if (board) asked.push("board");
        await this.ok("POST", `/api/ssh/setups/${setup.id}/confirm`, { token, relay: Boolean(relay), board });
        return false;
      }
      return !["testing", "connecting"].includes(setup.state);
    }, 300);
    assert.equal(setup.state, "done", JSON.stringify(setup));
    return { target: setup.target, asked };
  }

  async card(prompt) { return (await this.ok("POST", "/api/cards", { project: "", prompt })).id; }
  launch(key, cardId, targetId, prompt) {
    return this.call("POST", `/api/cards/${cardId}/run`, { key, targetId, runtime: "fixture", prompt });
  }
  latest(card) { return this.ok("GET", `/api/cards/${card}/run`); }
  end(run) { return this.ok("POST", `/api/runs/${run}/end`); }

  async events(run) {
    const all = [];
    for (;;) {
      const { events } = await this.ok("GET", `/api/runs/${run}/events?after=${all.at(-1)?.seq ?? 0}`);
      if (!events.length) return all;
      all.push(...events);
    }
  }

  // ssh gives the ssh processes that carry this Lunar's connections.
  async ssh() {
    const rows = (await run("ps", ["-axww", "-o", "pid=,ppid=,args="])).split("\n");
    return rows.flatMap((row) => {
      const m = /^\s*(\d+)\s+(\d+)\s+(.*)$/.exec(row);
      return m && Number(m[2]) === this.process.pid && /(^|\/)ssh /.test(m[3]) ? [{ pid: Number(m[1]), args: m[3] }] : [];
    });
  }
}

// plain is an event without what each side adds of its own.
const plain = ({ kind, payload }) => ({ kind, payload });

// turn is every event of one whole turn of the fixture agent, as
// internal/relayfixture makes it.
export function turn(prompt, count) {
  const ticks = Array.from({ length: count }, (_, i) => `tick ${i + 1}\n`);
  const message = (payload) => ({ kind: "message", payload }), status = (state) => ({ kind: "status", payload: { state } });
  return [message({ id: "turn1", role: "user", text: prompt }), status("working"),
    ...ticks.map((delta) => message({ id: "reply1", role: "assistant", delta })),
    message({ id: "reply1", role: "assistant", text: ticks.join("") }), status("idle")];
}

// sameTranscript checks what Lunar stored, event by event and in order, against what
// is due and against the agent's own record. A hole, a repeat or a swap fails.
export function sameTranscript(events, record, want) {
  assert.deepEqual(events.map(plain), want, "the transcript");
  assert.deepEqual(record.map(plain), want, "the agent's own record");
  events.forEach((e, i) => assert.ok(i === 0 || e.seq > events[i - 1].seq, "events are in order"));
}

// isPrefix checks that events are the first of want.
export function isPrefix(events, want) {
  assert.deepEqual(events.map(plain), want.slice(0, events.length), "the transcript so far");
}

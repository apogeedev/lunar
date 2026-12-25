#!/usr/bin/env node
// Production launch and recovery through a disposable OpenSSH server.
import assert from "node:assert/strict";
import { createHash } from "node:crypto";
import fs from "node:fs";
import { createServer } from "node:net";
import path from "node:path";
import { parseArgs } from "node:util";
import { Lab, Lunar, repo, run, settle, until } from "./harness.mjs";
import { liveUpgrades } from "./live-upgrades.mjs";

const { values: args } = parseArgs({ options: {
  distro: { type: "string", default: "debian" },
  platform: { type: "string" },
  "live-upgrades": { type: "boolean" },
} });
assert.ok(!args.platform || ["linux/amd64", "linux/arm64"].includes(args.platform));

const base = fs.mkdtempSync("/tmp/lunar-providers-");
const lab = new Lab(path.join(base, "lab"));
const profiles = [];
const fixture = "/home/lunar/provider-fixtures";
const work = "/home/lunar/work/beta folder";
const step = (message) => console.log(`ok - ${message}`);
const sh = (value) => "'" + value.replaceAll("'", "'\\''") + "'";

async function loopbackPort() {
  // Docker changes dynamically published ports on restart. Pin this lab to
  // a free port because Lunar correctly binds consent to the SSH endpoint.
  const server = createServer();
  await new Promise((resolve, reject) => {
    server.once("error", reject);
    server.listen(0, "127.0.0.1", resolve);
  });
  const { port } = server.address();
  await new Promise((resolve, reject) => server.close((error) => error ? reject(error) : resolve()));
  return port;
}

async function installProviders(arch) {
  const upload = async (name, source) => {
    await lab.ssh(`cat > ${sh(`${fixture}/${name}`)}`, fs.readFileSync(source));
  };
  await lab.ssh(`mkdir -p ${fixture}/claude ${fixture}/codex ${fixture}/opencode ~/.local/bin`);
  const oc = path.join(base, "opencode-fixture");
  await Promise.all([
    run("go", ["test", "-c", "-o", oc, "./cmd/lunar-relay"], {
      env: { ...process.env, GOOS: "linux", GOARCH: arch, CGO_ENABLED: "0" }, seconds: 300,
    }).then(() => upload("opencode-fixture", oc)),
    ...["fake-tui.mjs", "fixture-cli.mjs"].map((name) => upload(name, path.join(repo, "qa/smoke", name))),
    // Copy the interpreter from the integration image family. The SSH lab's
    // outbound block stays in force, including while installing the fixtures.
    run("bash", ["-o", "pipefail", "-c",
      'docker run --rm --network none --platform "$1" node:24-bookworm-slim cat /usr/local/bin/node | docker exec -i -u lunar "$2" sh -c "cat > $3/node"',
      "copy-node", `linux/${arch}`, lab.container, fixture], { seconds: 240 }),
  ]);
  const wrappers = {
    claude: `export LUNAR_TEST_CLAUDE_RELAY=1 CLAUDE_CONFIG_DIR="$HOME/.claude"
if [ "\${1:-}" = -p ]; then
  exec ${fixture}/node ${fixture}/fixture-cli.mjs ${fixture}/claude claude "$@"
fi
exec ${fixture}/node ${fixture}/fake-tui.mjs claude ${fixture}/claude "$@"`,
    codex: `export LUNAR_TEST_CODEX_RELAY=1 CODEX_HOME="$HOME/.codex"
exec ${fixture}/node ${fixture}/fake-tui.mjs codex ${fixture}/codex "$@"`,
    // Reuse the relay integration fixture for authenticated HTTP, SSE and fork.
    opencode: `export XDG_DATA_HOME=${fixture}/opencode LUNAR_OC_FIXTURE_CWD=${sh(work)}
export LUNAR_OC_FIXTURE_SYSTEM_PREFIX='You were started from Lunar on card '
exec ${fixture}/opencode-fixture -test.run='^TestOpenCodeFixtureProcess$' -- "$@"`,
  };
  for (const [runtime, script] of Object.entries(wrappers)) {
    await lab.ssh(`cat > ~/.local/bin/${runtime}; chmod 700 ~/.local/bin/${runtime}`,
      `#!/bin/sh\nset -eu\n${script}\n`);
  }
  await lab.ssh(`chmod 700 ${fixture}/node ${fixture}/opencode-fixture; ${fixture}/node --version`);
}

function actions(lunar, id) {
  const route = `/api/runs/${id}`;
  const view = () => lunar.ok("GET", route + "/interaction");
  const wait = (what, predicate) => until(what, async () => {
    const current = await view();
    return predicate(current) && current;
  });
  return {
    view, wait,
    trust: async () => {
      const { trust } = await wait("folder trust", (v) => v.trust);
      assert.equal(trust.dir, work);
      return lunar.ok("POST", route + "/trust", { request: trust.id, decision: "trust" });
    },
    request: async (pattern) => (await wait(`request ${pattern}`, (v) =>
      v.request && pattern.test(JSON.stringify(v.request.payload)))).request,
    answer: (id, answer) => lunar.call("POST", route + "/requests/" + id, answer),
    queue: (id, text, request = "") => lunar.ok("PUT", route + "/queue", { id, text, request }),
    cancel: (id) => lunar.ok("DELETE", route + "/inputs/" + id + "?op=cancel-" + id),
    interrupt: () => lunar.ok("POST", route + "/interrupt", { request: "" }),
    event: (kind, fragment) => until(`event ${kind} ${fragment}`, async () =>
      (await lunar.events(id)).find((e) => e.kind === kind && JSON.stringify(e.payload).includes(fragment))),
  };
}

async function launch(lunar, target, runtime, model, prompt, card, key = "first", mode = "auto") {
  card ??= await lunar.card(`SSH ${runtime} ${prompt}`);
  const route = `/api/cards/${card}/run`;
  const input = { key, targetId: target.id, runtime, model, effort: "high", mode, prompt };
  const started = await lunar.ok("POST", route, input);
  assert.equal(started.remote.cwd, work);
  const replay = () => lunar.ok("POST", route, input);
  assert.equal((await replay()).id, started.id);
  return { id: started.id, card, replay, ...actions(lunar, started.id) };
}

async function cut(...lunars) {
  await lab.partition("on");
  // Close both ends so an offline bdd command cannot wait for a half-open
  // controller connection to time out on the server.
  await lab.disconnect();
  for (const lunar of lunars) {
    for (const { pid } of await lunar.ssh()) {
      try { process.kill(pid, "SIGKILL"); }
      catch (error) { if (error.code !== "ESRCH") throw error; }
    }
  }
}

async function reconnect(lunar, machine) {
  await lab.partition("off");
  const reply = await lunar.ok("POST", `/api/ssh/machines/${machine}/refresh`);
  assert.equal(reply.connected, true, JSON.stringify(reply));
}

function silentWav() {
  const wav = Buffer.alloc(44 + 1600);
  wav.write("RIFF", 0);
  wav.writeUInt32LE(wav.length - 8, 4);
  wav.write("WAVEfmt ", 8);
  wav.writeUInt32LE(16, 16);
  wav.writeUInt16LE(1, 20); // PCM
  wav.writeUInt16LE(1, 22); // mono
  wav.writeUInt32LE(8000, 24);
  wav.writeUInt32LE(16000, 28);
  wav.writeUInt16LE(2, 32);
  wav.writeUInt16LE(16, 34);
  wav.write("data", 36);
  wav.writeUInt32LE(wav.length - 44, 40);
  return wav;
}

// FFmpeg/libmp3lame encoding of synthetic 8 kHz mono silence. See README.
const silentMp3 = Buffer.from([
  "/+MYxAAAAANIAAAAAExBTUU0LjFVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVV",
  "/+MYxDsAAANIAAAAAFVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVV",
  "/+MYxHYAAANIAAAAAFVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVV",
  "/+MYxLEAAANIAAAAAFVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVVV",
].join(""), "base64");

async function download(lunar, link, file, onPartial) {
  const post = (action, headers = {}) => fetch(lunar.address + "/api/files/" + action, {
    method: "POST",
    headers: { "Content-Type": "application/json", "X-Lunar-Session": lunar.token, ...headers },
    body: JSON.stringify(link),
    signal: AbortSignal.timeout(60_000),
  });
  const inspect = await post("inspect");
  assert.deepEqual(await inspect.json(), { path: file.remote, size: file.size, outside: file.outside });
  assert.equal(inspect.status, 200);
  const tag = inspect.headers.get("ETag");
  assert.ok(tag, "inspection must return a version tag");
  const response = await post("download", { "If-Match": tag });
  if (!response.ok) assert.fail(`download HTTP ${response.status}: ${await response.text()}`);
  assert.equal(response.headers.get("Content-Type"), "application/x-ndjson");
  let buffer = "", received = -1, terminal;
  for await (const chunk of response.body.pipeThrough(new TextDecoderStream())) {
    buffer += chunk;
    const lines = buffer.split("\n");
    buffer = lines.pop();
    for (const line of lines) {
      assert.equal(terminal, undefined, "records after the terminal download result");
      const record = JSON.parse(line);
      if (record.path || record.error) {
        assert.ok(received >= 0, "download must stream progress before its result");
        if (record.path) assert.equal(received, file.size);
        terminal = record;
        continue;
      }
      assert.equal(record.size, file.size);
      assert.ok(Number.isInteger(record.received) && record.received >= received && record.received <= file.size);
      if (received === -1) assert.equal(record.received, 0);
      received = record.received;
      if (onPartial && received > 0 && received < file.size) {
        await onPartial(received);
        onPartial = undefined;
      }
    }
  }
  assert.equal(buffer, "", "incomplete NDJSON record");
  assert.ok(terminal, "missing terminal download result");
  assert.equal(onPartial, undefined, "download never reported partial progress");
  return terminal;
}

async function remoteDownloads(lunar, codex, machine, sibling) {
  const downloads = path.join(lunar.env.HOME, "Downloads");
  fs.mkdirSync(downloads);
  const inProject = work + "/quiet sample.wav";
  const outOfProject = fixture + "/quiet sample.mp3";
  const large = work + "/large sample.bin";
  await lab.ssh(`cat > ${sh(inProject)}`, silentWav());
  await lab.ssh(`cat > ${sh(outOfProject)}`, silentMp3);
  await lab.ssh(`dd if=/dev/urandom of=${sh(large)} bs=1M count=50 status=none`);

  async function describe(remote, outside) {
    const [size, digest] = (await lab.ssh(`stat -c %s ${sh(remote)} && sha256sum ${sh(remote)}`)).trim().split(/\s+/);
    return { remote, outside, size: Number(size), digest };
  }
  const link = (target) => ({ run: codex.id, target });
  async function checkSaved(file, result) {
    const saved = path.join(downloads, path.posix.basename(file.remote));
    assert.deepEqual(result, { path: saved });
    assert.equal(fs.statSync(saved).size, file.size);
    const hash = createHash("sha256");
    for await (const chunk of fs.createReadStream(saved)) hash.update(chunk);
    assert.equal(hash.digest("hex"), file.digest);
    return saved;
  }
  for (const [remote, outside] of [[inProject, false], [outOfProject, true]]) {
    const file = await describe(remote, outside);
    await checkSaved(file, await download(lunar, link(outside ? remote : "./quiet sample.wav"), file));
  }
  step("remote WAV and outside-folder MP3 retained their names, sizes and SHA-256 digests");

  const file = await describe(large, false);
  assert.ok(file.size >= 50 * 1024 * 1024);
  const request = link(large);
  const entries = () => fs.readdirSync(downloads).sort();
  const before = entries();
  assert.deepEqual(before, [path.posix.basename(inProject), path.posix.basename(outOfProject)].sort());
  const partialFile = () => {
    const extra = entries().filter((name) => !before.includes(name));
    assert.equal(extra.length, 1, "expected a single in-progress download");
    assert.match(extra[0], /^\.lunar-download-/);
    return path.join(downloads, extra[0]);
  };
  // Limit only this container's egress so both checks have a window after
  // positive progress, even on a fast host.
  const tc = ["exec", lab.container, "tc", "qdisc"];
  await run("docker", [...tc, "add", "dev", "eth0", "root", "tbf", "rate", "80mbit", "burst", "128kb", "latency", "100ms"]);
  try {
    const lastSeq = (await lunar.events(codex.id)).at(-1).seq;
    const completed = await download(lunar, request, file, async () => {
      const partial = partialFile();
      await lab.look(`touch ${fixture}/codex/continue`);
      const tool = await codex.event("tool_result", "fixture output");
      const late = await codex.event("message", "Codex continued while disconnected.");
      assert.ok(lastSeq < tool.seq && tool.seq < late.seq, "expected fresh conversation events in order");
      assert.ok(fs.statSync(partial).size < file.size, "conversation output must arrive before the transfer finishes");
    });
    fs.unlinkSync(await checkSaved(file, completed));
    step("fresh conversation output arrived during the 50 MiB download with a matching SHA-256 digest");

    const failed = await download(lunar, request, file, async () => {
      partialFile();
      await cut(lunar, sibling);
    });
    assert.deepEqual(failed, { error: "remote_unreachable" });
    await until("the failed download's temporary file to be removed", () => entries().length === before.length);
    assert.deepEqual(entries(), before, "the interrupted download must leave no file behind");
    await codex.wait("download disconnected", (v) => v.run.disconnected);
    await reconnect(lunar, machine);
  } finally {
    await run("docker", [...tc, "del", "dev", "eth0", "root"], { cleanup: true });
  }
  await checkSaved(file, await download(lunar, request, file));
  assert.deepEqual(entries(), [...before, path.posix.basename(large)].sort());
  step("SSH loss during download returned an error, left no partial file and allowed a verified retry");
}

async function conversation(binary, relays) {
  for (const name of ["primary", "sibling"]) {
    const profile = new Lunar({ name, binary, relays, dir: path.join(base, name), sshConfig: lab.config, production: true });
    profiles.push(profile);
    await profile.start();
  }
  const [one, two] = profiles;
  const { target, asked } = await one.addDirectory(lab.alias, work);
  const other = await two.addDirectory(lab.alias, work);
  assert.deepEqual(asked, ["first_install", "board"]);
  assert.deepEqual(other.asked, asked);
  const machine = `/api/ssh/machines/${target.machine}`;
  const catalogs = await one.ok("POST", machine + "/runtimes/check");
  for (const [runtime, model] of [["claude", "claude-fixture-1"], ["codex", "fixture-model"], ["opencode", "lab/m"]]) {
    const row = catalogs.found?.runtimes.find((row) => row.id === runtime);
    assert.equal(row?.state, "ready", JSON.stringify(catalogs));
    assert.ok(row.models.items.some((entry) => entry.id === model), JSON.stringify(row.models));
  }
  step("production SSH readiness finds all three remote-only fixture catalogs");

  const claude = await launch(one, target, "claude", "claude-fixture-1", "scen:stream");
  await claude.wait("initial trust", (v) => v.trust);
  await cut(one);
  await claude.wait("start disconnected", (v) => v.run.disconnected);
  await reconnect(one, target.machine);
  assert.equal((await claude.replay()).id, claude.id);
  await claude.trust();
  await claude.event("message", "First streamed message");
  // Exercise the viewer's file-read route on the already running SSH relay.
  const text = "# SSH fixture\nRead-only source\n";
  await lab.ssh(`cat > ${sh(work + "/README.md")}`, text);
  assert.deepEqual(await one.ok("POST", "/api/files/read", { run: claude.id, target: "./README.md#L2" }),
    { path: work + "/README.md", text });
  step("the guarded remote file route reads the run's Linux file over OpenSSH");
  const launches = JSON.parse(await lab.look(`cat ${fixture}/claude/*.launch`));
  assert.equal(launches.cwd, work);
  for (const [flag, value] of [["--model", "claude-fixture-1"], ["--effort", "high"], ["--permission-mode", "acceptEdits"]]) {
    assert.equal(launches.args[launches.args.indexOf(flag) + 1], value);
  }
  await cut(one);
  await claude.wait("output disconnected", (v) => v.run.disconnected);
  const archived = await one.events(claude.id);
  await lab.look(`touch ${fixture}/claude/continue`);
  await until("provider output while cut", async () =>
    (await lab.look(`cat ~/.claude/projects/fake/*.jsonl`)).includes("Second streamed message"));
  assert.deepEqual(await one.events(claude.id), archived);
  await reconnect(one, target.machine);
  const approval = await claude.request(/printf fixture/);
  const cancelled = await claude.queue("cancel-me", "this must never arrive", approval.id);
  assert.equal(cancelled.queue.id, "cancel-me");
  await claude.cancel("cancel-me");
  await claude.queue("deliver-once", "scen:plan", approval.id);
  await cut(one);
  await claude.wait("approval disconnected", (v) => v.run.disconnected);
  const offlineAnswer = await claude.answer(approval.id, { outcome: "Yes" });
  assert.equal(offlineAnswer.status, 503, JSON.stringify(offlineAnswer.body));
  await reconnect(one, target.machine);
  const reconnectedApproval = await claude.request(/printf fixture/);
  assert.equal(reconnectedApproval.id, approval.id);
  const accepted = await claude.answer(approval.id, { outcome: "Yes" });
  assert.equal(accepted.status, 200, JSON.stringify(accepted.body));
  const plan = await claude.request(/Build/);
  const staleAnswer = await claude.answer(approval.id, { outcome: "Yes" });
  assert.deepEqual([staleAnswer.status, staleAnswer.body.error], [409, "stale"]);
  assert.equal((await claude.answer(plan.id, { outcome: "approved" })).status, 200);
  await claude.wait("plan settled", (v) => v.activity === "idle");
  const transcript = await one.events(claude.id);
  const userTurns = transcript.filter((e) => e.kind === "message" && e.payload.role === "user").map((e) => e.payload.text);
  assert.deepEqual(userTurns, ["scen:stream", "scen:plan"]);
  step("Claude trust, cwd, permission, output replay, queue cancellation, stale approval and plan verified");

  const codex = await launch(two, other.target, "codex", "fixture-model", "scen:relayturn");
  await codex.trust();
  await codex.event("message", "Codex started its reply.");
  await remoteDownloads(two, codex, other.target.machine, one);
  // The lab partition drops both profiles' SSH sessions.
  await reconnect(one, target.machine);
  const question = await codex.request(/Which color/);
  assert.equal((await codex.answer(question.id, { answers: [{ selected: ["Blue"] }, { selected: ["Large"] }] })).status, 200);
  await codex.wait("Codex ready", (v) => v.activity === "idle");
  const kickoff = (await two.events(codex.id)).filter((e) => e.kind === "message" && e.payload.role === "user");
  assert.deepEqual(kickoff.map((e) => e.payload.text), ["scen:relayturn"]);
  await codex.queue("interrupt", "scen:relayinterrupt");
  await codex.wait("Codex turn active", (v) => v.activity === "working");
  await codex.interrupt();
  await codex.wait("Codex interrupted", (v) => v.activity === "idle");
  assert.deepEqual((await one.ok("GET", "/api/runs")).runs.map((r) => r.id), [claude.id]);
  assert.deepEqual((await two.ok("GET", "/api/runs")).runs.map((r) => r.id), [codex.id]);
  step("Codex question and interrupt verified alongside the first profile's separate run");

  await one.end(claude.id);
  await claude.wait("Claude ended", (v) => v.run.endedAt);
  const resume = `/api/cards/${claude.card}/runs/${claude.id}/resume`;
  const fork = await one.ok("POST", resume, { key: "fork", mode: "native", permission: "auto" });
  assert.equal(fork.remote.cwd, work);
  assert.notEqual(fork.id, claude.id);
  assert.equal(fork.lineage.parentId, claude.id);
  assert.equal((await one.ok("POST", resume, { key: "fork", mode: "native", permission: "auto" })).id, fork.id);
  const forked = actions(one, fork.id);
  await forked.trust();
  const opened = await forked.wait("fork ready", (v) => v.run.state === "ready" && !v.trust);
  assert.equal(opened.kickoff, null);
  await forked.queue("first-fork-turn", "scen:interrupt");
  await forked.event("message", "scen:interrupt");
  await forked.interrupt();
  await forked.wait("fork first turn interrupted", (v) => v.activity === "idle");
  await one.end(fork.id);
  await forked.wait("fork ended", (v) => v.run.endedAt);

  const opencode = await launch(one, target, "opencode", "lab/m", "kickoff");
  const permit = await opencode.request(/printf fixture/);
  assert.equal((await opencode.answer(permit.id, { outcome: "once" })).status, 200);
  const ask = await opencode.request(/Keep the edit/);
  assert.equal((await opencode.answer(ask.id, { answers: [{ selected: ["Keep"] }] })).status, 200);
  await opencode.event("message", "fixture complete");
  await one.end(opencode.id);
  step("same-target native continuation and OpenCode permission, question and termination verified");

  const delegated = await launch(one, target, "claude", "claude-fixture-1", "scen:delegated");
  await delegated.trust();
  await delegated.event("message", "scen:delegated");
  const own = sh(delegated.card), wrong = sh(codex.card);
  const note = "offline own-card note from SSH fixture";
  const control = `
set -eu
bdd show ${own} > online-card
bdd note ${own} 'online own-card note from SSH fixture' > online-note
if bdd show ${wrong} > wrong-card 2>&1; then exit 20; fi
touch board-online
while [ ! -f board-offline ]; do sleep .1; done
bdd show ${own} --json > offline-card
bdd note ${own} ${sh(note)} > queued-note 2>&1
`;
  await lab.ssh(`cat > ${fixture}/claude/control.tmp; mv ${fixture}/claude/control.tmp ${fixture}/claude/board-control`, control);
  const inWork = (cmd) => lab.look(`cd ${sh(work)}; ${cmd}`);
  await until("online delegated bdd", () => inWork("test ! -f board-online || echo ready"));
  const onlineNotes = (await one.ok("GET", `/api/cards/${delegated.card}`)).notes;
  assert.equal(onlineNotes.filter((n) => n.body === "online own-card note from SSH fixture").length, 1);
  await cut(one);
  await delegated.wait("board disconnected", (v) => v.run.disconnected);
  await inWork("touch board-offline");
  await until("agent exited offline", () => lab.look(`
    if [ -s ${fixture}/claude/board-done ] &&
      ! kill -0 "$(cat ${fixture}/claude/board-done)" 2>/dev/null; then echo done; fi
  `));
  assert.equal(JSON.parse(await inWork("cat offline-card")).lunar.stale, true);
  assert.match(await inWork("cat queued-note"), /pending/i);
  await reconnect(one, target.machine);
  await delegated.wait("offline agent end recovered", (v) => v.run.endedAt);
  const delivered = async () => ((await one.ok("GET", `/api/cards/${delegated.card}`)).notes ?? []).filter((n) => n.body === note);
  const refused = async () => (await one.events(delegated.id)).filter((e) => e.kind === "notice" && JSON.stringify(e.payload).includes(note));
  await until("offline note settled", async () => (await delivered()).length + (await refused()).length);
  await reconnect(one, target.machine);
  assert.equal((await delivered()).length + (await refused()).length, 1);
  step((await delivered()).length ? "offline note delivered once after provider exit" : "offline note refusal retained in transcript after provider exit");

  // The sibling still owns its run. Revoke only the primary profile's board
  // trust, then grant it again before trying the old pane's bdd credentials.
  await lab.look(`rm ${fixture}/claude/board-control ${fixture}/claude/board-done`);
  const revoked = await launch(one, target, "claude", "claude-fixture-1", "scen:delegated");
  await revoked.trust();
  await revoked.event("message", "scen:delegated");
  const revokedMachine = await one.ok("DELETE", machine + "/trust");
  assert.equal(revokedMachine.consent.board.granted, false);
  const renewed = await one.confirmSetup(await one.ok("POST", machine + "/authorize"));
  assert.deepEqual(renewed.asked, ["board"]);
  const refusedNote = "old grant must never write";
  await lab.ssh(`cat > ${fixture}/claude/control.tmp; mv ${fixture}/claude/control.tmp ${fixture}/claude/board-control`, `
set -eu
if bdd note ${sh(revoked.card)} ${sh(refusedNote)} > revoked-note 2>&1; then exit 21; fi
`);
  await until("old grant refused", () => lab.look(`test ! -f ${fixture}/claude/board-done || echo done`));
  assert.match(await inWork("cat revoked-note"), /authoriz|trust|revok|refus/i);
  assert.ok(!(await one.ok("GET", `/api/cards/${revoked.card}`)).notes?.some((n) => n.body === refusedNote));
  await revoked.wait("revoked fixture ended", (v) => v.run.endedAt);

  // Cut the link before End, release the card as orphaned, then restart the
  // disposable container to remove its processes while retaining the disk.
  const orphan = await launch(one, target, "claude", "claude-fixture-1", "scen:interrupt");
  await orphan.trust();
  await orphan.event("message", "scen:interrupt");
  await cut(one, two);
  await orphan.wait("stop disconnected", (v) => v.run.disconnected);
  const started = performance.now();
  const stop = await one.call("POST", `/api/runs/${orphan.id}/end`);
  const ms = Math.round(performance.now() - started);
  assert.deepEqual([stop.status, stop.body.error], [409, "remote_orphan_offer"]);
  assert.equal(stop.body.run.id, orphan.id);
  const released = await one.ok("POST", `/api/runs/${orphan.id}/end/orphan`, { decision: "yes" });
  assert.equal(released.endReason, "orphaned");
  assert.ok(released.remote.stop);
  const retained = await one.events(orphan.id);
  await lab.restart();
  await reconnect(one, target.machine);
  const replacement = await launch(one, target, "claude", "claude-fixture-1", "scen:interrupt", orphan.card, "replacement");
  await replacement.trust();
  await replacement.event("message", "scen:interrupt");
  await orphan.wait("orphan cleanup confirmed", (v) => v.run.endReason === "orphaned" && !v.run.remote.stop);
  assert.deepEqual((await one.events(orphan.id)).slice(0, retained.length), retained);
  assert.equal((await one.latest(orphan.card)).id, replacement.id);
  assert.equal((await replacement.view()).run.endedAt, undefined);
  await one.end(replacement.id);
  await replacement.wait("replacement ended normally", (v) => v.run.endedAt);
  step(`offline End returned the orphan offer in ${ms} ms; container restart preserved history and cleanup left the replacement alone`);

  // Bring the sibling back after reboot before testing profile-scoped uninstall.
  await reconnect(two, other.target.machine);
  await two.end(codex.id);
  await codex.wait("rebooted Codex ended", (v) => v.run.endedAt);
  const sibling = await launch(two, other.target, "codex", "fixture-model", "scen:relayinterrupt");
  await sibling.trust();
  await sibling.event("message", "scen:relayinterrupt");
  const { machines } = await one.ok("GET", "/api/ssh/machines");
  const { uninstallToken } = machines.find((m) => m.id === target.machine);
  const uninstalled = await one.ok("POST", machine + "/uninstall", { confirmed: true, token: uninstallToken });
  assert.equal(uninstalled.uninstall, "done");
  await sibling.interrupt();
  await sibling.wait("sibling still usable after uninstall", (v) => v.activity === "idle");
  await two.end(sibling.id);
  step("revocation survived regrant and primary uninstall left the sibling profile usable");
}

let interrupt;
for (const [signal, code] of [["SIGINT", 130], ["SIGTERM", 143]]) {
  process.once(signal, () => { interrupt = code; void settle(); });
}
try {
  const assetsDir = path.join(base, "relays");
  const binary = path.join(base, "lunar");
  const build = Promise.all([
    run("go", ["build", "-o", binary, "./cmd/lunar"], { seconds: 300 }),
    run("./tools/relay.sh", ["--dir", assetsDir], { seconds: 600 }),
  ]);
  build.catch(() => {});
  await lab.up({ ...args, port: await loopbackPort() });
  const engine = (await run("docker", ["version", "-f", "{{.Server.Arch}}"])).trim();
  const [machine, release, tmux] = (await lab.ssh("uname -m; . /etc/os-release; echo $PRETTY_NAME; tmux -V")).trim().split("\n");
  const arch = { aarch64: "arm64", x86_64: "amd64" }[machine];
  assert.ok(arch, machine);
  if (args.platform) assert.equal(`linux/${arch}`, args.platform);
  console.log(`# ${release}, ${tmux}, linux/${arch} (${arch === ({ aarch64: "arm64", x86_64: "amd64" }[engine] ?? engine) ? "native to Docker engine" : `emulated on ${engine}`})`);
  await installProviders(arch);
  const [, assets] = await build;
  if (args["live-upgrades"]) {
    await liveUpgrades({ base, lab, profiles, binary, relays: assets.trim(), arch, fixture, work, launch, cut, step });
  } else {
    await conversation(binary, assets.trim());
  }
} catch (error) {
  console.error(error);
  for (const profile of profiles) if (profile.log) console.error(profile.log);
  process.exitCode = 1;
} finally {
  try {
    await settle();
    await Promise.all(profiles.map((profile) => profile.stop()));
    await lab.down();
    if (lab.container) {
      const left = await run("docker", ["ps", "-aq", "--filter", `name=^/${lab.container}$`], { cleanup: true });
      assert.equal(left.trim(), "", "disposable SSH container survived cleanup");
    }
    step("removed the disposable SSH container and stopped the local Lunar processes");
  } finally {
    fs.rmSync(base, { recursive: true, force: true });
    if (interrupt) process.exitCode = interrupt;
  }
}

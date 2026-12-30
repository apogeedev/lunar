// Journey assertions for both production clients. All strings sent are synthetic.
import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { join } from "node:path";
import { repo, until } from "./harness.mjs";

export const claudeVersions = ["2.1.354", "2.1.337"];
export const pins = {
  claude: process.env.LUNAR_QA_CLAUDE_VERSION ?? claudeVersions[0],
  codex: "0.174.0",
  opencode: "2.5.1",
};
// Codex and OpenCode use their isolated configured defaults. The remote
// launch API validates an explicit model against its discovered catalog.
const models = { opencode: "", claude: "sonnet", codex: "" };
const files = {
  "runtime-sandbox.py": "remote/runtime-sandbox.py",
  "installed-sandbox.py": "remote/installed-sandbox.py",
  "installed-model.mjs": "remote/installed-model.mjs",
  "runtime-stand-in.mjs": "smoke/runtime-stand-in.mjs",
};
const python = "/usr/bin/python3 -IB";

export async function stageInstalled({ root, remote, shell, openLease, step }) {
  const upload = (relative, source, mode = "600") =>
    remote(`umask 077; cat > ${root}/${relative} && chmod ${mode} ${root}/${relative}`, readFileSync(source), 180);
  step("distribution Linux sandbox prerequisites");
  // The host-only qualification runs before any binaries are transferred.
  const inventory = (await remote(`set -eu
    for tool in bwrap python3 git tmux; do
      if [ ! -x "/usr/bin/$tool" ]; then printf 'missing %s\\n' "$tool"; exit; fi
    done
    uname -sm; /usr/bin/tmux -V; /usr/bin/bwrap --version
    . /etc/os-release
    printf '%s %s\\n' "$ID" "$VERSION_ID"`)).trim();
  if (/^missing (bwrap|python3|git|tmux)$/.test(inventory)) step("Linux sandbox prerequisites (" + inventory + ")");
  assert.match(inventory, /^Linux (?:x86_64|aarch64)\ntmux [\w.]+\nbubblewrap [\d.]+\n[a-z0-9_-]+ [\d.]+$/);
  console.log(inventory);
  await remote(`umask 077; mkdir ${root}/qa ${root}/bin`);
  await upload("qa/runtime-sandbox.py", join(repo, "qa", files["runtime-sandbox.py"]));
  step("standalone host containment probe");
  const standalone = (await remote(`${python} ${root}/qa/runtime-sandbox.py`).catch((error) => {
    const stderr = error.message.split("\n").slice(1).join("\n");
    const blockers = ["No permissions to create a new namespace", "Operation not permitted", "Permission denied",
      "network namespace is shared", "expected loopback to be the only active interface", "network capabilities retained",
      "expected a routing denial", "non-loopback traffic was permitted", "bubblewrap exceeded the deadline"];
    const blocker = blockers.find((message) => stderr.includes(message));
    if (blocker) step("standalone host containment probe (" + blocker + ")");
    throw error;
  })).trim();
  assert.equal(standalone, "PASS: private loopback TCP/UDP and non-loopback IPv4/IPv6 routing denial in parent and child");
  console.log(standalone);

  step("caller-provided Linux CLI and stand-in interpreter staging");
  const staged = process.env.LUNAR_QA_LINUX_BIN_DIR;
  assert.ok(staged);
  for (const name of [...Object.keys(pins), "node"]) await upload("bin/" + name, join(staged, name), "700");
  for (const [name, source] of Object.entries(files)) {
    if (name !== "runtime-sandbox.py") await upload("qa/" + name, join(repo, "qa", source));
  }

  await remote(`umask 077
    printf 'qa:x:%s:%s::/home/qa:/bin/sh\n' "$(id -u)" "$(id -g)" > ${root}/qa/passwd
    printf 'qa:x:%s:\n' "$(id -g)" > ${root}/qa/group`);
  const dispatch = (profile, command) =>
    remote(`${python} ${root}/qa/installed-sandbox.py dispatch ${root}/${profile}/socket/command ${shell(command)}`);
  for (const profile of ["browser", "mac"]) {
    step(profile + " journey namespace qualification and stand-in");
    await remote(`umask 077; mkdir -p ${root}/${profile}/socket ${shell(root + "/" + profile + "/repo with spaces")}`);
    const lease = openLease(`${python} ${root}/qa/installed-sandbox.py launch ${root} ${profile} ${shell(pins.claude)}`);
    await until("sandbox and model", async () => {
      assert.equal(lease.exitCode, null);
      assert.equal(lease.signalCode, null);
      return (await dispatch(profile, "health").catch(() => "")) === "healthy";
    }, 50);
    console.log(`${profile}: in-namespace containment, native CLI version pins and stand-in health passed.`);
  }

  await remote(`umask 077; cat > ${root}/dispatch && chmod 700 ${root}/dispatch`, `#!/bin/sh
set -eu
case "$1" in browser|mac) profile=$1;; *) exit 2;; esac
exec ${python} ${root}/qa/installed-sandbox.py dispatch "${root}/$profile/socket/command" ssh "$2"
`);
  return dispatch;
}

export async function exerciseInstalled({ profile, label, call, target, dispatch, step }) {
  const ok = async (...args) => {
    step();
    const response = await call(...args);
    if (response.status >= 300) {
      const code = response.body?.error;
      const detail = /^[a-z_]+$/.test(code ?? "") ? " " + code : "";
      const error = new Error("HTTP " + response.status + detail);
      error.qaStatus = error.message;
      throw error;
    }
    return response.body;
  };
  const machine = "/api/ssh/machines/" + target.machine;
  const remote = (command) => {
    step();
    return dispatch(profile, command);
  };
  const health = async () => assert.equal(await remote("health"), "healthy");
  const state = async () => JSON.parse(await remote("state"));
  let passed = true;
  for (const [runtime, model] of Object.entries(models)) {
    let current;
    const phase = (what) => {
      current = what;
      step(label + " " + runtime + " " + what);
    };
    let route;
    try {
      phase("launch");
      await health();
      const { id: card } = await ok("POST", "/api/cards", { project: "", prompt: "Synthetic runtime card" });
      const first = "LUNAR-QA-FIRST ASK";
      const follow = "LUNAR-QA-FOLLOW FINE";
      const held = "LUNAR-QA-HOLD HOLD";
      const queued = "LUNAR-QA-QUEUE FINE";
      const input = { key: "qa-first", targetId: target.id, runtime, model, mode: "auto", prompt: first };
      const start = () => ok("POST", `/api/cards/${card}/run`, input);
      const run = await start();
      route = "/api/runs/" + run.id;
      assert.equal(run.remote.cwd, target.path);
      const view = () => ok("GET", route + "/interaction");
      const wait = (name, predicate) => until(name, async () => {
        const current = await view();
        return predicate(current) && current;
      }, 100);
      const events = async () => {
        const result = [];
        for (;;) {
          const page = (await ok("GET", route + "/events?after=" + (result.at(-1)?.seq ?? 0))).events;
          if (!page.length) return result;
          result.push(...page);
        }
      };
      const replied = (text) => until("assistant reply", async () => (await events()).some(
        ({ kind, payload }) => kind === "message" && payload.role === "assistant" && text.test(payload.text ?? "")), 90);
      const queue = (id, text) => ok("PUT", route + "/queue", { id, text, request: "" });
      const turns = async (marker) => {
        const seen = (await state()).turns.filter((entry) => entry.runtime === runtime && entry.marker === "LUNAR-QA-" + marker);
        if (runtime === "opencode") {
          for (const entry of seen) assert.equal(entry.model, "m");
        }
        return seen.length;
      };

      if (runtime !== "opencode") {
        phase("folder trust");
        const { trust } = await wait("folder trust", (v) => v.trust);
        assert.equal(trust.dir, target.path);
        assert.equal(await turns("FIRST"), 0);
        await health();
        phase("folder trust answer");
        await ok("POST", route + "/trust", { request: trust.id, decision: "trust" });
      }
      phase("question forwarding");
      const { request } = await wait("question", (v) => /Which color\?/.test(JSON.stringify(v.request?.payload ?? "")));
      await health();
      phase("question answer");
      await ok("POST", route + "/requests/" + request.id, { answers: [{ selected: ["Blue"] }, { selected: ["Large"] }] });
      await replied(/The tool has answered\./);
      await wait("first turn idle", (v) => v.activity === "idle");
      assert.equal(await turns("FIRST"), 1);

      phase("follow-up and transcript");
      await health();
      await queue("qa-follow", follow);
      await until("follow-up seen", () => turns("FOLLOW"), 90);
      await replied(/^Stand-in reply \d+\./);
      await wait("follow-up delivered and idle", (v) =>
        v.queue?.id === "qa-follow" && v.queue.state === "delivered" && v.activity === "idle");
      assert.equal(await turns("FOLLOW"), 1);

      phase("held turn and queued input");
      await health();
      await queue("qa-held", held);
      await until("model holding turn", async () => (await state()).held, 90);
      phase("held input delivery acknowledged");
      // The model can see the prompt before the relay frees the queue slot.
      await wait("held input delivered", (v) => v.queue?.id === "qa-held" && v.queue.state === "delivered");
      phase("queue input while the reply is held");
      await health();
      await queue("qa-queue", queued);
      assert.equal((await view()).queue?.id, "qa-queue");
      assert.equal(await turns("QUEUE"), 0);
      const pane = (await remote("panes")).trim();
      assert.match(pane, new RegExp(`^lunar-${run.id} %\\d+ \\d+$`));

      phase("test stream loss and exact recovery");
      await remote("cut");
      await wait("stream disconnected", (v) => v.run.disconnected);
      const archived = await events();
      await health();
      assert.equal(await remote("release"), "released");
      assert.equal((await remote("panes")).trim(), pane);
      assert.deepEqual(await events(), archived);
      await remote("resume");
      assert.equal((await ok("POST", machine + "/refresh")).connected, true);
      await replied(new RegExp(`^Unseen reply from ${runtime}\\.$`));
      await until("queued input at model", () => turns("QUEUE"), 90);
      await wait("recovered and idle", (v) =>
        !v.run.disconnected && v.queue?.id === "qa-queue" && v.queue.state === "delivered" && v.activity === "idle");
      assert.equal((await start()).id, run.id);
      assert.equal((await remote("panes")).trim(), pane);
      const recovered = await events();
      assert.deepEqual(recovered.slice(0, archived.length), archived);
      const messages = recovered.filter(({ kind, payload }) => kind === "message" && payload.text && !payload.partial);
      assert.deepEqual(messages.filter(({ payload }) => payload.role === "user").map(({ payload }) => payload.text),
        [first, follow, held, queued]);
      assert.equal(messages.filter(({ payload }) => payload.text === `Unseen reply from ${runtime}.`).length, 1);
      assert.equal(await turns("HOLD"), 1);
      assert.equal(await turns("QUEUE"), 1);

      phase("graceful End");
      await ok("POST", route + "/end");
      const ended = await wait("run ended", (v) => v.run.endedAt);
      assert.equal(ended.run.endReason, "stopped");
      await until("pane removed", async () => !(await remote("panes")).trim(), 30);
      assert.deepEqual((await events()).slice(0, recovered.length), recovered);
      const trust = runtime === "opencode" ? "no native trust dialog expected" : "explicit folder trust before kickoff";
      console.log(`${label} ${runtime} ${pins[runtime]}: ${trust}, first turn, question and answer, follow-up, attachment loss, exact transcript recovery, once-only queue, one pane and graceful End passed.`);
    } catch (error) {
      step();
      passed = false;
      const status = error.qaStatus ? ` (${error.qaStatus})` : "";
      console.error(`${label} ${runtime}: installed journey failed during ${current}${status}.`);
      try {
        await remote("resume");
        await health();
        if (route) {
          await ok("POST", machine + "/refresh");
          await ok("POST", route + "/end");
        }
        await until("failed run pane removed", async () => !(await remote("panes")).trim(), 20);
      } catch {
        step();
        console.error(label + ": stopping after the failed run's cleanup could not be verified.");
        return false;
      }
    }
  }
  return passed;
}

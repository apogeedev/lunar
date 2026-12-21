#!/usr/bin/env node
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { parseArgs } from "node:util";
import { Lab, Lunar, buildFixtures, run, settle, until } from "./harness.mjs";

delete process.env.SSH_AUTH_SOCK;
delete process.env.SSH_AGENT_PID;

const { values: args } = parseArgs({ options: {
  distro: { type: "string", default: "debian" },
  platform: { type: "string" },
} });
const base = fs.mkdtempSync("/tmp/lunar-forwarding-");
const lab = new Lab(path.join(base, "lab"), "forwarding");
const root = "/tmp/lunar-forwarding-test";
const socket = path.join(base, "agent.sock");
const key = path.join(base, "identity");
const config = path.join(base, "ssh-config");
const disabled = "lunar-lab-no-forwarding";
const agentEnv = { ...process.env, SSH_AUTH_SOCK: socket };
const profiles = [];
let agent, agentClosed, agentError;
const step = (message) => console.log(`ok - ${message}`);

async function startAgent() {
  await run("/usr/bin/ssh-keygen", ["-q", "-t", "ed25519", "-N", "", "-C", "lab-only", "-f", key]);
  agent = spawn("/usr/bin/ssh-agent", ["-D", "-a", socket], { stdio: "ignore" });
  agentClosed = new Promise((done) => agent.once("close", done));
  agent.once("error", (err) => { agentError = err; });
  await until("the disposable ssh-agent", () => {
    if (agentError) throw agentError;
    assert.equal(agent.exitCode, null, "ssh-agent exited during startup");
    return fs.existsSync(socket);
  }, 10);
  await run("/usr/bin/ssh-add", [key], { env: agentEnv, seconds: 10 });
}

function configureClient(forward) {
  const host = fs.readFileSync(path.join(lab.dir, "ssh/config.d/forwarding.conf"), "utf8");
  const newConfig = `Host ${lab.alias}
  ForwardAgent ${forward ? "yes" : "no"}
  IdentityAgent ${socket}
${host.replace(`Host ${lab.alias}\n`, `Host ${disabled}\n  ForwardAgent no\n`)}
Host *
  ControlMaster no
  ControlPath none
  ControlPersist no
Include ${lab.config}
`;
  fs.writeFileSync(config + ".tmp", newConfig, { mode: 0o600 });
  fs.renameSync(config + ".tmp", config);
}

async function enableServerForwarding() {
  // Change only this container's private copy after the stock lab has pinned its host key.
  await run("docker", ["exec", lab.container, "sh", "-ec", `
    sed -i 's/^AllowAgentForwarding no$/AllowAgentForwarding yes/' /etc/ssh/sshd_config
    /usr/sbin/sshd -T | grep -qx 'allowagentforwarding yes'
    pkill -HUP -o -x sshd
  `]);
  await until("sshd after reloading the lab-only configuration", async () => {
    try {
      await lab.ssh("true");
      return true;
    } catch {
      return false;
    }
  }, 20);
}

const keyFields = (line) => line.trim().split(/\s+/).slice(0, 2).join(" ");

async function installProbe(identity) {
  // Only the public key enters the container. Compare the full identity and count
  // there. The probe publishes a state and request number, never ssh-add output.
  await lab.ssh("umask 077; cat >/tmp/forwarding-expected", identity + "\n");
  await lab.ssh("umask 077; cat >/tmp/forwarding-probe", `
if [ -z "\${SSH_AUTH_SOCK:-}" ]; then
  echo unset
elif keys=$(timeout 3 ssh-add -L 2>/dev/null); then
  if printf '%s\\n' "$keys" | awk '{print $1, $2}' | cmp -s - /tmp/forwarding-expected; then
    echo match
  else
    echo unexpected
  fi
else
  status=$?
  case "$status" in
    1|2) echo unavailable ;;
    *) echo probe-error ;;
  esac
fi
`);
}

async function startPane(profile, target, name) {
  const card = await profile.card(name);
  const files = `/tmp/forwarding-${name}`;
  // The fixture agent starts this helper inside the pane with its own environment.
  // File requests work even while the SSH tunnel is cut.
  await lab.ssh(`umask 077; cat >${files}.sh`, `
previous=
while kill -0 "$PPID" 2>/dev/null; do
  if read -r request < "${files}.request" 2>/dev/null && [ "$request" != "$previous" ]; then
    result=$(sh /tmp/forwarding-probe)
    printf '%s %s\\n' "$request" "$result" > "${files}.tmp"
    mv "${files}.tmp" "${files}.result"
    previous=$request
  fi
  sleep 0.1
done
`);
  await lab.look(`touch ${files}.request`);
  const result = await profile.launch("first", card, target.id, `${name} fixture:sh=${files}.sh`);
  assert.equal(result.status, 200, JSON.stringify(result.body));
  assert.equal(result.body.remote.cwd, target.path);
  const id = result.body.id;
  const pane = await until(`the ${name} fixture agent`, async () => (await lab.agents()).find((entry) => entry.run === id));
  let request = 0;
  return {
    profile, card, pane,
    async check(expected) {
      request++;
      await lab.look(`printf '%s\\n' ${request} > ${files}.request`);
      const state = await until(`probe ${request} from ${name}`, async () => {
        const out = await lab.look(`cat ${files}.result 2>/dev/null || true`);
        const [sequence, status] = out.trim().split(" ");
        return sequence === String(request) && status;
      }, 20);
      assert.equal(state, expected, `${name} probe ${request}`);
    },
  };
}

async function supervisors() {
  const ps = await lab.look("ps -eo pid=,args= -ww");
  return ps.split("\n").flatMap((line) => /^\s*(\d+) lunar-relay: \S+ serve /.exec(line)?.[1] ?? []).sort();
}

async function conversation() {
  const fixtures = buildFixtures(base, root);
  fixtures.catch(() => {}); // reported when awaited
  await lab.up(args);
  await enableServerForwarding();
  await startAgent();
  configureClient(true);
  const identity = keyFields(fs.readFileSync(key + ".pub", "utf8"));
  await installProbe(identity);

  const [host, client, server, engine] = await Promise.all([
    lab.look(". /etc/os-release; echo \"$PRETTY_NAME\"; uname -m; tmux -V"),
    run("/bin/sh", ["-c", "/usr/bin/ssh -V 2>&1"]),
    lab.look("dpkg-query -W openssh-server"),
    run("docker", ["version", "--format", "{{.Server.Os}}/{{.Server.Arch}} {{.Server.Version}}"]),
  ]);
  console.log(`# ${os.platform()}/${os.arch()}, Docker ${engine.trim()}, ${host.trim().replaceAll("\n", ", ")}, ${server.trim()}, client ${client.trim()}`);

  const sshCheck = (alias) => run("/usr/bin/ssh", ["-F", config, alias, "sh /tmp/forwarding-probe"],
    { env: agentEnv, seconds: 15 }).then((out) => out.trim());
  assert.equal(await sshCheck(lab.alias), "match", "the positive OpenSSH alias forwards the sole identity");
  assert.equal(await sshCheck(disabled), "unset", "the disabled OpenSSH alias leaves the socket unset");

  const { lunar: binary, relays } = await fixtures;
  for (const name of ["one", "two"]) {
    const profile = new Lunar({ name, binary, relays, dir: path.join(base, name), sshConfig: config });
    // Give both profiles the same disposable agent so the disabled alias is the control.
    profile.env.SSH_AUTH_SOCK = socket;
    profiles.push(profile);
    await profile.start();
  }
  const [one, two] = profiles;
  const { target } = await one.addDirectory(lab.alias, "/home/lunar/work/alpha");
  const { target: otherTarget } = await two.addDirectory(disabled, "/home/lunar/work/alpha");
  const first = await startPane(one, target, "original");
  const other = await startPane(two, otherTarget, "other-profile");
  const originalSupervisors = await supervisors();
  assert.equal(originalSupervisors.length, 2, "the profiles use separate supervisors");
  const tmuxPanes = () => lab.look(`find ${root} -name tmux.sock -type s -exec tmux -S {} list-panes -a -F '#{pane_pid} #{pane_id}' \\; | sort`);
  const originalPanes = (await tmuxPanes()).trim().split("\n");
  assert.equal(originalPanes.length, 2);
  await first.check("match");
  await other.check("unset");
  step("the original tmux pane sees only the disposable identity and the disabled profile has no socket");

  const sameProcesses = async () => {
    assert.deepEqual(await supervisors(), originalSupervisors, "both supervisors survived");
    const agents = await lab.agents();
    const panes = (await tmuxPanes()).trim().split("\n");
    for (const entry of originalPanes) assert.ok(panes.includes(entry), "the original tmux panes survived");
    for (const initial of [first.pane, other.pane]) {
      assert.deepEqual(agents.find((entry) => entry.run === initial.run), initial, "the fixture agent was not relaunched");
    }
  };

  const cut = async () => {
    await lab.partition("on");
    const peers = await Promise.all(profiles.map((profile) => profile.ssh()));
    assert.ok(peers.every((connections) => connections.length > 0), "both Lunar SSH processes are present");
    await lab.disconnect();
    for (const { pid } of peers.flat()) {
      try { process.kill(pid, "SIGKILL"); } catch (err) { if (err.code !== "ESRCH") throw err; }
    }
    for (const { profile, card } of [first, other]) {
      await until("Lunar to observe the SSH disconnect", async () => (await profile.latest(card)).disconnected);
    }
    await first.check("unavailable");
    await other.check("unset");
    await sameProcesses();
    step("with SSH cut, the original pane lost access and the agents and supervisors stayed alive");
    return new Set(peers.flat().map(({ pid }) => pid));
  };
  const reconnect = async (oldPeers) => {
    await lab.partition("off");
    for (const { profile, card } of [first, other]) {
      await until("Lunar to reconnect", async () => !(await profile.latest(card)).disconnected, 90);
      const current = await profile.ssh();
      assert.ok(current.some(({ pid }) => !oldPeers.has(pid)), "Lunar opened a fresh SSH process");
    }
    await sameProcesses();
  };

  await reconnect(await cut());
  await first.check("match");
  await other.check("unset");
  const fresh = await startPane(one, target, "after-reconnect");
  await fresh.check("match");
  await sameProcesses();
  step("fresh SSH restored access to the same pane and to a new launch on the same supervisor");

  const oldPeers = await cut();
  await fresh.check("unavailable");
  configureClient(false);
  await reconnect(oldPeers);
  assert.equal(await sshCheck(lab.alias), "unset", "the same alias now opens without forwarding");
  await first.check("unavailable");
  await fresh.check("unavailable");
  await other.check("unset");
  const plain = await startPane(one, target, "without-forwarding");
  await plain.check("unset");
  await sameProcesses();
  const localKeys = (await run("/usr/bin/ssh-add", ["-L"], { env: agentEnv, seconds: 5 })).trim().split("\n");
  assert.ok(localKeys.length === 1 && keyFields(localKeys[0]) === identity, "the local agent still has its sole identity");
  step("reconnecting without forwarding leaves both existing panes without access and the new pane without a socket");
}

let caught;
let deadline;
const interrupted = new Promise((_, reject) => {
  deadline = setTimeout(() => reject(new Error("forwarding journey deadline exceeded")), 20 * 60_000);
  for (const [signal, code] of [["SIGINT", 130], ["SIGTERM", 143]]) {
    process.on(signal, () => {
      caught ??= code;
      reject(new Error(signal));
    });
  }
});

try {
  await Promise.race([conversation(), interrupted]);
} catch (err) {
  console.error(`not ok - ${err.stack}`);
  process.exitCode = 1;
} finally {
  clearTimeout(deadline);
  const idFile = path.join(lab.dir, ".lunar-ssh-lab");
  const id = fs.existsSync(idFile) ? fs.readFileSync(idFile, "utf8").trim() : "";
  const cleanup = await Promise.allSettled([
    (async () => {
      await settle();
      await Promise.all(profiles.map((profile) => profile.stop()));
      await lab.down();
      if (id) {
        const left = await run("docker", ["ps", "-aq", "--filter", `label=lunar.ssh-lab=${id}`], { cleanup: true });
        assert.equal(left.trim(), "", "a journey container survived cleanup");
      }
    })(),
    (async () => {
      if (!agent) return;
      const hard = setTimeout(() => agent.kill("SIGKILL"), 2000);
      agent.kill("SIGTERM");
      await agentClosed;
      clearTimeout(hard);
    })(),
  ]);
  if (cleanup.every(({ status }) => status === "fulfilled")) {
    fs.rmSync(base, { recursive: true, force: true });
    step("removed the disposable SSH agent, profiles and container");
  } else {
    for (const { reason } of cleanup) if (reason) console.error(reason);
    console.error(`# work directory retained for cleanup: ${base}`);
    process.exitCode = 1;
  }
}
process.exit(caught ?? process.exitCode);

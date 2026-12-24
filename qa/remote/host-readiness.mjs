// Explicit, account-free preflight for the production SSH route.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { Desktop, unsupported } from "../desktop/harness.mjs";
import { desktopInvocation } from "../desktop/mode.mjs";
import { Lunar, repo, run, until } from "./harness.mjs";
import { claudeVersions, exerciseInstalled, pins, stageInstalled } from "./installed-journey.mjs";

const { mode, option } = desktopInvocation(["--mac", "--installed"], { browserOnly: true });
const installed = option === "--installed";
const mac = Boolean(option);
const obstacle = mac && unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}
const destination = process.env.LUNAR_QA_SSH_TARGET;
if (!/^(?:[\w.-]+@)?[\w.][\w.:-]*$/.test(destination ?? "")) {
  console.error("Set LUNAR_QA_SSH_TARGET to an explicitly authorized, trusted destination.");
  process.exit(2);
}
if (installed && !claudeVersions.includes(pins.claude)) {
  console.error("Set LUNAR_QA_CLAUDE_VERSION to " + claudeVersions.join(" or ") + ".");
  process.exit(2);
}
const ssh = "/usr/bin/ssh";
const config = installed && process.env.LUNAR_QA_SSH_CONFIG;
const options = [...(config ? ["-F", config] : []), "-T", "-a", "-x", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oUpdateHostKeys=no",
  "-oControlMaster=no", "-oControlPath=none", "-oClearAllForwardings=yes", "-oConnectTimeout=8"];
const sshArgs = [...options, "--", destination];
const shell = (s) => "'" + s.replaceAll("'", "'\\''") + "'";
const remote = (command, input, seconds = 45) => run(ssh, [...sshArgs, "/bin/sh -c " + shell(command)], { input, seconds });
const shimOptions = options.map(shell).join(" ");
const local = mkdtempSync("/tmp/lunar-host-");
const systemd = "systemd-run --user --quiet --wait --pipe --collect --expand-environment=no";
const guard = "-p RestrictAddressFamilies=AF_UNIX -p ExitType=cgroup -p RuntimeMaxSec=15min";
const stop = new Error("interrupted");
const runtimes = ["claude", "codex", "opencode"];
const states = ["missing", "outdated", "timeout", "unknown", "signed_out", "unsupported", "ready"];
const reasons = ["interpreter_missing", "version", "auth", "environment", "not_served", "feature"];
const sshBlockers = ["Host key verification failed", "REMOTE HOST IDENTIFICATION HAS CHANGED",
  "Permission denied", "Connection refused", "Connection timed out", "Operation timed out",
  "No route to host", "Could not resolve hostname", "Connection closed"];
let root, control, controlClosed, controlOutput = "", client, desktop, interrupted = false;
let phase = "fresh SSH";
let dispatch;
const leases = [];
function openLease(command) {
  const child = spawn(ssh, [...sshArgs, "exec " + command], { stdio: ["pipe", "ignore", "ignore"] });
  child.stdin.on("error", () => {});
  leases.push({ child, closed: new Promise((resolve) => child.once("close", resolve)) });
  return child;
}
for (const signal of ["SIGINT", "SIGTERM"]) process.once(signal, () => { interrupted = true; });
function step(name = phase) {
  if (interrupted) throw stop;
  phase = name;
}
const unitPrefix = () => "lunar-qa-" + root.slice(-8) + "-";

function reportStatus({ id, state, version, floor, reason }) {
  assert.ok(states.includes(state));
  const safeVersion = (value) => /^\d+(?:\.\d+){0,2}[a-z]?(?:-[a-z0-9.-]+)?$/i.test(value ?? "") ? value : "unavailable";
  console.log(`${id} ${state} version=${safeVersion(version)} floor=${safeVersion(floor)} reason=${reasons.includes(reason) ? reason : "none"}`);
}

async function checkTarget(label, call, directory) {
  step(label + " SSH target setup");
  let setup = await call("POST", "/api/ssh/setups", { destination: "qa-target", directory });
  const permissions = [];
  await until("setup", async () => {
    const route = "/api/ssh/setups/" + setup.id;
    setup = await call("GET", route);
    if (setup.state === "confirm") {
      const { token, relay, board } = setup.confirm;
      if (relay) permissions.push(relay.reason);
      if (board) permissions.push("board");
      await call("POST", route + "/confirm", { token, relay: Boolean(relay), board });
      return false;
    }
    return !["testing", "connecting"].includes(setup.state);
  }, 90);
  if (setup.state !== "done") {
    const code = setup.problem?.code;
    phase += /^[a-z_]+$/.test(code ?? "") ? " (" + code + ")" : "";
    const detail = setup.problem?.detail ?? "";
    const known = ["it took too long", "the machine gave no answer", "Operation not permitted",
      "Permission denied", "Broken pipe", "unexpected end of file", "the machine answered", "status 97",
      "failed to read", "SSH exited", "No such file or directory", "input/output error",
      "Resource temporarily unavailable", "write", "lock", "mkdir", "digest", "gzip", "exit status"];
    const reason = known.find((text) => detail.includes(text));
    if (reason) phase += " " + reason;
  }
  assert.equal(setup.state, "done");
  assert.equal(setup.target.path, directory);
  assert.deepEqual(permissions, ["first_install", "board"]);

  step(label + " remote readiness");
  const machine = "/api/ssh/machines/" + setup.target.machine;
  // Allow the relay's full 90-second readiness budget plus transport time.
  const { found } = await call("POST", machine + "/runtimes/check", undefined, { timeoutMs: 110_000 });
  assert.deepEqual(found.tools.map(({ id }) => id).sort(), ["ps", "tmux"]);
  assert.deepEqual(found.runtimes.map(({ id }) => id).sort(), runtimes);
  console.log(label + " isolated readiness:");
  for (const status of [...found.tools, ...found.runtimes]) reportStatus(status);
  assert.equal(found.tools.find(({ id }) => id === "tmux").state, "ready");
  console.log(label + " onboarded a path with spaces and detected real Linux tmux.");
  return { target: setup.target, runtimes: found.runtimes };
}

function sshEnv() {
  return { QA_DESTINATION: destination, ...(process.env.SSH_AUTH_SOCK ? { SSH_AUTH_SOCK: process.env.SSH_AUTH_SOCK } : {}) };
}

function writeSSH(file, profile) {
  writeFileSync(file, `#!/bin/sh
set -eu
for argument do
  if [ "$argument" = -G ]; then
    # The app sees a synthetic alias and user. System SSH still resolves and
    # verifies the operator's original destination on each connection.
    conf=$(${ssh} ${shimOptions} -G -- "$QA_DESTINATION")
    /usr/bin/printf '%s\\n' "$conf" | /usr/bin/awk '
      $1 == "hostname" { print "hostname qa-target"; next }
      $1 == "user" { print "user qa"; next }
      $1 == "hostkeyalias" { next }
      { print }
    '
    exit
  fi
done
while [ "$#" -gt 0 ] && [ "$1" != -- ]; do shift; done
[ "$#" -eq 3 ] && [ "$2" = qa-target ] || exit 2
escaped=$(/usr/bin/printf %s "$3" | /usr/bin/sed "s/'/'\\\\\\\\''/g")
exec ${ssh} ${shimOptions} -- "$QA_DESTINATION" "${root}/dispatch ${profile} '$escaped'"
`, { mode: 0o700 });
}

try {
  assert.equal(await remote("printf OK"), "OK");
  control = spawn(ssh, [...sshArgs, "printf CONTROL; cat >/dev/null"], { stdio: ["pipe", "pipe", "ignore"] });
  controlClosed = new Promise((resolve) => control.once("close", resolve));
  control.stdin.on("error", () => {});
  control.stdout.on("data", (chunk) => { controlOutput += chunk; });
  await until("control", () => controlOutput === "CONTROL", 12);
  assert.equal(await remote("printf OK"), "OK");
  console.log("Fresh and independent control SSH connections verified.");

  if (!installed) {
    step("socket guard");
    const probe = `import errno, socket
with socket.socket(socket.AF_UNIX): pass
for family in (socket.AF_INET, socket.AF_INET6):
    for kind in (socket.SOCK_STREAM, socket.SOCK_DGRAM):
        try: socket.socket(family, kind).close()
        except OSError as e:
            assert e.errno in (errno.EPERM, errno.EAFNOSUPPORT)
        else: raise AssertionError("IP socket unexpectedly allowed")
print("guarded")
`;
    assert.equal((await remote(`${systemd} ${guard} /usr/bin/python3 -`, probe)).trim(), "guarded");
    const host = (await remote("uname -sm; tmux -V")).trim();
    assert.match(host, /^Linux (x86_64|aarch64)\ntmux [\w.]+$/);
    console.log(host);
    console.log("Guard blocked IPv4 and IPv6 TCP and UDP socket creation.");

    step("host runtime inventory");
    // Mirror the install locations in internal/readiness/path.go. This inventory
    // checks executable files without running them or exposing their paths.
    const inventory = (await remote(`for runtime in ${runtimes.join(" ")}; do
    resolved=$(command -v "$runtime" || true)
    present=absent
    for path in "$resolved" "$HOME"/.local/bin/"$runtime" "$HOME"/bin/"$runtime" \\
      "$HOME"/.opencode/bin/"$runtime" "$HOME"/.bun/bin/"$runtime" "$HOME"/.npm-global/bin/"$runtime" \\
      "$HOME"/.local/share/pnpm/"$runtime" "$HOME"/.volta/bin/"$runtime" \\
      "$HOME"/.local/share/mise/shims/"$runtime" "$HOME"/.asdf/shims/"$runtime" \\
      "$HOME"/.nvm/versions/node/*/bin/"$runtime" /home/linuxbrew/.linuxbrew/bin/"$runtime" \\
      /usr/local/sbin/"$runtime" /usr/local/bin/"$runtime" /usr/sbin/"$runtime" /usr/bin/"$runtime" \\
      /sbin/"$runtime" /bin/"$runtime" /snap/bin/"$runtime"; do
      case "$path" in
        /*) if [ -f "$path" ] && [ -x "$path" ]; then present=present; break; fi;;
      esac
    done
    printf '%s %s\\n' "$runtime" "$present"
  done`)).trim().split("\n");
    assert.equal(inventory.length, runtimes.length);
    for (const [index, line] of inventory.entries()) {
      assert.ok(["present", "absent"].some((state) => line === `${runtimes[index]} ${state}`));
      console.log(`Host inventory: ${line}`);
    }
  }

  step("private workspace");
  const path = (await remote("umask 077; mktemp -d /tmp/lunar-host.XXXXXXXX")).trim();
  assert.match(path, /^\/tmp\/lunar-host\.[A-Za-z0-9]{8}$/);
  root = path;
  const directory = root + "/repo with spaces";
  if (installed) {
    dispatch = await stageInstalled({ root, remote, shell, step, openLease });
  } else {
    await remote(`set -eu; umask 077
    mkdir -p ${root}/browser/.local/bin ${root}/mac/.local/bin ${root}/units ${shell(directory)}
    for profile in browser mac; do
      for runtime in claude codex opencode; do
        if [ -x "$HOME/.local/bin/$runtime" ]; then
          ln -s -- "$HOME/.local/bin/$runtime" "${root}/$profile/.local/bin/$runtime"
        fi
      done
    done
    env -i HOME=${root}/browser PATH=/usr/bin:/bin GIT_CONFIG_NOSYSTEM=1 git init -q ${shell(directory)}
    cat > ${root}/dispatch
    chmod 700 ${root}/dispatch`, `#!/bin/sh
set -eu
case "$1" in browser|mac) home=${root}/$1;; *) exit 2;; esac
shift
marker=$(mktemp "${root}/units/XXXXXXXX")
unit=${unitPrefix()}"\${marker##*/}".service
exec ${systemd} ${guard} --unit="$unit" --working-directory="$home" \\
  /usr/bin/env -i HOME="$home" TMPDIR=${root} PATH=/usr/bin:/bin LANG=C.UTF-8 /bin/sh -c "$1"
`);
  }

  step("production CLI and relay build");
  if (installed) {
    const revision = (await run("git", ["rev-parse", "HEAD"])).trim();
    assert.match(revision, /^[a-f0-9]{40}$/);
    console.log(`Source revision ${revision}. Expected Linux runtimes: ${runtimes.map((id) => id + " " + pins[id]).join(", ")}.`);
  }
  const binary = join(local, "lunar");
  await run("go", ["build", "-o", binary, "./cmd/lunar"], { seconds: 300 });
  const assets = (await run(join(repo, "tools/relay.sh"), ["--dir", join(local, "relay")], { seconds: 300 })).trim();
  const dir = join(local, "client");
  client = new Lunar({ name: "browser CLI", binary, relays: assets, dir, production: true });
  // Lunar's system SSH calls use one complete remote command after the target.
  // The shim moves only that command into the test's home and sandbox.
  writeSSH(join(dir, "bin", "ssh"), "browser");
  Object.assign(client.env, sshEnv());
  step("scoped SSH command preflight");
  assert.equal((await run(join(dir, "bin", "ssh"), ["--", "qa-target", "/bin/sh -c 'printf QA_OK'"], {
    env: client.env,
  })).trim(), "QA_OK");
  await client.start();

  const browserLabel = "Production browser CLI";
  const macLabel = "Packaged Mac WKWebView";
  const work = (profile) => installed ? root + "/" + profile + "/repo with spaces" : directory;
  const browserTarget = await checkTarget(browserLabel, client.ok.bind(client), work("browser"));
  if (mac) {
    step("packaged Mac build and launch");
    desktop = new Desktop({ mode });
    writeSSH(join(desktop.tools, "ssh"), "mac");
    await desktop.build();
    const app = await desktop.launch({ env: sshEnv() });
    await app.wait("profile ready", () => document.documentElement.dataset.profileReady === "true", null, 30000);
    const call = async (method, route, body, { timeoutMs } = {}) => {
      const { token } = (await app.request("GET", "/api/session")).body;
      return app.request(method, route, { body, timeoutMs, headers: { "X-Lunar-Session": token, "Content-Type": "application/json" } });
    };
    const request = async (...args) => {
      const reply = await call(...args);
      assert.ok(reply.status < 300);
      return reply.body;
    };
    const macTarget = await checkTarget(macLabel, request, work("mac"));
    step("local board isolation");
    const { id } = await request("POST", "/api/cards", { project: "", prompt: "Synthetic Mac card" });
    assert.equal((await client.call("GET", "/api/cards/" + id)).status, 404);
    const other = await client.card("Synthetic browser card");
    const reply = await app.request("GET", "/api/cards/" + other);
    assert.equal(reply.status, 404);
    console.log("Both local boards refused the other board's synthetic card.");
    if (installed) {
      const profiles = [
        ["browser", browserLabel, browserTarget, client.call.bind(client)],
        ["mac", macLabel, macTarget, call],
      ];
      // Wait for both clients to stop before releasing their shared resources.
      const outcomes = await Promise.allSettled(profiles.map(async ([profile, label, result, invoke]) => {
        const ready = result.runtimes.every(({ id, state, version }) => state === "ready" && version === pins[id]);
        if (!ready) {
          console.error(label + ": installed turns withheld because isolated readiness or a version pin failed.");
          return false;
        }
        return exerciseInstalled({ profile, label, call: invoke, target: result.target, dispatch, step });
      }));
      step();
      for (const outcome of outcomes) {
        if (outcome.status === "rejected") throw outcome.reason;
        if (!outcome.value) process.exitCode = 1;
      }
    }
  }

  if (!installed) {
    step("private tmux socket");
    const socket = root + "/qa.sock";
    await remote(`env -i HOME=${root}/browser PATH=/usr/bin:/bin TERM=xterm ` +
      `tmux -f /dev/null -S ${socket} new-session -d -s qa -c ${shell(directory)} 'sleep 120'`);
    assert.equal((await remote(`tmux -S ${socket} list-panes -a -F '#{pane_current_path}'`)).trim(), directory);
    await remote(`tmux -S ${socket} kill-server`);
    await until("private tmux server exit", async () => await remote(
      `if ! tmux -S ${socket} list-sessions >/dev/null 2>&1; then printf stopped; fi`), 10);
    console.log("Real tmux opened and closed an owned pane in the synthetic repository.");
  }
} catch (error) {
  const stderr = error.message.split("\n").slice(1).join("\n");
  const blocker = sshBlockers.find((message) => stderr.includes(message));
  console.error(`SSH QA failed during ${phase}${blocker ? " (" + blocker + ")" : ""}.`);
  if (error !== stop) process.exitCode = 1;
} finally {
  await desktop?.close((name, passed) => {
    if (!passed) {
      console.error("Local desktop cleanup failed.");
      process.exitCode = 1;
    }
  });
  await client?.stop().catch(() => {
    console.error("Local browser CLI cleanup failed.");
    process.exitCode = 1;
  });
  try {
    for (const { child } of leases) child.stdin.end();
    for (const { child, closed } of leases) {
      const timer = setTimeout(() => child.kill("SIGTERM"), 12_000);
      await closed;
      clearTimeout(timer);
    }
    if (root) {
      if (installed) {
        await remote(`set -eu
          test ! -e ${root}/browser/lease
          test ! -e ${root}/mac/lease
          rm -rf -- ${root}
          test ! -e ${root}`);
      } else await remote(`set -eu
        socket=${root}/qa.sock
        if tmux -S "$socket" list-sessions >/dev/null 2>&1; then
          tmux -S "$socket" kill-server
        fi
        for marker in ${root}/units/*; do
          [ -f "$marker" ] || continue
          unit=${unitPrefix()}"\${marker##*/}".service
          state=$(systemctl --user show "$unit" -p LoadState --value)
          [ "$state" = not-found ] || systemctl --user stop "$unit"
          state=$(systemctl --user show "$unit" -p ActiveState --value)
          case "$state" in inactive|failed) ;; *) exit 1;; esac
        done
        rm -rf -- ${root}
        test ! -e ${root}`);
      console.log("Owned remote processes stopped and private tree removed.");
    }
  } catch {
    console.error("Remote cleanup failed.");
    process.exitCode = 1;
  }
  try {
    if (control) {
      assert.equal(control.exitCode, null);
      assert.equal(control.signalCode, null);
    }
    assert.equal(await remote("printf OK"), "OK");
    console.log("Final fresh SSH verified.");
  } catch {
    console.error("Final SSH or independent control check failed.");
    process.exitCode = 1;
  } finally {
    control?.stdin.end();
    await controlClosed;
    rmSync(local, { recursive: true, force: true });
    if (interrupted && !process.exitCode) process.exitCode = 130;
  }
}

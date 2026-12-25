// Shared by the onboarding and installed-CLI checks.
import { execFile, execFileSync, spawn } from "node:child_process";
import { createHash } from "node:crypto";
import { existsSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { homedir, tmpdir, userInfo } from "node:os";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
export const binary = join(root, "bin", "lunar");

// Playwright's page.unroute() and context.unroute() do not wait for a handler
// that is still running: they let its request continue. When that handler then
// calls route.continue(), fulfill() or abort(), Playwright throws "Route is
// already handled!", which nothing awaits. That is no failure of the page or the
// check. Playwright gives the error no class or code, so its text has to do; any
// other rejection still ends the script.
process.on("unhandledRejection", (error) => {
  if (!String(error?.message).includes("Route is already handled")) throw error;
});

export function reporter() {
  let passed = 0;
  const failures = [];
  return {
    check(name, ok, detail = "") {
      if (ok) { passed++; console.log(`  ok   ${name}`); }
      else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
    },
    finish() {
      console.log(`\n${passed} checks passed, ${failures.length} failed`);
      if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exitCode = 1; }
    },
  };
}

// Whether a script was given --quick, to run only its opening journey. Anything
// else is refused, so that a misspelled flag is not taken for a full run.
export function quickMode(args = process.argv.slice(2)) {
  const unknown = args.filter((arg) => arg !== "--quick");
  if (unknown.length) throw new Error(`unknown argument ${unknown.join(" ")}; only --quick is accepted`);
  return args.length > 0;
}

export function findChrome() {
  const candidates = [process.env.CHROME_PATH];
  for (const base of [join(homedir(), "Library/Caches/ms-playwright"), join(homedir(), ".cache/ms-playwright")]) {
    if (!existsSync(base)) continue;
    for (const dir of readdirSync(base).filter((d) => /^chromium-\d+$/.test(d)).sort().reverse()) {
      for (const sub of ["chrome-mac-arm64/Chromium.app/Contents/MacOS/Chromium", "chrome-mac/Chromium.app/Contents/MacOS/Chromium", "chrome-linux/chrome"]) candidates.push(join(base, dir, sub));
    }
  }
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome");
  const found = candidates.find((p) => p && existsSync(p));
  if (!found) throw new Error("no Chromium found; set CHROME_PATH");
  return found;
}

// Starts bin/lunar with exactly `env`: nothing is inherited from this process.
export async function startLunar(data, env, addr = "127.0.0.1:0", executable = binary) {
  if (!existsSync(executable)) throw new Error(`${executable} missing; run tools/build.sh`);
  const child = spawn(executable, ["-addr", addr, "-data", data], { env, stdio: ["ignore", "pipe", "pipe"] });
  let log = "";
  let out = "";
  child.stderr.on("data", (d) => { log += d; });
  const gone = new Promise((done) => child.once("exit", done));
  const url = await new Promise((ok, fail) => {
    const timer = setTimeout(() => { child.kill("SIGKILL"); fail(new Error("lunar did not start")); }, 15000);
    child.stdout.on("data", (d) => {
      out += d;
      const m = out.match(/Lunar Overview (http:\/\/127\.0\.0\.1:\d+)/);
      if (m) { clearTimeout(timer); ok(m[1]); }
    });
    child.once("exit", (code) => { clearTimeout(timer); fail(new Error(`lunar exited ${code}: ${log}`)); });
  });
  const stop = async () => {
    if (child.exitCode !== null || child.signalCode !== null) return;
    child.kill("SIGINT");
    const force = setTimeout(() => child.kill("SIGKILL"), 8000);
    await gone;
    clearTimeout(force);
  };
  const crash = async () => { child.kill("SIGKILL"); await gone; };
  return { url, stop, crash, output: () => out + log };
}

// Processes still running whose command line or environment names `marker`.
export function processesNaming(marker) {
  return execFileSync("ps", ["-axeww", "-o", "pid=,command="], { encoding: "utf8", maxBuffer: 64 << 20 })
    .split("\n").filter((line) => line.includes(marker) && !line.includes("ps -axeww"))
    .map((line) => Number.parseInt(line, 10)).filter((pid) => pid !== process.pid);
}

// The tmux socket of the Lunar whose data root is `data`, in the default socket
// directory, as internal/runs names it. Only that data root's runs use it.
export function tmuxSocket(data) {
  return `/tmp/lunar-${userInfo().uid}/${createHash("sha256").update(resolve(data)).digest("hex").slice(0, 16)}`;
}

// Each smoke script builds its own tmuxstop (qa/smoke/tmuxstop) the first time
// it stops a server, into a directory removed when the script exits.
let tmuxstop = null;
function tmuxStopper() {
  if (tmuxstop) return tmuxstop;
  const dir = mkdtempSync(join(tmpdir(), "lunar-tmuxstop-"));
  process.on("exit", () => rmSync(dir, { recursive: true, force: true }));
  const out = join(dir, "tmuxstop");
  execFileSync("go", ["build", "-o", out, "./qa/smoke/tmuxstop"], {
    cwd: root, timeout: 180000, killSignal: "SIGKILL", stdio: ["ignore", "pipe", "pipe"],
  });
  return (tmuxstop = out);
}

// Stops the tmux server of the data root `data`, which outlives Lunar and keeps
// any pane its runs left, and waits until no process of it is running. A
// process is its if it was started with -S at exactly that socket, whatever
// its panes run or its other options say: tmuxstop reads each candidate's
// arguments whole from the kernel, as ps, joining them with spaces, cannot
// tell them apart. Nothing outside that one socket is touched: the directory
// is shared. tmuxstop never connects to the socket, as kill-server would, since
// its path can lead to another server: through a hard link, or another
// spelling of its name on a case-insensitive volume. SIGTERM, then SIGKILL,
// which ends even a suspended server, all within tmuxstop's bound of 15 s;
// tmuxstop itself is killed if it outlasts that. Throws, saying why, if a
// server was not seen to end, and then keeps the socket. A socket file left by
// a killed server is removed only if the directory holds it under exactly its
// name, so that another spelling, which names another server's socket, is not.
export async function stopTmux(data, { failOnForced = false } = {}) {
  const socket = tmuxSocket(data);
  const forced = await new Promise((ok, fail) => {
    execFile(tmuxStopper(), [socket], { encoding: "utf8", timeout: 20000, killSignal: "SIGKILL" }, (error, stdout, stderr) => {
      if (!error || error.code === 3) ok(error?.code === 3);
      else fail(new Error(`stop tmux server of ${socket}: ${stderr.trim() || error.message}`));
    });
  });
  try {
    const entry = readdirSync(dirname(socket), { withFileTypes: true }).find((e) => e.name === basename(socket));
    if (entry?.isSocket()) rmSync(socket, { force: true });
  } catch { /* gone */ }
  if (forced && failOnForced) throw new Error(`tmux server of ${socket} had to be killed`);
}

// The bound of one teardown step that gives none.
const stepTimeout = 15000;

// Runs each teardown step in turn, [name, fn, ms], however the ones before it
// end: a step that throws, rejects or is still pending after ms (15 s if none
// is given) is a failed check, and the next still runs. A step that bounds
// itself, as stopTmux does, gives null.
export async function settle(check, steps) {
  for (const [name, step, ms = stepTimeout] of steps) {
    let timer;
    const late = ms === null ? new Promise(() => {}) : new Promise((_, fail) => {
      timer = setTimeout(() => fail(new Error(`did not finish within ${ms} ms; going on without it`)), ms);
    });
    try { await Promise.race([(async () => step())(), late]); } catch (error) { check(name, false, error?.stack ?? String(error)); }
    finally { clearTimeout(timer); }
  }
}

export async function until(test, ms = 10000) {
  const end = Date.now() + ms;
  while (!(await test())) {
    if (Date.now() > end) return false;
    await new Promise((r) => setTimeout(r, 100));
  }
  return true;
}

// Chooses the option of `value` in one of the launcher's menus, by its button.
export async function chooseOption(launcher, button, value) {
  await launcher.locator(button).click();
  await launcher.locator(`${button}-menu [role=option][data-value="${value}"]`).click();
}

// An agent's journey through the packaged Mac app: found tools, a hidden
// window, Quit and reopen. See README.md.
//   node qa/desktop/agent.mjs --interactive [--fail=hidden|interrupt]
import { execFile, execFileSync } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, readFileSync, symlinkSync } from "node:fs";
import { join } from "node:path";
import { promisify } from "node:util";
import { reporter, startLunar, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, checkout, commandOf, Desktop, inAgent, listeners, unsupported } from "./harness.mjs";
import { buildSeed, checkBoardSockets, seedFolder, startFixtureAgent } from "./failure-fixture.mjs";
import { desktopInvocation, requireInteractive } from "./mode.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
// Long enough for macOS to have slowed an app that let it.
const hiddenFor = 35000;
const { mode, option } = desktopInvocation(["--fail=hidden", "--fail=interrupt"]);
const fail = option?.slice("--fail=".length);
const obstacle = unsupported() || (!fail && !existsSync("/usr/bin/sandbox-exec") ? "needs /usr/bin/sandbox-exec" : "");
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const evidence = (text) => console.log(`       ${text}`);
const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));
const prompt = "Start on the notes\nand say ünïcode ✓";
const followUp = "First follow-up, queued while busy — é 漢";
const second = "Second follow-up, queued before Quit";
const draft = "typed, not sent";
const runtimes = ["claude", "codex", "opencode"];

// Where Lunar looks on its own for tools that PATH lacks. The sandbox hides
// what is installed there, without which nothing could be seen as missing.
const hidden = ["/opt/homebrew/bin", "/usr/local/bin"].flatMap((dir) => ["tmux", ...runtimes].map((tool) => `${dir}/${tool}`));
const sandbox = `(version 1)(allow default)(deny file-read* ${hidden.map((path) => `(literal "${path}")`).join(" ")})
  (allow process-exec (literal "/bin/ps") (with no-sandbox))`;

// A home whose ~/.local/bin holds the named fakes, and nothing else does.
function makeHome(desktop, dir, names) {
  const bin = join(dir, ".local", "bin");
  mkdirSync(bin, { recursive: true, mode: 0o700 });
  for (const name of names) install(desktop, bin, name);
  return bin;
}
function install(desktop, bin, name) {
  const to = join(bin, name);
  if (name === "tmux") symlinkSync(execFileSync("/usr/bin/which", ["tmux"], { encoding: "utf8" }).trim(), to);
  else { copyFileSync(join(desktop.tools, name), to); chmodSync(to, 0o755); }
}

async function ready(app) {
  await app.wait("the board", () => Boolean(document.querySelector('section.lane[aria-label="Unassigned"]')), null, 30000);
  await app.evaluate(() => {
    const errors = window.qaErrors = [];
    window.addEventListener("error", (event) => errors.push(String(event.message)));
    window.addEventListener("unhandledrejection", (event) => errors.push(String(event.reason)));
  });
}
const noPageErrors = async (app) => {
  const errors = await app.evaluate(() => window.qaErrors);
  check("no page errors", errors.length === 0, errors.join("; "));
};

const description = "An agent journey";

async function newCard(app) {
  const created = await app.request("POST", "/api/cards", { body: { prompt: description } });
  if (created.status !== 201 || !created.body?.id) throw new Error(`seeding the card returned ${created.status}`);
  return created.body.id;
}

const session = async (app) => ({ "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token });
const readRun = async (app, card) => (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body;
const permission = async (app) => (await app.request("GET", "/api/settings")).body.permissionMode;
const detected = async (app) => (await app.request("GET", "/api/runtimes")).body.runtimes;

// Without tools: what Lunar says, and that it starts nothing.
async function missing(desktop, seed) {
  step("Missing runtimes and tmux (direct start in a sandbox, not LaunchServices)");
  const home = join(desktop.work, "bare home");
  const data = join(desktop.work, "bare data");
  mkdirSync(data, { mode: 0o700 });
  const bin = makeHome(desktop, home, ["osascript"]);
  seedFolder(seed, data, desktop.folder);
  // This direct start is the only sandboxed process.
  const app = await desktop.launch({ sandbox, env: { HOME: home, LUNAR_DESKTOP_ROOT: data, LUNAR_TOOL_PATH: undefined } });
  await ready(app);
  const none = await detected(app);
  check("no runtime is found", none.length === 3 && none.every((row) => row.install.state === "missing"), desktop.sanitized(JSON.stringify(none.map((row) => row.install))));
  await app.wait("Settings to open", () => document.querySelectorAll("dialog.settings[open] .runtime-row").length === 3);
  const rows = await app.evaluate(() => [...document.querySelectorAll("dialog.settings .runtime-row")].map((node) => node.textContent));
  check("Settings shows each as not installed", rows.every((text) => text.includes("Not installed")), rows.join(" | "));
  const card = await newCard(app);
  const openLauncher = async () => {
    await app.click(`.card-open[data-id="${card}"]`);
    await app.click("dialog.card-detail .card-action button.primary");
    await app.wait("the seeded folder", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, desktop.folder);
  };
  await app.evaluate(() => document.querySelector("dialog.settings").close());
  await openLauncher();
  await app.wait("missing-runtime guidance", () => document.querySelector(".launch-hint")?.textContent.startsWith("No runtime is ready."));
  check("the sandboxed launcher cannot start without a runtime", await app.evaluate(() => document.querySelector("dialog.launcher .launch-send").disabled));

  // Let the launcher discover the newly installed fakes in the same sandbox.
  // The registered folder is already on disk, so this never opens a sheet.
  for (const name of runtimes) install(desktop, bin, name);
  await app.evaluate(() => { window.qaOld = true; location.reload(); });
  await app.wait("a new page", () => !window.qaOld);
  await openLauncher();
  await app.wait("the ready runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude");
  await app.fill("#launch-prompt", prompt);
  await app.click("dialog.launcher .launch-send", 30000);
  await app.wait("the missing-tmux guidance", () => document.querySelector("dialog.launcher")?.textContent.includes("Lunar runs agents in tmux"), null, 30000);
  check("missing tmux leaves no run and keeps the prompt", (await readRun(app, card)) === null &&
    (await app.evaluate(() => document.querySelector("#launch-prompt").value)) === prompt);
  await app.quit();
}

async function journey(desktop) {
  step("Build");
  await desktop.build();
  const seed = buildSeed(desktop);
  const folderId = seedFolder(seed, desktop.data, desktop.folder);
  if (fail) return failureProbe(desktop, seed, folderId);
  await missing(desktop, seed);

  step("Launch as from Finder (LaunchServices, simulated PATH and HOME)");
  const bin = makeHome(desktop, desktop.home, [...runtimes, "osascript", "tmux"]);
  const env = { LUNAR_TOOL_PATH: undefined };
  let app = await desktop.launch({ env });
  await ready(app);
  const environment = await app.environment();
  check("the app gets no tool path of the run's", !environment.names.includes("LUNAR_TOOL_PATH"));
  check("it searches ~/.local/bin ahead of the shared and system directories", environment.path.split(":")[0] === bin, desktop.sanitized(environment.path));
  const found = await detected(app);
  check("the user's runtimes are the ones detected", found.length === 3 && found.every((row) => row.install.path === join(bin, row.id)), desktop.sanitized(JSON.stringify(found.map((row) => row.install))));
  check("the working folder is not in Git", !gitRepository(desktop.folder));

  step("Start the packaged executable in its agent role");
  const card = await newCard(app);
  const startedRun = await app.request("POST", `/api/cards/${card}/run`, {
    headers: await session(app),
    body: { key: "agent-journey", folderId, runtime: "claude", model: "claude-fixture-1", prompt },
  });
  if (startedRun.status !== 200 || !startedRun.body?.id) throw new Error(`starting the fixture agent returned ${startedRun.status}`);
  const run = startedRun.body;
  const record = join(desktop.data, "fixture-runs", `${run.id}.jsonl`);
  const turns = () => { try { return readFileSync(record, "utf8").trim().split("\n").map((line) => JSON.parse(line)); } catch { return []; } };
  const delivered = (...texts) => JSON.stringify(turns()) === JSON.stringify(texts);
  check("the agent gets the original prompt once and unchanged", await until(() => delivered(prompt), 20000), JSON.stringify(turns()));

  const socket = tmuxSocket(desktop.data);
  const { TMUX, TMUX_PANE, ...clean } = process.env;
  const tmux = (...rest) => execFileSync("tmux", ["-S", socket, ...rest], { env: clean, encoding: "utf8", timeout: 5000 }).trim();
  const pane = () => tmux("list-panes", "-a", "-F", "#{pid} #{session_id} #{pane_id} #{pane_pid} #{pane_dead}");
  const original = pane();
  const [, , , panePID] = original.split(" ");
  check("one live pane", original.split("\n").length === 1 && original.endsWith(" 0"), original);
  const started = tmux("list-panes", "-a", "-F", "#{pane_start_command}");
  check("its gate was given the tmux in ~/.local/bin", started.includes(join(bin, "tmux")), desktop.sanitized(started));
  check("it runs the app's own executable as the agent", commandOf(Number(panePID)) === desktop.binary && inAgent(Number(panePID)));
  const paneEnv = execFileSync("/bin/ps", ["-wwE", "-o", "command=", "-p", panePID], { encoding: "utf8" });
  check("with ~/.local/bin first on its PATH and the fake HOME", paneEnv.includes(` PATH=${bin}:`) && paneEnv.includes(` HOME=${desktop.home}`));
  const cwd = tmux("list-panes", "-a", "-F", "#{pane_current_path}");
  check("in the folder with spaces", cwd === desktop.folder, desktop.sanitized(cwd));
  evidence(`run ${run.id}; tmux server/session/pane/pid ${original}`);

  checkNoListener(app, "with an agent running");
  const report = (state) => execFileSync(seed, [desktop.data, "append", run.id], { input: JSON.stringify([["status", { state }]]), timeout: 30000 });
  const interaction = (from, headers) => from.request("GET", `/api/runs/${run.id}/interaction`, { headers });
  const firstSession = await session(app);
  if (!(await until(async () => (await interaction(app, firstSession)).body?.kickoff?.state === "delivered", 15000))) {
    throw new Error("the kickoff did not settle before queueing a follow-up");
  }
  const queue = async (from, text, id) => {
    const result = await from.request("PUT", `/api/runs/${run.id}/queue`, {
      headers: await session(from), body: { id, text },
    });
    if (result.status !== 200 || result.body?.queue?.state !== "queued" || result.body.queue.text !== text) {
      throw new Error(`the busy run did not queue the message (status ${result.status})`);
    }
  };
  const settled = async (from, id) => {
    const headers = await session(from);
    return until(async () => {
      const { body: view } = await interaction(from, headers);
      return view?.queue?.id === id && view.queue.state === "delivered";
    }, 15000);
  };
  report("working");
  await queue(app, followUp, "before-hide");
  check("a busy agent gets nothing yet", delivered(prompt));
  await windowLifecycle(desktop, app, { card, run, original, pane, delivered, turns, report });
  check("the first queue settles exactly once", await settled(app, "before-hide") && delivered(prompt, followUp), JSON.stringify(turns()));

  step("Other processes on the data root");
  const cli = join(desktop.work, "lunar-cli");
  execFileSync("go", ["build", "-tags", "fixture", "-o", cli, "./cmd/lunar"], { cwd: checkout, timeout: 240000 });
  const runCLI = promisify(execFile);
  const cliEnv = { PATH: `${bin}:/usr/bin:/bin`, HOME: desktop.home, TMPDIR: process.env.TMPDIR ?? "/tmp" };
  const refused = await runCLI(cli, ["-addr", "127.0.0.1:0", "-data", desktop.data], { env: cliEnv, timeout: 15000 }).then(() => null, (error) => error);
  check("the command line is refused the app's root", refused?.code === 1 && refused.stderr.includes("the Lunar app is using"), desktop.sanitized(refused ? `${refused.code} ${refused.stderr}` : "it ran"));
  const otherRoot = join(desktop.work, "other data");
  const server = await startLunar(otherRoot, cliEnv, "127.0.0.1:0", cli);
  try {
    const board = await (await fetch(`${server.url}/api/board`, { signal: AbortSignal.timeout(10000) })).json();
    check("and serves a root of its own beside the app", board.cardCount === 0);
  } finally { await server.stop(); }
  const otherApp = join(desktop.work, "other app data");
  mkdirSync(otherApp, { mode: 0o700 });
  // A separate root must admit a second LaunchServices app alongside the first.
  const beside = await desktop.launch({ env: { ...env, LUNAR_DESKTOP_ROOT: otherApp } });
  await ready(beside);
  check("a second app runs on a root of its own", beside.pid !== app.pid && alive(app.pid) && (await beside.request("GET", "/api/board")).body.cardCount === 0);
  await beside.quit();
  check("and leaves the first with its run", alive(app.pid) && pane() === original && delivered(prompt, followUp));

  step("Quit with the session live");
  report("working");
  await queue(app, second, "before-quit");
  const beforeBinding = await app.binding();
  const beforeSession = await session(app);
  const put = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "yolo" } });
  check("the pre-Quit setting is saved", put.status === 204 && (await permission(app)) === "yolo");
  await app.evaluate(() => localStorage.setItem("qa.kept", "yes"));
  await noPageErrors(app);
  const before = app.pid;
  await app.quit();
  check("Quit ends the app", !alive(before));
  check("and leaves no process of it but the agent", await until(() => appProcesses(desktop).length === 0, 10000), appProcesses(desktop).join());
  check("tmux keeps the pane and agent", pane() === original && alive(Number(panePID)), pane());
  report("idle");
  // Give the surviving pane several controller ticks to expose an unexpected sender.
  await sleep(5000);
  check("nothing delivers the queued message while the app is closed", delivered(prompt, followUp), JSON.stringify(turns()));

  step("Cold restart on the same root to adopt the surviving pane");
  app = await desktop.launch({ env });
  await ready(app);
  check("a new process", app.pid !== before);
  const keptCard = await app.request("GET", `/api/cards/${card}`);
  check("the card survives the cold restart", keptCard.status === 200 && keptCard.body.description === description);
  check("WebKit storage survives the cold restart", (await app.evaluate(() => localStorage.getItem("qa.kept"))) === "yes");
  const old = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "default" }, binding: beforeBinding });
  check("the pre-Quit binding cannot change the saved setting", old.status === 403 && old.body.error === "binding_invalid" &&
    (await app.binding()) !== beforeBinding && (await permission(app)) === "yolo");
  const renewed = await session(app);
  const oldSession = await app.request("GET", "/api/runs", { headers: beforeSession });
  check("the session token is renewed and the old one refused", renewed["X-Lunar-Session"] !== beforeSession["X-Lunar-Session"] &&
    oldSession.status === 403 && oldSession.body.error === "no_session");
  checkNoListener(app, "after a cold restart");
  check("the queued message is delivered once after restart", await settled(app, "before-quit") &&
    delivered(prompt, followUp, second), JSON.stringify(turns()));
  const again = await readRun(app, card);
  check("it reconciled the same live run", again.id === run.id && again.state !== "ended" && pane() === original, `${again.id} ${again.state} ${pane()}`);

  step("End the adopted session");
  const ended = await app.request("POST", `/api/runs/${run.id}/end`, { headers: renewed });
  check("ends the run", ended.status === 200 && ended.body.state === "ended");
  check("and its agent", await until(() => !alive(Number(panePID)), 10000));
  check("nothing more was delivered", delivered(prompt, followUp, second), JSON.stringify(turns()));
  evidence(`run ${run.id} ended; turns delivered ${turns().length}`);
  await noPageErrors(app);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
}

async function failureProbe(desktop, seed, folderId) {
  step("Queue a follow-up for a busy fixture agent and hide the window");
  const app = await desktop.launch();
  const agent = await startFixtureAgent(desktop, app, desktop.data, folderId, prompt);
  await agent.kickoff();
  execFileSync(seed, [desktop.data, "append", agent.id], {
    input: JSON.stringify([["status", { state: "working" }]]), timeout: 30000,
  });
  const working = async () => {
    const { status, body } = await app.request("GET", "/api/runs", { headers: agent.headers, timeoutMs: 3000 });
    if (status !== 200) throw new Error(`reading the live runs returned ${status}`);
    return body.runs.some((run) => run.id === agent.id && run.activity === "working");
  };
  if (!(await until(working, 10000))) throw new Error("the fixture agent did not become busy");
  const id = "busy-before-hide";
  const result = await app.request("PUT", `/api/runs/${agent.id}/queue`, {
    headers: agent.headers, body: { id, text: followUp },
  });
  if (result.status !== 200) throw new Error(`queueing the follow-up returned ${result.status}`);
  await front(desktop, app);
  await hide(app);
  const preconditions = async () => {
    const { queue } = await agent.interaction();
    const window = await app.window();
    return queue?.id === id && queue.state === "queued" && queue.text === followUp
      && await working() && agent.live() && agent.delivered() && window.window === 1 && window.visible === 0;
  };
  if (!(await preconditions())) throw new Error("the hidden window and busy queue were not established");
  if (fail === "interrupt") {
    injected = true;
    process.kill(process.pid, "SIGINT");
    return new Promise(() => {}); // The signal handler drives cleanup.
  }
  if (!(await until(() => agent.turns().length > 1, 15000)) && await preconditions()) {
    injected = true;
    throw new Error("waited 15000 ms for delivery while hidden");
  }
  throw new Error("the busy queue did not remain undelivered in the hidden window");
}

function checkNoListener(app, when) {
  const ports = listeners([app.pid]);
  check(`the app listens on no TCP port ${when}`, ports.length === 0, ports.join());
}

async function windowLifecycle(desktop, app, { card, run, original, pane, delivered, turns, report }) {
  requireInteractive(mode);
  step("Command-W, hidden delivery and reopen");
  await app.openConversation(card);
  await app.wait("the conversation composer", () => Boolean(document.querySelector(".composer textarea")));
  await app.fill(".composer textarea", draft);
  const route = await app.evaluate(() => location.hash);
  if (!route.startsWith(`#conversation=${card}`)) throw new Error("the conversation route did not name the card");
  await front(desktop, app);
  await hide(app);

  // Leave WebKit alone for the App Nap interval and the subsequent delivery.
  // The native window probe and the pane's receipt are the evidence here.
  await sleep(hiddenFor);
  check(`still hidden after ${hiddenFor / 1000} s`, (await app.window()).visible === 0);
  check("and still busy, so nothing was sent", delivered(prompt), JSON.stringify(turns()));
  const idleAt = Date.now();
  report("idle");
  if (!(await until(() => turns().length > 1, 15000))) throw new Error("waited 15000 ms for delivery while hidden");
  check("the queued message is delivered while hidden", (await app.window()).visible === 0 &&
    delivered(prompt, followUp), JSON.stringify(turns()));
  evidence(`delivered ${Date.now() - idleAt} ms after idle, window hidden`);

  await desktop.reopen();
  check("activation makes the window visible and key", await until(async () => {
    const window = await app.window();
    return window.visible === 1 && window.key === 1;
  }, 15000));
  check("on the same route, with the unsent text", (await app.evaluate(() => location.hash)) === route &&
    (await app.evaluate(() => document.querySelector(".composer textarea").value)) === draft);

  step("Same-root second launch activates the existing process");
  await front(desktop, app);
  await hide(app);
  await desktop.secondLaunch();
  check("a second launch shows the window again", await until(async () => (await app.window()).visible === 1, 15000));
  check("in the same process", alive(app.pid) && appProcesses(desktop).join() === String(app.pid), appProcesses(desktop).join());
  const now = await readRun(app, card);
  check("with the same live run and pane", now.id === run.id && now.state !== "ended" && pane() === original);
}
const gitRepository = (dir) => {
  try { execFileSync("git", ["-C", dir, "rev-parse", "--git-dir"], { stdio: "ignore" }); return true; } catch { return false; }
};
// The run's processes of the app, leaving out those in the agent's role.
const appProcesses = (desktop) => desktop.processes().filter((pid) => commandOf(pid) === desktop.binary && !inAgent(pid));

// Command-W goes to the key window, which an app opened behind others has not.
async function front(desktop, app) {
  if (!(await app.window()).key) await desktop.reopen();
  if (!(await until(async () => (await app.window()).key === 1, 10000))) throw new Error(`the window did not become key: ${JSON.stringify(await app.window())}`);
}
async function hide(app) {
  await app.commandW();
  if (!(await until(async () => (await app.window()).visible === 0, 10000))) throw new Error("Command-W did not hide the window");
}

const desktop = new Desktop({ mode });
let stop;
let injected = false;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([journey(desktop), stopped]);
} catch (error) {
  const expected = fail === "interrupt" ? "interrupted by SIGINT" : "waited 15000 ms for delivery while hidden";
  if (injected && error.message === expected) console.log(`injected --fail=${fail}`);
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  if (!injected || error.message !== expected) console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("Cleanup");
const began = Date.now();
const sockets = fail ? desktop.roots().map(tmuxSocket) : [];
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)), { failOnForced: Boolean(fail) });
check("no process of the run is left", desktop.processes().length === 0);
if (fail) checkBoardSockets(desktop, sockets, check);
const { files, kept } = desktop.leftovers();
check("and no file", files.length === 0, desktop.sanitized(files.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
// Flush the proof and cleanup report before ending an interrupted journey.
await new Promise((resolve) => process.stdout.write("", resolve));
process.exit();

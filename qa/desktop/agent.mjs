// An agent's journey through the packaged Mac app: found tools, a hidden
// window, Quit and reopen. See README.md.
//   node qa/desktop/agent.mjs [--fail=hidden|interrupt]
import { execFile, execFileSync, spawn } from "node:child_process";
import { chmodSync, copyFileSync, existsSync, mkdirSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { promisify } from "node:util";
import { reporter, startLunar, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, checkout, commandOf, Desktop, inAgent, unsupported } from "./harness.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
// Long enough for macOS to have slowed an app that let it.
const hiddenFor = 35000;
const args = process.argv.slice(2);
const fail = args[0]?.match(/^--fail=(hidden|interrupt)$/)?.[1];
if (args.length > 1 || (args.length && !fail)) {
  console.error("usage: node qa/desktop/agent.mjs [--fail=hidden|interrupt]");
  process.exit(2);
}
const obstacle = unsupported() || (existsSync("/usr/bin/sandbox-exec") ? "" : "needs /usr/bin/sandbox-exec");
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

async function newCard(app) {
  await app.click(".add-project");
  await app.fill("#project-name", "Alpha");
  await app.evaluate(() => document.querySelector("form.new-project").requestSubmit());
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await app.fill("#card-prompt", "An agent journey");
  await app.click("dialog.new-card button[type=submit]");
  await app.wait("the new card", () => !document.querySelector("dialog.new-card") && Boolean(document.querySelector('section.lane[aria-label="Alpha"] .card-open')));
  return app.evaluate(() => document.querySelector(".card-open").dataset.id);
}

async function openLauncher(app, folder) {
  await app.click(".card-open");
  await app.click("dialog.card-detail .card-action button.primary");
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [role=option][data-value="add"]');
  await app.chooseFolder(folder);
  await app.wait("the chosen folder", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, folder);
  await app.fill("#launch-prompt", prompt);
}

const session = async (app) => ({ "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token });
const readRun = async (app, card) => (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body;
const detected = async (app) => (await app.request("GET", "/api/runtimes")).body.runtimes;

// Without tools: what Lunar says, and that it starts nothing.
async function missing(desktop) {
  step("Missing runtimes and tmux (direct start in a sandbox, not LaunchServices)");
  const home = join(desktop.work, "bare home");
  const data = join(desktop.work, "bare data");
  mkdirSync(data, { mode: 0o700 });
  const bin = makeHome(desktop, home, ["osascript"]);
  const app = await desktop.launch({ sandbox, env: { HOME: home, LUNAR_DESKTOP_ROOT: data, LUNAR_TOOL_PATH: undefined } });
  await ready(app);
  const none = await detected(app);
  check("no runtime is found", none.length === 3 && none.every((row) => row.install.state === "missing"), desktop.sanitized(JSON.stringify(none.map((row) => row.install))));
  await app.wait("Settings to open", () => document.querySelectorAll("dialog.settings[open] .runtime-row").length === 3);
  const rows = await app.evaluate(() => [...document.querySelectorAll("dialog.settings .runtime-row")].map((node) => node.textContent));
  check("Settings shows each as not installed", rows.every((text) => text.includes("Not installed")), rows.join(" | "));
  await app.evaluate(() => document.querySelector("dialog.settings").close());
  const card = await newCard(app);
  await openLauncher(app, desktop.folder);
  await app.wait("the hint", () => document.querySelector(".launch-hint")?.textContent.startsWith("No runtime is ready."));
  check("the launcher says no runtime is ready", await app.evaluate(() => document.querySelector("dialog.launcher .launch-send").disabled));
  // The runtimes appear; tmux does not. A new page looks for them again.
  for (const name of runtimes) install(desktop, bin, name);
  await app.evaluate(() => { window.qaOld = true; location.reload(); });
  await app.wait("a new page", () => !window.qaOld);
  await ready(app);
  await app.click(".card-open");
  await app.click("dialog.card-detail .card-action button.primary");
  await app.wait("the folder chosen before", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, desktop.folder);
  await app.fill("#launch-prompt", prompt);
  await app.wait("the runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude", null, 30000);
  await app.click("dialog.launcher .launch-send", 30000);
  await app.wait("the tmux guidance", () => document.querySelector("dialog.launcher")?.textContent.includes("Lunar runs agents in tmux"), null, 30000);
  check("Start says how to get tmux", true);
  check("and makes no run", !(await readRun(app, card)));
  check("the prompt is kept", (await app.evaluate(() => document.querySelector("#launch-prompt").value)) === prompt);
  await app.quit();
}

async function journey(desktop) {
  step("Build");
  await desktop.build();
  const cli = join(desktop.work, "lunar-cli");
  execFileSync("go", ["build", "-tags", "fixture", "-o", cli, "./cmd/lunar"], { cwd: checkout, timeout: 240000 });

  await missing(desktop);

  step("Launch as from Finder (LaunchServices, simulated PATH and HOME)");
  const bin = makeHome(desktop, desktop.home, [...runtimes, "osascript", "tmux"]);
  const env = { LUNAR_TOOL_PATH: undefined };
  writeScenario(desktop, "trust");
  let app = await desktop.launch({ env });
  await ready(app);
  const environment = await app.environment();
  check("the app gets no tool path of the run's", !environment.names.includes("LUNAR_TOOL_PATH"));
  check("it searches ~/.local/bin ahead of the shared and system directories", environment.path.split(":")[0] === bin, desktop.sanitized(environment.path));
  const found = await detected(app);
  check("the user's runtimes are the ones detected", found.length === 3 && found.every((row) => row.install.path === join(bin, row.id)), desktop.sanitized(JSON.stringify(found.map((row) => row.install))));
  check("the working folder is not in Git", !gitRepository(desktop.folder));

  step("A run, and an interaction");
  const card = await newCard(app);
  await openLauncher(app, desktop.folder);
  await app.wait("the runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude");
  await app.click("dialog.launcher .launch-send", 30000);
  await app.wait("the trust question", (folder) => document.querySelector(".conversation")?.textContent.includes(`needs your permission to open ${folder}`), desktop.folder, 30000);
  const run = await readRun(app, card);
  const record = join(desktop.data, "fixture-runs", `${run.id}.jsonl`);
  const turns = () => { try { return readFileSync(record, "utf8").trim().split("\n").map((line) => JSON.parse(line)); } catch { return []; } };
  const delivered = (...texts) => JSON.stringify(turns()) === JSON.stringify(texts);
  check("the prompt waits for the answer", turns().length === 0);
  await app.click(".conversation .launch-text ~ button.primary");
  check("answering Trust delivers the prompt", await until(() => delivered(prompt), 20000), JSON.stringify(turns()));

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

  // Stands in for the agent's own reports of being busy and done.
  const seed = join(desktop.work, "seed");
  execFileSync("go", ["build", "-o", seed, "./qa/smoke/seed"], { cwd: checkout, timeout: 240000 });
  const report = (state) => execFileSync(seed, [desktop.data, "append", run.id], { input: JSON.stringify([["status", { state }]]), timeout: 30000 });
  const sendLabel = (label) => app.wait(`the ${label} button`, (l) => document.querySelector(".composer .send")?.getAttribute("aria-label") === l, label, 20000);
  const queue = async (text) => {
    await sendLabel("Queue");
    await app.fill(".composer textarea", text);
    await app.click(".composer .send");
    await app.wait("the queued message", (t) => document.querySelector('.input-slot[data-slot="queue"] .typed')?.textContent === t, text);
  };

  step("Queue a follow-up while busy, then Command-W");
  report("working");
  await queue(followUp);
  check("a busy agent gets nothing yet", delivered(prompt));
  await app.fill(".composer textarea", draft);
  const route = await app.evaluate(() => location.hash);
  check("the route names the card", route.startsWith(`#conversation=${card}`), route);
  await front(desktop, app);
  await hide(app);
  if (fail === "interrupt") {
    injected = true;
    process.kill(process.pid, "SIGINT");
    await sleep(60000);
  }
  // From here to the restore nothing runs in the page.
  await sleep(hiddenFor);
  check(`still hidden after ${hiddenFor / 1000} s`, (await app.window()).visible === 0);
  check("and still busy, so nothing was sent", delivered(prompt), JSON.stringify(turns()));
  const idleAt = Date.now();
  if (fail !== "hidden") report("idle");
  const sent = await until(() => turns().length > 1, 15000);
  if (!sent) {
    injected = fail === "hidden";
    throw new Error("waited 15000 ms for delivery while hidden");
  }
  check("the queued message is delivered while hidden", delivered(prompt, followUp), JSON.stringify(turns()));
  evidence(`delivered ${Date.now() - idleAt} ms after idle, window hidden`);
  await sleep(5000);
  check("exactly once", delivered(prompt, followUp), JSON.stringify(turns()));

  const restored = async (how) => {
    check(`${how} shows the window again`, await until(async () => (await app.window()).visible === 1, 15000), JSON.stringify(await app.window()));
    check("in the same process", alive(app.pid) && appProcesses(desktop).join() === String(app.pid), appProcesses(desktop).join());
    check("on the same route, with the unsent text", (await app.evaluate(() => location.hash)) === route && (await app.evaluate(() => document.querySelector(".composer textarea").value)) === draft);
    const now = await readRun(app, card);
    check("with the same live run and pane", now.id === run.id && now.state !== "ended" && pane() === original, `${now.id} ${now.state} ${pane()}`);
  };
  step("Restore by activation (open on the running app)");
  await desktop.reopen();
  await restored("activation");
  step("Restore by a second launch");
  await front(desktop, app);
  await hide(app);
  await desktop.secondLaunch();
  await restored("a second launch");
  check("which left nothing delivered twice", delivered(prompt, followUp), JSON.stringify(turns()));

  step("Other processes on the data root");
  const runCLI = promisify(execFile);
  const cliEnv = { PATH: `${bin}:/usr/bin:/bin`, HOME: desktop.home, TMPDIR: process.env.TMPDIR ?? "/tmp" };
  const refused = await runCLI(cli, ["-addr", "127.0.0.1:0", "-data", desktop.data], { env: cliEnv, timeout: 15000 }).then(() => null, (error) => error);
  check("the command line is refused the app's root", refused?.code === 1 && refused.stderr.includes("the Lunar app is using"), desktop.sanitized(refused ? `${refused.code} ${refused.stderr}` : "it ran"));
  const otherRoot = join(desktop.work, "other data");
  const server = await startLunar(otherRoot, cliEnv, "127.0.0.1:0", cli);
  try {
    const board = await (await fetch(`${server.url}/api/board`, { signal: AbortSignal.timeout(10000) })).json();
    check("and serves a root of its own beside the app", !JSON.stringify(board).includes("Alpha"));
  } finally { await server.stop(); }
  const otherApp = join(desktop.work, "other app data");
  mkdirSync(otherApp, { mode: 0o700 });
  const beside = await desktop.launch({ env: { ...env, LUNAR_DESKTOP_ROOT: otherApp } });
  await ready(beside);
  check("a second app runs on a root of its own", beside.pid !== app.pid && alive(app.pid) && !(await beside.evaluate(() => document.body.innerText.includes("Alpha"))));
  await beside.quit();
  check("and leaves the first with its run", alive(app.pid) && pane() === original && delivered(prompt, followUp));

  step("Quit with the session live");
  report("working");
  await queue(second);
  await app.fill(".composer textarea", "");
  const before = app.pid;
  await app.quit();
  check("Quit ends the app", !alive(before));
  check("and leaves no process of it but the agent", await until(() => appProcesses(desktop).length === 0, 10000), appProcesses(desktop).join());
  check("tmux keeps the pane and agent", pane() === original && alive(Number(panePID)), pane());
  report("idle");
  await sleep(5000);
  check("nothing delivers the queued message while the app is closed", delivered(prompt, followUp), JSON.stringify(turns()));

  step("Reopen on the same root");
  app = await desktop.launch({ env });
  await ready(app);
  check("a new process", app.pid !== before);
  check("the queued message is delivered", await until(() => turns().length > 2, 20000));
  await sleep(5000);
  check("exactly once", delivered(prompt, followUp, second), JSON.stringify(turns()));
  const again = await readRun(app, card);
  check("it reconciled the same live run", again.id === run.id && again.state !== "ended" && pane() === original, `${again.id} ${again.state} ${pane()}`);
  await app.openConversation(card);
  const history = () => app.evaluate(() => [...document.querySelectorAll(".conversation .turns p.typed")].filter((node) => !node.closest(".input-slot")).map((node) => node.textContent));
  await app.wait("the history", (text) => [...document.querySelectorAll(".conversation .turns p.typed")].some((node) => node.textContent === text), second);
  const shown = await history();
  check("the conversation shows each message once, in order", JSON.stringify(shown) === JSON.stringify([prompt, followUp, second]), JSON.stringify(shown));

  step("End session");
  await app.click(".end-session");
  check("ends the run", await until(async () => (await readRun(app, card)).state === "ended", 20000));
  check("and its agent", await until(() => !alive(Number(panePID)), 10000));
  check("nothing more was delivered", delivered(prompt, followUp, second), JSON.stringify(turns()));
  evidence(`run ${run.id} ended; turns delivered ${turns().length}`);
  await noPageErrors(app);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
  if (fail) throw new Error(`--fail=${fail} did not make the run fail`);
}

const writeScenario = (desktop, scenario) => writeFileSync(join(desktop.data, "fixture.claude"), scenario);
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
  check("Command-W hides the window", await until(async () => (await app.window()).visible === 0, 10000), JSON.stringify(await app.window()));
}

const desktop = new Desktop();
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
  console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("Cleanup");
const began = Date.now();
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)));
check("no process of the run is left", desktop.processes().length === 0);
const { files, kept } = desktop.leftovers();
check("and no file", files.length === 0, desktop.sanitized(files.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
process.exit();

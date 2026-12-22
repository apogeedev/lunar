// Checks the packaged Mac app in its own window. See README.md.
//   node qa/desktop/run.mjs [--fail=agent|page]
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { userInfo } from "node:os";
import { join } from "node:path";
import { reporter, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, checkout, commandOf, Desktop, inAgent, listeners, openFiles, unsupported } from "./harness.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
const args = process.argv.slice(2);
const fail = args[0]?.match(/^--fail=(agent|page)$/)?.[1];
if (args.length > 1 || (args.length && !fail)) {
  console.error("usage: node qa/desktop/run.mjs [--fail=agent|page]");
  process.exit(2);
}
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const description = "Ship the “release” notes\nSecond line: é 漢 🚀\n\nFourth line after a blank";
const prompt = "Look at the notes\nand say ünïcode ✓";
let injected = false;

async function ready(app) {
  await app.wait("the board", () => Boolean(document.querySelector('section.lane[aria-label="Unassigned"]')), null, 30000);
  await app.evaluate(() => {
    const errors = window.qaErrors = [];
    const report = console.error;
    console.error = (...args) => { errors.push(args.map(String).join(" ")); report(...args); };
    window.addEventListener("error", (event) => errors.push(String(event.message)));
    window.addEventListener("unhandledrejection", (event) => errors.push(String(event.reason)));
  });
}
const noPageErrors = async (app) => {
  const errors = await app.evaluate(() => window.qaErrors);
  check("no page errors", errors.length === 0, errors.join("; "));
};
const lanes = (app) => app.evaluate(() => [...document.querySelectorAll("section.lane")].map((node) => node.getAttribute("aria-label")).join("|"));

async function addProject(app, name) {
  await app.click(".add-project");
  await app.fill("#project-name", name);
  await app.evaluate(() => document.querySelector("form.new-project").requestSubmit());
  await app.wait(`the lane ${name}`, (n) => Boolean(document.querySelector(`section.lane[aria-label="${n}"]`)), name);
}

async function journey(desktop) {
  step("Build");
  await desktop.build();
  const plist = execFileSync("/usr/bin/plutil", ["-extract", "CFBundleIdentifier", "raw", join(desktop.bundle, "Contents/Info.plist")], { encoding: "utf8" }).trim();
  check("the app has an identifier of its own", plist === desktop.id, plist);

  step("Overview");
  let app = await desktop.launch();
  await ready(app);
  const origin = await app.evaluate(() => `${location.href} ${isSecureContext}`);
  check("the page has the app's origin, a secure context", origin === "wails://localhost/ true", origin);
  check("it is the Mac app's page in WebKit", await app.evaluate(async () => (await import("/platform.js")).host === "mac" && Boolean(window.webkit?.messageHandlers) && !window.chrome));
  check("Overview shows an empty board", (await app.text("h1")) === "Overview" && (await lanes(app)) === "Unassigned" && (await app.text("#totals")) === "0 projects · 0 cards", await app.text("#totals"));
  const laidOut = await app.evaluate(() => { const box = document.querySelector("#board").getBoundingClientRect(); return box.width > 400 && box.height > 100; });
  check("it is laid out", laidOut);
  const version = readFileSync(join(checkout, "cmd/lunar/version.go"), "utf8").match(/^var Version = "(.*)"$/m)[1];
  const head = execFileSync("git", ["rev-parse", "HEAD"], { cwd: checkout, encoding: "utf8" }).trim().slice(0, 7);
  await app.wait("the version", () => !document.querySelector("#build-version").textContent.includes("…"));
  check("the left bar shows the version and commit built", (await app.text("#build-version")) === `v${version} (${head})`, await app.text("#build-version"));

  step("Isolation");
  const environment = await app.environment();
  const inherited = environment.names.filter((name) => /^(ANTHROPIC|CLAUDE|CODEX|OPENAI|OPENCODE|XDG|TMUX|BDD|LUNAR)(_|$)/.test(name) && !["LUNAR_TOOL_PATH", "LUNAR_DESKTOP_ROOT", "LUNAR_QA_SOCKET"].includes(name));
  check("the app has the run's home and no setting of the user's tools", environment.home === desktop.home && inherited.length === 0, inherited.join());
  check("it searches the fake tools first", environment.path.startsWith(`${desktop.tools}:`));
  const user = userInfo().homedir;
  const files = openFiles(app.pid);
  check("its board is open in the run's directory", files.some((path) => path.startsWith(`${desktop.data}/`)));
  check("its board catalog is the run's, beside the root", existsSync(desktop.catalog) && !files.some((path) => path.startsWith(`${user}/Library/Application Support/Lunar`)), "the catalog is missing, or a file of the user's own Lunar is open");
  // Wherever a user's board is.
  const foreign = files.filter((path) => path.startsWith(`${user}/`));
  check("and nothing in the user's home", foreign.length === 0, desktop.sanitized(foreign.join()));
  const detected = (await app.request("GET", "/api/runtimes")).body.runtimes;
  check("only the fake CLIs are detected", detected.length === 3 && detected.every((row) => row.install.path.startsWith(`${desktop.tools}/`)), desktop.sanitized(JSON.stringify(detected.map((row) => row.install))));
  // That lsof would show a listener is checked on one of this process.
  const control = createServer();
  await new Promise((ok) => control.listen(0, "127.0.0.1", ok));
  const seen = listeners([process.pid]);
  control.close();
  check("a listener would be seen", seen.length === 1, seen.join());
  const silent = (pid, when) => { const at = listeners([pid]); check(`the app listens on no TCP port ${when}`, at.length === 0, at.join()); };
  silent(app.pid, "with the board open");

  step("WebKit features the page relies on");
  const ids = await app.evaluate(() => Array.from({ length: 50 }, () => crypto.randomUUID()));
  check("UUIDs are random and well formed", new Set(ids).size === 50 && ids.every((id) => /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(id)), ids[0]);
  const locks = await app.evaluate(async () => {
    const order = [];
    let release;
    const held = new Promise((ok) => { release = ok; });
    let taken;
    const granted = new Promise((ok) => { taken = ok; });
    const first = navigator.locks.request("qa", async () => { order.push("first"); taken(); await held; order.push("released"); });
    await granted;
    const refused = await navigator.locks.request("qa", { ifAvailable: true }, (lock) => lock === null);
    const second = navigator.locks.request("qa", () => { order.push("second"); });
    const during = await navigator.locks.query();
    release();
    await Promise.all([first, second]);
    const after = await navigator.locks.query();
    const named = (list) => list.filter((lock) => lock.name === "qa").length;
    return { refused, order: order.join(), during: [named(during.held), named(during.pending)].join(), after: named(after.held) };
  });
  check("Web Locks exclude, queue and release", locks.refused && locks.order === "first,released,second" && locks.during === "1,1" && locks.after === 0, JSON.stringify(locks));

  step("Projects and cards");
  await addProject(app, "Alpha");
  await addProject(app, "Beta Project");
  check("new projects get lanes", (await lanes(app)) === "Unassigned|Alpha|Beta Project", await lanes(app));
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await app.fill("#card-prompt", description);
  await app.click("dialog.new-card button[type=submit]");
  await app.wait("the new card", () => !document.querySelector("dialog") && Boolean(document.querySelector('section.lane[aria-label="Alpha"] .card-open')));
  const cardID = await app.evaluate(() => document.querySelector(".card-open").dataset.id);
  const readCard = async (from) => (await from.request("GET", `/api/cards/${cardID}`)).body;
  const stored = await readCard(app);
  check("the card reads back whole", stored.description === description && stored.column === "draft", JSON.stringify(stored));
  await app.click(".card-open");
  await app.wait("the card's details", () => Boolean(document.querySelector("dialog.card-detail")));
  check("its details show the text", (await app.text("dialog.card-detail")).includes("é 漢 🚀"));
  await app.click("dialog.card-detail .card-close");

  step("PUT and DELETE");
  const mode = async (from) => (await from.request("GET", "/api/settings")).body.permissionMode;
  const before = await mode(app);
  const put = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "yolo" } });
  check("PUT stores its body", before === "auto" && put.status === 204 && (await mode(app)) === "yolo", `${before} ${put.status}`);
  const bad = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "other" } });
  check("a PUT that is refused changes nothing", bad.status === 400 && (await mode(app)) === "yolo", String(bad.status));
  await app.click('section.lane[aria-label="Beta Project"] .remove-project');
  await app.wait("the lane to go", () => !document.querySelector('section.lane[aria-label="Beta Project"]'));
  const board = JSON.stringify((await app.request("GET", "/api/board")).body);
  check("DELETE archives a project", !board.includes("Beta Project") && board.includes("Alpha"));
  const gone = await app.request("DELETE", "/api/projects/no-such-project");
  check("DELETE of an unknown one is refused", gone.status === 404 && gone.body.error === "project_not_found", JSON.stringify(gone));

  step("Guarded operations");
  const token = (await app.request("GET", "/api/session")).body.token;
  const runs = (headers) => app.request("GET", "/api/runs", { headers });
  const without = await runs();
  const wrong = await runs({ "X-Lunar-Session": "0".repeat(token.length) });
  check("runs need the page's session token", without.status === 403 && without.body.error === "no_session" && wrong.status === 403);
  check("and are given with it", (await runs({ "X-Lunar-Session": token })).status === 200);

  step("Profile binding");
  const binding = await app.binding();
  check("the page carries a binding", typeof binding === "string" && binding.length > 20);
  const code = (r) => `${r.status} ${r.body?.error}`;
  const session = { "X-Lunar-Session": token };
  const unbound = await app.request("GET", "/api/board", { binding: null });
  check("a read without it is refused", code(unbound) === "403 binding_required", code(unbound));
  const unboundWrite = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "default" }, binding: null });
  check("so is a write, though unguarded", code(unboundWrite) === "403 binding_required", code(unboundWrite));
  const unboundGuarded = await app.request("GET", "/api/runs", { headers: session, binding: null });
  check("a valid session token does not stand in for it", code(unboundGuarded) === "403 binding_required", code(unboundGuarded));
  const forged = await app.request("GET", "/api/board", { binding: `${binding.slice(0, -4)}AAAA` });
  check("an altered one is refused", code(forged) === "403 binding_invalid", code(forged));
  const made = await app.request("GET", "/api/board", { binding: "not-a-binding" });
  check("and a made-up one", code(made) === "403 binding_invalid", code(made));
  check("no refusal changed the setting", (await app.request("GET", "/api/settings")).body.permissionMode !== "default");
  check("the page's own binding is given the board", (await app.request("GET", "/api/board")).status === 200);
  // Told to, the scripted agent never accepts the prompt.
  if (fail === "agent") {
    writeFileSync(join(desktop.data, "fixture.claude"), "blocked");
    injected = true;
  }
  await app.click(".card-open");
  await app.click("dialog.card-detail .card-action button.primary");
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [role=option][data-value="add"]');
  await app.chooseFolder(desktop.folder);
  await app.wait("the chosen folder", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, desktop.folder);
  await app.fill("#launch-prompt", prompt);
  await app.wait("the runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude");
  await app.click("dialog.launcher .launch-send", 30000);
  const readRun = async (from) => (await from.request("GET", `/api/cards/${cardID}/run`, { headers: { "X-Lunar-Session": (await from.request("GET", "/api/session")).body.token } })).body;
  check("Start conversation makes a run", await until(async () => Boolean(await readRun(app)), 15000));
  const runID = (await readRun(app)).id;
  const record = join(desktop.data, "fixture-runs", `${runID}.jsonl`);
  const turns = () => { try { return readFileSync(record, "utf8").trim().split("\n").map((line) => JSON.parse(line)); } catch { return []; } };
  if (!(await until(() => turns().length > 0, 15000))) throw new Error("waited 15000 ms for the agent to get the prompt");
  check("the agent gets the prompt unchanged", turns().length === 1 && turns()[0] === prompt, JSON.stringify(turns()));
  const agents = desktop.processes().filter((pid) => commandOf(pid) === desktop.binary && inAgent(pid));
  check("the agent is the app's own executable", agents.length === 1 && agents[0] !== app.pid, agents.join());
  const { TMUX, TMUX_PANE, ...env } = process.env;
  const panes = execFileSync("tmux", ["-S", tmuxSocket(desktop.data), "list-panes", "-a", "-F", "#{pane_id}"], { env, encoding: "utf8", timeout: 5000 }).trim().split("\n");
  check("in the one pane of the run's own tmux server", panes.length === 1, panes.join());
  await app.wait("the conversation", (text) => document.querySelector(".conversation")?.textContent.includes(text), "ünïcode ✓");
  check("the conversation shows the prompt", true);
  silent(app.pid, "with an agent running");
  // A script that outlasts its deadline must not hold up the checks.
  if (fail === "page") {
    injected = true;
    await app.evaluate(() => new Promise((resolve) => setTimeout(resolve, 30000)), null, 3);
  }
  await app.click(".end-session");
  check("End session ends the run", await until(async () => (await readRun(app)).state === "ended", 20000));
  check("and its agent", await until(() => !agents.some(alive), 10000));
  await noPageErrors(app);

  step("Restart");
  await app.evaluate(() => localStorage.setItem("qa.kept", "yes"));
  const first = app.pid;
  const earlier = await app.binding();
  await app.quit();
  check("Quit ends the app", !alive(first));
  app = await desktop.launch();
  await ready(app);
  check("a new process shows the same board", app.pid !== first && (await lanes(app)) === "Unassigned|Alpha" && (await app.text("#totals")).startsWith("1 project · 1 card"), `${await lanes(app)} ${await app.text("#totals")}`);
  check("the card is kept", (await readCard(app)).description === description);
  check("so is the setting", (await mode(app)) === "yolo");
  const ended = await readRun(app);
  check("and the ended run", ended.id === runID && ended.state === "ended", JSON.stringify(ended.state));
  check("and the page's own storage", (await app.evaluate(() => localStorage.getItem("qa.kept"))) === "yes");
  // The binding of the page before Quit is not this app's: it is refused, with no
  // renewal, and its write changes nothing.
  const old = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "default" }, binding: earlier });
  check("a binding from before the restart is refused", old.status === 403 && old.body.error === "binding_invalid", code(old));
  check("and its write was not applied", (await mode(app)) === "yolo");
  check("this page's binding is a new one", (await app.binding()) !== earlier);
  const renewed = (await app.request("GET", "/api/session")).body.token;
  check("the session token is new, and the old one refused", renewed !== token && (await app.request("GET", "/api/runs", { headers: { "X-Lunar-Session": token } })).status === 403);
  silent(app.pid, "after a restart");
  await noPageErrors(app);
  const second = app.pid;
  await app.quit();
  check("Quit ends it again", !alive(second));
  if (fail) throw new Error(`--fail=${fail} did not make the run fail`);
}

const desktop = new Desktop();
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([journey(desktop), stopped]);
} catch (error) {
  const expected = fail === "agent" ? "waited 15000 ms for the agent to get the prompt" : "the script did not finish in time";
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

// Checks the packaged Mac app in its own window. See README.md.
//   node qa/desktop/run.mjs --interactive [--fail=agent|page]
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { userInfo } from "node:os";
import { join } from "node:path";
import { reporter, until } from "../smoke/harness.mjs";
import { alive, checkout, commandOf, Desktop, inAgent, listeners, openFiles, unsupported } from "./harness.mjs";
import { desktopInvocation } from "./mode.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
const { mode, option } = desktopInvocation(["--fail=agent", "--fail=page"]);
const fail = option?.slice("--fail=".length);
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
async function create(app, path, body, field) {
  const result = await app.request("POST", path, { body });
  if (result.status !== 201 || !result.body?.[field]) throw new Error(`POST ${path} returned ${result.status}`);
  return result.body[field];
}

async function journey(desktop) {
  step("Build");
  await desktop.build();
  // The failure probes need a live fixture run. Register its folder offline.
  let folderId;
  if (fail) {
    const seed = join(desktop.work, "seed");
    execFileSync("go", ["build", "-o", seed, "./qa/smoke/seed"], { cwd: checkout, timeout: 240000 });
    folderId = Number(execFileSync(seed, [desktop.data, "folder", desktop.folder], { encoding: "utf8", timeout: 30000 }).trim());
    if (!Number.isSafeInteger(folderId) || folderId < 1) throw new Error("seeding the folder returned no ID");
  }

  const plist = execFileSync("/usr/bin/plutil", ["-extract", "CFBundleIdentifier", "raw", join(desktop.bundle, "Contents/Info.plist")], { encoding: "utf8" }).trim();
  check("the app has an identifier of its own", plist === desktop.id, plist);

  step("Overview");
  // One process for the custom-scheme transport, WebKit capabilities and host isolation.
  const app = await desktop.launch();
  await ready(app);
  if (fail) return failureProbe(desktop, app, folderId);
  const origin = await app.evaluate(() => `${location.href} ${isSecureContext}`);
  check("the page has the app's origin, a secure context", origin === "wails://localhost/ true", origin);
  check("it is the Mac app's page in WebKit", await app.evaluate(async () => (await import("/platform.js")).host === "mac" && Boolean(window.webkit?.messageHandlers) && !window.chrome));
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
  const ports = listeners([app.pid]);
  check("the app listens on no TCP port with the board open", ports.length === 0, ports.join());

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

  step("Custom-scheme request bodies, statuses and credentials");
  const project = await create(app, "/api/projects", { name: "Alpha" }, "slug");
  const card = await create(app, "/api/cards", { project, prompt: description }, "id");
  const stored = (await app.request("GET", `/api/cards/${card}`)).body;
  check("POST and GET round-trip multiline Unicode", stored.description === description && stored.column === "draft");

  const put = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "yolo" } });
  const permission = async () => (await app.request("GET", "/api/settings")).body.permissionMode;
  check("PUT stores its body", put.status === 204 && (await permission()) === "yolo", String(put.status));

  const token = (await app.request("GET", "/api/session")).body.token;
  const headers = { "X-Lunar-Session": token };
  const anonymous = await app.request("GET", "/api/runs");
  check("a binding alone cannot authorize runs", anonymous.status === 403 && anonymous.body.error === "no_session");
  check("the page's session and binding authorize runs", (await app.request("GET", "/api/runs", { headers })).status === 200);
  const unbound = await app.request("GET", "/api/runs", { headers, binding: null });
  check("a valid session token does not stand in for a binding", unbound.status === 403 && unbound.body.error === "binding_required");
  const denied = await app.request("PUT", "/api/settings/permission-mode", { body: { mode: "default" }, binding: null });
  check("a write without a binding changes nothing", denied.status === 403 && denied.body.error === "binding_required" && (await permission()) === "yolo");

  const removed = await app.request("DELETE", `/api/projects/${project}`);
  const board = (await app.request("GET", "/api/board")).body;
  check("DELETE archives a project and hides its card", removed.status === 204 && board.cardCount === 0 &&
    !board.lanes.some((lane) => lane.slug === project), String(removed.status));
  const gone = await app.request("DELETE", "/api/projects/no-such-project");
  check("DELETE of an unknown project returns the API error", gone.status === 404 && gone.body.error === "project_not_found");

  await noPageErrors(app);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
}

async function failureProbe(desktop, app, folderId) {
  const card = await create(app, "/api/cards", { prompt }, "id");
  if (fail === "agent") writeFileSync(join(desktop.data, "fixture.claude"), "blocked");
  const { token } = (await app.request("GET", "/api/session")).body;
  const headers = { "X-Lunar-Session": token };
  const started = await app.request("POST", `/api/cards/${card}/run`, {
    headers,
    body: { key: "failure-probe", folderId, runtime: "claude", model: "claude-fixture-1", prompt },
  });
  if (started.status !== 200 || !started.body?.id) throw new Error(`starting the fixture agent returned ${started.status}`);
  let agent;
  if (!(await until(() => {
    agent = desktop.processes().find((pid) => commandOf(pid) === desktop.binary && inAgent(pid));
    return Boolean(agent);
  }, 5000))) throw new Error("the packaged fixture agent did not start");
  const record = join(desktop.data, "fixture-runs", `${started.body.id}.jsonl`);
  if (fail === "agent") {
    const blocked = await until(async () => {
      const { body } = await app.request("GET", `/api/runs/${started.body.id}/interaction`, { headers });
      return body?.blocked === "The fixture waits for a choice in its terminal.";
    }, 10000);
    if (!blocked) throw new Error("the fixture agent did not reach its blocked screen");
    const received = await until(() => existsSync(record) && readFileSync(record, "utf8").trim().length > 0, 15000);
    if (!received && alive(agent)) {
      injected = true;
      throw new Error("waited 15000 ms for the agent to get the prompt");
    }
  } else {
    if (!(await until(() => existsSync(record) && readFileSync(record, "utf8").trim().length > 0, 15000))) {
      throw new Error("the fixture agent did not receive its prompt before the page failure probe");
    }
    injected = true;
    await app.evaluate(() => new Promise((resolve) => setTimeout(resolve, 30000)), null, 3);
  }
  throw new Error(`--fail=${fail} did not make the run fail`);
}

const desktop = new Desktop({ mode });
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

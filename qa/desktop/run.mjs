// Background-only packaged WKWebView checks. See README.md.
//   node qa/desktop/run.mjs [--fail=agent|--fail=page]
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, writeFileSync } from "node:fs";
import { createServer } from "node:net";
import { userInfo } from "node:os";
import { join } from "node:path";
import { reporter, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, checkout, Desktop, listeners, openFiles, unsupported } from "./harness.mjs";
import { buildSeed, checkBoardSockets, seedFolder, startFixtureAgent } from "./failure-fixture.mjs";
import { scenarioInvocation } from "./mode.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
const { mode, option } = scenarioInvocation("run");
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
  let overview;
  assert.ok(await until(async () => {
    try {
      overview = await app.probe("overview");
      return overview.board && overview.bound && overview.version && !overview.version.includes("…");
    } catch { return false; }
  }, 30000), "the bound WKWebView Overview did not become ready");
  assert.deepEqual(await app.probe("ready"),
    { ready: true, href: "wails://localhost/", secure: true, visibility: "hidden", webKit: true });
  await assertHidden(app);
  return overview;
}

async function assertHidden(app) {
  assert.deepEqual(await app.window(), { window: 1, visible: 0, key: 0, miniaturized: 0, active: 0 });
  assert.equal(await app.panels(), 0);
  assert.equal(await app.probe("menuItems"), 0);
}
async function create(app, path, body, field) {
  const result = await app.request("POST", path, { body });
  if (result.status !== 201 || !result.body?.[field]) throw new Error(`POST ${path} returned ${result.status}`);
  return result.body[field];
}

async function journey(desktop) {
  step("Build");
  await desktop.build();
  if (fail) return failureProbe(desktop);

  const plist = execFileSync("/usr/bin/plutil", ["-extract", "CFBundleIdentifier", "raw", join(desktop.bundle, "Contents/Info.plist")], { encoding: "utf8" }).trim();
  check("the app has an identifier of its own", plist === desktop.id, plist);

  const loginBinName = `login-shell-bin-${desktop.suffix}`;
  const loginBin = join(desktop.home, loginBinName);
  mkdirSync(loginBin);
  writeFileSync(join(desktop.home, ".zprofile"), `export PATH="$HOME/${loginBinName}:$PATH"\n`);
  const shellEnv = { SHELL: "/bin/zsh" };

  step("Overview");
  // One process for the custom-scheme transport, WebKit capabilities and host isolation.
  const app = await desktop.launch({ env: shellEnv });
  const overview = await ready(app);
  await app.probe("captureErrors");
  check("it is the Mac app's page in hidden WebKit", overview.platform === "mac" && !overview.chrome);
  const version = readFileSync(join(checkout, "cmd/lunar/version.go"), "utf8").match(/^var Version = "(.*)"$/m)[1];
  const head = execFileSync("git", ["rev-parse", "HEAD"], { cwd: checkout, encoding: "utf8" }).trim().slice(0, 7);
  check("the left bar shows the version and commit built", overview.version === `v${version} (${head})`, overview.version);

  step("Hidden fixture boundaries and idle polling");
  await assert.rejects(app.probe("unknown"), /unknown hidden probe step/);
  for (const path of ["/api/folders/pick", "//example.invalid/api/board", "/api/board?extra=true"]) {
    await assert.rejects(app.request("GET", path), /request forbidden/);
  }
  await assert.rejects(app.request("POST", "/api/cards/test/run", {
    body: { runtime: "codex" },
  }), /only the local fixture agent/);
  await assert.rejects(app.key("Enter"), /explicit operator opt-in/);
  await assert.rejects(app.evaluate(() => alert("unexpected")), /explicit operator opt-in/);
  await assert.rejects(desktop.reopen(), /explicit operator opt-in/);
  await assert.rejects(desktop.secondLaunch(), /explicit operator opt-in/);
  assert.deepEqual(await app.probe("read"), { status: 200, mode: "auto" });
  await app.probe("armTimer");
  await new Promise((resolve) => setTimeout(resolve, 6500));
  const timer = await app.probe("timer");
  check("the hidden Overview stays quiet", timer.visibility === "hidden" && timer.boardReads === 0, JSON.stringify(timer));
  console.log(`  hidden page timer sample: ${timer.delayMs ?? "no callback"} ms`);

  step("Isolation");
  const environment = await app.environment();
  const inherited = environment.names.filter((name) => /^(ANTHROPIC|CLAUDE|CODEX|OPENAI|OPENCODE|XDG|TMUX|BDD|LUNAR)(_|$)/.test(name) && !["LUNAR_TOOL_PATH", "LUNAR_DESKTOP_ROOT", "LUNAR_QA_SOCKET"].includes(name));
  check("the app has the run's home and no setting of the user's tools", environment.home === desktop.home && inherited.length === 0, inherited.join());
  check("it searches the fake tools first", environment.path.startsWith(`${desktop.tools}:`));
  check("with TERM set the app skips the login shell's PATH",
    environment.names.includes("TERM") && !environment.path.split(":").includes(loginBin));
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
  const ids = await app.probe("uuids");
  check("UUIDs are random and well formed", new Set(ids).size === 50 && ids.every((id) => /^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$/.test(id)), ids[0]);
  const locks = await app.probe("locks");
  check("Web Locks exclude, queue and release", locks.refused && locks.order === "first,released,second" && locks.during === "1,1" && locks.after === 0, JSON.stringify(locks));

  step("Custom-scheme request bodies, statuses and credentials");
  const project = await create(app, "/api/projects", { name: "Alpha" }, "slug");
  const card = await create(app, "/api/cards", { project, prompt: description }, "id");
  const stored = (await app.request("GET", `/api/cards/${card}`)).body;
  check("POST and GET round-trip multiline Unicode", stored.description === description && stored.column === "draft");

  const put = await app.probe("write");
  const permission = async () => (await app.request("GET", "/api/settings")).body.permissionMode;
  check("PUT stores its body", put === 204 && (await permission()) === "yolo", String(put));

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

  const errors = await app.probe("errors");
  check("no page errors", errors.length === 0, errors.join("; "));
  await app.quit();
  await desktop.finishHidden();
  check("Quit ends the app", !alive(app.pid));

  step("Hidden restart and guarded startup failure");
  const restarted = await desktop.launch({ env: { ...shellEnv, TERM: undefined } });
  await ready(restarted);
  const loginEnvironment = await restarted.environment();
  const pathEntries = loginEnvironment.path.split(":");
  const loginIndex = pathEntries.indexOf(loginBin);
  check("with TERM unset the app searches the login shell's PATH after the tool path and before /usr/bin",
    !loginEnvironment.names.includes("TERM") && pathEntries[0] === desktop.tools &&
    loginIndex > 0 && loginIndex < pathEntries.indexOf("/usr/bin"));
  assert.deepEqual(await restarted.probe("read"), { status: 200, mode: "yolo" });
  assert.equal(await restarted.probe("storage"), "stored");
  await restarted.quit();
  await desktop.finishHidden();
  await desktop.probeStartupFailure();
  check("the missing-root startup failure was observed", true);
}

async function failureProbe(desktop) {
  step("Start the fixture agent for the failure probe");
  const folderId = seedFolder(buildSeed(desktop), desktop.data, desktop.folder);
  if (fail === "agent") writeFileSync(join(desktop.data, "fixture.claude"), "blocked");
  const app = await desktop.launch();
  const agent = await startFixtureAgent(desktop, app, desktop.data, folderId, prompt);
  await assertHidden(app);
  if (fail === "agent") {
    const blocked = "The fixture waits for a choice in its terminal.";
    if (!(await until(async () => (await agent.interaction()).blocked === blocked, 10000))) {
      throw new Error("the fixture agent did not reach its blocked screen");
    }
    const received = await until(() => agent.turns().length > 0, 15000);
    if (!received && agent.live() && (await agent.interaction()).blocked === blocked) {
      injected = true;
      throw new Error("waited 15000 ms for the agent to get the prompt");
    }
  } else {
    await agent.kickoff();
    try {
      await app.probe("deadline");
    } catch (error) {
      if (error.message === "the script did not finish in time" && agent.live()
        && await app.probe("deadlineStarted")) injected = true;
      throw error;
    }
  }
  throw new Error(`--fail=${fail} did not make the run fail`);
}

const desktop = new Desktop({ mode });
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => {
  process.exitCode = 1;
  stop(new Error(`interrupted by ${signal}`));
});
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([journey(desktop), stopped]);
} catch (error) {
  const expected = fail === "agent" ? "waited 15000 ms for the agent to get the prompt" : "the script did not finish in time";
  if (injected && error.message === expected) console.log(`injected --fail=${fail}`);
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  if (!injected || error.message !== expected) console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("Cleanup");
const began = Date.now();
const sockets = fail ? desktop.roots().map(tmuxSocket) : [];
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)), { failOnForced: true });
check("no process of the run is left", desktop.processes().length === 0);
if (fail) checkBoardSockets(desktop, sockets, check);
const { files, kept } = desktop.leftovers();
check("and no file", files.length === 0, desktop.sanitized(files.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
// Flush the proof and cleanup report before ending an interrupted journey.
await new Promise((resolve) => process.stdout.write("", resolve));
process.exit();

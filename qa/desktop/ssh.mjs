// Packaged WKWebView and browser CLI against a pinned, disposable SSH lab.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { createRequire } from "node:module";
import { cpSync, existsSync, mkdirSync, readFileSync, symlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { Desktop, alive, checkout, listeners, unsupported } from "./harness.mjs";
import { Lab, run, settle, sleep, until } from "../remote/harness.mjs";
import { findChrome, reporter } from "../smoke/harness.mjs";

const hardened = process.argv[2] === "--hardened";
const obstacle = unsupported();
if (obstacle || process.argv.length !== (hardened ? 3 : 2)) {
  console.error(obstacle ? `qa/desktop: not run: ${obstacle}` : "usage: node qa/desktop/ssh.mjs [--hardened]");
  process.exit(2);
}
let chromium, chrome;
let dependency = "playwright-core from qa/smoke (run npm ci --prefix qa/smoke)";
try {
  ({ chromium } = createRequire(new URL("../smoke/package.json", import.meta.url))("playwright-core"));
  dependency = "Chrome or Chromium (set CHROME_PATH if needed)";
  chrome = findChrome();
  dependency = "Docker with a reachable engine";
  execFileSync("docker", ["version"], { stdio: "ignore", timeout: 10000 });
} catch {
  console.error(`qa/desktop: not run: SSH journey needs ${dependency}. See qa/desktop/README.md.`);
  process.exit(2);
}
const desktop = new Desktop();
desktop.hardened = hardened;
const lab = new Lab(join(desktop.link, "lab"));
const fixture = "/home/lunar/desktop-fixture";
const directory = "/home/lunar/work/alpha";
const source = "# Desktop SSH fixture\nRead-only source\n";
const sshLog = join(desktop.link, "connections");
const { check, finish } = reporter();
const pass = (name) => check(name, true);
let browserLaunch, currentApp;
let stopping = false;

const lines = (file) => existsSync(file) ? readFileSync(file, "utf8").trim().split("\n").filter(Boolean) : [];
const headers = async (app) => ({
  "Content-Type": "application/json",
  "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token,
});
const call = async (app, method, path, body) => app.request(method, path, { body, headers: await headers(app) });
async function ok(app, method, path, body) {
  const reply = await call(app, method, path, body);
  assert.ok(reply.status < 300, `${method} ${path}: ${reply.status} ${JSON.stringify(reply.body)}`);
  return reply.body;
}
const machines = async (app) => (await ok(app, "GET", "/api/ssh/machines")).machines ?? [];
const profile = (app) => app.evaluate(() => document.querySelector('meta[name="lunar-profile"]')?.content);
const ready = (app, id) => app.wait("profile ready", (expected) =>
  document.documentElement.dataset.profileReady === "true" &&
  (!expected || document.querySelector('meta[name="lunar-profile"]')?.content === expected), id, 30000);
const showText = (app, selector, text) => app.wait(text, ([s, t]) =>
  document.querySelector(s)?.textContent.includes(t), [selector, text], 30000);
const selector = (app, query) => app.wait(query, (s) => document.querySelector(s)?.checkVisibility(), query, 30000);
const latest = (app, card) => ok(app, "GET", `/api/cards/${card}/run`);
const interaction = (app, id) => ok(app, "GET", `/api/runs/${id}/interaction`);
const pathFor = (machine) => `/api/ssh/machines/${machine.id}`;

async function switchTo(app, id) {
  await app.evaluate((id) => window.lunarProfiles.switchProfile(id), id, 30);
  await ready(app, id);
}

// The packaged build can refuse to save SSH launcher choices. Keep that
// finding visible and use the native recovery action so the restart is real.
async function quitAfterRemoteChoice(app) {
  try {
    await app.askToQuit();
    const warning = await until("process exit or the native save warning", async () =>
      alive(app.pid) ? await app.alert() : { exited: true }, 20);
    if (warning.exited) return;
    assert.match(warning, /Some changes could not be saved/);
    assert.match(warning, /launcher choices/);
    console.log("  observed: remote launcher choices could not be saved; choosing Quit Anyway");
    await app.alert(2);
    await until("Quit Anyway to exit", () => !alive(app.pid), 20);
  } catch (error) {
    // A successful Quit can close the driver before it answers the alert probe.
    if (!["the app closed the connection", "the app is not connected"].includes(error.message)) throw error;
    await until("the process to exit after the driver closes", () => !alive(app.pid), 5);
  }
}

async function importBoard(app, root) {
  await app.evaluate((h) => {
    window.qaImport = fetch("/api/desktop/profiles/commands/import", {
      method: "POST",
      headers: { ...h, "X-Lunar-Binding": document.querySelector('meta[name="lunar-binding"]').content },
      body: JSON.stringify({ action: "choose", name: "SSH Copy" }),
    }).then((reply) => reply.json());
  }, await headers(app));
  await app.chooseFolder(root);
  const { selection } = await app.evaluate(() => window.qaImport, null, 30);
  const imported = await ok(app, "POST", "/api/desktop/profiles/commands/import", { action: "confirm", selection });
  await switchTo(app, imported.id);
  return imported.id;
}

async function installFixture() {
  await lab.up();
  const arch = (await lab.look("uname -m")).trim();
  assert.ok(["aarch64", "x86_64"].includes(arch), arch);
  const platform = arch === "aarch64" ? "linux/arm64" : "linux/amd64";
  console.log(`  Debian lab: ${platform}`);
  await lab.ssh(`mkdir -p ${fixture} ~/.local/bin; cat > ${directory}/README.md`, source);
  const cli = readFileSync(join(checkout, "qa/smoke/fixture-cli.mjs"));
  const tui = readFileSync(join(checkout, "qa/smoke/fake-tui.mjs"), "utf8");
  await lab.ssh(`cat > ${fixture}/fixture-cli.mjs`, cli);
  assert.ok(tui.includes("First streamed message"));
  await lab.ssh(`cat > ${fixture}/fake-tui.mjs`, tui.replace("First streamed message", "First streamed message. See [fixture source](./README.md#L2)."));
  await run("bash", ["-o", "pipefail", "-c",
    'docker run --rm --pull never --network none --platform "$1" node:24-bookworm-slim cat /usr/local/bin/node | docker exec -i -u lunar "$2" sh -c "cat > $3/node"',
    "copy-node", platform, lab.container, fixture], { seconds: 240 });
  await lab.ssh(`cat > ~/.local/bin/claude; chmod 700 ~/.local/bin/claude ${fixture}/node`, `#!/bin/sh
case "\${1:-}" in
  auth|-p|--version) exec ${fixture}/node ${fixture}/fixture-cli.mjs ${fixture} claude "$@" ;;
esac
test -z "\${SSH_AUTH_SOCK+x}\${OPENAI_API_KEY+x}" || exit 93
printf 'absent\\n' >> ${fixture}/agent-sockets
export LUNAR_TEST_CLAUDE_RELAY=1 CLAUDE_CONFIG_DIR="$HOME/.claude"
exec ${fixture}/node ${fixture}/fake-tui.mjs claude ${fixture} "$@"
`);
  mkdirSync(join(desktop.home, ".ssh"), { mode: 0o700 });
  symlinkSync(lab.config, join(desktop.home, ".ssh", "config"));
  // -F selects only the lab config. Record connections independently of the UI.
  writeFileSync(join(desktop.tools, "ssh"), `#!/bin/sh
for arg do
  if [ "$arg" = -G ]; then exec /usr/bin/ssh -F '${lab.config}' "$@"; fi
done
printf 'connect\\n' >> '${sshLog}'
exec /usr/bin/ssh -F '${lab.config}' "$@"
`, { mode: 0o700 });
}

async function launcher(app, card) {
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await selector(app, "dialog.launcher[open]");
}

async function approveImportedTarget(app) {
  const route = "/api/ssh/setups";
  let setup = await ok(app, "POST", route, { destination: lab.alias, directory });
  return until("SSH setup", async () => {
    setup = await ok(app, "GET", `${route}/${setup.id}`);
    if (setup.state === "confirm") {
      assert.equal(Boolean(setup.confirm.relay), true);
      assert.equal(setup.confirm.board, true);
      await ok(app, "POST", `${route}/${setup.id}/confirm`, { token: setup.confirm.token, relay: true, board: true });
      return false;
    }
    if (["testing", "connecting"].includes(setup.state)) return false;
    assert.equal(setup.state, "done", JSON.stringify(setup));
    assert.equal(setup.target.path, directory);
    return true;
  }, 90);
}

async function launch(app, card, machine, prompt, ui = false) {
  if (ui) {
    await launcher(app, card);
    await app.click("#launch-folder");
    await selector(app, `#launch-folder-menu [data-value="remote:${machine.targets[0].id}"]`);
    assert.ok(await app.evaluate(() => [...document.querySelectorAll("#launch-folder-menu [role=option]")]
      .some((item) => item.textContent.includes("my repo"))));
    await app.click(`#launch-folder-menu [data-value="remote:${machine.targets[0].id}"]`);
    await app.fill("#launch-prompt", prompt);
    await app.click("#launch-runtime");
    const options = await app.evaluate(() => [...document.querySelectorAll("#launch-runtime-menu [role=option]")]
      .map((row) => [row.dataset.value, row.getAttribute("aria-disabled")]));
    assert.equal(options.find(([name]) => name === "codex")?.[1], "true");
    assert.equal(options.find(([name]) => name === "opencode")?.[1], "true");
    await app.click('#launch-runtime-menu [data-value="claude"]');
    await app.click(".launch-send", 30000);
  } else {
    await ok(app, "POST", `/api/cards/${card}/run`, { key: "first", runtime: "claude", targetId: machine.targets[0].id,
      model: "claude-fixture-1", effort: "high", mode: "auto", prompt });
  }
  const started = await until("remote launch", () => latest(app, card));
  assert.equal(started.remote.cwd, directory);
  if (!ui) await app.openConversation(card);
  await selector(app, ".launch-banner button.primary");
  await app.click(".launch-banner button.primary");
  return started.id;
}

async function journey() {
  await installFixture();
  await desktop.build({ doubles: true });
  const assets = join(desktop.bundle, "Contents", "Resources", "relay");
  await run(join(checkout, "tools/relay.sh"), ["--verify", assets]);
  const manifest = JSON.parse(readFileSync(join(assets, "manifest.json")));
  assert.deepEqual(manifest.artifacts.map(({ target }) => target).sort(), ["linux/amd64", "linux/arm64"]);
  await run("/usr/bin/codesign", ["--verify", "--strict", "--deep", desktop.bundle]);
  pass("both Linux payloads verify inside the signed fixture bundle");

  async function launchApp() {
    currentApp = await desktop.launch({ env: { OPENAI_API_KEY: "desktop-fixture-marker" } });
    return currentApp;
  }
  let app = await launchApp();
  await ready(app);
  assert.equal(await app.evaluate(async () => (await import("/platform.js")).host), "mac");
  assert.ok((await app.environment()).names.includes("OPENAI_API_KEY"));
  const main = await profile(app);
  const card = (await ok(app, "POST", "/api/cards", { project: "", prompt: "Packaged SSH fixture" })).id;
  await selector(app, `.card-open[data-id="${card}"]`);
  await launcher(app, card);
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [data-value="add"]');
  await app.chooseFolder(desktop.folder);
  await app.wait("local folder chosen", () => document.querySelector("#launch-folder")?.textContent.includes("my repo"));
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [data-value="add-remote"]');
  await app.fill("#remote-destination", "lunar-lab-");
  await showText(app, "dialog.remote-add", lab.alias);
  assert.deepEqual(lines(sshLog), []);
  await app.fill("#remote-destination", lab.alias);
  await app.fill("#remote-directory", directory);
  await app.click("dialog.remote-add button[type=submit]");
  await app.wait("relay approval", () => [...document.querySelectorAll("dialog.remote-add button")]
    .some((button) => button.textContent === "Grant full board access and save"), null, 90000);
  await app.evaluate(() => [...document.querySelectorAll("dialog.remote-add button")]
    .find((button) => button.textContent === "Grant full board access and save").click());
  await showText(app, "dialog.remote-add", "Done");
  await app.evaluate(() => [...document.querySelectorAll("dialog.remote-add button")]
    .find((button) => button.textContent === "Done").click());
  await app.wait("setup closed", () => !document.querySelector("dialog.remote-add[open]"));
  assert.ok(lines(sshLog).length > 0, "SSH wrapper recorded no connections during setup");
  await quitAfterRemoteChoice(app);
  const copied = join(desktop.work, "source");
  cpSync(desktop.data, copied, { recursive: true });
  const startCount = lines(sshLog).length;
  app = await launchApp();
  await ready(app, main);
  const first = (await machines(app))[0];
  assert.equal(first.destination, lab.alias);
  assert.equal(first.connected, false);
  await app.click("#settings-open");
  await app.click('.settings-rail [data-section="targets"]');
  await showText(app, "#targets", lab.alias);
  await app.click("dialog.settings .dialog-strip .icon-button");
  const copy = await importBoard(app, copied);
  const imported = (await machines(app))[0];
  assert.equal(imported.destination, lab.alias);
  assert.equal(imported.launch.allowed, false);
  assert.equal(imported.consent.relay.granted, false);
  assert.equal(imported.consent.board.granted, false);
  await selector(app, `.card-open[data-id="${card}"]`);
  await sleep(1000);
  assert.equal(lines(sshLog).length, startCount);
  pass("idle cold start, Targets and import make no SSH connection; the copy retains its matching card and target without consent");

  await approveImportedTarget(app);
  const second = (await machines(app))[0];
  const readiness = async (app, machine) => (await ok(app, "POST", pathFor(machine) + "/runtimes/check")).found.runtimes;
  const before = await readiness(app, second);
  assert.deepEqual(Object.fromEntries(before.map((row) => [row.id, row.state])),
    { claude: "signed_out", codex: "missing", opencode: "missing" });
  // Use the real remote sign-in API and its fixture CLI. No provider page is opened.
  const signIn = pathFor(second) + "/runtimes/claude/signin";
  const methods = await ok(app, "GET", signIn);
  let auth = await ok(app, "POST", signIn, { action: methods.methods[0].action });
  const attempt = `/api/ssh/signins/${auth.id}`;
  const nonce = auth.nonce;
  await ok(app, "POST", attempt + "/confirm", { nonce });
  auth = await until("fixture code prompt", async () => {
    const state = await ok(app, "GET", attempt);
    assert.notEqual(state.state, "failed", JSON.stringify(state));
    return state.event?.kind === "input" && state;
  });
  await ok(app, "POST", attempt + "/open", { nonce });
  assert.deepEqual(lines(desktop.opened).map(JSON.parse), [[auth.event.url]]);
  await ok(app, "POST", attempt + "/input", { nonce, question: auth.event.question, value: "fixture-code" });
  await until("fixture sign-in", async () => (await ok(app, "GET", attempt)).state === "done");
  assert.equal((await readiness(app, second)).find((row) => row.id === "claude").state, "ready");
  pass("actual remote readiness distinguishes a signed-out fixture and missing CLIs, then confirms fixture sign-in");

  await app.quit();
  const beforeColdStart = lines(sshLog).length;
  app = await launchApp();
  await ready(app, copy);
  assert.equal((await machines(app))[0].connected, false);
  await sleep(1000);
  assert.equal(lines(sshLog).length, beforeColdStart);
  pass("cold start leaves both explicitly authorized idle profiles disconnected");

  await readiness(app, second);
  await ok(app, "POST", "/api/desktop/notifications/permission");
  await ok(app, "PUT", "/api/desktop/notifications", { input: true, finish: true });
  const sibling = await launch(app, card, second, "scen:interrupt");
  await switchTo(app, main);
  assert.equal((await readiness(app, first)).find((row) => row.id === "claude").state, "ready");
  await ok(app, "PUT", "/api/desktop/notifications", { input: true, finish: true });
  const primary = await launch(app, card, first, "scen:stream", true);
  assert.notEqual(primary, sibling);
  await showText(app, ".conversation", "First streamed message");
  await app.click(".conversation button.file-link");
  await showText(app, 'dialog[aria-labelledby="remote-file-title"] code', source);
  assert.deepEqual(await app.evaluate(() => {
    const viewer = document.querySelector("dialog.remote-file");
    return [viewer.querySelector("code").textContent, viewer.querySelectorAll("textarea, [contenteditable=true]").length];
  }), [source, 0]);
  await app.click('dialog.remote-file header button');
  pass("WKWebView launches from a picker with both folders, accepts trust and reads a Linux file in the viewer");

  const topology = async () => {
    const supervisors = (await lab.look("ps -eo args= -ww")).split("\n").filter((line) => /lunar-relay: \S+ serve /.test(line));
    const sockets = (await lab.look("find /home/lunar -name tmux.sock -type s")).trim().split("\n");
    const servers = await Promise.all(sockets.map((socket) => lab.look(`tmux -S '${socket}' list-panes -a -F '#{pid} #{pane_pid} #{pane_current_path}'`)));
    const installations = supervisors.map((line) => /--installation (\S+)/.exec(line)?.[1]);
    assert.ok(installations.every(Boolean));
    assert.equal(new Set(installations).size, 2);
    assert.equal(supervisors.length, 2);
    assert.equal(sockets.length, 2);
    assert.equal(new Set(servers.map((line) => line.trim().split(" ")[0])).size, 2);
    assert.ok(servers.every((line) => line.trim().split("\n").length === 1 && line.trim().endsWith(directory)));
    return servers.sort();
  };
  await until("two provider panes", async () => (await lab.look(`cat ${fixture}/agent-sockets`)).trim() === "absent\nabsent");
  const panes = await topology();
  assert.deepEqual(listeners([app.pid]), []);
  pass("identical aliases and card IDs run in different relay installations and tmux servers without a forwarded agent socket, local provider marker or Mac TCP listener");

  await app.fill(".composer textarea", "desktop queued once");
  await app.wait("Queue button", () => document.querySelector(".composer .send")?.getAttribute("aria-label") === "Queue");
  await app.click(".composer .send");
  await showText(app, '.input-slot[data-slot="queue"]', "desktop queued once");
  const noticeLog = join(desktop.notices, "log.jsonl");
  const beforeHide = lines(noticeLog).length;
  await desktop.reopen();
  await until("key window", async () => (await app.window()).key === 1, 10);
  await app.commandW();
  await until("hidden window", async () => (await app.window()).visible === 0, 10);
  await lab.look(`touch ${fixture}/continue`);
  const notice = await until("profile-tagged input notification", () => lines(noticeLog).slice(beforeHide)
    .map(JSON.parse).find((event) => event.op === "deliver" && event.title === "Needs your input" &&
      event.profile === main && event.card === card && event.run === primary));
  assert.equal(notice.id, `${main}:remote:${first.id}:${primary}`);
  assert.ok(notice.body.includes(lab.alias));
  await app.notificationClick(notice.card, notice.run, notice.profile);
  await until("notification reopens the window", async () => (await app.window()).visible === 1, 10);
  await showText(app, ".decision-choices", "Yes");
  await app.commandW();
  await until("window hidden during decision", async () => (await app.window()).visible === 0, 10);
  const { request } = await interaction(app, primary);
  await ok(app, "POST", `/api/runs/${primary}/requests/${request.id}`, { outcome: "Yes" });
  await until("hidden delivery", async () => (await lab.look("cat ~/.claude/projects/fake/*.jsonl")).includes("desktop queued once"));
  assert.equal((await app.window()).visible, 0);
  await desktop.reopen();
  await until("normal reopen", async () => (await app.window()).visible === 1, 10);
  pass("Command-W keeps the queue alive and the simulated notification click reopens its conversation");

  await quitAfterRemoteChoice(app);
  assert.deepEqual(await topology(), panes);
  app = await launchApp();
  await ready(app, main);
  assert.equal((await latest(app, card)).id, primary);
  await app.openConversation(card);
  await showText(app, ".conversation", "desktop queued once");
  assert.equal((await lab.look("cat ~/.claude/projects/fake/*.jsonl")).split("\n")
    .filter((line) => line.includes("desktop queued once")).length, 1);
  assert.deepEqual(await topology(), panes);
  pass("cold restart restores the synced transcript and the original panes without repeating the queued turn");

  await switchTo(app, copy);
  assert.equal((await latest(app, card)).id, sibling);
  await app.notificationClick(notice.card, notice.run, notice.profile);
  await ready(app, main);
  await showText(app, ".conversation", "desktop queued once");
  pass("notification for a matching card routes across profiles to the producing run");

  await lab.partition("on");
  await lab.disconnect();
  await until("offline run", async () => (await latest(app, card)).disconnected);
  const stopPath = `/api/runs/${primary}/end`;
  const stop = await call(app, "POST", stopPath);
  assert.deepEqual([stop.status, stop.body.error], [409, "remote_orphan_offer"]);
  const ended = await ok(app, "POST", stopPath + "/orphan", { decision: "yes" });
  assert.equal(ended.endReason, "orphaned");
  await switchTo(app, copy);
  const deletion = "/api/desktop/profiles/commands/delete";
  const target = { id: main, name: "Default" };
  const preview = await ok(app, "POST", deletion, target);
  assert.equal(preview.orphan_cleanup, true);
  const refused = await call(app, "POST", deletion, { ...target, confirm: preview.confirm });
  assert.deepEqual([refused.status, refused.body.error], [409, "orphan_cleanup_pending"]);
  const warned = await ok(app, "POST", deletion, target);
  assert.equal((await ok(app, "POST", deletion, { ...target, confirm: warned.confirm, abandon_orphans: true })).cleanup, "complete");
  await lab.partition("off");
  await ok(app, "POST", pathFor(second) + "/refresh");
  assert.equal((await latest(app, card)).id, sibling);
  await until("sibling reconciles after reconnect", async () => !(await interaction(app, sibling)).run.disconnected, 90);
  assert.deepEqual(await topology(), panes);
  await ok(app, "POST", `/api/runs/${sibling}/end`);
  await until("sibling ended", async () => (await latest(app, card)).state === "ended");
  pass("deletion refuses silent abandonment and explicit abandonment preserves the sibling's recoverable run");

  const cliRoot = join(desktop.work, "browser");
  mkdirSync(cliRoot);
  const cli = await desktop.launchCLI(cliRoot);
  if (stopping) return;
  browserLaunch = chromium.launch({ executablePath: chrome });
  const browser = await browserLaunch;
  const page = await browser.newPage();
  // The browser can reach only the local CLI, including when exercising SSH setup.
  await page.route("**/*", (route) => new URL(route.request().url()).origin === cli.url ? route.continue() : route.abort());
  await page.goto(cli.url);
  await page.locator(".new-card-button").first().click();
  await page.locator("#card-prompt").fill("Browser SSH fixture");
  await page.locator("dialog.new-card button[type=submit]").click();
  await page.locator(".card-open").click();
  await page.locator("dialog.card-detail .card-action button.primary").click();
  await page.locator("#launch-folder").click();
  await page.locator('#launch-folder-menu [data-value="add-remote"]').click();
  await page.locator("#remote-destination").fill(lab.alias);
  await page.locator("#remote-directory").fill(directory);
  await page.locator("dialog.remote-add button[type=submit]").click();
  await page.getByRole("button", { name: "Grant full board access and save" }).click({ timeout: 90000 });
  await page.getByRole("button", { name: "Done", exact: true }).click({ timeout: 90000 });
  await page.locator("#launch-prompt").fill("scen:stream");
  await page.locator(".launch-send").click({ timeout: 30000 });
  await page.getByRole("button", { name: "Trust", exact: true }).click({ timeout: 30000 });
  await page.getByRole("button", { name: "fixture source", exact: true }).click({ timeout: 30000 });
  const viewer = page.getByRole("dialog", { name: "Remote file" });
  assert.equal(await viewer.locator("code").textContent(), source);
  assert.equal(await viewer.locator("textarea, [contenteditable=true]").count(), 0);
  await viewer.getByRole("button", { name: "Close", exact: true }).click();
  await page.locator(".decision-choices").getByRole("button", { name: "Yes", exact: true }).click({ timeout: 30000 });
  await page.locator(".decision-choices").waitFor({ state: "hidden", timeout: 30000 });
  const authLog = await lab.look(`cat ${fixture}/log`);
  assert.equal(authLog.split("\n").filter((line) => /^claude \d+ auth login\b/.test(line)).length, 1);
  pass("Chromium through the real CLI sets up and launches on the lab, reads the same file, and answers a remote decision");
}

let rejectStop;
const stopped = new Promise((_, reject) => { rejectStop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => rejectStop(new Error(signal)));
const timer = setTimeout(() => rejectStop(new Error("desktop SSH journey exceeded 12 minutes")), 720000);
try {
  await Promise.race([journey(), stopped]);
} catch (error) {
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  console.log(await desktop.diagnose());
} finally {
  stopping = true;
  clearTimeout(timer);
  console.log("\nCleanup");
  try {
    const browser = await browserLaunch?.catch(() => null);
    await browser?.close();
  } catch (error) {
    check("the browser closes", false, desktop.sanitized(String(error)));
  }
  await settle();
  if (currentApp && alive(currentApp.pid)) {
    try {
      await quitAfterRemoteChoice(currentApp);
    } catch (error) {
      check("the app exits for cleanup", false, desktop.sanitized(String(error)));
    }
  }
  await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)), {
    beforeRemove: async () => {
      if (!existsSync(join(lab.dir, ".lunar-ssh-lab"))) return;
      const label = readFileSync(join(lab.dir, ".lunar-ssh-lab"), "utf8").trim();
      await lab.down();
      const containers = await run("docker", ["ps", "-aq", "--filter", `label=lunar.ssh-lab=\${label}`], { cleanup: true });
      assert.equal(containers.trim(), "");
      pass("no container of the SSH lab is left");
    },
  });
  check("no process of the run is left", desktop.processes().length === 0);
  const { files } = desktop.leftovers();
  check("no file of the run is left", files.length === 0);
  finish();
}
// An interrupted journey may still be waiting for an event after teardown.
await new Promise((resolve) => process.stdout.write("", resolve));
process.exit();

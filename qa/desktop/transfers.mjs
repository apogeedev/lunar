// Settings and folder-based CLI round trips with real stores and disposable boards.
import { execFileSync } from "node:child_process";
import { existsSync, lstatSync, mkdirSync, readdirSync, readFileSync, writeFileSync } from "node:fs";
import { basename, join } from "node:path";
import { findChrome, processesNaming, reporter, tmuxSocket } from "../smoke/harness.mjs";
import { Desktop, unsupported } from "./harness.mjs";
import { scenarioInvocation } from "./mode.mjs";

const { mode } = scenarioInvocation("transfers");
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

let chromium, chrome;
try {
  ({ chromium } = await import("../smoke/node_modules/playwright-core/index.mjs"));
  chrome = findChrome();
} catch (error) {
  console.error(`qa/desktop: transfer browser unavailable (${error.code ?? error.message}). See qa/desktop/README.md.`);
  process.exit(2);
}

const { check: report, finish } = reporter();
const check = (name, ok, detail) => report(name, ok, detail && desktop.sanitized(detail));
const step = (name) => console.log(`\n${name}`);
const profile = (app) => app.evaluate(() => document.querySelector('meta[name="lunar-profile"]')?.content);
const session = async (app) => ({ "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token });
async function profiles(app) {
  const reply = await app.request("GET", "/api/desktop/profiles", { headers: await session(app) });
  if (reply.status !== 200) throw new Error(`profiles: ${JSON.stringify(reply)}`);
  return reply.body;
}
const control = (key) => `#profiles [data-focus="${key}"]`;
const click = (app, key) => app.click(control(key));
async function settings(app) {
  if (!(await app.evaluate(() => Boolean(document.querySelector("dialog.settings[open]"))))) await app.click("#settings-open");
  await app.click('.settings-rail [data-section="profiles"]');
  await app.wait("the profile list", () => document.querySelector("#profiles .profile-row"));
}

const text = (app, selector, value) => app.wait(value, ([s, expected]) =>
  document.querySelector(s)?.textContent?.includes(expected), [selector, value]);
async function chooseImport(app, name, root) {
  await click(app, "profile-import");
  await app.fill("#profile-import-name", name);
  await click(app, "profile-import-choose");
  await app.chooseFolder(root);
}

async function confirmImport(app, name, old) {
  await click(app, "profile-confirm");
  await app.wait(`the imported board ${name}`, (before) => document.documentElement.dataset.profileReady === "true" &&
    document.querySelector('meta[name="lunar-profile"]')?.content !== before, old, 30000);
  const list = await profiles(app);
  const id = await profile(app);
  check(`${name} is the active profile`, list.active === id && list.profiles.some((entry) => entry.id === id && entry.name === name));
  return id;
}

async function exportPicker(app, id, parent) {
  await click(app, `profile-export:${id}`);
  await click(app, "profile-choose");
  await app.chooseFolder(parent);
}

function inventory(root) {
  return readdirSync(root, { recursive: true }).sort();
}

function noStages(desktop) {
  check("no transfer staging or scratch directories remain",
    !inventory(desktop.work).some((entry) => basename(entry).startsWith(".lunar-transfer-")));
}

async function http(cli, path, body, method = body ? "POST" : "GET") {
  const reply = await fetch(cli.url + path, {
    method, ...(body ? { headers: { "Content-Type": "application/json" }, body: JSON.stringify(body) } : {}),
    signal: AbortSignal.timeout(10000),
  });
  if (!reply.ok) throw new Error(`${path}: ${reply.status} ${await reply.text()}`);
  return method === "GET" || reply.status !== 204 ? reply.json() : null;
}

const cliCard = (cli, project, prompt) => http(cli, "/api/cards", { project, prompt });

async function addDesktopProject(app, name) {
  const response = await app.request("POST", "/api/projects", {
    headers: { "Content-Type": "application/json" }, body: { name },
  });
  if (response.status !== 201) throw new Error(`create project: ${JSON.stringify(response)}`);
}

async function openLauncher(app, card) {
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await app.wait("the launcher prompt", () => document.querySelector("#launch-prompt:not([readonly])"));
}

async function closeLauncher(app) {
  await app.click('dialog.launcher button[aria-label="Close"]');
  await app.wait("the launcher to close", () => !document.querySelector("dialog.launcher"));
  if (await app.evaluate(() => Boolean(document.querySelector("dialog.card-detail[open]")))) await app.click("dialog.card-detail .card-close");
}

async function verifyBoard(app, card, run, repo) {
  await app.wait("the imported project and card", (id) => document.querySelector(`section.lane[aria-label="Travel board"] .card-open[data-id="${id}"]`), card);
  await app.click(`.card-open[data-id="${card}"]`);
  await app.wait("the ended history", (id) => document.querySelector(`dialog.card-detail .history a[href*="run=${id}"]`), run);
  await app.click("dialog.card-detail .card-close");
  const saved = await app.request("GET", "/api/settings");
  check("the board retains YOLO and an available registered repository",
    saved.body.permissionMode === "yolo" && saved.body.folders.some((folder) => folder.path === repo && folder.available === true), JSON.stringify(saved.body));
}

async function browserEdit(desktop, cli) {
  const browser = await chromium.launchPersistentContext(join(desktop.work, "browser"), {
    headless: true, executablePath: chrome, env: { HOME: desktop.home, TMPDIR: desktop.work, PATH: "/usr/bin:/bin" },
    handleSIGINT: false, handleSIGTERM: false, handleSIGHUP: false, timeout: 20000,
  });
  try {
    const page = await browser.newPage();
    page.setDefaultTimeout(10000);
    await page.goto(cli.url, { timeout: 15000 });
    await page.locator('section.lane[aria-label="Travel board"]').waitFor();
    await page.locator("#settings-open").click();
    await page.locator("dialog.settings").waitFor();
    check("folder-based CLI shows one browser board with no Profiles UI",
      (await page.locator("#profiles, .profile-button, meta[name=lunar-profile]").count()) === 0 &&
      [404, 405].includes((await fetch(cli.url + "/api/desktop/profiles", { signal: AbortSignal.timeout(5000) })).status));
    await page.locator("dialog.settings .dialog-strip .icon-button").click();
    await page.locator('section.lane[aria-label="Travel board"] .new-card-button').click();
    await page.locator("#card-prompt").fill("Browser-only card");
    await page.locator("dialog.new-card button[type=submit]").click();
    await page.locator(".card-open", { hasText: "Browser-only card" }).waitFor();
  } finally {
    await browser.close();
  }
}

async function verifyRemoteHistory(app, orphan) {
  const headers = await session(app);
  const history = await app.request("GET", `/api/runs/${orphan}/events`, { headers });
  const saved = await app.request("GET", "/api/ssh/machines", { headers });
  const machine = saved.body.machines?.find((row) => row.destination === "stale-fixture-alias");
  check("offline SSH transcript is readable in the Mac app",
    history.status === 200 && JSON.stringify(history.body).includes("Offline SSH transcript"));
  check("the saved SSH alias is inert and asks for fresh approval",
    machine?.targets.some((target) => target.path === "/srv/fixture") && !machine.connected &&
    !machine.launch.allowed && !machine.consent.relay.granted && !machine.consent.board.granted);
}

async function roundTrip(desktop, app, source, sourceCard, run, orphan, repo, defaultID) {
  step("An independent import, an active export, and a browser edit of the export");
  await chooseImport(app, "Travel", source);
  await text(app, "#profiles .profile-facts", "YOLO");
  await text(app, "#profiles .profile-facts", "1 project");
  await text(app, "#profiles .profile-facts", "3 conversations");
  await text(app, "#profiles .profile-facts", "1 saved SSH folder");
  await text(app, "#profiles .profile-yolo", "without asking for permission");
  const travel = await confirmImport(app, "Travel", defaultID);
  await verifyBoard(app, sourceCard, run, repo);
  await verifyRemoteHistory(app, orphan);
  const workingTree = join(desktop.catalog, "profiles", travel, "working tree");
  mkdirSync(workingTree);
  writeFileSync(join(workingTree, "keep"), "local working tree sentinel");
  await addDesktopProject(app, "Desktop edit");

  const draft = "Unsent text edited immediately before export";
  const selected = join(desktop.work, "second repository");
  mkdirSync(selected);
  await openLauncher(app, sourceCard);
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [role=option][data-value="add"]');
  await app.chooseFolder(selected);
  await app.wait("the second repository to be selected", (path) =>
    document.querySelector("#launch-folder")?.getAttribute("aria-label")?.endsWith(`, ${path}`), selected);
  const folders = (await app.request("GET", "/api/settings")).body.folders;
  for (const path of [repo, selected]) {
    const folder = folders.find((entry) => entry.path === path);
    await app.click("#launch-folder");
    await app.click(`#launch-folder-menu [role=option][data-value="${folder.id}"]`);
  }
  await app.fill("#launch-prompt", draft);
  await closeLauncher(app);
  await settings(app);
  await exportPicker(app, travel, desktop.work);
  const exported = join(desktop.work, "Lunar export - Travel");
  await text(app, "#profiles .profile-path", exported);
  await click(app, "profile-confirm");
  await text(app, "#profiles .profile-flow [role=status]", "Exported to:");
  await text(app, "#profiles .profile-path", exported);
  await click(app, "profile-done");
  const assets = [".bdd", "board", "desktop", "runs"].flatMap((dir) => [dir, `${dir}/${dir === ".bdd" ? "bdd" : "db"}.sqlite`]);
  const actual = inventory(exported);
  check("export holds only its four private SQLite stores, without a working tree",
    JSON.stringify(actual) === JSON.stringify(assets.sort()) && actual.every((name) => {
      const entry = lstatSync(join(exported, name));
      return (entry.isFile() || entry.isDirectory()) && (entry.mode & 0o077) === 0;
    }), actual.join());
  check("export leaves the managed board's working tree in place",
    readFileSync(join(workingTree, "keep"), "utf8") === "local working tree sentinel");
  noStages(desktop);

  const cli = await desktop.launchCLI(exported);
  check("export launches as a CLI board with the desktop project",
    JSON.stringify(await http(cli, "/api/board")).includes("Desktop edit"));
  await addDesktopProject(app, "Desktop-only after export");
  check("desktop edits after export do not reach the CLI copy",
    !JSON.stringify(await http(cli, "/api/board")).includes("Desktop-only after export"));
  await browserEdit(desktop, cli);
  const token = (await http(cli, "/api/session")).token;
  const history = await fetch(cli.url + `/api/runs/${orphan}/events`, {
    headers: { "X-Lunar-Session": token }, signal: AbortSignal.timeout(10000),
  });
  check("the exported CLI serves the offline SSH transcript",
    history.ok && (await history.text()).includes("Offline SSH transcript"));
  check("browser edits to the export do not reach the desktop profile",
    !JSON.stringify((await app.request("GET", "/api/board")).body).includes("Browser-only card"));
  await cli.stop();
  const exportedBoard = join(exported, "board/db.sqlite");
  const beforeReimport = readFileSync(exportedBoard);
  await chooseImport(app, "Round Trip", exported);
  await text(app, "#profiles .profile-facts", "Included");
  await confirmImport(app, "Round Trip", travel);
  await verifyBoard(app, sourceCard, run, repo);
  await verifyRemoteHistory(app, orphan);
  await app.wait("the browser card on the reimported board", () => [...document.querySelectorAll(".card-open")].some((card) => card.textContent.includes("Browser-only card")));
  await openLauncher(app, sourceCard);
  await app.wait("the exported draft and launcher folder choice", ([draft, path]) => document.querySelector("#launch-prompt")?.value === draft &&
    document.querySelector("#launch-folder")?.getAttribute("aria-label")?.endsWith(`, ${path}`), [draft, selected]);
  await closeLauncher(app);
  check("reimport shows the browser edit, the immediately edited draft, and its launcher choice", true);
  check("reimport leaves the browser-edited export intact", readFileSync(exportedBoard).equals(beforeReimport));
}

async function journey(desktop) {
  step("Build the packaged fixture app and start a separate folder-based CLI");
  await desktop.build({ doubles: true });
  const seedBin = join(desktop.work, "seed");
  desktop.buildHelper("seed build", ["-o", seedBin, "./qa/smoke/seed"], { timeout: 180000 });
  const seed = (root, command, id) => execFileSync(seedBin, [root, command, id], {
    env: { HOME: desktop.home, PATH: `${desktop.tools}:/usr/bin:/bin`, TMPDIR: desktop.work },
    encoding: "utf8", timeout: 20000,
  }).trim();
  const source = join(desktop.work, "CLI source");
  const repo = desktop.folder;
  mkdirSync(source);
  writeFileSync(join(repo, "keep"), "repository sentinel");
  // Include extraneous files in the source so the allowlist has something to exclude.
  mkdirSync(join(source, "working tree"));
  writeFileSync(join(source, "working tree", "keep"), "source sentinel");
  const cli = await desktop.launchCLI(source);
  const { slug } = await http(cli, "/api/projects", { name: "Travel board" });
  const { id: card } = await cliCard(cli, slug, "Original CLI card");
  await http(cli, "/api/settings/permission-mode", { mode: "yolo" }, "PUT");
  seed(source, "folder", repo);
  const run = seed(source, "start", card);
  seed(source, "end", run);
  const app = await desktop.launch();
  await settings(app);
  const defaultID = await profile(app);
  await cli.stop();
  const orphan = seed(source, "orphan", card);
  await roundTrip(desktop, app, source, card, run, orphan, repo, defaultID);

  step("Check the source after independent desktop and CLI edits");
  const original = await desktop.launchCLI(source);
  const board = JSON.stringify(await http(original, "/api/board"));
  check("source still contains its own cards and neither desktop nor browser edits",
    board.includes("Original CLI card") &&
    !board.includes("Desktop edit") && !board.includes("Desktop-only after export") && !board.includes("Browser-only card"));
  await original.stop();
  check("the external repository and source working tree are kept",
    readFileSync(join(repo, "keep"), "utf8") === "repository sentinel" &&
    readFileSync(join(source, "working tree", "keep"), "utf8") === "source sentinel");
  noStages(desktop);
}

const desktop = new Desktop({ mode, temporaryDirectory: "/tmp" });
let stop;
const interrupted = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => {
  process.exitCode = 1;
  stop(new Error(`interrupted by ${signal}`));
});
const timeout = setTimeout(() => stop(new Error("the transfer journey timed out")), 8 * 60 * 1000);
try {
  await Promise.race([journey(desktop), interrupted]);
} catch (error) {
  check("the transfer journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  console.log(await desktop.diagnose());
} finally {
  clearTimeout(timeout);
  step("Cleanup");
  const sockets = desktop.roots().map(tmuxSocket);
  await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)));
  check("no process of the run is left", desktop.processes().length === 0);
  check("all tracked board sockets and servers are gone",
    sockets.every((socket) => !existsSync(socket) && processesNaming(socket).length === 0));
  const { files } = desktop.leftovers();
  check("no roots or files of the run are left", files.length === 0, desktop.sanitized(files.join()));
  finish();
}
process.exit();

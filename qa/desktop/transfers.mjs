// Settings and folder-based CLI round trips with real stores and disposable boards.
import { execFileSync } from "node:child_process";
import { cpSync, existsSync, lstatSync, mkdirSync, readdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { basename, join } from "node:path";
import { findChrome, processesNaming, reporter, tmuxSocket } from "../smoke/harness.mjs";
import { alive, checkout, Desktop, unsupported } from "./harness.mjs";
import { desktopInvocation } from "./mode.mjs";

const { mode } = desktopInvocation();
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
const closeSettings = (app) => app.click("dialog.settings .dialog-strip .icon-button");

async function settings(app, section = "profiles") {
  if (!(await app.evaluate(() => Boolean(document.querySelector("dialog.settings[open]"))))) await app.click("#settings-open");
  await app.click(`.settings-rail [data-section="${section}"]`);
  if (section === "profiles") await app.wait("the profile list", () => document.querySelector("#profiles .profile-row"));
}

const text = (app, selector, value) => app.wait(value, ([s, expected]) =>
  document.querySelector(s)?.textContent?.includes(expected), [selector, value]);
const ready = (app, id) => app.wait("the active board", (expected) => document.documentElement.dataset.profileReady === "true" &&
  document.querySelector('meta[name="lunar-profile"]')?.content === expected, id, 30000);

async function chooseImport(app, name, root) {
  await click(app, "profile-import");
  await importName(app, name);
  await app.chooseFolder(root);
}

async function importName(app, name) {
  await app.fill("#profile-import-name", name);
  await click(app, "profile-import-choose");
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
  if (parent) await app.chooseFolder(parent);
  else await app.cancelFolder();
}

const disabled = (app, key, expected) => app.wait(`${key} disabled with its reason`, ([s, reason]) => {
  const button = document.querySelector(s);
  return button?.getAttribute("aria-disabled") === "true" && button.title.includes(reason);
}, [control(key), expected]);

async function deleteCommand(app, body) {
  return app.request("POST", "/api/desktop/profiles/commands/delete", {
    headers: { ...await session(app), "Content-Type": "application/json" },
    body,
  });
}

async function refuseDelete(app, body, expected) {
  const answer = await deleteCommand(app, body);
  check(`the delete command refuses ${body.name} with ${expected}`, answer.status === 409 && answer.body.error === expected, JSON.stringify(answer));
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

function livePane(desktop, root) {
  const panes = execFileSync(join(desktop.tools, "tmux"), ["-S", tmuxSocket(root), "list-panes", "-a", "-F", "#{pane_dead}"], {
    env: { HOME: desktop.home, PATH: "/usr/bin:/bin" }, encoding: "utf8", timeout: 5000,
  });
  return panes.trim().split("\n").includes("0");
}

const cliCard = (cli, project, prompt) => http(cli, "/api/cards", { project, prompt });

async function addDesktopProject(app, name) {
  await app.click(".add-project");
  await app.fill("#project-name", name);
  await app.evaluate(() => document.querySelector("form.new-project").requestSubmit());
  await app.wait(`project ${name}`, (project) => [...document.querySelectorAll("section.lane")].some((lane) => lane.getAttribute("aria-label") === project), name);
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

async function refusedImports(desktop, app, source, running, seed, card, project) {
  step("Import cancellation and unsafe sources");
  const catalogBefore = inventory(desktop.catalog).filter((entry) => entry.startsWith("profiles/"));
  await click(app, "profile-import");
  await importName(app, "default");
  await text(app, "#profile-import-error", "already exists");
  check("duplicate name was rejected before opening a folder panel", (await app.panels()) === 0);
  await importName(app, "Refused");
  await app.cancelFolder();
  await text(app, "#profiles .profile-status", "No folder was chosen");
  await click(app, "profile-cancel");

  const refused = async (root, why) => {
    await chooseImport(app, "Refused", root);
    await text(app, "#profiles .profile-status", why);
    check(`import feedback says ${why}`, true);
    await click(app, "profile-cancel");
  };
  await refused(source, "is using this folder");
  const live = seed(source, "start", card);
  await running.stop();
  check("a fixture tmux agent remains after the CLI stopped", !alive(running.pid) && livePane(desktop, source));
  await refused(source, "have not ended");
  seed(source, "end", live);

  const empty = join(desktop.work, "empty");
  const bddOnly = join(desktop.work, "bdd only");
  mkdirSync(empty);
  mkdirSync(bddOnly);
  cpSync(join(source, ".bdd"), join(bddOnly, ".bdd"), { recursive: true });
  await refused(empty, "not a Lunar folder");
  await refused(bddOnly, "not a Lunar folder");

  const broken = join(desktop.work, "broken");
  const linked = join(desktop.work, "linked");
  cpSync(source, broken, { recursive: true });
  cpSync(source, linked, { recursive: true });
  writeFileSync(join(broken, "runs/db.sqlite"), "damaged SQLite fixture");
  rmSync(join(linked, "runs/db.sqlite"));
  symlinkSync(join(source, "runs/db.sqlite"), join(linked, "runs/db.sqlite"));
  await refused(broken, "database in this folder is damaged");
  await refused(linked, "contains links or unusual files");
  await refused(desktop.data, "belongs to Lunar");
  await chooseImport(app, "Refused", source);
  await text(app, "#profile-flow-title", "Review the folder");
  await click(app, "profile-cancel");
  await text(app, "#profiles > [role=status]", "Import cancelled");

  await chooseImport(app, "Refused", source);
  await text(app, "#profile-flow-title", "Review the folder");
  const changed = await desktop.launchCLI(source);
  await cliCard(changed, project, "Source changed during review");
  await changed.stop();
  await click(app, "profile-confirm");
  await text(app, "#profiles .profile-status", "changed");
  await click(app, "profile-cancel");
  check("failed and cancelled imports publish no profile or catalog folder",
    (await profiles(app)).profiles.length === 1 &&
    JSON.stringify(inventory(desktop.catalog).filter((entry) => entry.startsWith("profiles/"))) === JSON.stringify(catalogBefore));
  noStages(desktop);
}

async function browserEdit(desktop, cli) {
  const browser = await chromium.launchPersistentContext(join(desktop.work, "browser"), {
    executablePath: chrome, env: { HOME: desktop.home, TMPDIR: desktop.work, PATH: "/usr/bin:/bin" },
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
  await settings(app);

  await exportPicker(app, travel);
  await text(app, "#profiles .profile-status", "No folder was chosen");
  await click(app, "profile-cancel");
  await exportPicker(app, travel, desktop.work);
  const exported = join(desktop.work, "Lunar export - Travel");
  await text(app, "#profiles .profile-path", exported);
  await click(app, "profile-cancel");
  await text(app, "#profiles > [role=status]", "Export cancelled");
  check("cancelling the preview creates no output", !existsSync(exported));

  // An alias of the very board being exported is still an overlapping destination.
  const alias = join(desktop.work, "alias to Travel");
  symlinkSync(join(desktop.catalog, "profiles", travel), alias);
  await exportPicker(app, travel, alias);
  await text(app, "#profiles .profile-status", "belongs to Lunar");
  await click(app, "profile-cancel");

  await exportPicker(app, travel, desktop.work);
  await text(app, "#profiles .profile-path", exported);
  mkdirSync(exported);
  writeFileSync(join(exported, "keep"), "collision sentinel");
  await click(app, "profile-confirm");
  await text(app, "#profiles .profile-status", "Nothing was overwritten");
  check("output collision leaves the directory untouched",
    inventory(exported).join() === "keep" && readFileSync(join(exported, "keep"), "utf8") === "collision sentinel");
  noStages(desktop);
  await click(app, "profile-cancel");
  rmSync(exported, { recursive: true });
  await closeSettings(app);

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
  check("export opens the native chooser after a launcher selection", true);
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
  await closeSettings(app);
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
  await settings(app);
  await chooseImport(app, "Round Trip", exported);
  await text(app, "#profiles .profile-facts", "Included");
  const round = await confirmImport(app, "Round Trip", travel);
  await verifyBoard(app, sourceCard, run, repo);
  await verifyRemoteHistory(app, orphan);
  await app.wait("the browser card on the reimported board", () => [...document.querySelectorAll(".card-open")].some((card) => card.textContent.includes("Browser-only card")));
  await openLauncher(app, sourceCard);
  await app.wait("the exported draft and launcher folder choice", ([draft, path]) => document.querySelector("#launch-prompt")?.value === draft &&
    document.querySelector("#launch-folder")?.getAttribute("aria-label")?.endsWith(`, ${path}`), [draft, selected]);
  await closeLauncher(app);
  check("reimport shows the browser edit, the immediately edited draft, and its launcher choice", true);
  return { travel, round, exported };
}

async function removeDefault(desktop, app, data, seed, card, defaultID) {
  step("Delete guards, unrelated live agent during export, and confirmed removal");
  const travelRoot = join(desktop.catalog, "profiles", data.travel);
  const target = { id: data.travel, name: "Travel" };
  const pending = await deleteCommand(app, target);
  if (pending.status !== 200 || !pending.body.confirm) throw new Error("could not obtain a deletion confirmation for idle Travel");
  const agent = seed(travelRoot, "start", card);
  await settings(app);
  await disabled(app, `profile-delete:${data.travel}`, "agents that haven’t ended");
  await disabled(app, `profile-export:${data.travel}`, "agents that haven’t ended");
  await refuseDelete(app, { ...target, confirm: pending.body.confirm }, "profile_busy");
  await refuseDelete(app, { id: data.round, name: "Round Trip" }, "profile_active");
  check("the unrelated profile has a live fixture pane", livePane(desktop, travelRoot));

  await exportPicker(app, defaultID, desktop.work);
  const defaultCopy = join(desktop.work, "Lunar export - Default");
  await text(app, "#profiles .profile-path", defaultCopy);
  await click(app, "profile-confirm");
  await text(app, "#profiles .profile-flow [role=status]", "Exported to:");
  await text(app, "#profiles .profile-path", defaultCopy);
  check("inactive Default exports while a different board still has a live agent", existsSync(defaultCopy) && livePane(desktop, travelRoot));
  await click(app, "profile-done");
  seed(travelRoot, "end", agent);

  seed(desktop.data, "orphan", card);
  const previewDelete = async () => {
    await click(app, `profile-delete:${defaultID}`);
    await text(app, "#profile-flow-title", "Delete “Default”?");
    await text(app, "#profiles .profile-flow", "permanently deleted");
    await text(app, "#profiles .profile-flow", "exported copies are kept");
    await text(app, "#profiles .profile-flow", "sessions may still be running");
    await app.wait("Cancel focused and Delete requires opt-in", () => document.activeElement?.dataset.focus === "profile-cancel" &&
      document.querySelector('#profiles [data-focus="profile-confirm"]')?.getAttribute("aria-disabled") === "true");
  };
  await previewDelete();
  await click(app, "profile-cancel");
  check("cancelled deletion keeps Default and its files",
    existsSync(join(desktop.data, "board/db.sqlite")) && (await profiles(app)).profiles.some((entry) => entry.id === defaultID));
  await previewDelete();
  await click(app, "profile-abandon-orphans");
  await click(app, "profile-confirm");
  await text(app, "#profiles > [role=status]", "“Default” was deleted.");
  check("confirmed deletion removes Default from the catalog and disk",
    !existsSync(desktop.data) && !(await profiles(app)).profiles.some((entry) => entry.id === defaultID));

  await app.quit();
  // The fixture requires an existing private LUNAR_DESKTOP_ROOT for WebKit.
  // Default's board files were removed. Recreate only the empty fixture entry.
  mkdirSync(desktop.data, { mode: 0o700 });
  app = await desktop.launch();
  await ready(app, data.round);
  const after = await profiles(app);
  check("restart retains the active board and does not resurrect Default",
    after.profiles.length === 2 && after.profiles.every((entry) => [data.travel, data.round].includes(entry.id)) &&
    readdirSync(desktop.data).every((entry) => entry === "webkit"));
  return defaultCopy;
}

async function journey(desktop) {
  step("Build the packaged fixture app and start a separate folder-based CLI");
  await desktop.build({ doubles: true });
  const seedBin = join(desktop.work, "seed");
  execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: checkout, timeout: 180000 });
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
  await disabled(app, `profile-delete:${defaultID}`, "Switch to another profile");
  await refuseDelete(app, { id: defaultID, name: "Default" }, "profile_active");
  check("the sole profile stays present", (await profiles(app)).profiles.length === 1);
  await settings(app, "targets");
  await app.click('#targets [data-focus="add-folder"]');
  await app.chooseFolder(repo);
  await text(app, "#targets", repo);
  await settings(app);
  await refusedImports(desktop, app, source, cli, seed, card, slug);
  const orphan = seed(source, "orphan", card);
  const data = await roundTrip(desktop, app, source, card, run, orphan, repo, defaultID);
  const defaultCopy = await removeDefault(desktop, app, data, seed, card, defaultID);

  step("The originals, repositories and exported copies after restart");
  const original = await desktop.launchCLI(source);
  const board = JSON.stringify(await http(original, "/api/board"));
  check("source still contains its own cards and neither desktop nor browser edits",
    board.includes("Original CLI card") && board.includes("Source changed during review") &&
    !board.includes("Desktop edit") && !board.includes("Desktop-only after export") && !board.includes("Browser-only card"));
  await original.stop();
  const copy = await desktop.launchCLI(data.exported);
  check("the exported board still contains the browser edit",
    JSON.stringify(await http(copy, "/api/board")).includes("Browser-only card"));
  await copy.stop();
  check("external repository, source working tree and the deleted profile's export are kept",
    readFileSync(join(repo, "keep"), "utf8") === "repository sentinel" &&
    readFileSync(join(source, "working tree", "keep"), "utf8") === "source sentinel" &&
    existsSync(join(defaultCopy, "board/db.sqlite")));
  noStages(desktop);
}

const desktop = new Desktop({ mode, temporaryDirectory: "/tmp" });
let stop;
const interrupted = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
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

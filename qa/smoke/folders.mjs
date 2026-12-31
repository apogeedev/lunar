// Browser checks of Settings > Targets and the permission mode against the packaged binary. A scripted
// `osascript` alone on PATH stands in for the macOS chooser; the dialog itself
// is a manual check (see README.md).
import { spawn } from "node:child_process";
import { chmodSync, existsSync, lstatSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const binary = join(root, "bin", "lunar");
let passed = 0;
const failures = [];
function check(name, ok, detail = "") {
  if (ok) { passed++; console.log(`  ok   ${name}`); } else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
}
function findChrome() {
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
if (!existsSync(binary)) throw new Error("bin/lunar missing; run tools/build.sh");

const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-folders-")));
const bin = join(work, "bin");
const answer = join(work, "answer"); // what the chooser returns; empty cancels
const repo = join(work, "my repo");
const alias = join(work, "alias");
for (const dir of [bin, repo]) mkdirSync(dir);
writeFileSync(join(repo, "notes.txt"), "kept\n");
symlinkSync(repo, alias);
writeFileSync(join(bin, "osascript"), `#!/bin/sh
path=$(/bin/cat '${answer}')
if [ -z "$path" ]; then echo 'execution error: User canceled. (-128)' >&2; exit 1; fi
printf '%s/\\n' "$path"
`);
chmodSync(join(bin, "osascript"), 0o755);

const describe = () => JSON.stringify([repo, join(repo, "notes.txt")].map((p) => {
  const s = lstatSync(p);
  return [p, s.mode, s.mtimeMs, s.isFile() ? readFileSync(p, "utf8") : readdirSync(p)];
}));
const before = describe();

let child;
async function start() {
  child = spawn(binary, ["-addr", "127.0.0.1:0", "-data", join(work, "data")], { stdio: ["ignore", "pipe", "inherit"], env: { HOME: work, PATH: bin } });
  return new Promise((ok, fail) => {
    const timer = setTimeout(() => fail(new Error("lunar did not start")), 15000);
    let out = "";
    child.stdout.on("data", (d) => { out += d; const m = out.match(/https?:\/\/127\.0\.0\.1:\d+/); if (m) { clearTimeout(timer); ok(m[0]); } });
    child.once("exit", () => fail(new Error("lunar exited")));
  });
}
async function stop() {
  if (!child || child.exitCode !== null) return;
  const gone = new Promise((ok) => child.once("exit", ok));
  child.kill("SIGINT");
  await gone;
}

let browser;
try {
  let base = await start();
  browser = await chromium.launch({ executablePath: findChrome() });
  const page = await browser.newPage({ viewport: { width: 1280, height: 800 } });
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  const dialog = page.locator("dialog.settings[open]");
  const rows = dialog.locator(".folder-row");
  const mode = (name) => dialog.getByRole("button", { name, exact: true });
  const pressed = async (name) => await mode(name).getAttribute("aria-pressed") === "true";
  const add = dialog.getByRole("button", { name: "Add folder…" });
  const notice = dialog.locator("#targets > .settings-notice");
  const modeNotice = dialog.locator(".mode .settings-notice");
  async function openTargets() {
    await page.goto(`${base}/?runtimes=allReady`);
    if (!await dialog.count()) await page.getByRole("button", { name: "Settings" }).click();
    await dialog.getByRole("link", { name: "Targets" }).click();
    await rows.or(dialog.getByText("No folders yet.")).first().waitFor();
  }
  async function pick(path) {
    writeFileSync(answer, path);
    const done = page.waitForResponse((r) => r.url().endsWith("/api/folders/pick"));
    const reread = page.waitForResponse((r) => r.url().endsWith("/api/settings"));
    await add.click();
    await done;
    await reread;
    await page.waitForFunction(() => !document.querySelector("[data-focus='add-folder'][aria-disabled]"));
  }

  await openTargets();
  check("the rail jumps to Targets", await page.waitForFunction(() => document.querySelector(".settings-rail [data-section=targets][aria-current=true]"), null, { timeout: 3000 }).then(() => true, () => false));
  check("starts empty", await dialog.getByText("No folders yet.").count() === 1);
  check("Auto is the default", await pressed("Auto") && !await pressed("YOLO"));
  check("the mode comes first in Runtimes, without a description", await dialog.locator("#runtimes > :nth-child(2)").getByRole("group", { name: "Permission mode" }).count() === 1
    && await dialog.locator("#runtimes").getByText("For agents started from now on", { exact: true }).count() === 0);
  const copy = await dialog.textContent();
  check("the long explanations are gone", !["Agents work in these folders", "Applies to agents started from now on", "Auto: The runtime asks", "YOLO: Permits runtime actions"].some((text) => copy.includes(text)));

  await pick(repo);
  check("a path with spaces is listed by name and canonical path", await rows.count() === 1 && await rows.locator("h3").textContent() === "my repo" && await rows.locator(".folder-path").textContent() === repo);
  const badge = dialog.locator(".settings-rail [data-section=targets] .badge");
  check("the rail counts it", await badge.textContent() === "1");
  const removal = dialog.getByRole("button", { name: "Remove my repo" });
  const opacity = () => removal.evaluate((n) => getComputedStyle(n).opacity);
  await page.mouse.move(0, 0);
  const hidden = await opacity();
  await rows.hover();
  const hovered = await opacity();
  await page.mouse.move(0, 0);
  await add.focus();
  await page.keyboard.press("Tab");
  check("Remove shows on hover and on keyboard focus only", hidden === "0" && hovered === "1" && await opacity() === "1" && await removal.evaluate((n) => n === document.activeElement), `${hidden} ${hovered} ${await opacity()}`);
  await page.keyboard.press("Tab");
  const addRemote = dialog.getByRole("button", { name: "Add remote target…" });
  check("the remote add action follows the local folder controls in tab order",
    await addRemote.evaluate((n) => n === document.activeElement));
  await pick(alias);
  check("a symlink to it adds nothing", await rows.count() === 1);
  await pick("");
  check("cancelling is silent", await rows.count() === 1 && await notice.textContent() === "");
  await pick(join(work, "absent"));
  check("a missing choice is reported", await rows.count() === 1 && /can’t be opened/.test(await notice.textContent()));

  // A poll that changes the height of Runtimes while the pointer is down on a
  // Targets control must leave it under the pointer, or the release misses it.
  writeFileSync(answer, "");
  for (const { how, from, to, partly, name, request } of [
    { how: "Runtimes growing, Targets partly in view", from: "noneInstalled", to: "allReady", partly: true, name: "Add folder…", request: "POST /api/folders/pick" },
    { how: "Runtimes growing, page at the top", from: "noneInstalled", to: "allReady", name: "Add folder…", request: "POST /api/folders/pick" },
    { how: "Runtimes shrinking, page at the top", from: "allReady", to: "noneInstalled", name: "Add folder…", request: "POST /api/folders/pick" },
    { how: "Runtimes growing, Targets partly in view", from: "noneInstalled", to: "allReady", partly: true, name: "Remove my repo", request: "DELETE /api/folders/" },
    { how: "Runtimes unchanged", from: "noneInstalled", to: "noneInstalled", partly: true, name: "Add folder…", request: "POST /api/folders/pick" },
  ]) {
    const tab = await browser.newPage({ viewport: { width: 1040, height: 740 } });
    tab.on("pageerror", (e) => errors.push(String(e)));
    const sent = [];
    tab.on("request", (r) => { if (r.method() !== "GET") sent.push(`${r.method()} ${new URL(r.url()).pathname}`); });
    await tab.route("**/api/folders/*", (route) => route.request().method() === "DELETE" ? route.fulfill({ status: 204 }) : route.continue()); // keeps the folder
    await tab.clock.install();
    await tab.goto(`${base}/?runtimes=${from}`);
    const settings = tab.locator("dialog.settings[open]");
    await tab.locator("#board .matrix").waitFor();
    await tab.waitForTimeout(200);
    if (!await settings.count()) await tab.getByRole("button", { name: "Settings" }).click();
    await settings.locator(".folder-row").waitFor();
    const scroller = settings.locator(".settings-content");
    const at = () => scroller.evaluate((n) => ({
      folders: Math.round(n.querySelector("#targets").getBoundingClientRect().top - n.getBoundingClientRect().top),
      runtimes: n.querySelector("#runtimes").offsetHeight, scrollTop: n.scrollTop, padding: n.style.paddingTop,
    }));
    if (partly) {
      await scroller.hover();
      await tab.mouse.wheel(0, (await at()).folders - 50);
      for (let i = 0; i < 20 && (await at()).folders !== 50; i++) await tab.waitForTimeout(50);
    }
    const control = settings.getByRole("button", { name });
    const box = await control.boundingBox();
    const start = await at();
    await tab.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await tab.mouse.down();
    await tab.evaluate((next) => window.__runtimes.set(next), to);
    await tab.clock.fastForward(31000);
    await tab.waitForTimeout(150);
    const polled = await at();
    const moved = (await control.boundingBox()).y - box.y;
    const detail = JSON.stringify({ start, polled, moved, sent });
    check(`${how}: the poll leaves the pressed ${name} in place`, Math.abs(moved) <= 1 && Math.sign(polled.runtimes - start.runtimes) === (from === to ? 0 : to === "allReady" ? 1 : -1)
      && (partly ? start.folders === 50 : start.scrollTop === 0), detail);
    await tab.mouse.up();
    await tab.clock.runFor(100);
    await tab.waitForTimeout(150);
    check(`${how}: releasing ${name} activates it once`, sent.length === 1 && sent[0].startsWith(request), JSON.stringify(sent));
    check(`${how}: no added space is left after ${name}`, (await at()).padding === "", JSON.stringify(await at()));
    await tab.close();
  }

  await mode("YOLO").click();
  await dialog.locator("[data-focus='mode:yolo'][aria-pressed='true']").waitFor();

  await stop();
  base = await start();
  await openTargets();
  check("folder and mode survive a restart", await rows.count() === 1 && await pressed("YOLO"));

  await dialog.getByRole("button", { name: "Remove my repo" }).click();
  await dialog.getByText("No folders yet.").waitFor();
  check("removal leaves focus inside Settings", await page.evaluate(() => !!document.activeElement?.closest("dialog.settings")));
  await mode("Auto").click();
  await dialog.locator("[data-focus='mode:auto'][aria-pressed='true']").waitFor();
  await stop();
  base = await start();
  await openTargets();
  check("removal and Auto survive a restart", await rows.count() === 0 && await pressed("Auto"));
  check("the directory is untouched", describe() === before);

  await pick(repo);
  rmSync(repo, { recursive: true });
  await openTargets();
  check("a removed directory is marked unavailable", await rows.locator(".folder-path").textContent() === `missing · ${repo}`);
  await page.mouse.move(0, 0);
  check("and its Remove always shows", await opacity() === "1");
  check("and is not recreated", !existsSync(repo));

  // The reread after a write fails: the acknowledged mode must still show, and
  // Auto must be restorable. `stored` asks the server, bypassing the page.
  const stored = async () => (await (await fetch(`${base}/api/settings`)).json()).permissionMode;
  const failReads = (route) => route.fulfill({ status: 503, body: "{}" });
  async function choose(name) {
    const [written] = await Promise.all([
      page.waitForResponse((r) => r.url().endsWith("/api/settings/permission-mode"), { timeout: 5000 }),
      page.waitForResponse((r) => r.url().endsWith("/api/settings"), { timeout: 5000 }),
      mode(name).click(),
    ]);
    return written.status();
  }
  await openTargets();
  await page.route("**/api/settings", failReads);
  check("YOLO is written", await choose("YOLO") === 204);
  check("an acknowledged YOLO shows although the reread fails", await pressed("YOLO") && !await pressed("Auto"));
  await choose("Auto");
  check("Auto can then be restored", await pressed("Auto") && !await pressed("YOLO") && await stored() === "auto");

  // Changed behind the page's back: Auto still shows, and choosing it writes.
  await fetch(`${base}/api/settings/permission-mode`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "yolo" }) });
  check("the page is stale", await pressed("Auto") && await stored() === "yolo");
  await choose("Auto");
  check("choosing the shown mode overwrites the stored one", await stored() === "auto");

  // Never read at all: the mode is unknown and Auto is still offered.
  await fetch(`${base}/api/settings/permission-mode`, { method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode: "yolo" }) });
  await page.goto(`${base}/?runtimes=allReady`);
  if (!await dialog.count()) await page.getByRole("button", { name: "Settings" }).click();
  await notice.getByText("Couldn’t load your folders", { exact: false }).waitFor();
  check("an unknown mode shows neither choice", !await pressed("Auto") && !await pressed("YOLO") && /Couldn’t load the permission mode/.test(await modeNotice.textContent()));
  await choose("Auto");
  check("and Auto can be restored", await pressed("Auto") && await stored() === "auto");

  // A write that fails, with no reread to settle it, leaves the mode unknown.
  const failWrites = (route) => route.fulfill({ status: 500, body: "{}" });
  await page.route("**/api/settings/permission-mode", failWrites);
  await choose("YOLO");
  check("a failed write shows neither choice and says so", !await pressed("Auto") && !await pressed("YOLO") && /Couldn’t change the permission mode/.test(await modeNotice.textContent()));
  await page.unroute("**/api/settings/permission-mode", failWrites);
  await page.unroute("**/api/settings", failReads);

  check("Runtimes is on the same page", await dialog.getByRole("heading", { name: "Runtimes", exact: true }).count() === 1 && await dialog.getByRole("list", { name: "Detected runtimes" }).count() === 1);
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await stop();
  rmSync(work, { recursive: true, force: true });
}
console.log(`\n${passed} passed, ${failures.length} failed`);
if (failures.length) process.exit(1);

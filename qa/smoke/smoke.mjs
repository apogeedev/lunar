// Smoke test of the packaged Overview: bin/lunar, a temporary data root, a real browser.
import { spawn } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const binary = join(root, "bin", "lunar");
const shots = process.env.SMOKE_SHOTS && resolve(process.env.SMOKE_SHOTS);
if (shots) mkdirSync(shots, { recursive: true });

let passed = 0;
const failures = [];
function check(name, ok, detail = "") {
  if (ok) { passed++; console.log(`  ok   ${name}`); }
  else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
}
const step = (name) => console.log(`\n${name}`);

function findChrome() {
  const candidates = [process.env.CHROME_PATH];
  for (const base of [join(homedir(), "Library/Caches/ms-playwright"), join(homedir(), ".cache/ms-playwright")]) {
    if (!existsSync(base)) continue;
    for (const dir of readdirSync(base).filter((d) => /^chromium-\d+$/.test(d)).sort().reverse()) {
      for (const sub of ["chrome-mac-arm64/Chromium.app/Contents/MacOS/Chromium", "chrome-mac/Chromium.app/Contents/MacOS/Chromium", "chrome-linux/chrome"]) {
        candidates.push(join(base, dir, sub));
      }
    }
  }
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome");
  const found = candidates.find((p) => p && existsSync(p));
  if (!found) throw new Error("no Chromium found; set CHROME_PATH");
  return found;
}

function startServer(data) {
  const child = spawn(binary, ["-addr", "127.0.0.1:0", "-data", data], { stdio: ["ignore", "pipe", "pipe"] });
  let log = "";
  child.stderr.on("data", (d) => { log += d; });
  const url = new Promise((ok, fail) => {
    let out = "";
    child.stdout.on("data", (d) => {
      out += d;
      const m = out.match(/Lunar Overview (http:\/\/\S+)/);
      if (m) ok(m[1]);
    });
    child.on("exit", (code) => fail(new Error(`lunar exited ${code}: ${log}`)));
    setTimeout(() => fail(new Error("lunar did not start")), 15000);
  });
  const stop = () => new Promise((done) => {
    child.removeAllListeners("exit");
    child.once("exit", done);
    child.kill("SIGINT");
  });
  return { url, stop, log: () => log };
}

const count = (loc) => loc.count();
async function lane(page, name) { return page.locator(`section.lane[aria-label="${name}"]`); }
async function cell(page, laneName, column) { return page.getByRole("group", { name: `${laneName}, ${column}`, exact: true }); }

async function addProject(page, name) {
  await page.getByRole("button", { name: "+ add project" }).click();
  await page.getByLabel("Project name").fill(name);
  await page.getByLabel("Project name").press("Enter");
  await page.locator(`section.lane[aria-label="${name}"]`).waitFor();
}

if (!existsSync(binary)) throw new Error("bin/lunar missing; run make build");
const data = mkdtempSync(join(tmpdir(), "lunar-smoke-"));
let server = startServer(data);
let browser;
const description = "Ship the release notes\nSecond line with detail\n\nFourth line after a blank";
try {
  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  const page = await context.newPage();
  const pageErrors = [];
  page.on("pageerror", (e) => pageErrors.push(String(e)));
  page.on("console", (m) => { if (m.type() === "error" && !/favicon/.test(m.location().url)) pageErrors.push(`${m.text()} (${m.location().url})`); });
  let base = await server.url;

  step("Empty start");
  await page.goto(base);
  await page.getByText("No projects yet").waitFor();
  check("empty board message", true);
  check("totals read 0 projects · 0 cards", (await page.locator("#totals").textContent()) === "0 projects · 0 cards");
  check("four stage counts", (await page.locator("#stage-counts li").allTextContents()).join("|") === "Draft 0|In progress 0|In review 0|Done 0");
  check("sidebar shows Lunar and Overview", (await page.locator("nav").textContent()).includes("Overview"));
  if (shots) await page.screenshot({ path: join(shots, "empty-desktop.png") });

  step("Create two lanes");
  await addProject(page, "Alpha");
  await addProject(page, "Beta");
  check("both lanes visible", (await count(page.locator("section.lane"))) === 2);
  check("totals read 2 projects", (await page.locator("#totals").textContent()).startsWith("2 projects"));
  await page.getByRole("button", { name: "+ add project" }).click();
  await page.getByLabel("Project name").press("Enter");
  check("blank project name refused", await page.getByText("Enter a project name.").isVisible());
  await page.getByLabel("Project name").press("Escape");

  step("Create a multiline card (keyboard)");
  const alphaDraft = await cell(page, "Alpha", "Draft");
  await alphaDraft.getByRole("button", { name: "+ new card" }).click();
  const dlg = page.locator("dialog.new-card");
  await dlg.waitFor();
  check("modal names the lane", (await dlg.locator(".dialog-strip").textContent()).includes("Alpha"));
  check("prompt placeholder is “Describe the task…”", (await page.getByPlaceholder("Describe the task…").count()) === 1);
  check("prompt is focused on open", await page.locator("#card-prompt").evaluate((n) => n === document.activeElement));
  check("create disabled while blank", await page.getByRole("button", { name: "create" }).isDisabled());
  await page.locator("#card-prompt").fill("   \n ");
  check("create stays disabled for whitespace", await page.getByRole("button", { name: "create" }).isDisabled());
  await page.locator("#card-prompt").fill(description);
  check("create enabled with text", await page.getByRole("button", { name: "create" }).isEnabled());
  // Focus must stay trapped in the modal while tabbing.
  const inside = [];
  for (let i = 0; i < 6; i++) { await page.keyboard.press("Tab"); inside.push(await page.evaluate(() => document.activeElement?.closest("dialog") ? "dialog" : document.activeElement?.tagName)); }
  check("Tab never reaches the page behind the modal", inside.every((v) => v === "dialog" || v === "BODY") /* BODY: focus left to browser UI, not the page behind */, inside.join(","));
  await page.keyboard.press("Escape");
  await dlg.waitFor({ state: "detached" });
  check("Escape closes the modal", true);
  check("focus returns to “+ new card”", await alphaDraft.getByRole("button", { name: "+ new card" }).evaluate((n) => n === document.activeElement));
  check("nothing stored by a cancelled draft", (await count(page.locator(".card"))) === 0);
  await alphaDraft.getByRole("button", { name: "+ new card" }).click();
  await page.locator("#card-prompt").fill(description);
  await page.getByRole("button", { name: "create" }).click();
  await page.locator("dialog.new-card").waitFor({ state: "detached" });
  const card = page.locator(".card");
  check("card appears in Alpha / Draft", (await count(alphaDraft.locator(".card"))) === 1);
  const cardTitle = (await card.locator(".card-open").textContent()).trim();
  check("title is the prompt with whitespace collapsed", cardTitle === description.split(/\s+/).join(" "), cardTitle);
  const cardId = (await card.locator(".card-id").textContent()).trim();
  check("new card takes focus", await card.locator(".card-open").evaluate((n) => n === document.activeElement));
  check("totals read 1 card", (await page.locator("#totals").textContent()).endsWith("1 card"));

  step("Inspect details");
  await card.locator(".card-open").press("Enter");
  const detail = page.locator("dialog.card-detail");
  await detail.waitFor();
  check("breadcrumb is project / column / id", (await detail.locator(".dialog-strip .mono").first().textContent()) === `Alpha / Draft / ${cardId}`);
  check("description keeps its line breaks", (await detail.locator(".description").evaluate((n) => n.textContent)) === description);
  check("description renders multiple lines", await detail.locator(".description").evaluate((n) => getComputedStyle(n).whiteSpace.startsWith("pre")));
  if (shots) await page.screenshot({ path: join(shots, "details-desktop.png") });

  step("Move across lanes to Done using only the keyboard");
  await page.getByRole("button", { name: "Move card" }).focus();
  await page.keyboard.press("Enter");
  check("project select focused", await page.locator("#move-project").evaluate((n) => n === document.activeElement));
  await page.locator("#move-project").selectOption({ label: "Beta" });
  await page.keyboard.press("Tab");
  await page.locator("#move-column").selectOption({ label: "Done" });
  await page.keyboard.press("Tab");
  await page.keyboard.press("Tab"); // Cancel -> Move
  check("Move button reached by Tab", await page.evaluate(() => document.activeElement.textContent) === "Move");
  await page.keyboard.press("Enter");
  await detail.waitFor({ state: "detached" });
  const betaDone = await cell(page, "Beta", "Done");
  check("card now in Beta / Done", (await count(betaDone.locator(".card"))) === 1);
  check("Alpha lane is vacated", (await count(page.locator(".card-id", { hasText: cardId }))) === 1 && (await count((await lane(page, "Alpha")).locator(".card"))) === 0);
  check("moved card takes focus", await betaDone.locator(".card-open").evaluate((n) => n === document.activeElement));
  check("move is announced", (await page.locator("#toast").textContent()).includes("Moved to Beta / Done"));
  check("Done count is 1", (await page.locator("#stage-counts").textContent()).includes("Done 1"));

  step("Occupied-lane deletion is refused");
  await (await lane(page, "Beta")).getByRole("button", { name: "Delete project" }).click();
  check("occupied message shown", await page.getByText("Move or archive the remaining cards before deleting this project.").waitFor({ timeout: 3000 }).then(() => true, () => false));
  check("no confirmation dialog opened", (await count(page.locator("dialog"))) === 0);
  check("Beta lane still present", (await count(await lane(page, "Beta"))) === 1);

  step("Archive");
  if (shots) await page.screenshot({ path: join(shots, "done-desktop.png") });
  await betaDone.getByRole("button", { name: `archive ${cardId}` }).click();
  await page.locator("#toast", { hasText: "Archived" }).waitFor();
  check("“Archived” notice shown", true);
  check("card gone from board", (await count(page.locator(".card"))) === 0);
  check("totals read 0 cards", (await page.locator("#totals").textContent()).endsWith("0 cards"));
  check("archived card is no longer listed after reload", await (async () => {
    await page.reload(); await page.locator("section.lane").first().waitFor();
    return (await count(page.locator(".card"))) === 0;
  })());

  step("Delete the vacated lanes (keyboard confirm)");
  for (const name of ["Alpha", "Beta"]) {
    await (await lane(page, name)).getByRole("button", { name: "Delete project" }).click();
    const confirm = page.locator("dialog.confirm");
    await confirm.waitFor();
    check(`${name}: confirm dialog focuses Cancel`, await confirm.getByRole("button", { name: "Cancel" }).evaluate((n) => n === document.activeElement));
    await page.keyboard.press("Escape");
    await confirm.waitFor({ state: "detached" });
    check(`${name}: Escape keeps the lane`, (await count(await lane(page, name))) === 1);
    await (await lane(page, name)).getByRole("button", { name: "Delete project" }).click();
    await confirm.waitFor();
    await page.keyboard.press("Tab");
    await page.keyboard.press("Enter");
    await page.locator(`section.lane[aria-label="${name}"]`).waitFor({ state: "detached" });
    check(`${name}: deleted`, true);
  }
  await page.getByText("No projects yet").waitFor();
  check("board is empty again", true);

  step("Persistence across restart");
  await addProject(page, "Keep me");
  await (await cell(page, "Keep me", "Draft")).getByRole("button", { name: "+ new card" }).click();
  await page.locator("#card-prompt").fill("Persisted card\nwith a second line");
  await page.getByRole("button", { name: "create" }).click();
  await page.locator(".card").waitFor();
  const keptId = (await page.locator(".card-id").textContent()).trim();
  await server.stop();
  server = startServer(data);
  base = await server.url;
  await page.goto(base);
  await page.locator("section.lane").first().waitFor();
  check("project survives restart", (await count(await lane(page, "Keep me"))) === 1);
  check("card survives restart", (await page.locator(".card-id").allTextContents()).includes(keptId));
  check("archived card is still absent", (await count(page.locator(".card"))) === 1);
  await page.locator(".card-open").click();
  check("description survives restart", (await page.locator("dialog .description").textContent()) === "Persisted card\nwith a second line");
  await page.keyboard.press("Escape");

  step("Visual: narrow viewport and long title");
  await page.getByRole("button", { name: "+ new card" }).click();
  const longPrompt = "A very long unbroken title " + "supercalifragilistic".repeat(8) + " and then ordinary words that continue past any sensible card width";
  await page.locator("#card-prompt").fill(longPrompt);
  await page.getByRole("button", { name: "create" }).click();
  await page.locator(".card").nth(1).waitFor();
  check("title is cut at 72 characters", [...(await page.locator(".card-open").nth(0).textContent()).trim()].length <= 73 + 1);
  await page.setViewportSize({ width: 390, height: 800 });
  const overflow = await page.evaluate(() => ({ doc: document.documentElement.scrollWidth - innerWidth, cards: [...document.querySelectorAll(".card")].filter((c) => c.scrollWidth > c.clientWidth + 1).length }));
  check("page does not scroll sideways at 390px", overflow.doc <= 0, `overflow ${overflow.doc}px`);
  check("no card overflows its box at 390px", overflow.cards === 0, `${overflow.cards} cards`);
  if (shots) await page.screenshot({ path: join(shots, "narrow.png"), fullPage: true });
  await page.setViewportSize({ width: 1440, height: 900 });
  if (shots) await page.screenshot({ path: join(shots, "long-title-desktop.png") });

  step("Console and page errors");
  check("no uncaught errors or console errors", pageErrors.length === 0, pageErrors.join("; "));
  check("server logged nothing unexpected", server.log().trim() === "", server.log().trim());
} catch (error) {
  failures.push("harness error");
  console.log(`\nERROR ${error.stack ?? error}`);
} finally {
  await browser?.close();
  await server.stop().catch(() => {});
  rmSync(data, { recursive: true, force: true });
}

console.log(`\n${passed} checks passed, ${failures.length} failed`);
if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exit(1); }

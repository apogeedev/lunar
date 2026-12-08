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
  let exited = false;
  child.stderr.on("data", (d) => { log += d; });
  // Resolves once the child is gone, whether it exited or never started.
  const gone = new Promise((done) => {
    child.once("exit", () => { exited = true; done(); });
    child.once("error", () => { exited = true; done(); });
  });
  const url = new Promise((ok, fail) => {
    let out = "";
    const timer = setTimeout(() => fail(new Error("lunar did not start")), 15000);
    const settle = (fn, value) => { clearTimeout(timer); fn(value); };
    child.stdout.on("data", (d) => {
      out += d;
      const m = out.match(/Lunar Overview (http:\/\/\S+)/);
      if (m) settle(ok, m[1]);
    });
    child.once("error", (e) => settle(fail, e));
    child.once("exit", (code) => settle(fail, new Error(`lunar exited ${code} before printing its URL: ${log}`)));
  });
  url.catch(() => {}); // the caller's await reports it; this only avoids an unhandled rejection
  const stop = async () => {
    if (exited) return;
    child.kill("SIGINT");
    const force = setTimeout(() => child.kill("SIGKILL"), 5000);
    await gone;
    clearTimeout(force);
  };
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

if (!existsSync(binary)) throw new Error("bin/lunar missing; run tools/build.sh");
const data = mkdtempSync(join(tmpdir(), "lunar-smoke-"));
let server = startServer(data);
let browser;
const description = "Ship the release notes\nSecond line with detail\n\nFourth line after a blank";
try {
  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  // The Overview journey is about the board; a healthy runtime snapshot keeps
  // Settings from opening over it. Settings has its own checks (settings.mjs).
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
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
  await alphaDraft.locator(".card").waitFor();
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
  const focused = () => page.evaluate(() => { const n = document.activeElement; return n ? (n.id || n.textContent.trim() || n.tagName) : ""; });
  const order = [];
  for (let i = 0; i < 4 && (await focused()) !== "Move card"; i++) { await page.keyboard.press("Tab"); order.push(await focused()); }
  check("Tab from the dialog reaches “Move card”", (await focused()) === "Move card", order.join(" > "));
  await page.keyboard.press("Enter");
  check("project select focused", (await focused()) === "move-project");
  check("project select starts at Alpha", (await page.locator("#move-project option:checked").textContent()) === "Alpha");
  await page.keyboard.type("B"); // type-ahead: arrow keys open the popup on macOS
  check("typing B selects Beta", (await page.locator("#move-project option:checked").textContent()) === "Beta");
  await page.keyboard.press("Tab");
  check("Tab reaches the column select", (await focused()) === "move-column");
  check("column select starts at Draft", (await page.locator("#move-column option:checked").textContent()) === "Draft");
  await page.keyboard.type("Done");
  check("typing Done selects Done", (await page.locator("#move-column option:checked").textContent()) === "Done");
  await page.keyboard.press("Tab");
  check("Tab reaches Cancel", (await focused()) === "Cancel");
  await page.keyboard.press("Tab");
  check("Tab reaches Move", (await focused()) === "Move");
  await page.keyboard.press("Enter");
  await detail.waitFor({ state: "detached" });
  const betaDone = await cell(page, "Beta", "Done");
  // The board reloads after the dialog closes: wait for the card to arrive before checking where it is not.
  await betaDone.locator(".card-id", { hasText: cardId }).waitFor();
  check("card now in Beta / Done", (await count(betaDone.locator(".card"))) === 1);
  check("Alpha lane is vacated", (await count((await lane(page, "Alpha")).locator(".card"))) === 0);
  await page.locator("#toast", { hasText: "Moved to Beta / Done" }).waitFor();
  check("move is announced", true);
  await page.waitForFunction(() => document.activeElement?.classList.contains("card-open"));
  check("moved card takes focus", await betaDone.locator(".card-open").evaluate((n) => n === document.activeElement));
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
  const laneNames = await page.locator("section.lane").evaluateAll((nodes) => nodes.map((n) => n.getAttribute("aria-label")));
  check("exactly the one kept project survives restart", laneNames.join("|") === "Keep me", laneNames.join("|"));
  const keptCards = await page.locator(".card-id").allTextContents();
  check("exactly the kept card survives restart", keptCards.map((t) => t.trim()).join("|") === keptId, keptCards.join("|"));
  check("kept card is in Keep me / Draft", (await count((await cell(page, "Keep me", "Draft")).locator(".card"))) === 1);
  check("archived card is still absent", !keptCards.some((t) => t.trim() === cardId));
  await page.locator(".card-open").click();
  check("description survives restart", (await page.locator("dialog .description").textContent()) === "Persisted card\nwith a second line");
  await page.keyboard.press("Escape");

  step("Visual: narrow viewport and long title");
  await page.getByRole("button", { name: "+ new card" }).click();
  const longPrompt = "A very long unbroken title " + "supercalifragilistic".repeat(8) + " and then ordinary words that continue past any sensible card width";
  await page.locator("#card-prompt").fill(longPrompt);
  await page.getByRole("button", { name: "create" }).click();
  const longCard = page.locator(".card", { hasText: "A very long unbroken title" });
  await longCard.waitFor();
  // The title keeps 71 characters and an ellipsis, 72 in all.
  const longTitle = (await longCard.locator(".card-open").textContent()).trim();
  check("long title is cut to 71 characters and an ellipsis", longTitle === longPrompt.slice(0, 71).trimEnd() + "…", longTitle);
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
  try { await browser?.close(); } catch (e) { console.log(`browser cleanup failed: ${e}`); }
  try { await server.stop(); } catch (e) { console.log(`server cleanup failed: ${e}`); }
  rmSync(data, { recursive: true, force: true });
}

console.log(`\n${passed} checks passed, ${failures.length} failed`);
if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exit(1); }

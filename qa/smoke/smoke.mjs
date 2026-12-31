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
const laneNames = async (page) => (await page.locator("section.lane").evaluateAll((nodes) => nodes.map((n) => n.getAttribute("aria-label")))).join("|");
async function cell(page, laneName, column) { return page.getByRole("group", { name: `${laneName}, ${column}`, exact: true }); }

async function addProject(page, name) {
  await page.getByRole("button", { name: "Add project" }).click();
  await page.getByLabel("New project").fill(name);
  await page.getByLabel("New project").press("Enter");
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
  const healthy = (target) => target.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  await healthy(context);
  const page = await context.newPage();
  const pageErrors = [];
  let refusedUndoPath;
  page.on("pageerror", (e) => pageErrors.push(String(e)));
  page.on("console", (m) => {
    const { url } = m.location();
    if (m.type() !== "error" || /favicon/.test(url)) return;
    // The injected 503 is logged by both Chromium and the Undo handler.
    if (refusedUndoPath && (
      (url.endsWith(refusedUndoPath) && m.text() === "Failed to load resource: the server responded with a status of 503 (Service Unavailable)") ||
      (url.endsWith("/board.js") && m.text().split("\n", 1)[0] === `Error: ${refusedUndoPath}: 503`)
    )) return;
    pageErrors.push(`${m.text()} (${url})`);
  });
  let base = await server.url;

  step("Empty start");
  await page.goto(base);
  await page.locator("section.lane").first().waitFor();
  check("only Unassigned is shown", (await laneNames(page)) === "Unassigned");
  check("totals read 0 projects · 0 cards", (await page.locator("#totals").textContent()) === "0 projects · 0 cards");
  check("four column counts", (await page.locator(".columns .count").allTextContents()).join("|") === "0|0|0|0");
  check("sidebar shows Lunar and Overview", (await page.locator("nav").textContent()).includes("Overview"));
  if (shots) await page.screenshot({ path: join(shots, "empty-desktop.png") });

  step("Create two lanes");
  await addProject(page, "Alpha");
  await addProject(page, "Beta");
  check("both lanes follow Unassigned", (await laneNames(page)) === "Unassigned|Alpha|Beta", await laneNames(page));
  check("totals read 2 projects", (await page.locator("#totals").textContent()).startsWith("2 projects"));
  await page.getByRole("button", { name: "Add project" }).click();
  await page.getByLabel("New project").press("Enter");
  check("blank project name refused", await page.getByText("Enter a project name.").isVisible());
  const projectField = page.getByLabel("New project");
  await projectField.fill("Cancelled project");
  await projectField.press("Escape");
  check("Escape discards the typed project", !(await projectField.isVisible()) && (await laneNames(page)) === "Unassigned|Alpha|Beta");

  step("Create a multiline card (keyboard)");
  const alphaDraft = await cell(page, "Alpha", "Draft");
  await alphaDraft.getByRole("button", { name: "New card" }).click();
  const dlg = page.locator("dialog.new-card");
  await dlg.waitFor();
  check("modal names the lane", (await dlg.locator(".dialog-strip").textContent()).includes("Alpha"));
  check("prompt placeholder is “Describe the task…”", (await page.getByPlaceholder("Describe the task…").count()) === 1);
  check("prompt is focused and keeps the text-field outline on mouse open", await page.locator("#card-prompt").evaluate((node) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === "solid" && getComputedStyle(node).outlineWidth === "2px"));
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
  check("focus returns to “New card”", await alphaDraft.getByRole("button", { name: "New card" }).evaluate((n) => n === document.activeElement));
  check("nothing stored by a cancelled draft", (await count(page.locator(".card"))) === 0);
  await alphaDraft.getByRole("button", { name: "New card" }).click();
  const prompt = description + "\n\n# Plan\n\n- first\n- second `code`";
  await page.locator("#card-prompt").fill(prompt);
  await page.getByRole("button", { name: "create" }).click();
  await page.locator("dialog.new-card").waitFor({ state: "detached" });
  const card = page.locator(".card");
  await alphaDraft.locator(".card").waitFor();
  check("card appears in Alpha / Draft", (await count(alphaDraft.locator(".card"))) === 1);
  const cardTitle = (await card.locator(".card-open").textContent()).trim();
  check("title is the prompt with whitespace collapsed", cardTitle === prompt.split(/\s+/).join(" ").slice(0, 71).trimEnd() + "…", cardTitle);
  const cardId = (await card.locator(".card-id").textContent()).trim();
  check("new card takes focus", await card.locator(".card-open").evaluate((n) => n === document.activeElement));
  check("totals read 1 card", (await page.locator("#totals").textContent()).endsWith("1 card"));

  step("Inspect details");
  const cardOpen = card.locator(".card-open");
  const detail = page.locator("dialog.card-detail");
  // Chromium can treat focus as keyboard-visible after typing, which Lunar
  // ignores for navigation. Model a WebKit click that leaves no focused opener.
  await page.evaluate(() => document.activeElement.blur());
  await page.keyboard.press("a");
  await cardOpen.evaluate((node) => node.click());
  await detail.waitFor();
  const close = detail.locator(".card-close");
  const closeFocus = await close.evaluate((node) => ({
    focused: node === document.activeElement,
    visible: node.matches(":focus-visible"),
    outline: getComputedStyle(node).outlineStyle,
  }));
  check("the automatic Close focus matches :focus-visible but draws no ring after a pointer open",
    closeFocus.focused && closeFocus.visible && closeFocus.outline === "none", JSON.stringify(closeFocus));
  await page.keyboard.press("Escape");
  await detail.waitFor({ state: "detached" });
  const cardRing = (style) => cardOpen.evaluate((node, expected) =>
    node === document.activeElement && getComputedStyle(node, "::after").outlineStyle === expected, style);
  check("Escape restores the card without a ring after a pointer open", await cardRing("none"));
  await page.keyboard.press("Shift+Tab");
  await page.keyboard.press("Tab");
  check("Tab draws the card's ring on its pseudo-element", await cardRing("solid"));
  await cardOpen.press("Enter");
  await detail.waitFor();
  check("opening by keyboard draws the ring on Close", await close.evaluate((node) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === "solid"));
  await page.keyboard.press("Tab");
  const body = detail.locator(".dialog-body");
  const bodyRing = (style) => body.evaluate((node, expected) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === expected, style);
  check("Tab draws the ring on the scrollable details body", await bodyRing("solid"));
  // Cancel the pointer default so focus stays on that same scroll area.
  await body.evaluate((node) => node.addEventListener("mousedown", (event) => event.preventDefault(), { once: true }));
  await body.click({ position: { x: 1, y: 1 } });
  check("a pointer press clears the ring even when focus stays", await bodyRing("none"));
  await page.keyboard.press("Shift+Tab");
  check("the next Tab draws the ring again", await close.evaluate((node) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === "solid"));
  check("breadcrumb is project / column / id", (await detail.locator(".breadcrumb").textContent()) === `Alpha / Draft / ${cardId}`);
  const toggle = detail.getByRole("button", { name: "Description" });
  const descriptionBody = detail.locator("#card-description");
  check("description starts closed with an expand label", (await toggle.getAttribute("aria-expanded")) === "false"
    && (await toggle.locator(".section-action").textContent()) === "expand" && !(await descriptionBody.isVisible()));
  await toggle.press("Space");
  check("Space expands it", (await toggle.getAttribute("aria-expanded")) === "true" && await descriptionBody.isVisible());
  check("description keeps its line breaks", (await detail.locator(".markdown > p").allTextContents()).join("\n\n") === description);
  check("description renders multiple lines", await detail.locator(".markdown p").first().evaluate((n) => getComputedStyle(n).whiteSpace.startsWith("pre")));
  const markdown = detail.locator(".markdown");
  check("the heading, list and inline code render", (await markdown.locator("h3").textContent()) === "Plan"
    && (await markdown.locator("li").allTextContents()).join("|") === "first|second code"
    && (await markdown.locator("li code").textContent()) === "code");
  if (shots) await page.screenshot({ path: join(shots, "details-desktop.png") });

  const inset = await toggle.evaluate((n) => n.getBoundingClientRect().right - n.querySelector(".section-action").getBoundingClientRect().right);
  check("its collapse label sits at the right edge", inset >= 0 && inset <= 16, String(inset));
  await toggle.press("Enter");
  check("Enter collapses it", (await toggle.getAttribute("aria-expanded")) === "false" && !(await detail.locator(".markdown").isVisible()));
  await toggle.click();
  check("a click expands it", (await toggle.getAttribute("aria-expanded")) === "true" && await detail.locator(".markdown").isVisible());
  check("no Notes section without notes", (await detail.getByRole("button", { name: "Notes" }).count()) === 0);
  check("a draft has no conversations", await detail.getByText("No conversations yet").isVisible());
  check("Refine is the only action", (await detail.locator(".primary").allTextContents()).join() === "Refine");
  await page.keyboard.press("Escape");
  await detail.waitFor({ state: "detached" });
  check("Escape returns focus to the card", await card.locator(".card-open").evaluate((n) => n === document.activeElement));

  await card.locator(".card-open").click();
  check("description starts closed again when the card reopens", (await toggle.getAttribute("aria-expanded")) === "false" && !(await descriptionBody.isVisible()));
  check("a mouse click opens details with no ring on Close", await close.evaluate((node) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === "none"));
  await detail.locator(".card-close").click();
  await detail.waitFor({ state: "detached" });
  check("clicking Close returns focus to the card without a ring", await cardRing("none"));

  step("Click outside a modal");
  await card.locator(".card-open").click();
  await detail.waitFor();
  await page.mouse.click(5, 5);
  await detail.waitFor({ state: "detached" });
  check("an outside click closes the details", true);
  check("and returns focus to the card", await card.locator(".card-open").evaluate((n) => n === document.activeElement));
  await alphaDraft.getByRole("button", { name: "New card" }).dblclick();
  await page.waitForTimeout(100);
  check("a double click on “New card” leaves its modal open", await dlg.isVisible());
  await page.mouse.click(5, 5);
  await dlg.waitFor({ state: "detached" });
  {
    // Card details open after a read, so the rest of the double click can land
    // outside them.
    await page.evaluate(() => {
      window.clicks = [];
      addEventListener("click", (e) => window.clicks.push(`${e.target.matches("dialog") ? "dialog" : "page"} ${e.detail}`), true);
    });
    const at = await card.boundingBox();
    // The modal is narrowed so that it does not cover the card.
    const narrow = await page.addStyleTag({ content: "dialog.card-detail { width: 300px; }" });
    await page.mouse.click(at.x + 4, at.y + at.height / 2);
    await detail.waitFor();
    await page.mouse.down({ clickCount: 2 });
    await page.mouse.up({ clickCount: 2 });
    await page.waitForTimeout(100);
    const clicks = await page.evaluate(() => window.clicks.join());
    check("nor does a double click on a card close its details", clicks === "page 1,dialog 2" && await detail.isVisible(), clicks);
    await page.mouse.click(5, 5);
    await detail.waitFor({ state: "detached" });
    await narrow.evaluate((n) => n.remove());
  }
  {
    // Two quick taps on one spot count as a double click, even with a modal
    // closed and another opened by key between them.
    const touch = await browser.newContext({ viewport: { width: 1440, height: 900 }, hasTouch: true });
    await healthy(touch);
    const tab = await touch.newPage();
    tab.on("pageerror", (e) => pageErrors.push(String(e)));
    await tab.goto(base);
    const add = (await cell(tab, "Alpha", "Draft")).getByRole("button", { name: "New card" });
    const modal = tab.locator("dialog.new-card");
    await tab.waitForLoadState("networkidle");
    await tab.evaluate(() => {
      window.taps = [];
      addEventListener("click", (e) => { if (e.target.matches("dialog")) window.taps.push(e.detail); }, true);
    });
    await add.click();
    await modal.waitFor();
    await tab.touchscreen.tap(5, 5);
    await tab.keyboard.press("Enter");
    await tab.touchscreen.tap(5, 5);
    await tab.waitForTimeout(100);
    const taps = await tab.evaluate(() => window.taps.join());
    check("the second of two quick taps closes a modal reopened by key between them", taps === "1,2" && await modal.count() === 0, `click counts ${taps}`);
    await touch.close();
  }
  await card.locator(".card-open").click();
  await detail.waitFor();
  // The details have no padding of their own, so this gives them some.
  await detail.evaluate((n) => { n.style.padding = "20px"; });
  const box = await detail.boundingBox();
  await page.mouse.click(box.x + 8, box.y + 8);
  await page.waitForTimeout(100);
  check("a click on the padding does not close it", await detail.isVisible());
  const drag = async (from, to) => {
    await page.mouse.move(...from);
    await page.mouse.down();
    await page.mouse.move(...to, { steps: 5 });
    await page.mouse.up();
    await page.waitForTimeout(100);
  };
  const within = [box.x + box.width / 2, box.y + box.height / 2];
  await drag(within, [5, 5]);
  check("nor does a drag from inside to outside", await detail.isVisible());
  await drag([5, 5], within);
  check("nor one from outside to inside", await detail.isVisible());
  await page.mouse.click(5, 5);
  await detail.waitFor({ state: "detached" });

  step("Drag across lanes to Done");
  const betaDone = await cell(page, "Beta", "Done");
  await card.dragTo(betaDone);
  // The board reloads after the drop: wait for the card to arrive before checking where it is not.
  await betaDone.locator(".card-id", { hasText: cardId }).waitFor();
  check("card now in Beta / Done", (await count(betaDone.locator(".card"))) === 1);
  check("Alpha lane is vacated", (await count((await lane(page, "Alpha")).locator(".card"))) === 0);
  const toast = page.locator("#toast");
  await toast.filter({ hasText: "Moved to Beta / Done" }).waitFor({ state: "attached" });
  check("move is announced", (await toast.getAttribute("role")) === "status" && await toast.evaluate((n) => getComputedStyle(n).display !== "none" && getComputedStyle(n).visibility === "visible"));
  const hidden = () => toast.evaluate((n) => n.offsetWidth <= 1 && n.offsetHeight <= 1 && getComputedStyle(n).clipPath === "inset(50%)");
  check("but shows no toast", await hidden());
  await page.waitForFunction(() => document.activeElement?.classList.contains("card-open"));
  check("moved card takes focus", await betaDone.locator(".card-open").evaluate((n) => n === document.activeElement));
  check("Done count is 1", (await page.locator(".columns .count").last().textContent()) === "1");

  step("Archive");
  if (shots) await page.screenshot({ path: join(shots, "done-desktop.png") });
  const archiveButton = betaDone.getByRole("button", { name: `Archive ${cardId}`, exact: true });
  const archivedNotice = toast.filter({ hasText: "Archived" });
  const undo = (notice) => notice.getByRole("button", { name: "Undo", exact: true });
  const restoredId = betaDone.locator(".card-id", { hasText: cardId });
  await archiveButton.click();
  await archivedNotice.waitFor();
  check("“Archived” notice shown", !(await hidden()));
  check("card gone from board", (await count(page.locator(".card"))) === 0);
  check("totals read 0 cards", (await page.locator("#totals").textContent()).endsWith("0 cards"));

  await undo(archivedNotice).click();
  await restoredId.waitFor();
  check("Undo restores the card to Beta / Done", (await restoredId.textContent()).trim() === cardId);
  check("Undo restores the total to 1 card", (await page.locator("#totals").textContent()).endsWith("1 card"));
  check("the restored card takes focus", await betaDone.locator(".card-open").evaluate((n) => n === document.activeElement));
  check("Undo clears the archive notice", (await toast.textContent()).trim() === "");
  await page.reload();
  await restoredId.waitFor();
  check("the restored card stays in Beta / Done after reload", (await restoredId.textContent()).trim() === cardId);

  await archiveButton.click();
  const unarchivePath = `/api/cards/${encodeURIComponent(cardId)}/unarchive`;
  const unarchiveRoute = `**${unarchivePath}`;
  await page.route(unarchiveRoute, (route) => route.fulfill({ status: 503, json: { error: "internal" } }), { times: 1 });
  const failedNotice = toast.filter({ hasText: "Couldn’t undo archive. Try again." });
  refusedUndoPath = unarchivePath;
  try {
    await undo(archivedNotice).click();
    await failedNotice.waitFor();
    check("a failed Undo shows “Couldn’t undo archive. Try again.”", await failedNotice.isVisible());
    check("a failed Undo leaves the card off the board", (await count(page.locator(".card"))) === 0);
  } finally {
    refusedUndoPath = undefined;
    await page.unroute(unarchiveRoute);
  }
  await undo(failedNotice).click();
  await restoredId.waitFor();
  check("Undo in the failure notice restores the card", (await restoredId.textContent()).trim() === cardId);

  // Hold the server's archive response until the dialog has its own notice region.
  let releaseArchive;
  const archiveHeld = new Promise((resolve) => { releaseArchive = resolve; });
  await page.route(`**/api/cards/${encodeURIComponent(cardId)}/archive`, async (route) => {
    const response = await route.fetch();
    await archiveHeld;
    await route.fulfill({ response });
  }, { times: 1 });
  try {
    await archiveButton.click();
    await alphaDraft.getByRole("button", { name: "New card" }).click();
    await dlg.waitFor();
  } finally {
    releaseArchive();
  }
  const dialogNotice = dlg.locator(".toast", { hasText: "Archived" });
  await undo(dialogNotice).waitFor();
  check("the open dialog receives the archive notice and Undo", await dialogNotice.isVisible());
  await page.keyboard.press("Escape");
  await dlg.waitFor({ state: "detached" });
  await undo(archivedNotice).click();
  await restoredId.waitFor();
  check("Undo from the page notice restores the card after the dialog closes", (await restoredId.textContent()).trim() === cardId);

  await archiveButton.click();
  await archivedNotice.waitFor();
  check("the card finishes the step archived", (await count(page.locator(".card"))) === 0);
  check("archived card is no longer listed after reload", await (async () => {
    await page.reload(); await page.locator("section.lane").first().waitFor();
    return (await count(page.locator(".card"))) === 0;
  })());

  step("Remove the vacated lanes");
  for (const name of ["Alpha", "Beta"]) {
    await page.getByRole("button", { name: `Archive project ${name}` }).press("Enter");
    await (await lane(page, name)).waitFor({ state: "detached" });
  }
  check("only Unassigned is left", (await laneNames(page)) === "Unassigned", await laneNames(page));

  step("Persistence across restart");
  await addProject(page, "Keep me");
  await (await cell(page, "Keep me", "Draft")).getByRole("button", { name: "New card" }).click();
  await page.locator("#card-prompt").fill("Persisted card\nwith a second line");
  await page.getByRole("button", { name: "create" }).click();
  await page.locator(".card").waitFor();
  const keptId = (await page.locator(".card-id").textContent()).trim();
  await server.stop();
  server = startServer(data);
  base = await server.url;
  await page.goto(base);
  await page.locator("section.lane").first().waitFor();
  check("exactly the one kept project survives restart", (await laneNames(page)) === "Unassigned|Keep me", await laneNames(page));
  const keptCards = await page.locator(".card-id").allTextContents();
  check("exactly the kept card survives restart", keptCards.map((t) => t.trim()).join("|") === keptId, keptCards.join("|"));
  check("kept card is in Keep me / Draft", (await count((await cell(page, "Keep me", "Draft")).locator(".card"))) === 1);
  check("archived card is still absent", !keptCards.some((t) => t.trim() === cardId));
  await page.locator(".card-open").click();
  check("description survives restart", (await page.locator("dialog .markdown").textContent()) === "Persisted card\nwith a second line");
  await page.keyboard.press("Escape");

  step("Visual: narrow viewport and long title");
  await (await cell(page, "Keep me", "Draft")).getByRole("button", { name: "New card" }).click();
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

  step("Unsent New card text");
  {
    // A page of its own, as the failures below are logged to its console.
    const tab = await context.newPage();
    tab.on("pageerror", (e) => pageErrors.push(String(e)));
    const modal = tab.locator("dialog.new-card");
    const field = tab.locator("#card-prompt");
    const create = modal.getByRole("button", { name: "create" });
    const cancel = modal.getByRole("button", { name: "cancel" });
    const outside = () => tab.mouse.click(5, 5);
    const ready = async () => {
      await tab.locator("section.lane").first().waitFor();
      await tab.waitForLoadState("networkidle");
    };
    const compose = async (name) => {
      await (await cell(tab, name, "Draft")).getByRole("button", { name: "New card" }).click();
      await modal.waitFor();
    };
    const closed = () => modal.waitFor({ state: "detached" });
    const shown = () => field.inputValue();
    const leave = {
      "an outside click": outside,
      Escape: () => tab.keyboard.press("Escape"),
      "×": () => modal.getByRole("button", { name: "Close" }).click(),
    };
    await tab.goto(base);
    await ready();
    for (const [name, close] of Object.entries(leave)) {
      await compose("Keep me");
      await field.fill(`Left by ${name}\n  indented`);
      await close();
      await closed();
      check(`focus returns to “New card” after ${name}`, await (await cell(tab, "Keep me", "Draft")).getByRole("button", { name: "New card" }).evaluate((n) => n === document.activeElement));
      await compose("Keep me");
      check(`text left by ${name} is back`, (await shown()) === `Left by ${name}\n  indented` && await create.isEnabled(), await shown());
      await outside();
      await closed();
    }
    await compose("Unassigned");
    check("Unassigned has its own text", (await shown()) === "" && await create.isDisabled());
    await field.fill("For no project");
    await outside();
    await closed();
    await tab.reload();
    await ready();
    await compose("Keep me");
    check("the text survives a reload", (await shown()) === "Left by ×\n  indented" && await create.isEnabled(), await shown());

    let answer;
    const answered = new Promise((done) => { answer = done; });
    const refuse = async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      await answered;
      await route.fulfill({ status: 500, json: { error: "internal" } });
    };
    await tab.route("**/api/cards", refuse);
    await create.click();
    await outside();
    await outside();
    check("an ignored outside click leaves focus in the field", await field.evaluate((n) => n === document.activeElement));
    await tab.keyboard.press("Escape");
    await tab.waitForTimeout(100);
    check("no outside click closes it while a card is created, nor Escape after one", await modal.isVisible() && await create.isDisabled());
    answer();
    await modal.getByText("Couldn’t create card. Try again.").waitFor();
    await outside();
    await closed();
    await tab.unroute("**/api/cards", refuse);
    await compose("Keep me");
    check("a failed create keeps the text", (await shown()) === "Left by ×\n  indented");
    await create.click();
    await closed();
    await tab.locator(".card", { hasText: "Left by ×" }).waitFor();
    await compose("Keep me");
    check("a successful create clears it", (await shown()) === "" && await create.isDisabled());
    await outside();
    await closed();
    await compose("Unassigned");
    check("and leaves the other project's text", (await shown()) === "For no project");
    await cancel.click();
    await closed();
    await compose("Unassigned");
    check("cancel discards it", (await shown()) === "");
    await field.fill("Saved earlier");
    await outside();
    await closed();

    // The instance, and with it the saved text, is not known until the settings are read.
    let release;
    const hold = async () => {
      const held = new Promise((done) => { release = done; });
      await tab.unroute("**/api/settings");
      await tab.route("**/api/settings", async (route) => { await held; await route.continue(); });
      await tab.reload();
      await tab.locator("section.lane").first().waitFor();
      await compose("Unassigned");
    };
    await hold();
    check("the modal opens before the saved text is known", (await shown()) === "" && await field.isEditable());
    release();
    check("which then fills the untouched field", await tab.waitForFunction(() => document.querySelector("#card-prompt").value === "Saved earlier", null, { timeout: 5000 }).then(() => true, () => false) && await create.isEnabled());
    await hold();
    // Typed with the mouse already down outside, so the press found an empty field.
    await tab.mouse.move(5, 5);
    await tab.mouse.down();
    await tab.keyboard.type("Typed first");
    await tab.mouse.up();
    await tab.waitForTimeout(100);
    check("text typed between the press and release of an outside click keeps the modal open", await modal.isVisible() && (await shown()) === "Typed first");
    await outside();
    await tab.waitForTimeout(100);
    check("an outside click is ignored while the text cannot be kept", await modal.isVisible());
    release();
    await tab.waitForFunction(() => Object.values(localStorage).some((v) => v.includes("Typed first")), null, { timeout: 5000 }).catch(() => {});
    check("late text does not replace what was typed", (await shown()) === "Typed first");
    await outside();
    await closed();
    await hold();
    await field.fill("Typed and left");
    await tab.keyboard.press("Escape");
    await closed();
    await compose("Keep me");
    check("text not yet stored stays with its project", (await shown()) === "" && await create.isDisabled());
    await modal.getByRole("button", { name: "Close" }).click();
    await closed();
    await compose("Unassigned");
    check("text not yet stored is back on reopening, with create enabled", (await shown()) === "Typed and left" && await create.isEnabled(), await shown());
    await outside();
    await tab.waitForTimeout(100);
    check("and an outside click is still ignored", await modal.isVisible());
    await modal.getByRole("button", { name: "Close" }).click();
    await closed();
    release();
    await tab.waitForFunction(() => Object.values(localStorage).some((v) => v.includes("Typed and left")), null, { timeout: 5000 }).catch(() => {});
    await compose("Unassigned");
    check("text left by Escape before then is kept too", (await shown()) === "Typed and left");
    await outside();
    await closed();
    await hold();
    await field.fill("Dropped");
    await cancel.click();
    await closed();
    await compose("Unassigned");
    check("a cancel before then leaves the reopened field empty", (await shown()) === "" && await create.isDisabled());
    release();
    await tab.waitForFunction(() => !Object.values(localStorage).some((v) => v.includes("Typed and left")), null, { timeout: 5000 }).catch(() => {});
    check("and the stored text does not come back", (await shown()) === "" && await tab.evaluate(() => !Object.values(localStorage).some((v) => v.includes("Typed and left"))));
    await outside();
    await closed();

    await tab.unroute("**/api/settings");
    await tab.addInitScript(() => Object.defineProperty(window, "localStorage", { get() { throw new Error("denied"); } }));
    await tab.reload();
    await ready();
    await compose("Keep me");
    await field.fill("Held in the page");
    await outside();
    await closed();
    await compose("Keep me");
    check("without storage the text lasts as long as the page", (await shown()) === "Held in the page" && await create.isEnabled());
    await tab.close();
  }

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

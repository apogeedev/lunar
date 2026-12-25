// The open Overview follows outside changes: bin/lunar, the bdd CLI on its
// temporary data root, and a real browser that is never reloaded.
import { execFileSync } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

// The documented 5 second interval, with slack for the request itself.
const WITHIN = 7000;

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const sleep = (ms) => new Promise((r) => setTimeout(r, ms));

const data = mkdtempSync(join(tmpdir(), "lunar-refresh-"));
// BDD_WORKSPACE names the temporary root, so no other tracker can be reached.
const bdd = (...args) => execFileSync("bdd", ["--actor", "smoke", ...args], { env: { PATH: process.env.PATH, HOME: data, BDD_WORKSPACE: data }, cwd: data, encoding: "utf8" });

let server, browser;
try {
  server = await startLunar(data, { PATH: "", HOME: data });
  const api = async (path, body, method = body && "POST") => {
    const response = await fetch(server.url + path, { method, body: body && JSON.stringify(body) });
    if (!response.ok) throw new Error(`${path}: ${response.status}`);
    return response.status === 204 ? null : response.json();
  };
  const atlas = (await api("/api/projects", { name: "Atlas" })).slug;
  const make = async (prompt) => (await api("/api/cards", { project: atlas, prompt })).id;
  const first = await make("First Atlas card");
  const second = await make("Second Atlas card");

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 900, height: 500 } });
  // A healthy runtime snapshot keeps Settings from opening over the board.
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const cell = (column) => page.getByRole("group", { name: `Atlas, ${column}`, exact: true });
  const card = (id) => page.locator(`.card-open[data-id="${id}"]`);
  const inColumn = (id, column) => cell(column).locator(`.card-open[data-id="${id}"]`);
  const arrives = (id, column, ms = WITHIN) => inColumn(id, column).waitFor({ timeout: ms }).then(() => true, () => false);
  const counts = async () => (await page.locator(".columns .count").allTextContents()).join("|");
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
  const scroll = () => page.locator("#board").evaluate((n) => `${n.scrollLeft},${n.scrollTop}`);
  await card(first).waitFor();
  await page.evaluate(() => { window.notReloaded = true; });

  // Holds the next background read, already answered with the board as it is
  // now, and returns a function that delivers it.
  const holdRead = async () => {
    let held;
    const caught = new Promise((done) => { held = done; });
    await page.route("**/api/board", async (route) => held({ route, response: await route.fetch() }), { times: 1 });
    const { route, response } = await caught;
    return () => route.fulfill({ response });
  };

  step("An outside move appears");
  await card(first).focus();
  await page.locator("#board").evaluate((n) => n.scrollTo(60, 20));
  const before = await scroll();
  bdd("update", first, "--status", "in_progress");
  check("card arrives in In progress", await arrives(first, "In progress"));
  check("card appears once", (await card(first).count()) === 1);
  check("column counts update", (await counts()) === "1|1|0|0", await counts());
  check("focus follows the card", await focused(card(first)));
  check("scroll position is kept", before !== "0,0" && (await scroll()) === before, `${before} -> ${await scroll()}`);
  check("page was not reloaded", await page.evaluate(() => window.notReloaded === true));

  step("Return to the tab");
  const visibility = (state) => page.evaluate((value) => {
    Object.defineProperty(document, "visibilityState", { configurable: true, get: () => value });
    document.dispatchEvent(new Event("visibilitychange"));
  }, state);
  let reads = 0;
  page.on("request", (r) => { if (r.url().endsWith("/api/board")) reads++; });
  await visibility("hidden");
  await sleep(500);
  reads = 0;
  bdd("update", first, "--status", "awaiting_review");
  await sleep(WITHIN);
  check("a hidden page does not read", reads === 0, `${reads} reads`);
  await visibility("visible");
  check("returning reads at once", await arrives(first, "In review", 2000));

  step("Hiding the tab during a read");
  bdd("update", first, "--status", "in_progress");
  let deliver = await holdRead();
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await visibility("hidden");
  reads = 0;
  await deliver();
  await sleep(500);
  check("the queued read is not sent", reads === 0, `${reads} reads`);
  check("the response is not applied", (await inColumn(first, "In review").count()) === 1);
  await visibility("visible");
  check("returning catches up", await arrives(first, "In progress", 2000));
  bdd("update", first, "--status", "awaiting_review");
  await arrives(first, "In review");

  step("An open dialog and an open editor are left alone");
  await card(second).click();
  const description = page.locator("dialog.card-detail").getByRole("button", { name: "Description" });
  await description.click();
  bdd("update", first, "--status", "in_progress");
  await sleep(WITHIN);
  check("board waits behind the dialog", (await inColumn(first, "In review").count()) === 1);
  check("the expanded description stays open", (await description.getAttribute("aria-expanded")) === "true"
    && await page.locator("dialog.card-detail #card-description").isVisible());
  await page.keyboard.press("Escape");
  check("board catches up after the dialog", await arrives(first, "In progress"));
  await page.getByRole("button", { name: "Add project" }).click();
  await page.getByLabel("New project").fill("Half typed");
  bdd("update", first, "--status", "awaiting_review");
  await sleep(WITHIN);
  check("project name being typed is kept", (await page.getByLabel("New project").inputValue()) === "Half typed");
  check("and keeps focus", await focused(page.getByLabel("New project")));
  await page.getByLabel("New project").press("Escape");
  check("board catches up after the editor", await arrives(first, "In review"));

  step("An active drag is left alone");
  const drag = async (id, column) => {
    const from = await card(id).boundingBox();
    const to = await cell(column).boundingBox();
    await page.mouse.move(from.x + 5, from.y + 5);
    await page.mouse.down();
    await page.mouse.move(to.x + 20, to.y + 20, { steps: 5 });
    return to;
  };
  const to = await drag(second, "In progress");
  bdd("update", first, "--status", "in_progress");
  await sleep(WITHIN);
  check("board waits during the drag", (await inColumn(first, "In review").count()) === 1);
  await page.mouse.move(to.x + 30, to.y + 30, { steps: 2 });
  await page.mouse.up();
  check("the drop still moves the card", await arrives(second, "In progress"));
  check("and the outside change arrives", await arrives(first, "In progress"));

  step("An active project drag is left alone");
  await api("/api/projects", { name: "Beacon" });
  const order = async () => (await page.locator("section.lane").evaluateAll((nodes) => nodes.map((n) => n.getAttribute("aria-label")))).join("|");
  check("a project added elsewhere arrives", await until(async () => (await order()) === "Unassigned|Atlas|Beacon", WITHIN), await order());
  // Scrolled back and collapsed, so that both handles are on the page.
  await page.locator("#board").evaluate((n) => n.scrollTo(0, 0));
  await page.locator('section.lane[aria-label="Atlas"] .disclosure').click();
  const grip = await page.getByRole("button", { name: "Reorder project Beacon", exact: true }).boundingBox();
  const atlasBand = await page.locator('section.lane[aria-label="Atlas"] .band').boundingBox();
  await page.mouse.move(grip.x + grip.width / 2, grip.y + grip.height / 2);
  await page.mouse.down();
  await page.mouse.move(atlasBand.x + 300, atlasBand.y + 3, { steps: 8 });
  check("the drag shows its line", (await page.locator(".insert-above").count()) === 1);
  bdd("update", first, "--status", "awaiting_review");
  await sleep(WITHIN);
  // The lane is collapsed, which hides its cells from roles.
  check("board waits during the drag", (await page.locator(`[aria-label="Atlas, In progress"] .card-open[data-id="${first}"]`).count()) === 1);
  check("and keeps its line", (await page.locator(".insert-above").count()) === 1);
  await page.mouse.up();
  check("the drop still moves the project", await until(async () => (await order()) === "Unassigned|Beacon|Atlas", 3000), await order());
  await page.locator('section.lane[aria-label="Atlas"] .disclosure').click();
  check("and the outside change arrives", await arrives(first, "In review"));
  await api("/api/projects/atlas/move", { before: "beacon" });
  check("a move sent elsewhere arrives", await until(async () => (await order()) === "Unassigned|Atlas|Beacon", WITHIN), await order());
  await api("/api/projects/beacon", undefined, "DELETE");
  await page.locator('section.lane[aria-label="Beacon"]').waitFor({ state: "detached", timeout: WITHIN });
  bdd("update", first, "--status", "in_progress");
  await arrives(first, "In progress");

  step("A delayed older response cannot undo a move");
  let release = await holdRead();
  await cell("Done").scrollIntoViewIfNeeded();
  await drag(second, "Done");
  await page.mouse.up();
  await inColumn(second, "Done").waitFor();
  await release();
  await sleep(500);
  check("moved card stays in Done", (await inColumn(second, "Done").count()) === 1 && (await card(second).count()) === 1);

  step("A delayed older response cannot undo an archive");
  release = await holdRead();
  await page.getByRole("button", { name: `Archive ${second}` }).click();
  await card(second).waitFor({ state: "detached" });
  await release();
  await sleep(500);
  check("archived card stays gone", (await card(second).count()) === 0);
  check("counts stay current", (await counts()) === "0|1|0|0", await counts());

  step("Markdown details and notes");
  const text = "## Scope\n\n- one `code`\n- two\n\n```\nblock\n```\n\n[safe](https://example.com) [bad](javascript:alert(1)) <img src=x onerror=\"window.pwned=1\">";
  bdd("update", first, "--description", text);
  bdd("note", first, "Older note");
  bdd("note", first, `\nNewest **note**\n\n${text}`);
  const opened = page.locator("dialog.card-detail");
  const notes = opened.getByRole("button", { name: "Notes" });
  const rendered = async (body) => (await body.locator("h4").textContent()) === "Scope" && (await body.locator("li").count()) === 2
    && (await body.locator("li code").textContent()) === "code" && (await body.locator("pre").textContent()) === "block"
    && (await body.locator("a").allTextContents()).join() === "safe" && (await body.locator("img").count()) === 0
    && (await body.textContent()).includes("<img src=x");
  await card(first).click();
  await opened.getByRole("button", { name: "Description" }).click();
  check("the description renders as Markdown, HTML as text", await rendered(opened.locator("#card-description")));
  check("Notes start closed", (await notes.getAttribute("aria-expanded")) === "false" && !(await opened.getByText("Older note").isVisible()));
  check("with a count and the newest first line", (await opened.locator(".badge").textContent()) === "2" && (await opened.locator(".preview").textContent()) === "Newest **note**");
  await notes.press("Space");
  check("Space opens them", (await notes.getAttribute("aria-expanded")) === "true");
  const articles = opened.locator("#card-notes article");
  check("newest first, with author and date", (await articles.count()) === 2 && (await articles.last().textContent()).includes("Older note")
    && /^smoke · \w{3} \d+ · \d\d:\d\d$/.test(await articles.first().locator(".note-meta").textContent()));
  check("as Markdown, HTML as text", await rendered(articles.first()) && await page.evaluate(() => !window.pwned));
  check("a card without runs has no conversations", (await opened.locator(".history li").count()) === 0 && await opened.getByText("No conversations yet").isVisible());
  await page.setViewportSize({ width: 375, height: 500 });
  const wide = await opened.evaluate((n) => [n, ...n.querySelectorAll(".dialog-strip, .dialog-body, .card-section, .card-action, .history")].filter((m) => m.scrollWidth > m.clientWidth).map((m) => m.className));
  check("nothing overflows sideways at 375px", wide.length === 0, wide.join());
  await notes.click();
  check("the collapsed Notes label stays on one line", (await notes.locator(".eyebrow").boundingBox()).height < 16);
  await page.setViewportSize({ width: 900, height: 500 });
  await opened.getByRole("button", { name: "Close" }).click();
  check("× returns focus to the card", await until(() => focused(card(first)), 2000));

  step("An outside archive");
  await card(first).focus();
  bdd("label", "add", first, "archived");
  check("card leaves the board", await until(async () => (await card(first).count()) === 0, WITHIN));
  check("focus stays in its lane", await focused(cell("Draft").getByRole("button", { name: "New card" })));
  step("A held Space still activates its button");
  const newCard = cell("Draft").getByRole("button", { name: "New card" });
  await newCard.focus();
  await api("/api/projects", { name: "Beacon" });
  deliver = await holdRead();
  await page.keyboard.down("Space");
  await deliver();
  await sleep(500);
  await page.keyboard.up("Space");
  check("the new-card dialog opens", await page.locator("dialog[open]").waitFor({ timeout: 2000 }).then(() => true, () => false));
  await page.keyboard.press("Escape");
  const beacon = page.locator('.lane[data-slug="beacon"]');
  check("the outside project then arrives", await beacon.waitFor({ timeout: WITHIN }).then(() => true, () => false));

  step("Focus survives an outside project removal");
  await beacon.locator(".remove-project").focus();
  await api("/api/projects/beacon", undefined, "DELETE");
  await beacon.waitFor({ state: "detached", timeout: WITHIN });
  check("focus moves to +", await focused(page.getByRole("button", { name: "Add project" })));
  step("A move leaves the board where it is scrolled");
  const board = page.locator("#board");
  for (let i = 1; i <= 12; i++) bdd("update", await make(`Filler ${i}`), "--status", "in_progress");
  // In progress lists the oldest card first, so a moved one lands below the
  // fillers, past the 5 cards its list shows. Below Atlas, further lanes give the
  // board height to scroll.
  for (const name of ["Cove", "Delta", "Ember"]) {
    const { slug } = await api("/api/projects", { name });
    for (let i = 1; i <= 5; i++) await api("/api/cards", { project: slug, prompt: `${name} ${i}` });
  }
  const moved = await make("Moved out of view");
  const refused = await make("Refused out of view");
  await page.reload();
  await card(refused).waitFor();
  const offScreen = (id) => card(id).evaluate((n) => {
    const box = n.getBoundingClientRect();
    return [document.getElementById("board"), n.closest("ul")].some((scroller) => {
      const view = scroller.getBoundingClientRect();
      return box.bottom <= view.top || box.top >= view.bottom;
    });
  });
  // Drops a card on the visible part of In progress, with the board scrolled to
  // `top` while the card is held. Returns the scroll position at the drop.
  const dropAt = async (id, top) => {
    await drag(id, "In progress");
    await board.evaluate((n, y) => n.scrollTo(40, y), top);
    const target = await cell("In progress").boundingBox();
    const view = await board.boundingBox();
    const x = target.x + 20, y = (Math.max(target.y, view.y) + Math.min(target.y + target.height, view.y + view.height)) / 2;
    await page.mouse.move(x, y, { steps: 3 });
    await page.mouse.move(x + 5, y + 5, { steps: 2 });
    const position = await scroll();
    await page.mouse.up();
    return position;
  };
  await board.evaluate((n) => n.scrollTo(40, 0));
  let held = await dropAt(moved, 30);
  check("the card moves", await arrives(moved, "In progress", 3000));
  check("it has focus", await until(() => focused(card(moved)), 2000));
  check("it is out of view", await offScreen(moved));
  check("the board has not scrolled", held === "40,30" && (await scroll()) === held, `${held} -> ${await scroll()}`);
  check("the move is announced", await until(async () => (await page.locator("body").textContent()).includes("Moved to Atlas / In progress."), 2000));

  await board.evaluate((n) => n.scrollTo(40, 0));
  await page.route(`**/api/cards/${refused}/move`, (route) => route.fulfill({ status: 500, json: { error: "refused" } }), { times: 1 });
  held = await dropAt(refused, 260);
  const notice = page.locator('section.lane[aria-label="Atlas"] .notice');
  check("a failed move is reported", await until(async () => (await notice.textContent()) === "Couldn’t move card. Try again.", 3000));
  check("the card is back in Draft", (await inColumn(refused, "Draft").count()) === 1);
  check("it has focus", await until(() => focused(card(refused)), 2000));
  check("it is out of view", await offScreen(refused));
  check("the board has not scrolled", held === "40,260" && (await scroll()) === held, `${held} -> ${await scroll()}`);

  step("A new card is still scrolled into view");
  await board.evaluate((n) => n.scrollTo(0, 0));
  for (let i = 1; i <= 8; i++) await make(`Draft filler ${i}`);
  await page.reload();
  await card(refused).waitFor();
  await cell("Draft").getByRole("button", { name: "New card" }).click();
  await page.locator("dialog.new-card textarea").first().fill("Created below the fold");
  await page.locator("dialog.new-card button[type=submit]").click();
  const created = page.locator(".card-open:focus");
  check("the new card has focus", await until(async () => (await created.count()) === 1 && (await created.textContent()).includes("Created below the fold"), 3000));
  check("the board scrolled to it", !(await offScreen(await created.getAttribute("data-id"))) && (await scroll()) !== "0,0", await scroll());
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

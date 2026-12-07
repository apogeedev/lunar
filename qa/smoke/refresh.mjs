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
  const counts = async () => (await page.locator("#stage-counts li").allTextContents()).join("|");
  const headers = async () => (await page.locator(".columns .count").allTextContents()).join("|");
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
  check("stage counts update", (await counts()) === "Draft 1|In progress 1|In review 0|Done 0", await counts());
  check("column header counts update", (await headers()) === "1|1|0|0", await headers());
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
  await page.locator("dialog.card-detail").getByRole("button", { name: "Move card" }).click();
  await page.locator("#move-column").selectOption("done");
  bdd("update", first, "--status", "in_progress");
  await sleep(WITHIN);
  check("board waits behind the dialog", (await inColumn(first, "In review").count()) === 1);
  check("dialog keeps its choice", (await page.locator("#move-column").inputValue()) === "done");
  await page.keyboard.press("Escape");
  check("board catches up after the dialog", await arrives(first, "In progress"));
  await page.getByRole("button", { name: "+ add project" }).click();
  await page.getByLabel("Project name").fill("Half typed");
  bdd("update", first, "--status", "awaiting_review");
  await sleep(WITHIN);
  check("project name being typed is kept", (await page.getByLabel("Project name").inputValue()) === "Half typed");
  check("and keeps focus", await focused(page.getByLabel("Project name")));
  await page.getByLabel("Project name").press("Escape");
  check("board catches up after the editor", await arrives(first, "In review"));

  step("An active drag is left alone");
  const from = await card(second).boundingBox();
  const to = await cell("In progress").boundingBox();
  await page.mouse.move(from.x + 5, from.y + 5);
  await page.mouse.down();
  await page.mouse.move(to.x + 20, to.y + 20, { steps: 5 });
  bdd("update", first, "--status", "in_progress");
  await sleep(WITHIN);
  check("board waits during the drag", (await inColumn(first, "In review").count()) === 1);
  await page.mouse.move(to.x + 30, to.y + 30, { steps: 2 });
  await page.mouse.up();
  check("the drop still moves the card", await arrives(second, "In progress"));
  check("and the outside change arrives", await arrives(first, "In progress"));

  step("A delayed older response cannot undo a move");
  let release = await holdRead();
  await card(second).click();
  await page.locator("dialog.card-detail").getByRole("button", { name: "Move card" }).click();
  await page.locator("#move-column").selectOption("done");
  await page.getByRole("button", { name: "Move", exact: true }).click();
  await inColumn(second, "Done").waitFor();
  await release();
  await sleep(500);
  check("moved card stays in Done", (await inColumn(second, "Done").count()) === 1 && (await card(second).count()) === 1);

  step("A delayed older response cannot undo an archive");
  release = await holdRead();
  await page.getByRole("button", { name: `archive ${second}` }).click();
  await card(second).waitFor({ state: "detached" });
  await release();
  await sleep(500);
  check("archived card stays gone", (await card(second).count()) === 0);
  check("counts stay current", (await counts()) === "Draft 0|In progress 1|In review 0|Done 0", await counts());

  step("An outside archive");
  await card(first).focus();
  bdd("label", "add", first, "archived");
  check("card leaves the board", await until(async () => (await card(first).count()) === 0, WITHIN));
  check("focus stays in its lane", await focused(cell("Draft").getByRole("button", { name: "+ new card" })));
  step("A held Space still activates its button");
  const newCard = cell("Draft").getByRole("button", { name: "+ new card" });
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

  step("Focus survives an outside project deletion");
  await beacon.locator(".delete-project").focus();
  await api("/api/projects/beacon", undefined, "DELETE");
  await beacon.waitFor({ state: "detached", timeout: WITHIN });
  check("focus moves to add project", await focused(page.getByRole("button", { name: "+ add project" })));
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

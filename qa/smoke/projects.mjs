// Adding and removing projects: bin/lunar, a temporary data root and a real browser.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

// The documented 5 second refresh interval, with slack for the request itself.
const WITHIN = 7000;

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const shots = process.env.SMOKE_SHOTS && resolve(process.env.SMOKE_SHOTS);
if (shots) mkdirSync(shots, { recursive: true });

const data = mkdtempSync(join(tmpdir(), "lunar-projects-"));
// BDD_WORKSPACE names the temporary root, so no other tracker can be reached.
const bdd = (...args) => execFileSync("bdd", ["--actor", "smoke", ...args], { env: { PATH: process.env.PATH, HOME: data, BDD_WORKSPACE: data }, cwd: data, encoding: "utf8" });

let server, browser;
try {
  const env = { PATH: "", HOME: data };
  server = await startLunar(data, env);
  const api = async (path, body, method = body && "POST") => {
    const response = await fetch(server.url + path, { method, body: body && JSON.stringify(body) });
    if (!response.ok) throw new Error(`${path}: ${response.status}`);
    return response.status === 204 ? null : response.json();
  };

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 500 } });
  // A healthy runtime snapshot keeps Settings from opening over the board.
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const lane = (name) => page.locator(`section.lane[aria-label="${name}"]`);
  const lanes = async () => (await page.locator("section.lane").evaluateAll((nodes) => nodes.map((n) => n.getAttribute("aria-label")))).join("|");
  const add = page.getByRole("button", { name: "Add project", exact: true });
  const input = page.getByLabel("New project");
  const alert = page.locator(".new-project").getByRole("alert");
  const remove = (name) => page.getByRole("button", { name: `Archive project ${name}`, exact: true });
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
  const opacity = (locator) => locator.evaluate((n) => getComputedStyle(n).opacity);
  const totals = () => page.locator("#totals").textContent();
  const create = async (name) => {
    await add.click();
    await input.fill(name);
    await input.press("Enter");
    await input.waitFor({ state: "detached" });
  };
  const says = (text) => until(async () => (await alert.textContent()).includes(text), 3000);

  step("Empty store");
  await lane("Unassigned").waitFor();
  check("Unassigned is the only lane", (await lanes()) === "Unassigned", await lanes());
  check("totals read 0 projects", (await totals()) === "0 projects · 0 cards");
  check("Unassigned has no ×", (await page.locator(".remove-project").count()) === 0);
  await lane("Unassigned").getByRole("button", { name: "New card" }).click();
  await page.locator("#card-prompt").fill("Loose card");
  await page.getByRole("button", { name: "create" }).click();
  check("a card can be added to it", await lane("Unassigned").locator(".card").waitFor({ timeout: 3000 }).then(() => true, () => false));
  const unassigned = lane("Unassigned").getByRole("button", { name: "Unassigned", exact: true });
  await unassigned.click();
  check("it collapses", !(await lane("Unassigned").locator(".card").isVisible()));
  await unassigned.click();
  check("and expands", await lane("Unassigned").locator(".card").isVisible());

  step("The + row");
  await add.focus();
  await page.keyboard.press("Enter");
  check("opening focuses the name", await focused(input));
  check("there are no buttons in the row", (await page.locator(".new-project button").count()) === 0);
  if (shots) await page.screenshot({ path: join(shots, "add-project.png") });
  await page.keyboard.press("Escape");
  check("Esc closes the row", (await input.count()) === 0);
  check("and returns focus to +", await focused(add));
  await add.click();
  await input.fill("Dropped");
  await add.click();
  check("+ closes the row too", (await input.count()) === 0 && await focused(add));
  await create("Atlas");
  check("Enter creates", (await lanes()) === "Unassigned|Atlas", await lanes());
  check("focus goes to +", await focused(add));
  await create("Beacon");
  await create("Cove");

  step("Refused names");
  await add.click();
  check("a reopened row starts empty", (await input.inputValue()) === "");
  await input.fill("  ");
  await input.press("Enter");
  check("a blank name is refused", await says("Enter a project name.") && await focused(input));
  await input.fill("aTLAS");
  await input.press("Enter");
  check("a name on the board is refused", await says("“aTLAS” is already on the board."));
  check("and the text is kept", (await input.inputValue()) === "aTLAS" && await focused(input));
  await page.route("**/api/projects", (route) => route.fulfill({ status: 500, json: { error: "internal" } }), { times: 1 });
  await input.fill("Delta");
  await input.press("Enter");
  check("a server failure is shown", await says("Couldn’t create project. Try again."));
  check("and the text is kept", (await input.inputValue()) === "Delta" && await focused(input));
  await input.press("Escape");

  step("Remove a project with cards");
  const draft = (await api("/api/cards", { project: "atlas", prompt: "Atlas draft" })).id;
  const done = (await api("/api/cards", { project: "atlas", prompt: "Atlas done" })).id;
  await api(`/api/cards/${done}/move`, { project: "atlas", column: "done" });
  const records = () => [draft, done].map((id) => bdd("show", id, "--json")).join("\n");
  const stored = records();
  await page.reload();
  await lane("Atlas").waitFor();
  await page.mouse.move(640, 5);
  check("× is not shown at rest", (await opacity(remove("Atlas"))) === "0");
  await lane("Atlas").getByRole("button", { name: "Atlas", exact: true }).focus();
  await page.keyboard.press("Tab");
  check("× is shown on keyboard focus", await focused(remove("Atlas")) && await until(async () => (await opacity(remove("Atlas"))) === "1", 1000));
  await add.focus();
  await lane("Atlas").locator(".band").hover();
  check("× is shown on lane header hover", await until(async () => (await opacity(remove("Atlas"))) === "1", 1000));
  if (shots) await page.screenshot({ path: join(shots, "remove-project.png") });

  await page.route("**/api/projects/atlas", (route) => route.fulfill({ status: 500, json: { error: "internal" } }), { times: 1 });
  await remove("Atlas").click();
  const notice = lane("Atlas").getByRole("alert");
  check("a failed removal is shown in the lane", await until(async () => (await notice.textContent()) === "Couldn’t archive project. Try again.", 3000));
  check("which stays", (await lanes()) === "Unassigned|Atlas|Beacon|Cove", await lanes());

  await remove("Atlas").click();
  await lane("Atlas").waitFor({ state: "detached" });
  check("one click removes the lane", (await lanes()) === "Unassigned|Beacon|Cove", await lanes());
  check("no dialog opened", (await page.locator("dialog").count()) === 0);
  check("focus goes to +", await until(() => focused(add), 2000));
  check("its cards leave the counts", (await totals()) === "2 projects · 1 card" && (await page.locator(".columns .count").last().textContent()) === "0", await totals());
  check("its stored cards are unchanged", records() === stored);

  step("Restore it after a restart");
  await server.stop();
  server = await startLunar(data, env);
  await page.goto(server.url);
  await lane("Beacon").waitFor();
  check("it is still off the board", (await lanes()) === "Unassigned|Beacon|Cove", await lanes());
  await create("ATLAS");
  check("the lane is back in its place", (await lanes()) === "Unassigned|Atlas|Beacon|Cove", await lanes());
  check("with its cards", (await lane("Atlas").locator(".card").count()) === 2 && (await totals()) === "3 projects · 3 cards");
  check("which are unchanged", records() === stored);

  step("A double click");
  // Slow enough that Beacon has moved under the pointer by the second click.
  await remove("Atlas").dblclick({ delay: 100 });
  await lane("Atlas").waitFor({ state: "detached" });
  await page.waitForTimeout(500);
  check("removes one lane", (await lanes()) === "Unassigned|Beacon|Cove", await lanes());
  await create("Atlas");

  step("A project removed in another tab");
  await add.focus();
  await api("/api/projects/cove", undefined, "DELETE");
  await remove("Cove").click();
  await lane("Cove").waitFor({ state: "detached", timeout: 3000 });
  check("× still succeeds", await until(() => focused(add), 2000) && (await page.locator(".band .notice:not(:empty)").count()) === 0);

  step("A board that cannot be read after a change");
  // Writes sent by the page, to show that only the read is repeated.
  const writes = [];
  page.on("request", (r) => { if (r.method() !== "GET" && r.url().includes("/api/projects")) writes.push(r.method()); });
  const breakReads = () => page.route("**/api/board", (route) => route.fulfill({ status: 500, json: { error: "internal" } }));
  const fixReads = () => page.unroute("**/api/board");
  const before = await lanes();
  const addUnread = async (name) => {
    await breakReads();
    await add.click();
    await input.fill(name);
    await input.press("Enter");
    return says(`“${name}” was added, but the board couldn’t be refreshed.`);
  };
  check("an added project is reported in the row", await addUnread("Dune"));
  check("with its name", (await input.inputValue()) === "Dune" && await focused(input));
  check("and the lanes stay", (await lanes()) === before, await lanes());
  await input.press("Enter");
  check("a retry that fails says so again", await says("“Dune” was added") && (await lanes()) === before);
  await fixReads();
  await input.press("Enter");
  check("Enter reads the board again", await lane("Dune").waitFor({ timeout: 3000 }).then(() => true, () => false));
  check("the row closes and focus goes to +", (await input.count()) === 0 && await until(() => focused(add), 2000));
  check("the project was sent once", writes.join() === "POST", writes.join());
  await addUnread("Ember");
  await fixReads();
  check("the background refresh recovers too", await lane("Ember").waitFor({ timeout: WITHIN }).then(() => true, () => false));
  check("and closes the row", (await input.count()) === 0 && await focused(add));
  await addUnread("Flint");
  await input.press("Escape");
  check("Esc closes the row", (await input.count()) === 0 && await focused(add));
  await fixReads();
  check("and the project still appears", await lane("Flint").waitFor({ timeout: WITHIN }).then(() => true, () => false));

  writes.length = 0;
  const full = await lanes();
  await breakReads();
  await remove("Atlas").click();
  await lane("Atlas").waitFor({ state: "detached", timeout: 3000 });
  check("only the removed lane leaves", (await lanes()) === full.replace("|Atlas", ""), await lanes());
  check("with its cards", (await totals()) === "4 projects · 1 card" && (await page.locator(".columns .count").last().textContent()) === "0", await totals());
  check("the failed refresh is shown", (await page.locator("#toast").textContent()).startsWith("Project archived, but the board couldn’t be refreshed."));
  check("focus goes to +", await until(() => focused(add), 2000));
  await api("/api/projects", { name: "Grove" });
  await fixReads();
  check("the board catches up", await lane("Grove").waitFor({ timeout: WITHIN }).then(() => true, () => false) && (await lane("Atlas").count()) === 0);
  check("the removal was sent once", writes.join() === "DELETE", writes.join());
  await create("Atlas");

  step("Reorder projects");
  const handle = (name) => page.getByRole("button", { name: `Reorder project ${name}`, exact: true });
  const disclosure = (name) => lane(name).locator(".disclosure");
  const lines = () => page.locator(".insert-above, .insert-below").count();
  const projectMoves = [];
  page.on("request", (r) => { if (/\/api\/projects\/[^/]+\/move$/.test(r.url())) projectMoves.push(`${r.url().split("/").at(-2)}>${JSON.parse(r.postData()).before}`); });
  // Starts dragging the handle and stops over the top or bottom edge of a node.
  const dragOver = async (name, target, edge) => {
    const from = await handle(name).boundingBox();
    const box = await target.boundingBox();
    await page.mouse.move(from.x + from.width / 2, from.y + from.height / 2);
    await page.mouse.down();
    await page.mouse.move(box.x + 300, edge === "top" ? box.y + 3 : box.y + box.height - 3, { steps: 8 });
  };
  // The lane a line is drawn on, and on which side.
  const line = () => page.locator(".insert-above, .insert-below").evaluateAll((nodes) => nodes.map((n) => `${n.classList.contains("insert-above") ? "above" : "below"} ${n.getAttribute("aria-label")}`).join());
  const settled = () => page.waitForTimeout(400);
  for (const name of ["Dune", "Ember", "Flint", "Grove"]) await disclosure(name).click();
  check("the lanes to reorder", (await lanes()) === "Unassigned|Atlas|Beacon|Dune|Ember|Flint|Grove", await lanes());
  check("every project has a handle", (await page.locator(".reorder").count()) === 6 && await handle("Atlas").isVisible());
  check("Unassigned has none", (await lane("Unassigned").locator(".reorder").count()) === 0 && (await lane("Unassigned").locator(".reorder-space").count()) === 1);
  const nameLeft = (name) => disclosure(name).evaluate((n) => Math.round(n.getBoundingClientRect().left));
  check("names stay aligned", (await nameLeft("Unassigned")) === (await nameLeft("Beacon")), `${await nameLeft("Unassigned")} vs ${await nameLeft("Beacon")}`);
  check("the handle sits left of the name", (await handle("Beacon").boundingBox()).x < (await nameLeft("Beacon")));
  check("with a grab cursor", (await handle("Beacon").evaluate((n) => getComputedStyle(n).cursor)) === "grab");
  await create("A project name long enough to be cut short");
  const longName = lane("A project name long enough to be cut short");
  check("a long name is cut inside the column", await longName.locator(".disclosure span").evaluate((n) => n.scrollWidth > n.clientWidth && getComputedStyle(n).textOverflow === "ellipsis")
    && (await longName.locator(".band h2").evaluate((n) => Math.round(n.getBoundingClientRect().width))) === 160);
  await remove("A project name long enough to be cut short").click();
  await longName.waitFor({ state: "detached" });
  if (shots) await page.screenshot({ path: join(shots, "reorder-handles.png") });

  await handle("Beacon").click();
  await handle("Dune").click();
  check("clicking a handle neither collapses nor expands", (await disclosure("Beacon").getAttribute("aria-expanded")) === "true" && (await disclosure("Dune").getAttribute("aria-expanded")) === "false");

  const atlasCards = await lane("Atlas").locator(".card").count();
  await dragOver("Atlas", lane("Grove"), "bottom");
  check("dragging to the end shows one line below the last lane", (await line()) === "below Grove", await line());
  await page.mouse.up();
  check("the drop moves the project last", await until(async () => (await lanes()) === "Unassigned|Beacon|Dune|Ember|Flint|Grove|Atlas", 3000), await lanes());
  check("with its cards", atlasCards > 0 && (await lane("Atlas").locator(".card").count()) === atlasCards, String(atlasCards));
  check("no line is left", (await lines()) === 0);
  check("focus is on its handle", await until(() => focused(handle("Atlas")), 2000));

  await dragOver("Atlas", lane("Beacon"), "top");
  check("dragging up shows a line above the lane", (await line()) === "above Beacon", await line());
  if (shots) await page.screenshot({ path: join(shots, "reorder-drag.png") });
  await page.mouse.up();
  check("the drop moves it up", await until(async () => (await lanes()) === "Unassigned|Atlas|Beacon|Dune|Ember|Flint|Grove", 3000), await lanes());

  await dragOver("Beacon", lane("Ember"), "bottom");
  check("over a collapsed lane, the line marks the next one", (await line()) === "above Flint", await line());
  await page.mouse.up();
  check("the drop moves the project down", await until(async () => (await lanes()) === "Unassigned|Atlas|Dune|Ember|Beacon|Flint|Grove", 3000), await lanes());

  await dragOver("Grove", lane("Unassigned"), "bottom");
  check("anywhere on Unassigned means first", (await line()) === "above Atlas", await line());
  await page.mouse.up();
  check("the drop moves it first", await until(async () => (await lanes()) === "Unassigned|Grove|Atlas|Dune|Ember|Beacon|Flint", 3000), await lanes());
  check("collapsed lanes stay collapsed", (await disclosure("Grove").getAttribute("aria-expanded")) === "false" && (await disclosure("Dune").getAttribute("aria-expanded")) === "false");
  check("expanded ones stay expanded", (await disclosure("Beacon").getAttribute("aria-expanded")) === "true");
  check("four moves were sent", projectMoves.join() === "atlas>,atlas>beacon,beacon>flint,grove>atlas", projectMoves.join());

  projectMoves.length = 0;
  const order = await lanes();
  await dragOver("Beacon", lane("Beacon"), "bottom");
  await page.mouse.up();
  await dragOver("Beacon", lane("Flint"), "top");
  await page.mouse.up();
  await settled();
  check("a drop at its own place sends nothing", projectMoves.length === 0 && (await lanes()) === order, projectMoves.join());
  check("and leaves no line", (await lines()) === 0);
  await dragOver("Beacon", page.locator(".board-head"), "top");
  check("over the column headers there is no line", (await lines()) === 0);
  await page.mouse.up();
  await settled();
  check("a release outside the lanes sends nothing", projectMoves.length === 0 && (await lanes()) === order && (await lines()) === 0);
  await dragOver("Beacon", lane("Dune"), "top");
  await page.keyboard.press("Escape");
  await page.mouse.up();
  await settled();
  check("Esc sends nothing", projectMoves.length === 0 && (await lanes()) === order && (await lines()) === 0, projectMoves.join());

  step("Reorder projects with the keyboard");
  const scrollTop = () => page.locator("#board").evaluate((n) => n.scrollTop);
  await page.locator("#board").evaluate((n) => n.scrollTo(0, 40));
  const top0 = await scrollTop();
  await handle("Beacon").focus();
  await page.keyboard.press("ArrowUp");
  check("↑ moves the project up one place", await until(async () => (await lanes()) === "Unassigned|Grove|Atlas|Dune|Beacon|Ember|Flint", 3000), await lanes());
  check("focus stays on its handle", await until(() => focused(handle("Beacon")), 2000));
  check("the board does not scroll", (await scrollTop()) === top0, `${top0} to ${await scrollTop()}`);
  check("the new place is announced", await until(async () => (await page.locator("#toast").textContent()) === "Moved Beacon to position 4 of 6.", 2000), await page.locator("#toast").textContent());
  await page.keyboard.press("ArrowDown");
  check("↓ moves it down one place", await until(async () => (await lanes()) === "Unassigned|Grove|Atlas|Dune|Ember|Beacon|Flint", 3000) && await until(() => focused(handle("Beacon")), 2000), await lanes());
  projectMoves.length = 0;
  await handle("Grove").focus();
  await page.keyboard.press("ArrowUp");
  await handle("Flint").focus();
  await page.keyboard.press("ArrowDown");
  await settled();
  check("at either end nothing happens", projectMoves.length === 0 && (await lanes()) === "Unassigned|Grove|Atlas|Dune|Ember|Beacon|Flint" && (await scrollTop()) === top0, projectMoves.join());

  step("A failed reorder");
  await page.route("**/api/projects/*/move", (route) => route.fulfill({ status: 500, json: { error: "internal" } }), { times: 1 });
  await handle("Beacon").focus();
  await page.keyboard.press("ArrowUp");
  check("the lane says so", await until(async () => (await lane("Beacon").getByRole("alert").textContent()) === "Couldn’t move project. Try again.", 3000));
  check("the board shows the stored order", (await lanes()) === "Unassigned|Grove|Atlas|Dune|Ember|Beacon|Flint", await lanes());
  check("focus stays on its handle", await until(() => focused(handle("Beacon")), 2000));
  await page.keyboard.press("ArrowUp");
  check("trying again works", await until(async () => (await lanes()) === "Unassigned|Grove|Atlas|Dune|Beacon|Ember|Flint", 3000), await lanes());

  step("Reorder a project archived in another tab");
  await create("Hazel");
  // Keeps the background refresh from removing the lane before the key is pressed.
  const held = [];
  await page.route("**/api/board", (route) => { held.push(route); });
  await handle("Hazel").focus();
  await api("/api/projects/hazel", undefined, "DELETE");
  projectMoves.length = 0;
  const refused = page.waitForResponse((r) => r.url().endsWith("/api/projects/hazel/move"));
  await page.keyboard.press("ArrowUp");
  check("the move is refused", (await refused).status() === 404 && projectMoves.join() === "hazel>flint", projectMoves.join());
  await page.unroute("**/api/board");
  for (const route of held) await route.continue();
  check("the lane leaves and the order stays", await until(async () => (await lanes()) === "Unassigned|Grove|Atlas|Dune|Beacon|Ember|Flint", 3000), await lanes());
  const toast = page.locator("#toast");
  check("the page says the move failed", await until(async () => (await toast.textContent()) === "Couldn’t move project. Try again.", 3000) && await toast.evaluate((n) => n.classList.contains("failed") && !n.classList.contains("quiet")), await toast.textContent());
  check("focus goes to +", await until(() => focused(add), 2000));
  check("no lane shows a notice", (await page.locator(".band .notice:not(:empty)").count()) === 0);

  step("The order is kept");
  await page.reload();
  await lane("Atlas").waitFor();
  check("after a reload", (await lanes()) === "Unassigned|Grove|Atlas|Dune|Beacon|Ember|Flint", await lanes());

  step("Cards still move between lanes");
  const loose = lane("Unassigned").locator(".card").first();
  const looseId = await loose.locator(".card-open").getAttribute("data-id");
  const target = page.getByRole("group", { name: "Grove, In progress", exact: true });
  const from = await loose.boundingBox();
  const to = await target.boundingBox();
  projectMoves.length = 0;
  await page.mouse.move(from.x + 5, from.y + 5);
  await page.mouse.down();
  await page.mouse.move(to.x + 20, to.y + 20, { steps: 8 });
  check("a dragged card draws no lane line", (await lines()) === 0);
  await page.mouse.up();
  check("the card moves", await target.locator(`.card-open[data-id="${looseId}"]`).waitFor({ timeout: 3000 }).then(() => true, () => false));
  check("and no project moves", projectMoves.length === 0 && (await lanes()) === "Unassigned|Grove|Atlas|Dune|Beacon|Ember|Flint", await lanes());
  // Back to the order the steps below expect.
  await api("/api/projects/grove/move", { before: "" });
  await page.reload();
  await lane("Grove").waitFor();
  check("a move sent elsewhere shows after a reload", (await lanes()) === "Unassigned|Atlas|Dune|Beacon|Ember|Flint|Grove", await lanes());

  step("A scrolled board");
  const inView = (locator) => locator.evaluate((n) => {
    const box = n.getBoundingClientRect();
    return n.contains(document.elementFromPoint(box.x + box.width / 2, box.y + box.height / 2));
  });
  await page.setViewportSize({ width: 700, height: 400 });
  await page.locator("#board").evaluate((n) => n.scrollTo(0, n.scrollHeight));
  check("the board is scrolled", (await page.locator("#board").evaluate((n) => n.scrollTop)) > 50);
  await add.click();
  check("the row is visible", await inView(input) && await inView(page.locator("#project-hint")));
  await page.locator("#board").evaluate((n) => n.scrollTo(n.scrollWidth, n.scrollHeight));
  check("also scrolled sideways", await inView(input) && await inView(page.locator("#project-hint")));
  await input.fill("Half typed");
  await api("/api/projects", { name: "Outside" });
  await page.waitForTimeout(WITHIN);
  check("a background refresh leaves it alone", (await input.inputValue()) === "Half typed" && await focused(input) && (await lane("Outside").count()) === 0);
  await input.press("Escape");
  check("the board catches up", await lane("Outside").waitFor({ timeout: WITHIN }).then(() => true, () => false));
  await page.setViewportSize({ width: 390, height: 600 });
  await add.focus();
  await page.keyboard.press("Enter");
  check("the row fits a narrow page", await inView(input) && await inView(page.locator("#project-hint")));
  if (shots) await page.screenshot({ path: join(shots, "add-project-narrow.png") });
  const scrollRight = () => page.locator("#board").evaluate((n) => { n.scrollTo(n.scrollWidth, 100); return n.scrollLeft > 150 && n.scrollTop === 100; });
  // Where the lanes are on screen; closing the row changes scrollTop instead.
  const laneTop = () => lane("Beacon").evaluate((n) => Math.round(n.getBoundingClientRect().top));
  check("the narrow board is scrolled right", await scrollRight() && !(await inView(add)));
  let top = await laneTop();
  await input.press("Escape");
  check("Esc brings + into view", await focused(add) && await inView(add) && (await laneTop()) === top, `${top} to ${await laneTop()}`);
  await scrollRight();
  top = await laneTop();
  await remove("Grove").evaluate((n) => n.focus({ preventScroll: true }));
  await page.keyboard.press("Enter");
  await lane("Grove").waitFor({ state: "detached" });
  check("so does a removal", await until(async () => await focused(add) && await inView(add), 2000) && (await laneTop()) === top, `${top} to ${await laneTop()}`);
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

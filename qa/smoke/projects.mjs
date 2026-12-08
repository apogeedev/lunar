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
  await lane("Unassigned").getByRole("button", { name: "+ new card" }).click();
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
  check("× is shown on keyboard focus", await focused(remove("Atlas")) && (await opacity(remove("Atlas"))) === "1");
  await add.focus();
  await lane("Atlas").hover();
  check("× is shown on lane hover", (await opacity(remove("Atlas"))) === "1");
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
  check("its cards leave the counts", (await totals()) === "2 projects · 1 card" && (await page.locator("#stage-counts").textContent()).includes("Done 0"), await totals());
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
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

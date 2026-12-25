// Collapsible project lanes: bin/lunar, a temporary data root and a real browser.
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join, resolve } from "node:path";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

// The documented 5 second refresh interval, with slack for the request itself.
const WITHIN = 7000;

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const data = mkdtempSync(join(tmpdir(), "lunar-collapse-"));
let server, browser;
try {
  server = await startLunar(data, { PATH: "", HOME: data });
  const api = async (path, body, method = body && "POST") => {
    const response = await fetch(server.url + path, { method, body: body && JSON.stringify(body) });
    if (!response.ok) throw new Error(`${path}: ${response.status}`);
    return response.status === 204 ? null : response.json();
  };
  const slugs = {};
  const ids = {};
  for (const name of ["Atlas", "Estuary", "Solstice"]) {
    slugs[name] = (await api("/api/projects", { name })).slug;
    ids[name] = (await api("/api/cards", { project: slugs[name], prompt: `${name} card` })).id;
  }

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1440, height: 900 } });
  // A healthy runtime snapshot keeps Settings from opening over the board.
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const lane = (name) => page.locator(`section.lane[aria-label="${name}"]`);
  const toggle = (name) => lane(name).getByRole("button", { name, exact: true });
  const card = (id) => page.locator(`.card-open[data-id="${id}"]`);
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
  const top = async (name) => (await lane(name).boundingBox()).y;
  const totals = async () => [await page.locator("#totals").textContent(), ...await page.locator(".columns .count").allTextContents()].join("|");
  // What Tab visits from the first project header to the end of the board.
  const tabOrder = async () => {
    await toggle("Atlas").focus();
    const seen = [];
    for (let i = 0; i < 40; i++) {
      await page.keyboard.press("Tab");
      const here = await page.evaluate(() => ({ id: document.activeElement.dataset.id, lane: document.activeElement.closest(".lane")?.getAttribute("aria-label"), text: document.activeElement.getAttribute("aria-label") ?? document.activeElement.textContent }));
      if (!here.lane) break;
      seen.push(here);
    }
    return seen;
  };
  await card(ids.Solstice).waitFor();

  step("Collapse the middle project with the keyboard");
  check("lanes start expanded", (await toggle("Estuary").getAttribute("aria-expanded")) === "true");
  const before = { totals: await totals(), third: await top("Solstice") };
  await toggle("Estuary").focus();
  await page.keyboard.press("Enter");
  check("Enter collapses", (await toggle("Estuary").getAttribute("aria-expanded")) === "false");
  check("focus stays on the header", await focused(toggle("Estuary")));
  check("its cells are hidden", !(await card(ids.Estuary).isVisible()));
  check("name and count stay visible", await toggle("Estuary").isVisible() && await lane("Estuary").getByText("1 card", { exact: true }).isVisible());
  check("the third project moves up", (await top("Solstice")) < before.third - 50);
  check("overall counts are unchanged", (await totals()) === before.totals, await totals());
  const order = await tabOrder();
  const inEstuary = order.filter((stop) => stop.lane === "Estuary").map((stop) => stop.text);
  check("only the handle, header and × remain in focus order", inEstuary.join("|") === "Reorder project Estuary|Estuary|Archive project Estuary", inEstuary.join("|"));
  check("other cards stay in focus order", order.some((stop) => stop.id === ids.Solstice));
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "collapsed.png") });

  step("A board refresh keeps the lane collapsed");
  await toggle("Estuary").focus();
  const added = (await api("/api/cards", { project: slugs.Estuary, prompt: "Added outside" })).id;
  check("the outside card arrives", await until(async () => (await card(added).count()) === 1, WITHIN));
  check("still collapsed", (await toggle("Estuary").getAttribute("aria-expanded")) === "false" && !(await card(added).isVisible()));
  check("focus stays on the header", await focused(toggle("Estuary")));

  step("A focused card that moves into a collapsed lane");
  await card(ids.Atlas).focus();
  await api(`/api/cards/${ids.Atlas}/move`, { project: slugs.Estuary, column: "draft" });
  check("focus goes to that lane's header", await until(() => focused(toggle("Estuary")), WITHIN));

  // A collapsed lane has no cells to drop on.
  await api(`/api/cards/${ids.Solstice}/move`, { project: slugs.Estuary, column: "draft" });
  check("a card that moves in stays hidden", await until(async () => (await lane("Estuary").locator(`.card-open[data-id="${ids.Solstice}"]`).count()) === 1, WITHIN) && !(await card(ids.Solstice).isVisible()));

  step("Expand");
  await page.keyboard.press("Space");
  check("Space expands", (await toggle("Estuary").getAttribute("aria-expanded")) === "true");
  for (const id of [ids.Estuary, added, ids.Atlas, ids.Solstice]) check(`card ${id} is back`, await card(id).isVisible());

  step("The whole header toggles");
  const band = lane("Estuary").locator(".band");
  const { width } = await band.boundingBox();
  await band.click({ position: { x: width / 2, y: 15 } });
  check("a click beside the name collapses", (await toggle("Estuary").getAttribute("aria-expanded")) === "false");
  await lane("Estuary").getByText("4 cards", { exact: true }).click();
  check("a click on the count expands", (await toggle("Estuary").getAttribute("aria-expanded")) === "true");
  await page.route("**/api/projects/estuary", (route) => route.fulfill({ status: 500, json: { error: "internal" } }), { times: 1 });
  await lane("Estuary").getByRole("button", { name: "Archive project Estuary" }).click();
  await lane("Estuary").getByText("Couldn’t archive project.").waitFor();
  check("× does not toggle", (await toggle("Estuary").getAttribute("aria-expanded")) === "true");

  step("Reload remembers the last lane toggle");
  await toggle("Estuary").click();
  await page.reload();
  check("a collapsed lane stays collapsed after reload", (await toggle("Estuary").getAttribute("aria-expanded")) === "false");
  await toggle("Estuary").click();
  const expanded = (await toggle("Estuary").getAttribute("aria-expanded")) === "true";
  await page.reload();
  check("an expanded lane stays expanded after reload", expanded && (await toggle("Estuary").getAttribute("aria-expanded")) === "true");

  step("Archiving clears the saved collapse");
  await api("/api/projects", { name: "Beacon" });
  await lane("Beacon").waitFor({ timeout: WITHIN });
  await toggle("Beacon").click();
  await page.reload();
  check("Beacon has a saved collapse before archiving", (await toggle("Beacon").getAttribute("aria-expanded")) === "false");
  await api("/api/projects/beacon", undefined, "DELETE");
  await lane("Beacon").waitFor({ state: "detached", timeout: WITHIN });
  await api("/api/projects", { name: "Beacon" });
  await lane("Beacon").waitFor({ timeout: WITHIN });
  check("restored lane is expanded", (await toggle("Beacon").getAttribute("aria-expanded")) === "true");
  await page.reload();
  check("restored lane stays expanded after reload", (await toggle("Beacon").getAttribute("aria-expanded")) === "true");
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

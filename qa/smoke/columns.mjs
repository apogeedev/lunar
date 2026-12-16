// The height of the board's card lists and the loading of Done cards: bin/lunar,
// the bdd CLI on its temporary data root, a tmux run seeded with scripted events,
// and a real browser.
import { execFileSync } from "node:child_process";
import { mkdtempSync, realpathSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, settle, startLunar, stopTmux, until } from "./harness.mjs";

// The documented 5 second refresh interval, with slack for the request itself.
const WITHIN = 7000;

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = mkdtempSync(join(tmpdir(), "lunar-columns-"));
const data = realpathSync(work);
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, events) => execFileSync(seedBin, [data, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim();
// BDD_WORKSPACE names the temporary root, so no other tracker can be reached.
const bdd = (...args) => execFileSync("bdd", ["--actor", "smoke", ...args], { env: { PATH: process.env.PATH, HOME: data, BDD_WORKSPACE: data }, cwd: data, encoding: "utf8" });

let server, browser, run;
try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: data });
  const api = async (path, body) => {
    const response = await fetch(server.url + path, body && { method: "POST", body: JSON.stringify(body) });
    if (!response.ok) throw new Error(`${path}: ${response.status}`);
    return response.status === 204 ? null : response.json();
  };
  const make = async (project, prompt, column) => {
    const { id } = await api("/api/cards", { project, prompt });
    if (column) await api(`/api/cards/${id}/move`, { project, column });
    return id;
  };
  const fill = async (project, count, name, column) => {
    const ids = [];
    for (let i = 1; i <= count; i++) ids.push(await make(project, `${name} ${i}`, column));
    return ids;
  };
  for (const name of ["Atlas", "Beacon"]) await api("/api/projects", { name });
  const WRAPS = "with a title long enough to wrap in its column";
  const drafts = await fill("atlas", 5, "Draft");
  const working = [];
  // Titles of one line and of several, so that no fixed height fits.
  for (let i = 1; i <= 7; i++) working.push(await make("atlas", i % 2 ? `Work ${i} ${WRAPS}` : `Work ${i}`, "in_progress"));
  const reviews = await fill("atlas", 6, "Review", "in_review");
  // The last one moved is the first one listed.
  const done = (await fill("atlas", 25, "Done", "done")).reverse();
  await fill("", 6, "Loose");
  await fill("beacon", 8, "Beacon draft");
  run = seed("start", done[22]);
  seed("append", run, [["status", { state: "working" }]]);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1300, height: 900 } });
  // A healthy runtime snapshot keeps Settings from opening over the board.
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  // What the bottom edge of a list shows: the height of its fade, how many cards
  // end above it with their outline, and whether the first card that crosses the
  // edge shows its ID and at least 8px of its title.
  await page.addInitScript(() => {
    window.edge = (n) => {
      const bottom = n.getBoundingClientRect().bottom;
      const fade = getComputedStyle(n).maskImage === "none" ? 0 : parseFloat(getComputedStyle(n).getPropertyValue("--fade"));
      const cards = [...n.children];
      const cut = cards.find((c) => c.getBoundingClientRect().bottom > bottom + 0.5);
      return {
        fade,
        clear: cards.filter((c) => c.getBoundingClientRect().bottom + 3 <= bottom - fade + 0.5).length,
        id: !!cut && cut.querySelector(".card-id").getBoundingClientRect().bottom <= bottom,
        title: !!cut && cut.querySelector("h3").getBoundingClientRect().top + 8 <= bottom,
      };
    };
  });
  await page.goto(server.url);

  const board = page.locator("#board");
  const lane = (name) => page.locator(`section.lane[aria-label="${name}"]`);
  const cell = (project, column) => page.locator(`.cell[aria-label="${project}, ${column}"]`);
  const list = (project, column) => cell(project, column).locator("ul");
  const card = (id) => page.locator(`.card-open[data-id="${id}"]`);
  const focused = (id) => card(id).evaluate((n) => n === document.activeElement);
  const ids = (project, column) => cell(project, column).locator(".card-open").evaluateAll((all) => all.map((n) => n.dataset.id));
  const top = (project, column) => list(project, column).evaluate((n) => n.scrollTop);
  // Scrolls and waits for the page to have seen it.
  const scrollTo = (project, column, y) => list(project, column).evaluate((n, to) => new Promise((seen) => {
    n.scrollTop = to;
    requestAnimationFrame(() => requestAnimationFrame(() => seen(n.scrollTop)));
  }), y);
  // How many cards are wholly and at least partly inside their list, and whether it scrolls.
  const view = (project, column) => list(project, column).evaluate((n) => {
    const box = n.getBoundingClientRect();
    const cards = [...n.children].map((c) => c.getBoundingClientRect());
    return {
      whole: cards.filter((c) => c.top >= box.top - 0.5 && c.bottom <= box.bottom + 0.5).length,
      seen: cards.filter((c) => c.bottom > box.top + 0.5 && c.top < box.bottom - 0.5).length,
      scrolls: n.scrollHeight > n.clientHeight + 1 && getComputedStyle(n).overflowY === "scroll",
      ...window.edge(n),
    };
  });
  // At the top: 5 cards and no more, or 5 clear of the fade and, cropped, a sixth
  // with its ID and the start of its title.
  const fits = async (project, column, more = true) => {
    const at = await view(project, column);
    return at.whole === 5 && at.seen === (more ? 6 : 5) && at.scrolls === more && at.fade > 0 === more &&
      (!more || (at.clear >= 5 && at.id && at.title));
  };
  const fade = async (project, column) => (await view(project, column)).fade;
  const says = async (project, column) => JSON.stringify(await view(project, column));
  const inView = (id) => card(id).evaluate((n) => {
    const at = n.closest(".card").getBoundingClientRect();
    return [n.closest("ul"), document.getElementById("board")].every((m) => {
      const box = m.getBoundingClientRect();
      return at.top >= box.top && at.bottom <= box.bottom;
    });
  });
  // The project's count, the four column counts and the total.
  const counts = async () => [await lane("Atlas").locator(".lane-count").textContent(), ...await page.locator(".columns .count").allTextContents(), await page.locator("#card-total").textContent()].join("|");
  await card(done[0]).waitFor();

  step("5 cards high");
  check("5 cards show without scrolling", await fits("Atlas", "Draft", false), await says("Atlas", "Draft"));
  check("of 6, the first 5 show, and the top of the last", await fits("Atlas", "In review"), await says("Atlas", "In review"));
  check("also with titles on several lines", await fits("Atlas", "In progress"), await says("Atlas", "In progress"));
  check("Unassigned does the same", await fits("Unassigned", "Draft"), await says("Unassigned", "Draft"));
  const tallest = await lane("Atlas").locator(".cells").evaluate((n) => {
    const height = (node) => node.getBoundingClientRect().height;
    const inner = [...n.querySelectorAll(".cell")].map((c) => c.lastElementChild.getBoundingClientRect().bottom - c.getBoundingClientRect().top);
    return { row: height(n), inner: Math.max(...inner) };
  });
  check("the project is as tall as its tallest column", tallest.row - tallest.inner >= 0 && tallest.row - tallest.inner < 6, JSON.stringify(tallest));
  await scrollTo("Atlas", "In progress", 9999);
  check("the list scrolls to its last card", await inView(working[6]));
  check("where the fade is gone", (await fade("Atlas", "In progress")) === 0);
  await scrollTo("Atlas", "In progress", 60);
  check("part way it is there", (await fade("Atlas", "In progress")) > 0);
  await scrollTo("Atlas", "In progress", 9999);
  check("the other columns stay", (await top("Atlas", "In review")) === 0 && (await top("Atlas", "Done")) === 0);
  const add = cell("Beacon", "Draft").getByRole("button", { name: "New card" });
  await add.scrollIntoViewIfNeeded();
  const addAt = (await add.boundingBox()).y;
  await scrollTo("Beacon", "Draft", 9999);
  check("New card stays in place above a scrolled list", (await top("Beacon", "Draft")) > 0 && (await add.boundingBox()).y === addAt);
  // The outline reaches 2px past the card, as the ring does.
  const room = (id) => card(id).evaluate((n) => {
    const at = n.closest(".card").getBoundingClientRect(), box = n.closest("ul").getBoundingClientRect();
    return Math.min(at.top - box.top, box.bottom - at.bottom, at.left - box.left, box.right - at.right);
  });
  check("the last card has room for its outline and ring", (await room(working[6])) >= 2, `${await room(working[6])}px`);
  await scrollTo("Atlas", "In progress", 0);
  check("so do the first and the fifth", (await room(working[0])) >= 2 && (await room(working[4])) >= 2);

  step("Focus and the fade");
  // Whether a card is in view and its outline ends above the fade.
  const clear = async (id) => await inView(id) && await card(id).evaluate((n) => {
    const list = n.closest("ul");
    return n.closest(".card").getBoundingClientRect().bottom + 3 <= list.getBoundingClientRect().bottom - window.edge(list).fade + 0.5;
  });
  // Tabs from one card to the next, and names those that are not clear.
  const tabs = async (cards, key) => {
    const hidden = [];
    await card(cards[0]).focus();
    for (const id of cards.slice(1)) {
      await page.keyboard.press(key);
      await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
      if (!(await focused(id)) || !(await clear(id))) hidden.push(id);
    }
    return hidden.join();
  };
  // Titles that are in view, but under the fade or with their card cut at the top.
  const unclear = [];
  for (let y = 0; y <= 90; y += 6) {
    for (const id of working) {
      await card(id).evaluate((n) => n.blur());
      await scrollTo("Atlas", "In progress", y);
      await card(id).focus();
      await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
      if (!(await clear(id))) unclear.push(`${id} from ${y}`);
    }
  }
  check("focus clears a card from any scroll position", unclear.length === 0, unclear.join());
  await scrollTo("Atlas", "In progress", 0);
  // In a window so low that the board has to scroll as well.
  await page.setViewportSize({ width: 1300, height: 420 });
  const low = [];
  for (const id of working) {
    await card(id).evaluate((n) => n.blur());
    await scrollTo("Atlas", "In progress", 0);
    await board.evaluate((n) => { n.scrollTop = 0; });
    await card(id).focus();
    await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
    if (!(await clear(id))) low.push(id);
  }
  check("also when the board scrolls too", low.length === 0, low.join());
  await page.setViewportSize({ width: 1300, height: 900 });
  await scrollTo("Atlas", "In progress", 0);
  const down = await tabs(working, "Tab");
  check("every card reached with Tab is clear of the fade", down === "", down);
  const up = await tabs(working.toReversed(), "Shift+Tab");
  check("and with Shift+Tab", up === "", up);
  await scrollTo("Atlas", "In progress", 0);
  const crop = async () => {
    const box = await list("Atlas", "In progress").boundingBox();
    return [box.x + 30, box.y + box.height - 8];
  };
  await page.mouse.click(...await crop());
  const opened = page.locator("dialog.card-detail");
  check("a click in the fade opens the cropped card", await opened.waitFor({ timeout: 3000 }).then(() => true, () => false) && (await opened.locator(".crumb-id").textContent()) === working[5]);
  await page.keyboard.press("Escape");
  await opened.waitFor({ state: "detached" });
  await scrollTo("Atlas", "In progress", 0);
  // Dragged by the faded part and dropped where it came from, which moves nothing.
  await page.evaluate(() => addEventListener("dragstart", (event) => { window.draggedId = event.target.querySelector?.(".card-open")?.dataset.id; }, { once: true }));
  const [x, y] = await crop();
  await page.mouse.move(x, y);
  await page.mouse.down();
  await page.mouse.move(x + 20, y - 30, { steps: 5 });
  await page.mouse.up();
  const draggedId = await page.evaluate(() => window.draggedId);
  check("and a drag from there takes it", draggedId === working[5], String(draggedId));
  check("the column is as it was", (await ids("Atlas", "In progress")).join() === working.join());
  await scrollTo("Atlas", "In progress", 0);

  step("The height follows the width");
  const listHeight = () => list("Atlas", "In progress").evaluate((n) => n.clientHeight);
  const wide = await listHeight();
  await page.setViewportSize({ width: 1000, height: 900 });
  check("narrower: 5 cards, and taller", await until(async () => (await listHeight()) > wide && await fits("Atlas", "In progress"), 2000), `${wide} -> ${await listHeight()}, ${await says("Atlas", "In progress")}`);
  await lane("Atlas").locator(".disclosure").click();
  await page.setViewportSize({ width: 1300, height: 900 });
  await lane("Atlas").locator(".disclosure").click();
  check("after a resize while collapsed", await until(async () => (await listHeight()) === wide && await fits("Atlas", "In progress"), 2000), `${wide} -> ${await listHeight()}`);
  const kept = await scrollTo("Atlas", "In progress", 60);
  await page.locator(".rail-item").click();
  await page.locator(".conversation").waitFor();
  await page.setViewportSize({ width: 1000, height: 900 });
  const behind = await make("beacon", "Added behind the conversation", "in_review");
  await card(behind).waitFor({ state: "attached", timeout: WITHIN });
  await page.goBack();
  check("after a resize and a redraw behind a conversation", await until(async () => (await listHeight()) > wide, 2000), `${wide} -> ${await listHeight()}`);
  check("which keeps the scroll position", kept === 60 && (await top("Atlas", "In progress")) === kept, String(await top("Atlas", "In progress")));
  await page.setViewportSize({ width: 1300, height: 900 });
  await scrollTo("Atlas", "In progress", 0);
  await api(`/api/cards/${behind}/move`, { project: "beacon", column: "draft" });
  await cell("Beacon", "Draft").locator(`.card-open[data-id="${behind}"]`).waitFor({ state: "attached", timeout: WITHIN });

  step("Done loads 10 at a time");
  const loaded = async (n) => JSON.stringify(await ids("Atlas", "Done")) === JSON.stringify(done.slice(0, n));
  const tally = () => lane("Atlas").locator(".tally").allTextContents().then((all) => all.join("|"));
  const all = "43 cards|20|7|6|25|58";
  check("the 10 latest are there", await loaded(10), String((await ids("Atlas", "Done")).length));
  check("5 of them show", await fits("Atlas", "Done"), await says("Atlas", "Done"));
  check("the counts cover all", (await counts()) === all, await counts());
  check("an agent on a card not loaded is counted", await until(async () => (await tally()) === "1 working", 5000) && (await card(done[22]).count()) === 0, await tally());
  // Scrolled by focus, as Shift+Tab from below does.
  await card(done[9]).focus();
  check("focus on the last of them loads 10 more", await until(() => loaded(20), 2000));
  check("and leaves it clear of the fade", (await fade("Atlas", "Done")) > 0 && await clear(done[9]));
  await page.reload();
  await card(done[0]).waitFor();
  await until(async () => (await tally()) === "1 working", 5000);
  await scrollTo("Atlas", "Done", 9999);
  check("scrolling to the end loads 10 more", await until(() => loaded(20), 2000), String((await ids("Atlas", "Done")).length));
  check("and the fade stays", (await fade("Atlas", "Done")) > 0);
  check("with the same counts", (await counts()) === all && (await tally()) === "1 working", await counts());

  step("An outside change");
  const at = { Done: await scrollTo("Atlas", "Done", 400), "In progress": await scrollTo("Atlas", "In progress", 50), "In review": await scrollTo("Atlas", "In review", 20) };
  await card(done[14]).evaluate((n) => n.focus({ preventScroll: true }));
  bdd("update", reviews[0], "--title", "Retitled outside");
  check("arrives", await until(async () => (await card(reviews[0]).textContent()) === "Retitled outside", WITHIN));
  const now = {};
  for (const column of Object.keys(at)) now[column] = await top("Atlas", column);
  check("every list keeps its scroll position", JSON.stringify(now) === JSON.stringify(at) && Object.values(at).every((y) => y > 0), `${JSON.stringify(at)} -> ${JSON.stringify(now)}`);
  check("the loaded cards stay", await loaded(20));
  check("and so does focus", await focused(done[14]));
  await scrollTo("Atlas", "Done", 9999);
  check("the end loads the last 5", await until(() => loaded(25), 2000), String((await ids("Atlas", "Done")).length));
  check("where the fade stays until it is reached", (await fade("Atlas", "Done")) > 0);
  await scrollTo("Atlas", "Done", 9999);
  check("and then goes", (await fade("Atlas", "Done")) === 0 && await inView(done[24]));
  check("with the same counts still", (await counts()) === all, await counts());
  check("the agent's card shows its state", (await page.locator(".card", { has: card(done[22]) }).locator(".state").textContent()) === "Working" && (await tally()) === "1 working");

  step("Archiving while cards are not loaded");
  await page.reload();
  await card(done[0]).waitFor();
  check("a reload starts with 10", await loaded(10));
  await page.getByRole("button", { name: `Archive ${done[1]}` }).click();
  await card(done[1]).waitFor({ state: "detached" });
  done.splice(1, 1);
  check("the next card comes in", await loaded(10), (await ids("Atlas", "Done")).join());
  check("the list is 5 cards high", await fits("Atlas", "Done"), await says("Atlas", "Done"));
  check("the counts follow", (await counts()) === "42 cards|20|7|6|24|57", await counts());
  check("focus moves to the card after it", await focused(done[1]));

  step("The details of a card that is not loaded");
  const far = done[21]; // the one with the agent
  const detail = page.locator("dialog.card-detail");
  await scrollTo("Atlas", "Done", 9999);
  await until(() => loaded(20), 2000);
  await scrollTo("Atlas", "Done", 9999);
  await card(far).click();
  await detail.locator(".history li a").click();
  await page.locator(".conversation").waitFor();
  // Reloading the conversation makes the page forget what was loaded, and Back
  // returns to the details over the board.
  await page.reload();
  await page.locator(".conversation").waitFor();
  await card(done[0]).waitFor({ state: "attached" });
  await page.goBack();
  await detail.waitFor();
  check("are open while it is not loaded", (await card(far).count()) === 0 && await loaded(10));
  await page.keyboard.press("Escape");
  check("closing them loads and focuses it", await until(async () => (await card(far).count()) === 1 && await focused(far), 2000));
  check("in view", await inView(far));

  step("A drop on a scrolled list");
  const before = await scrollTo("Atlas", "Done", 300);
  const review = reviews[5];
  await scrollTo("Atlas", "In review", 9999);
  const reviewTop = await top("Atlas", "In review");
  const boardTop = await board.evaluate((n) => n.scrollTop);
  const from = await card(review).boundingBox();
  const to = await cell("Atlas", "Done").boundingBox();
  await page.mouse.move(from.x + 5, from.y + 5);
  await page.mouse.down();
  // On the faded edge of the list.
  const edge = await list("Atlas", "Done").boundingBox();
  await page.mouse.move(to.x + 40, edge.y + edge.height - 12, { steps: 5 });
  await page.mouse.move(to.x + 45, edge.y + edge.height - 8, { steps: 2 });
  await page.mouse.up();
  done.unshift(review);
  check("puts the card first in Done", await until(async () => (await ids("Atlas", "Done"))[0] === review, 3000), (await ids("Atlas", "Done"))[0]);
  check("with focus", await until(() => focused(review), 2000));
  check("neither the list nor the board scrolls", before === 300 && (await top("Atlas", "Done")) === before && (await board.evaluate((n) => n.scrollTop)) === boardTop, `${before} -> ${await top("Atlas", "Done")}`);
  check("the column it left has 5 cards, no scrolling and no fade", reviewTop > 0 && await fits("Atlas", "In review", false), await says("Atlas", "In review"));
  // Between the last card and the bottom of a taller neighbour.
  const loose = cell("Beacon", "In progress");
  await loose.scrollIntoViewIfNeeded();
  const source = await card(drafts[0]).boundingBox();
  const empty = await loose.boundingBox();
  await page.mouse.move(source.x + 5, source.y + 5);
  await page.mouse.down();
  await page.mouse.move(empty.x + 40, empty.y + empty.height - 12, { steps: 5 });
  await page.mouse.move(empty.x + 45, empty.y + empty.height - 8, { steps: 2 });
  await page.mouse.up();
  check("a cell takes a card below its list", await until(async () => (await ids("Beacon", "In progress")).join() === drafts[0], 3000));

  step("A new card in a full Draft list");
  await scrollTo("Beacon", "Draft", 0);
  await add.click();
  await page.locator("dialog.new-card textarea").fill("Created below the fifth");
  await page.locator("dialog.new-card button[type=submit]").click();
  const created = page.locator(".card-open:focus", { hasText: "Created below the fifth" });
  check("has focus", await created.waitFor({ timeout: 3000 }).then(() => true, () => false));
  const createdId = await created.getAttribute("data-id");
  check("is in view, with room for its outline", await inView(createdId) && (await room(createdId)) >= 2 && (await top("Beacon", "Draft")) > 0);

  step("The last Done cards");
  await page.reload();
  await card(done[0]).waitFor();
  for (const id of done.slice(2)) bdd("label", "add", id, "archived");
  check("2 are left", await until(async () => (await ids("Atlas", "Done")).length === 2, WITHIN));
  const empties = () => cell("Atlas", "Done").locator(".empty-cell").count();
  await page.getByRole("button", { name: `Archive ${done[0]}` }).click();
  await card(done[0]).waitFor({ state: "detached" });
  check("with one left the cell is not empty", (await empties()) === 0 && (await ids("Atlas", "Done")).join() === done[1]);
  await page.getByRole("button", { name: `Archive ${done[1]}` }).click();
  check("with none left it is", await until(async () => (await empties()) === 1, 2000));
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => server?.stop()],
    ["its run ends", () => { if (run) try { seed("end", run); } catch (error) { console.log(String(error)); } }],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(work, { recursive: true, force: true });
}
finish();

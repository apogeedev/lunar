// A card's conversation history and run links: bin/lunar, a temporary data root,
// runs seeded in real tmux sessions, and a real browser.
import { execFileSync } from "node:child_process";
import { mkdtempSync, realpathSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

const shot = async (page, name) => { if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `${name}.png`) }); };
const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = mkdtempSync(join(tmpdir(), "lunar-history-"));
const data = realpathSync(work);
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, input) => execFileSync(seedBin, [data, command, id], { input, encoding: "utf8" }).trim();
const append = (id, events) => seed("append", id, JSON.stringify(events));
const say = (id, text, role = "assistant") => ["message", { id, role, text }];

let server, browser;
const started = [];
try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: data });
  const api = async (path, body) => (await fetch(server.url + path, body && { method: "POST", body: JSON.stringify(body) })).json();
  const project = (await api("/api/projects", { name: "Atlas" })).slug;
  const card = (await api("/api/cards", { project, prompt: "History card" })).id;
  const other = (await api("/api/cards", { project, prompt: "Other card" })).id;
  const start = (id) => { const run = seed("start", id); started.push(run); return run; };

  const foreign = start(other);
  append(foreign, [say("x", "Another card's secret")]);
  seed("end", foreign);

  // 22 ended runs, then a live one that continues the last of them.
  const ended = [];
  for (let i = 1; i <= 22; i++) {
    const run = start(card);
    append(run, [say("m", `Turn of run ${i}`)]);
    if (i === 1) {
      append(run, [["request", { id: "q", type: "question", questions: [{ question: "Which?", options: [{ label: "A" }] }] }],
        ["tool_call", { id: "t", name: "Bash", input: { command: "ls" } }]]);
    }
    seed("end", run);
    ended.push(run);
  }
  const long = "A long point that wraps over several lines on a narrow screen. ".repeat(4);
  seed("summary", ended[21], `${long}\nSecond point <img src=x onerror="window.pwned=1">\nThird point\nFourth point`);
  const live = seed("continue", ended[0]);
  started.push(live);
  append(live, [say("c", "Turn of the continuation")]);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1000, height: 700 } });
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const dialog = page.locator("dialog.card-detail");
  const entries = dialog.locator(".history li");
  const view = page.locator(".conversation");
  const shows = (text) => view.getByText(text).first().waitFor({ timeout: 6000 }).then(() => true, () => false);
  const link = (run) => dialog.locator(`li[data-run="${run}"] a`);
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement).catch(() => false);
  const ids = () => entries.evaluateAll((n) => n.map((li) => li.dataset.run));
  const controls = () => view.locator("textarea, input, section.decision, .launch-banner button, .end-session").count();

  // Holds the first response to `url` until released; later ones pass.
  const hold = async (url) => {
    let release, arrived = false;
    const gate = new Promise((resolve) => { release = resolve; });
    let first = true;
    await page.route(url, async (route) => {
      if (!first) return route.continue();
      first = false;
      const response = await route.fetch();
      arrived = true;
      await gate;
      await route.fulfill({ response });
    });
    return {
      // Fails, rather than hangs, if the request is never made.
      held: async () => {
        if (!await until(async () => arrived)) throw new Error(`no request for ${url}`);
      },
      release: async () => {
        const done = page.waitForResponse(url);
        release();
        await (await done).finished();
        await page.unroute(url);
      },
    };
  };
  step("The list");
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  const newest = [live, ...ended.toReversed()];
  check("all runs are counted", (await dialog.locator(".history-head span").textContent()) === "23");
  check("live first, then newest ended", (await ids()).join() === newest.slice(0, 21).join());
  check("the live entry says where it came from", (await entries.first().textContent()).includes("Continued from Claude Code"));
  check("an ended entry gives times and duration", /\d\d:\d\d–\d\d:\d\d · /.test(await entries.nth(1).locator(".when").textContent()));
  check("a run without a summary says so", (await entries.nth(2).textContent()).includes("No summary"));
  check("summary HTML is text", (await dialog.locator(".history img").count()) === 0);
  await shot(page, "history");
  await page.setViewportSize({ width: 375, height: 600 });
  const height = (await entries.nth(1).locator(".summary").boundingBox()).height;
  check("a summary shows three lines at most", height > 40 && height < 60, String(height));
  await shot(page, "history-narrow");
  check("nothing overflows sideways", await dialog.evaluate((n) => [n, ...n.querySelectorAll(".dialog-body, .history")].every((m) => m.scrollWidth <= m.clientWidth)));
  await page.setViewportSize({ width: 1000, height: 700 });

  step("Summaries made while the card is open");
  await link(ended[20]).focus();
  seed("summary", ended[20], "Made just now");
  check("one appears by itself", await until(async () => (await entries.nth(2).textContent()).includes("↳Made just now")));
  check("focus stays on its entry", await focused(link(ended[20])));
  await page.route(`**/api/cards/${card}/runs`, async (route) => {
    const response = await route.fetch();
    const page = await response.json();
    for (const run of page.runs) if (run.id === ended[19]) run.summaryStatus = "generating";
    await route.fulfill({ response, json: page });
  });
  check("one being made says so", await until(async () => (await entries.nth(3).textContent()).includes("Summarizing…")));
  await page.unroute(`**/api/cards/${card}/runs`);
  check("the list keeps its order", (await ids()).join() === newest.slice(0, 21).join());

  step("Summaries disabled for a runtime");
  const disabledText = "Summary disabled for this runtime, enable it in Settings";
  const summaryChoice = async (enabled) => {
    const response = await fetch(server.url + "/api/settings/summarization", {
      method: "PUT",
      body: JSON.stringify({ summarization: {
        codex: enabled ? "codex" : "disabled",
        claude: enabled ? "claude" : "disabled",
        opencode: "disabled",
        openCodeModel: "",
      } }),
    });
    if (response.status !== 204) throw new Error(`setting summarization returned ${response.status}`);
  };
  const noteFor = (run) => dialog.locator(`li[data-run="${run}"] .no-summary`);
  await summaryChoice(false);
  check("a live and an ended run without a summary say it is disabled", await until(async () =>
    (await noteFor(live).allTextContents())[0] === disabledText && (await noteFor(ended[19]).allTextContents())[0] === disabledText));
  check("an existing summary stays visible while its runtime is disabled",
    await entries.nth(2).locator(".summary").textContent() === "↳Made just now");
  await page.setViewportSize({ width: 375, height: 600 });
  check("the disabled message fits at 375px", await noteFor(live).evaluate((node) =>
    [node, node.closest("li"), node.closest(".history")].every((item) => item.scrollWidth <= item.clientWidth)));
  await page.setViewportSize({ width: 1000, height: 700 });
  await link(ended[19]).focus();
  await summaryChoice(true);
  check("enabling summaries updates the open list and keeps focus on its entry", await until(async () =>
    await noteFor(live).count() === 0 && await noteFor(ended[19]).textContent() === "No summary" && await focused(link(ended[19]))));

  step("Older pages");
  const more = dialog.getByRole("button", { name: "Show older conversations" });
  const last = await hold(new RegExp(`/api/cards/${card}/runs\\?before=`));
  await more.press("Enter");
  await last.held();
  await page.keyboard.press("Shift+Tab");
  check("the keyboard can move on while a page loads", await focused(link(ended[2])));
  await last.release();
  await until(async () => (await ids()).join() === newest.join());
  check("and stays where it went", !(await more.isVisible()) && await focused(link(ended[2])));
  await page.keyboard.press("Escape");
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  await more.press("Enter");
  check("the rest follow in order", await until(async () => (await ids()).join() === newest.join()));
  check("the control goes and focus moves to what it brought", !(await more.isVisible()) && await focused(link(ended[1])));

  step("Read an ended run while one is live, and come back");
  await link(ended[0]).press("Enter");
  check("that run opens", await shows("Turn of run 1") && (await view.getByText("Turn of the continuation").count()) === 0);
  check("at its own address", page.url().endsWith(`#conversation=${card}&run=${ended[0]}`));
  check("read-only", await shows("Transcript is read-only") && (await controls()) === 0);
  await page.reload();
  check("a reload keeps the run", await shows("Turn of run 1") && (await view.getByText("Turn of run 2", { exact: true }).count()) === 0);
  await page.goBack();
  check("Back returns to the card", await dialog.waitFor({ timeout: 6000 }).then(() => true, () => false));
  check("and to its entry, past the first page", await until(() => focused(link(ended[0]))));
  await page.goForward();
  check("Forward shows the run again", await shows("Turn of run 1") && await until(async () => (await dialog.count()) === 0));
  await page.goBack();
  await dialog.waitFor();
  await page.keyboard.press("Escape");
  await page.reload();
  await page.waitForTimeout(500);
  check("a closed card stays closed over a reload", (await dialog.count()) === 0);

  step("A card still loading when the history moves on");
  const runsURL = `**/api/cards/${card}/runs`;
  await page.goto(server.url);
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await link(ended[21]).click();
  await shows("Turn of run 22");
  const slow = await hold(runsURL);
  await page.goBack();
  await slow.held();
  await page.goForward();
  await shows("Turn of run 22");
  await slow.release();
  await page.waitForTimeout(500);
  check("it does not open over the transcript", (await dialog.count()) === 0 && page.url().endsWith(`&run=${ended[21]}`));
  await page.goBack();
  check("and Back still brings the card", await dialog.waitFor({ timeout: 6000 }).then(() => true, () => false));
  await page.keyboard.press("Escape");

  step("A live list older than the run's end");
  const third = (await api("/api/cards", { project, prompt: "Third card" })).id;
  const stale = start(third);
  append(stale, [say("s", "Turn of the stale run")]);
  const list = await hold("**/api/runs");
  await page.goto(`${server.url}/?stale`);
  await list.held(); // read while the run was live
  seed("end", stale);
  await page.evaluate((hash) => { location.hash = hash; }, `conversation=${third}&run=${stale}`);
  check("the archive renders", await shows("Turn of the stale run") && await shows("Transcript is read-only"));
  // Controls that a later read takes away again count too.
  await page.evaluate(() => {
    window.offered = false;
    new MutationObserver(() => {
      if (document.querySelector(".conversation :is(textarea, .end-session, section.decision)")) window.offered = true;
    }).observe(document.body, { childList: true, subtree: true });
  });
  await list.release();
  await page.locator(`.rail-item[data-run="${stale}"]`).waitFor({ state: "attached" }).catch(() => {});
  await page.waitForTimeout(2500); // past the next read of the list
  check("it gains no controls", !(await page.evaluate(() => window.offered)) && (await controls()) === 0);

  step("A continuation");
  await page.goto(`${server.url}/#conversation=${card}&run=${live}`);
  check("shows what it inherited", await shows("Turn of run 1") && await shows("Turn of the continuation"));
  check("with a divider naming both agents", await shows("Continued with Codex · from Claude Code"));
  await shot(page, "continuation");
  const segment = view.locator(".segment");
  check("the inherited part is attributed to its author", (await segment.locator(".who").allTextContents()).includes("Claude Code"));
  check("and has no controls", (await segment.locator("button:visible, input, textarea").count()) === 0
    && (await segment.textContent()).includes("No decision was confirmed"));
  const call = segment.locator(".tool");
  check("its unfinished call says so and does not pulse", (await call.locator(".mark").getAttribute("title")) === "no result recorded" && (await call.evaluate((n) => n.getAnimations({ subtree: true }).length)) === 0 && (await segment.locator(".cluster").count()) === 0);
  check("only the dividers of a continuation show", await view.locator(".opening").isHidden());
  check("the live run keeps its composer", (await view.locator("textarea").count()) === 1);

  step("An older inherited page that brings the call before a lone one");
  const paged = (await api("/api/cards", { project, prompt: "Paged card" })).id;
  const source = start(paged);
  // The latest page of 200 begins with the second of two consecutive calls.
  append(source, [...Array.from({ length: 30 }, (_, i) => say(`o${i}`, `Older turn ${i}`)), ["tool_call", { id: "t1", name: "Bash", input: { command: "before" } }], ["tool_call", { id: "t2", name: "Bash", input: { command: "after" } }],
    ...Array.from({ length: 199 }, (_, i) => say(`p${i}`, `Inherited turn ${i}`))]);
  seed("end", source);
  const heir = seed("continue", source);
  started.push(heir);
  await page.goto(`${server.url}/#conversation=${paged}&run=${heir}`);
  await shows("Inherited turn 0");
  check("the call is alone at first", (await call.count()) === 1 && (await segment.locator(".cluster").count()) === 0);
  const older = await hold(new RegExp(`/api/runs/${source}/events\\?.*before=32(&|$)`));
  await view.locator(".reading").evaluate((n) => { n.scrollTop = 0; });
  await older.held();
  check("a line says that more is on its way", (await segment.locator(".earlier").textContent()) === "Loading earlier messages…" && (await view.getByRole("button", { name: /earlier/i }).count()) === 0);
  await shot(page, "earlier");
  const after = call.filter({ hasText: "after" }).locator("summary");
  await after.focus();
  const was = (await after.boundingBox()).y;
  await older.release();
  check("both form a group", await until(async () => (await call.count()) === 2 && (await segment.locator(".cluster").count()) === 1));
  check("which is open, with the focus kept on the call", await after.isVisible() && await focused(after));
  check("itself still closed", await call.evaluateAll((n) => n.every((m) => !m.open)));
  const moved = (await after.boundingBox()).y - was;
  check("and the reader's place kept", Math.abs(moved) < 2, String(moved));
  await segment.locator(".cluster > summary").click();
  check("the group still closes", await after.isHidden());

  step("Scrolling up through every inherited part");
  const deep = (await api("/api/cards", { project, prompt: "Deep card" })).id;
  const turns = (name) => Array.from({ length: 450 }, (_, i) => say(`${name}${i}`, `${name} ${i}`));
  const eldest = start(deep);
  append(eldest, turns("Eldest"));
  seed("end", eldest);
  const middle = seed("continue", eldest);
  started.push(middle);
  append(middle, turns("Middle"));
  seed("end", middle);
  const newestRun = seed("continue", middle);
  started.push(newestRun);
  append(newestRun, turns("Newest"));
  const flight = {}; // for each run, the requests for earlier events now and at most
  const isOlder = (r) => /\/api\/runs\/([^/]+)\/events\?.*before=/.exec(r.url())?.[1];
  page.on("request", (r) => {
    const id = isOlder(r);
    if (!id) return;
    const of = flight[id] ??= { now: 0, most: 0, all: 0 };
    of.all++;
    of.most = Math.max(of.most, ++of.now);
  });
  for (const over of ["requestfinished", "requestfailed"]) page.on(over, (r) => { if (isOlder(r)) flight[isOlder(r)].now--; });
  await page.goto(`${server.url}/#conversation=${deep}&run=${newestRun}`);
  await shows("Newest 449");
  const texts = () => view.locator(".turns > .message").evaluateAll((n) => n.filter((m) => m.checkVisibility()).map((m) => /(Eldest|Middle|Newest) \d+$/.exec(m.textContent)?.[0]));
  const order = ["Eldest", "Middle", "Newest"].flatMap((name) => Array.from({ length: 450 }, (_, i) => `${name} ${i}`));
  // Whatever shows is the end of the whole, at every step.
  let gapless = true, steps = 0, all = [];
  await view.locator(".reading").hover();
  await until(async () => {
    await page.mouse.wheel(0, -5000);
    await page.waitForTimeout(30);
    all = await texts();
    steps++;
    gapless &&= all.join() === order.slice(-all.length).join();
    return all.length === order.length;
  }, 40000);
  check("reaches the first message of the first", all.join() === order.join(), `${all.length} of ${order.length}`);
  check("with no gap on the way", gapless && steps > 3, `${steps} steps`);
  check("one request at a time for each", Object.keys(flight).length === 3 && Object.values(flight).every(({ most }) => most === 1), JSON.stringify(flight));
  const total = () => Object.values(flight).reduce((sum, { all }) => sum + all, 0);
  const enough = total();
  await page.keyboard.press("End");
  await page.keyboard.press("Home");
  await page.waitForTimeout(500);
  check("and none once all is there", total() === enough && (await view.locator(".earlier:visible").count()) === 0);

  step("Links that name no run of the card");
  for (const [what, run] of [["another card's run", foreign], ["an unknown run", "nope"], ["an empty run", ""], ["a dot run", "."], ["a dot-dot run", ".."]]) {
    await page.goto(`${server.url}/#conversation=${card}&run=${run}`);
    await page.reload();
    check(`${what} is refused`, await shows("This conversation wasn’t found on this card."));
    await page.waitForTimeout(2500);
    check(`${what} shows nothing else`, (await view.locator(".turns > *").count()) === 0 && (await controls()) === 0);
  }

  step("A card link without a run");
  await page.goto(`${server.url}/#conversation=${card}`);
  check("still shows the live run", await shows("Turn of the continuation"));
  seed("end", live);
  await page.goto(`${server.url}/#conversation=${other}`);
  check("or else the latest", await shows("Another card's secret"));

  step("A summary for a row that an ending run pushes to the next page");
  const later = start(card);
  append(later, [say("l", "Turn of a later run")]);
  await page.goto(server.url);
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  const boundary = (await ids()).at(-1);
  await more.press("Enter");
  await until(async () => !(await more.isVisible()));
  await link(boundary).focus();
  seed("end", later);
  seed("summary", boundary, "Summarized past the page boundary");
  const row = dialog.locator(`li[data-run="${boundary}"]`);
  check("it still appears", await until(async () => (await row.textContent()).includes("↳Summarized past the page boundary")));
  check("and the same link keeps focus", await focused(link(boundary)));
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  for (const id of started) try { seed("end", id); } catch { /* already ended */ }
  rmSync(work, { recursive: true, force: true });
}
finish();

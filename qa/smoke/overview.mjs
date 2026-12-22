// Agents and their cards on the Overview: bin/lunar, a temporary data root, real
// tmux sessions seeded with scripted events, and a real browser.
import { execFileSync } from "node:child_process";
import { mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until, settle, stopTmux } from "./harness.mjs";

// The documented 5 second refresh interval, with slack for the request itself.
const WITHIN = 7000;

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const shots = process.env.SMOKE_SHOTS && resolve(process.env.SMOKE_SHOTS);
if (shots) mkdirSync(shots, { recursive: true });
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = mkdtempSync(join(tmpdir(), "lunar-overview-"));
const data = realpathSync(work);
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, events) => execFileSync(seedBin, [data, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim(); // bounded, as teardown calls it too
const status = (run, state) => seed("append", run, [["status", { state }]]);

let server, browser;
const started = [];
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
  const start = (card, state) => {
    const run = seed("start", card);
    started.push(run);
    if (state) status(run, state);
    return run;
  };
  for (const name of ["lunar-web", "runtime-adapters", "docs"]) await api("/api/projects", { name });
  await make("", "Write a section on folders");
  await make("lunar-web", "Keyboard shortcuts for moving cards");
  const compact = await make("lunar-web", "Compact Overview layout", "in_progress");
  const idle = await make("lunar-web", "Transcript: collapse long tool clusters", "in_progress");
  await make("lunar-web", "Archive button on Done cards", "in_review");
  const done = await make("lunar-web", "Stretch card hit area over the whole card", "done");
  const resume = await make("runtime-adapters", "Codex adapter: resume after tmux restart", "in_progress");
  const signIn = await make("runtime-adapters", "Settings: show sign-in state for each runtime", "in_review");
  await make("runtime-adapters", "Claude Code version floor check", "done");
  await make("docs", "Describe the board");
  const idleRun = start(idle, "idle");
  const resumeRun = start(resume, "working");
  const compactRun = start(compact, "working");
  const signInRun = start(signIn);
  seed("append", signInRun, [["request", { id: "q", type: "question", questions: [{ question: "Which?", options: [{ label: "A" }, { label: "B" }] }] }]]);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1440, height: 820 } });
  // A healthy runtime snapshot keeps Settings from opening over the board.
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const agent = (run) => page.locator(`.rail-item[data-run="${run}"]`);
  const open = (id) => page.locator(`.card-open[data-id="${id}"]`);
  const card = (id) => page.locator(`.card:has(.card-open[data-id="${id}"])`);
  const lane = (name) => page.locator(`section.lane[aria-label="${name}"]`);
  const order = () => page.locator(".rail-item").evaluateAll((all) => all.map((n) => n.dataset.run).join());
  const tallies = async (name) => (await lane(name).locator(".tally").allTextContents()).join("|");
  const ringed = () => page.locator(".card.ring .card-open").evaluateAll((all) => all.map((n) => n.dataset.id).join());
  const marked = () => page.locator(".rail-item.linked").evaluateAll((all) => all.map((n) => n.dataset.run).join());
  // Which card is ringed and which agent has the hover style.
  const linked = async (id, run) => (await ringed()) === id && (await marked()) === run;
  const now = async () => `ring ${await ringed()}, agent ${await marked()}`;
  const away = () => page.mouse.move(700, 800);
  // An outside change that redraws the board.
  const redraw = async () => {
    const id = await make("docs", "Added outside");
    await open(id).waitFor({ state: "attached", timeout: WITHIN });
  };

  step("Agents, newest first");
  const first = [signInRun, compactRun, resumeRun, idleRun].join();
  check("the newest is on top", await until(async () => (await order()) === first), await order());
  check("the heading counts them", (await page.locator(".agents-head").textContent()) === "Agents4");
  check("a row reads its title and state", await page.getByRole("button", { name: /^Compact Overview layout\s*, Working$/ }).count() === 1);
  check("its tooltip adds the runtime", (await agent(compactRun).getAttribute("title")) === "Compact Overview layout · Working · Claude Code");
  if (shots) await page.screenshot({ path: join(shots, "overview.png") });

  step("Lane counts");
  check("working and needs input are counted", (await tallies("lunar-web")) === "1 working" && (await tallies("runtime-adapters")) === "1 working|1 needs input", await tallies("runtime-adapters"));
  check("a lane without agents shows neither", (await tallies("docs")) === "");
  status(idleRun, "working");
  check("a state change shows without a reload", await until(async () => (await tallies("lunar-web")) === "2 working"));
  check("and keeps the order", (await order()) === first);
  await lane("runtime-adapters").locator(".disclosure").click();
  seed("append", signInRun, [["resolved", { id: "q", answers: [{ selected: ["B"] }] }], ["status", { state: "working" }]]);
  check("a collapsed lane follows too", await until(async () => (await tallies("runtime-adapters")) === "2 working"), await tallies("runtime-adapters"));
  check("still in order", (await order()) === first);

  step("A card in a collapsed lane");
  await agent(resumeRun).hover();
  check("gets no visible ring", !(await card(resume).isVisible()) && (await page.locator(".card.ring:visible").count()) === 0);
  check("and its lane stays collapsed", (await lane("runtime-adapters").locator(".disclosure").getAttribute("aria-expanded")) === "false");
  await lane("runtime-adapters").locator(".disclosure").click();
  await page.locator("h1").click();
  await away();
  check("nothing is linked at rest", await linked("", ""), await now());

  step("From an agent to its card");
  await agent(compactRun).hover();
  check("hover rings exactly its card", await linked(compact, compactRun), await now());
  if (shots) await page.screenshot({ path: join(shots, "overview-linked.png") });
  await redraw();
  check("a refresh keeps the ring", await linked(compact, compactRun), await now());
  await agent(resumeRun).hover();
  check("the next agent takes over", await linked(resume, resumeRun), await now());
  await away();
  check("leaving clears it", await linked("", ""), await now());
  await agent(compactRun).focus();
  check("focus rings exactly its card", await linked(compact, compactRun), await now());
  await redraw();
  check("also after a refresh", await linked(compact, compactRun), await now());
  await page.locator("#settings-open").focus();
  check("losing focus clears it", await linked("", ""), await now());

  step("From a card to its agent");
  await open(compact).hover();
  check("hover marks exactly its agent", await linked("", compactRun), await now());
  await redraw();
  check("a refresh keeps the mark", await until(() => linked("", compactRun), 1000), await now());
  await open(done).hover();
  check("a card without an agent marks none", await linked("", ""), await now());
  await away();
  await open(resume).focus();
  check("focus marks exactly its agent", await linked("", resumeRun), await now());
  await redraw();
  check("also after a refresh", await linked("", resumeRun), await now());
  await agent(compactRun).hover();
  check("hovering an agent wins over the focused card", await linked(compact, compactRun), await now());
  await redraw();
  check("also after a refresh", await linked(compact, compactRun), await now());
  await away();
  await page.locator("#settings-open").focus();
  check("leaving both clears it", await linked("", ""), await now());

  step("A new agent on a Done card");
  const doneRun = start(done, "working");
  check("appears on top", await until(async () => (await order()) === [doneRun, first].join()), await order());
  check("and in its lane's count", await until(async () => (await tallies("lunar-web")) === "3 working"), await tallies("lunar-web"));
  check("the card shows its state and archive", (await card(done).locator(".card-top .state").textContent()) === "Working" && (await card(done).getByRole("button", { name: `Archive ${done}` }).count()) === 1);
  await card(done).hover();
  if (shots) await page.screenshot({ path: join(shots, "overview-done-agent.png") });
  await card(done).getByRole("button", { name: `Archive ${done}` }).click();
  await card(done).waitFor({ state: "detached" });
  check("archiving opens nothing", (await page.locator("dialog, .conversation").count()) === 0);
  check("and leaves the lane's count at once", (await tallies("lunar-web")) === "2 working", await tallies("lunar-web"));
  seed("end", doneRun);
  check("an ended agent leaves the list", await until(async () => (await order()) === first), await order());

  step("The needs-input dot");
  seed("append", signInRun, [["request", { id: "q2", type: "question", questions: [{ question: "Again?", options: [{ label: "A" }, { label: "B" }] }] }]]);
  const animation = () => agent(signInRun).locator(".dot").evaluate((n) => getComputedStyle(n).animationName);
  check("pulses", await until(async () => (await animation()) === "pulse"));
  await page.emulateMedia({ reducedMotion: "reduce" });
  check("except with reduced motion", (await animation()) === "none");
  await page.emulateMedia({ reducedMotion: null });

  step("The running build");
  const build = page.locator("#build-version");
  const head = execFileSync("git", ["rev-parse", "HEAD"], { cwd: root, encoding: "utf8" }).slice(0, 7);
  const [, version] = readFileSync(join(root, "cmd/lunar/version.go"), "utf8").match(/^var Version = "([^"]+)"$/m);
  check("the left bar shows its version and commit", await until(async () => (await build.textContent()) === `v${version} (${head})`), await build.textContent());
  // Where the footer is, and whether the agents scroll above it.
  const footer = () => page.evaluate(() => {
    const nav = document.querySelector("nav");
    const agents = document.querySelector(".live-agents");
    const box = document.querySelector(".build").getBoundingClientRect();
    return {
      bottom: box.bottom === innerHeight,
      below: agents.getBoundingClientRect().bottom <= box.top,
      scrolls: agents.scrollHeight > agents.clientHeight,
      still: nav.scrollHeight <= nav.clientHeight && nav.scrollWidth <= nav.clientWidth && document.documentElement.scrollWidth <= innerWidth,
    };
  });
  const placed = async (name, scrolls) => {
    const at = await footer();
    check(name, at.bottom && at.below && at.still && at.scrolls === scrolls, JSON.stringify(at));
  };
  await placed("at the bottom of the window", false);
  await page.setViewportSize({ width: 1440, height: 200 });
  await placed("and stays there while more agents than fit scroll", true);
  await page.locator(".rail-item").last().scrollIntoViewIfNeeded();
  await placed("also scrolled to the last agent", true);
  await page.setViewportSize({ width: 640, height: 700 });
  await placed("and in a narrow window", false);
  const line = await build.evaluate((n) => {
    const text = n.textContent;
    const height = n.offsetHeight;
    n.textContent = "v10.20.30-beta.1 (6126afa)";
    const cut = { width: document.querySelector("nav").offsetWidth, oneLine: n.offsetHeight === height && height < 20, cut: n.scrollWidth > n.clientWidth, ellipsis: getComputedStyle(n).textOverflow === "ellipsis" };
    const { scrollWidth, clientWidth } = document.querySelector("nav");
    n.textContent = text;
    return { ...cut, fits: scrollWidth <= clientWidth };
  });
  check("where a long version is cut on one line", line.width === 128 && line.oneLine && line.cut && line.ellipsis && line.fits, JSON.stringify(line));
  await page.setViewportSize({ width: 1440, height: 820 });

  const other = await context.newPage();
  other.on("pageerror", (e) => errors.push(String(e)));
  let answer;
  await other.route("**/api/version", (route) => { answer = route; });
  await other.goto(server.url);
  if (!(await until(() => answer, WITHIN))) throw new Error("the page did not ask for /api/version");
  await other.locator(".rail-item").first().waitFor();
  check("a placeholder shows until it is known", (await other.locator("#build-version").textContent()) === "v…");
  const warned = other.waitForEvent("console", (message) => message.text().includes("/api/version: 500"));
  await answer.fulfill({ status: 500, json: { error: "internal" } });
  await warned;
  check("and after a failure, with the board and agents in place", (await other.locator("#build-version").textContent()) === "v…" && (await other.locator(".card").count()) > 0 && (await other.locator(".rail-item").count()) === 4);
  await other.close();

  step("A narrow window");
  await page.setViewportSize({ width: 390, height: 700 });
  const fits = await page.evaluate(() => {
    const overlap = (nodes) => nodes.some((n, i) => i && n.getBoundingClientRect().left < nodes[i - 1].getBoundingClientRect().right - 0.5);
    return {
      page: document.documentElement.scrollWidth <= innerWidth,
      bar: !overlap([...document.querySelector(".content > header").children]),
      rail: [...document.querySelectorAll("nav a, .rail-item")].every((row) => !overlap([...row.querySelectorAll(":scope > :not(.visually-hidden)")]) && row.scrollWidth <= row.clientWidth && row.scrollHeight <= row.clientHeight),
      board: document.getElementById("board").scrollWidth > document.getElementById("board").clientWidth,
    };
  });
  check("nothing overlaps and the board scrolls sideways", Object.values(fits).every(Boolean), JSON.stringify(fits));
  if (shots) await page.screenshot({ path: join(shots, "overview-narrow.png") });
  await page.setViewportSize({ width: 1440, height: 820 });

  step("The open conversation");
  await agent(compactRun).click();
  check("its row is current", await until(async () => (await agent(compactRun).getAttribute("aria-current")) === "page"));
  if (shots) await page.screenshot({ path: join(shots, "overview-conversation.png") });
  await placed("the build stays at the bottom", false);
  await page.setViewportSize({ width: 1440, height: 200 });
  await placed("also under agents that scroll", true);
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => server?.stop()],
    ["its runs end", () => { for (const id of started) try { seed("end", id); } catch (error) { console.log(String(error)); } }],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(work, { recursive: true, force: true });
}
finish();

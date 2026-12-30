// The resume actions of a card's history entries, against bin/lunar-fixture
// (scripted adapters in real tmux panes, none of which can fork a session) with
// stubbed runtime checks: an empty and a one-run Draft card, how Change agent is
// revealed beside Resume (hover, keyboard focus, touch), Resume pressed more than
// once while the session turns out to be gone, and two tabs playing a
// continuation of two different ancestors at once. No provider is contacted.
import { execFileSync } from "node:child_process";
import { mkdtempSync, realpathSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { binary, findChrome, reporter, startLunar, stopTmux, until } from "./harness.mjs";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-resume-actions-")));
const data = join(work, "data");
execFileSync("mkdir", [data]);
const seedBin = join(work, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, input) => execFileSync(seedBin, [data, command, id], { input, encoding: "utf8" }).trim();
const say = (id, text, role = "assistant") => ["message", { id, role, text }];

const row = (id, name, auth = "signed_in") => ({ id, name, install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: auth } });
let server, browser;
const started = [];
const errors = [];
try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: work }, "127.0.0.1:0", join(dirname(binary), "lunar-fixture"));
  const token = (await (await fetch(`${server.url}/api/session`)).json()).token;
  const api = async (path, body) => (await fetch(server.url + path, { method: body ? "POST" : "GET", headers: { "X-Lunar-Session": token }, body: body && JSON.stringify(body) }));
  const project = (await (await api("/api/projects", { name: "Atlas" })).json()).slug;
  const newCard = async (prompt) => (await (await api("/api/cards", { project, prompt })).json()).id;
  const begin = (card) => { const run = seed("start", card); started.push(run); return run; };
  const endedRun = (card, text) => {
    const run = begin(card);
    execFileSync(seedBin, [data, "append", run], { input: JSON.stringify([say("u", `Ask of ${text}`, "user"), say("a", `Answer of ${text}`)]) });
    seed("end", run);
    return run;
  };
  const history = async (card) => (await api(`/api/cards/${card}/runs`)).json();

  const empty = await newCard("Empty card");
  const single = await newCard("Single card");
  const only = endedRun(single, "the only run");
  const gone = await newCard("Gone card");
  const forkless = endedRun(gone, "a session that is gone");
  const raced = await newCard("Raced card");
  const alpha = endedRun(raced, "ALPHA");
  const bravo = endedRun(raced, "BRAVO");

  browser = await chromium.launch({ executablePath: findChrome() });
  const runtimes = { runtimes: [
    { ...row("claude", "Claude Code"), models: { state: "listed", items: [{ value: "opus", displayName: "Opus", supportedEffortLevels: ["low", "high"] }] } },
    row("codex", "Codex"),
    row("opencode", "OpenCode", "signed_out"),
  ] };
  // A browser context whose runtime checks are stubbed. With `native`, the
  // server's resume options are rewritten to offer Resume, as a runtime that
  // can fork would; the POST still reaches the real server.
  const newContext = async (options = {}, native = false) => {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 }, ...options });
    await context.route("**/api/runtimes", (route) => route.fulfill({ json: runtimes }));
    await context.route("**/api/runtimes/opencode/signin", (route) => route.fulfill({ json: { signedIn: false } }));
    await context.route("**/api/onboarding/runtimes/codex/models", (route) => route.fulfill({ json: { models: [{ id: "gpt", name: "GPT", efforts: ["low", "xhigh"], defaultEffort: "xhigh" }] } }));
    if (native) {
      await context.route(/\/api\/cards\/[^/]+\/runs\/[^/]+\/resume$/, async (route) => {
        if (route.request().method() !== "GET") return route.continue();
        const response = await route.fetch();
        const json = await response.json();
        await route.fulfill({ response, json: json.live ? json : { ...json, native: true, nativeReason: "" } });
      });
    }
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.goto(server.url);
    return page;
  };
  const parts = (page) => {
    const dialog = page.locator("dialog.card-detail");
    const entry = (run) => dialog.locator(`li[data-run="${run}"]`);
    return {
      dialog, entry,
      open: async (card) => { await page.locator(`.card-open[data-id="${card}"]`).click(); await dialog.waitFor(); },
      opacity: (run) => entry(run).locator("button.change").evaluate((n) => getComputedStyle(n).opacity),
    };
  };

  step("No conversations yet");
  let page = await newContext();
  let { dialog, entry, open, opacity } = parts(page);
  await open(empty);
  check("the count is zero", (await dialog.locator(".history-head span").textContent()) === "0");
  check("it says so", await dialog.getByText("No conversations yet").isVisible());
  check("and lists nothing", (await dialog.locator(".history li").count()) === 0);
  check("with no resume note", (await dialog.locator(".resume-note:visible").count()) === 0);
  await page.keyboard.press("Escape");

  step("One run on a Draft card");
  await open(single);
  check("the card is a Draft", (await dialog.locator(".breadcrumb").textContent()).includes("Draft"), await dialog.locator(".breadcrumb").textContent());
  check("the count is one", (await dialog.locator(".history-head span").textContent()) === "1");
  check("its real run is listed", (await dialog.locator(".history li").evaluateAll((n) => n.map((li) => li.dataset.run))).join() === only);
  check("with its transcript", await entry(only).getByRole("link", { name: /Read transcript/ }).isVisible());
  check("and Change agent", await until(async () => (await entry(only).locator("button.change").count()) === 1));
  check("no sample entries remain", !(await dialog.textContent()).includes("Identified two conflicting keyboard shortcuts"));
  await page.close();

  step("Change agent beside Resume");
  page = await newContext({}, true);
  ({ dialog, entry, open, opacity } = parts(page));
  await open(single);
  const resumeButton = entry(only).getByRole("button", { name: /^Resume/ });
  check("Resume is offered", await until(() => resumeButton.isVisible()));
  await page.mouse.move(1, 1);
  check("Change agent is hidden at rest", await until(async () => (await opacity(only)) === "0"));
  await entry(only).hover();
  check("hover reveals it", await until(async () => (await opacity(only)) === "1"));
  await page.mouse.move(1, 1);
  check("and leaving hides it again", await until(async () => (await opacity(only)) === "0"));
  await entry(only).getByRole("link", { name: /Read transcript/ }).focus();
  await page.keyboard.press("Tab");
  check("Tab reaches Resume", await resumeButton.evaluate((n) => n === document.activeElement));
  check("keyboard focus reveals it", (await opacity(only)) === "1");
  await page.keyboard.press("Tab");
  check("and Tab reaches it next", await entry(only).locator("button.change").evaluate((n) => n === document.activeElement));
  await page.keyboard.press("Enter");
  const picker = page.locator("dialog.launcher");
  check("Enter on it opens the picker", await picker.waitFor({ timeout: 6000 }).then(() => true, () => false));
  check("with no instructions field", (await picker.locator("textarea").count()) === 0);
  check("and nothing submitted on focus", (await history(single)).total === 1);
  await page.mouse.click(5, 5);
  check("a click outside closes the picker and returns to its card", await until(async () => (await picker.count()) === 0 && await dialog.isVisible()));
  check("with focus on the entry it came from", await until(() => entry(only).evaluate((node) => node.contains(document.activeElement))));
  await page.mouse.down({ clickCount: 2 });
  await page.mouse.up({ clickCount: 2 });
  await page.waitForTimeout(100);
  check("where the rest of a double click leaves the card open", await dialog.isVisible());
  await page.close();

  step("On a touch screen");
  page = await newContext({ hasTouch: true, isMobile: true, viewport: { width: 390, height: 800 } }, true);
  ({ dialog, entry, open, opacity } = parts(page));
  check("the page has no hover", await page.evaluate(() => matchMedia("(hover: none)").matches));
  await open(single);
  check("Resume is offered", await until(() => entry(only).getByRole("button", { name: /^Resume/ }).isVisible()));
  check("Change agent shows without hover", await until(async () => (await opacity(only)) === "1"));
  await entry(only).locator("button.change").tap();
  check("a tap opens the picker", await page.locator("dialog.launcher").waitFor({ timeout: 6000 }).then(() => true, () => false));
  check("still nothing started", (await history(single)).total === 1);
  await page.close();

  step("Resume pressed twice, and the session is gone");
  page = await newContext({}, true);
  ({ dialog, entry, open, opacity } = parts(page));
  const posts = [];
  page.on("request", (request) => {
    if (request.method() === "POST" && /\/runs\/[^/]+\/resume$/.test(request.url())) posts.push(request.postDataJSON());
  });
  await open(gone);
  const resume = entry(forkless).getByRole("button", { name: /^Resume/ });
  await until(() => resume.isVisible());
  await resume.focus();
  await page.keyboard.press("Enter");
  await page.keyboard.press("Enter");
  const alert = entry(forkless).locator(".resume-error");
  check("the failure is explained", await until(async () => (await alert.textContent()).includes("can’t be resumed")), await alert.textContent());
  check("one request was sent", posts.length === 1, JSON.stringify(posts));
  check("for a native resume", posts[0]?.mode === "native" && Boolean(posts[0]?.key));
  check("nothing was started", (await history(gone)).total === 1 && (await history(gone)).runs.every((run) => run.state === "ended"));
  check("Resume is withdrawn", await until(async () => (await entry(forkless).getByRole("button", { name: /^Resume/ }).count()) === 0));
  check("Change agent stays in view", (await entry(forkless).locator("button.change.always").count()) === 1 && (await opacity(forkless)) === "1");
  check("and the transcript stays linked", await entry(forkless).getByRole("link", { name: /Read transcript/ }).isVisible());
  await page.close();

  step("Two tabs continue two ancestors at once");
  const tabs = [await newContext(), await newContext()];
  const plays = [];
  for (const [i, source] of [[0, alpha], [1, bravo]]) {
    const tab = parts(tabs[i]);
    await tab.open(raced);
    const change = tab.entry(source).locator("button.change");
    await change.waitFor();
    await change.click();
    const chooser = tabs[i].locator("dialog.launcher");
    await chooser.waitFor();
    const play = chooser.getByRole("button", { name: /^Play/ });
    check(`tab ${i + 1} is ready to play`, await until(async () => !(await play.isDisabled())));
    plays.push(play);
  }
  // Both POSTs answered is the signal that the race is over.
  const answers = tabs.map((tab) => tab.waitForResponse((response) => response.request().method() === "POST"
    && /\/runs\/[^/]+\/resume$/.test(response.url()), { timeout: 20000 }));
  await Promise.all(plays.map((play) => play.click()));
  const replies = await Promise.all(answers.map(async (answer) => { const response = await answer; return { status: response.status(), body: await response.json() }; }));
  const won = replies.filter((reply) => reply.status === 200);
  const busy = replies.filter((reply) => reply.status === 409 && reply.body.error === "card_busy");
  check("one request won and the other was refused as card_busy", won.length === 1 && busy.length === 1, JSON.stringify(replies.map((reply) => [reply.status, reply.body.error])));
  check("the refusal names the winning run", Boolean(won[0]?.body.id) && busy[0]?.body.run?.id === won[0]?.body.id, JSON.stringify([won[0]?.body.id, busy[0]?.body.run?.id]));
  const after = async () => (await history(raced));
  const final = await after();
  check("exactly one continuation was made", final.total === 3, JSON.stringify(final.total));
  const live = final.runs.filter((run) => run.state !== "ended");
  check("and it is the one live run", live.length === 1 && live[0].id === won[0]?.body.id, JSON.stringify(final.runs.map((run) => [run.id, run.state])));
  const winner = live[0]?.lineage?.parentId ?? live[0]?.parentId;
  const loser = [alpha, bravo].indexOf(winner) === 0 ? 1 : 0;
  const lost = tabs[loser].locator("dialog.launcher");
  check("the other tab keeps its picker open", await lost.isVisible());
  check("and says the card is held", await until(async () => /live conversation/i.test(await lost.locator(".launch-status").textContent())), await lost.locator(".launch-status").textContent());
  const jump = lost.getByRole("button", { name: "Jump to live conversation" });
  check("with Jump to live conversation", await until(() => jump.isVisible()));
  await jump.click();
  const view = tabs[loser].locator(".conversation");
  check("which opens the live run", await until(async () => tabs[loser].url().includes(`conversation=${raced}`)
    && (await view.textContent()).includes(`Answer of ${winner === alpha ? "ALPHA" : "BRAVO"}`)
    && (await view.locator("textarea").count()) === 1), tabs[loser].url());
  check("and none of the losing ancestor's turns", !(await view.textContent()).includes(`Answer of ${winner === alpha ? "BRAVO" : "ALPHA"}`));
  check("both sources are unchanged", final.runs.filter((run) => run.id === alpha || run.id === bravo).every((run) => run.state === "ended"));
  for (const tab of tabs) await tab.close();
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  for (const id of started) try { seed("end", id); } catch { /* already ended */ }
  await stopTmux(data).catch(() => {});
  rmSync(work, { recursive: true, force: true });
}
finish();

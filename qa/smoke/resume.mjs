// Resuming an ended conversation: the entry actions, the continuation picker and
// the conversation it opens, against bin/lunar-fixture (scripted adapters in real
// tmux panes, none of which can fork a session) with stubbed runtime checks. No
// provider is contacted.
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

const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-resume-")));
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

  const card = await newCard("Resume card");
  const busy = await newCard("Busy card");
  const other = await newCard("Other card");
  const source = begin(card);
  execFileSync(seedBin, [data, "append", source], { input: JSON.stringify([say("u", "Please look at the bug", "user"), say("a", "It is in the parser.")]) });
  seed("end", source);
  const ended = begin(busy);
  seed("end", ended);
  const live = begin(busy);
  const foreign = begin(other);
  seed("end", foreign);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [
    { ...row("claude", "Claude Code"), models: { state: "listed", items: [{ value: "opus", displayName: "Opus", supportedEffortLevels: ["low", "high"] }] } },
    row("codex", "Codex"),
    row("opencode", "OpenCode", "signed_out"),
  ] } }));
  let catalog = [{ id: "gpt", name: "GPT", efforts: ["low", "xhigh"], defaultEffort: "xhigh" }];
  await context.route("**/api/onboarding/runtimes/codex/models", (route) => route.fulfill({ json: { models: catalog } }));
  // A refresh shows once every runtime has answered. Unstubbed, this one would run
  // the installed opencode, which can take longer than a check waits under load.
  await context.route("**/api/runtimes/opencode/signin", (route) => route.fulfill({ json: { signedIn: false } }));
  const page = await context.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const dialog = page.locator("dialog.card-detail");
  const picker = page.locator("dialog.launcher");
  const entry = (run) => dialog.locator(`li[data-run="${run}"]`);
  const conversation = page.locator(".conversation");
  const inheritedShown = () => until(async () => {
    const text = (await conversation.locator(".inherited").allTextContents()).join("\n");
    return text.includes("Please look at the bug") && text.includes("It is in the parser.");
  });

  step("The server keeps cards apart");
  check("another card's run is unknown", (await api(`/api/cards/${card}/runs/${foreign}/resume`)).status === 404);
  check("and its briefing too", (await api(`/api/cards/${card}/runs/${foreign}/briefing?runtime=codex`)).status === 404);
  check("an unknown run is unknown", (await api(`/api/cards/${card}/runs/nope/resume`)).status === 404);

  step("A live conversation holds both actions back");
  await page.locator(`.card-open[data-id="${busy}"]`).click();
  await dialog.waitFor();
  check("no Resume", (await dialog.getByRole("button", { name: /^Resume/ }).count()) === 0);
  check("no Change agent", (await dialog.getByRole("button", { name: /^Change agent/ }).count()) === 0);
  check("the reason is given once", (await dialog.getByText("End the live session to resume an earlier conversation.").count()) === 1);
  check("the transcript of the ended entry is still linked", await entry(ended).getByRole("link", { name: /Read transcript/ }).isVisible());
  const refused = await api(`/api/cards/${busy}/runs/${ended}/resume`, { key: "k", mode: "handoff", runtime: "codex", model: "gpt", effort: "low" });
  check("the server refuses too, naming the live run", refused.status === 409 && (await refused.json()).run?.id === live);
  await page.keyboard.press("Escape");

  step("A warm first paint of the picker");
  {
    // Keep the startup settings request unanswered while runtimes warm.
    let release;
    const read = new Promise((resolve) => { release = resolve; });
    await page.route("**/api/runtimes", async (route) => { await read; await route.fallback(); });
    await page.route("**/api/settings", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      await read;
      await route.fallback();
    });
    // Let the startup runtime read finish before holding the dialog refresh.
    await page.unroute("**/api/runtimes");
    await page.reload();
    await until(async () => await page.evaluate(async () =>
      ((await import("/adapter.js")).liveRuntimes.peek()?.length ?? 0) > 0));
    await page.route("**/api/runtimes", async (route) => { await read; await route.fallback(); });
    await page.locator(`.card-open[data-id="${card}"]`).click();
    await dialog.waitFor();
    await entry(source).locator("button.change").click();
    await picker.waitFor();
    check("the default target is on screen at once", await until(async () =>
      (await picker.locator("#launch-runtime").getAttribute("data-value")) === "codex"
      && (await picker.locator("#launch-model").getAttribute("data-value")) === "gpt"
      && (await picker.locator("#launch-effort").getAttribute("data-value")) === "xhigh"));
    check("without saying the runtimes are still being checked", !(await picker.locator(".launch-hint[role=status]").textContent()).includes("Checking runtimes…"));
    check("all three menus are enabled", await picker.locator("#launch-runtime").isEnabled()
      && await picker.locator("#launch-model").isEnabled() && await picker.locator("#launch-effort").isEnabled());
    await picker.locator("#launch-effort").click();
    await picker.locator("#launch-effort-menu [data-value=low]").click();
    const settingsRead = page.waitForResponse((response) => response.url().endsWith("/api/settings") && response.request().method() === "GET");
    release();
    await settingsRead;
    check("an edit made before settings answers survives", await until(async () =>
      (await picker.locator("#launch-effort").getAttribute("data-value")) === "low"));
    await page.unroute("**/api/runtimes");
    await page.unroute("**/api/settings");
    await page.keyboard.press("Escape");
    // Closing the picker returns to the card it came from.
    await until(async () => await dialog.isVisible());
    await page.keyboard.press("Escape");
    await until(async () => !(await dialog.isVisible()));
  }

  step("The picker reconciles runtime refreshes");
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  await entry(source).locator("button.change").click();
  await picker.waitFor();
  await until(async () => (await picker.locator("#launch-model").getAttribute("data-value")) === "gpt");
  check("the early effort choice is remembered", (await picker.locator("#launch-effort").getAttribute("data-value")) === "low");
  const sameCatalogRead = page.waitForResponse((response) => response.url().endsWith("/api/onboarding/runtimes/codex/models"));
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await sameCatalogRead;
  check("an unchanged catalog preserves the choice without a notice", await until(async () =>
    (await picker.locator("#launch-model").getAttribute("data-value")) === "gpt"
    && (await picker.locator(".launch-status .notice").textContent()) === ""));
  catalog = [{ id: "new-gpt", name: "New GPT", efforts: ["low", "xhigh"], defaultEffort: "low" }];
  const changedCatalogRead = page.waitForResponse((response) => response.url().endsWith("/api/onboarding/runtimes/codex/models"));
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await changedCatalogRead;
  check("a removed model is replaced and explained", await until(async () =>
    (await picker.locator("#launch-model").getAttribute("data-value")) === "new-gpt"
    && (await picker.locator(".launch-status .notice").textContent()).includes("has changed")));
  await page.keyboard.press("Escape");
  await until(async () => await dialog.isVisible());
  await page.keyboard.press("Escape");
  await until(async () => !(await dialog.isVisible()));
  catalog = [{ id: "gpt", name: "GPT", efforts: ["low", "xhigh"], defaultEffort: "xhigh" }];
  await page.evaluate(async () => (await import("/adapter.js")).liveRuntimes.load({ refresh: true }));

  step("Change agent");
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  check("Resume is missing where the session cannot be forked", (await dialog.getByRole("button", { name: /^Resume/ }).count()) === 0);
  const change = entry(source).locator("button.change");
  await change.waitFor();
  check("so Change agent stays in view", (await change.evaluate((n) => getComputedStyle(n).opacity)) === "1");
  check("and says why", (await entry(source).locator(".resume-note").textContent()).includes("Change agent"));
  await change.click();
  await picker.waitFor();
  check("the card and source are shown", (await picker.textContent()).includes("Resume card") && (await picker.textContent()).includes("Claude Code"));
  check("the original folder is shown", (await picker.locator(".continue-folder").textContent()) === data);
  check("there is no prompt field", (await picker.locator("textarea").count()) === 0);
  check("the source's own runtime is not offered", !(await picker.locator("#launch-runtime-menu").textContent()).includes("Claude Code"));
  check("Codex is chosen with its own model", await until(async () => (await picker.locator("#launch-model").getAttribute("data-value")) === "gpt"));
  check("the history it would receive is named", await until(async () => (await picker.locator(".continue-history").textContent()).includes("Claude Code")));
  check("Play is ready", await until(async () => !(await picker.getByRole("button", { name: /^Play/ }).isDisabled())));

  step("Play");
  await picker.getByRole("button", { name: /^Play/ }).focus();
  await page.keyboard.press("Enter");
  await page.keyboard.press("Enter");
  await conversation.waitFor();
  check("the boundary names both agents", await until(async () => (await conversation.textContent()).includes("Continued with Codex · from Claude Code")));
  check("the earlier turns are shown", await inheritedShown());
  check("manual Change agent has no recovery notice", (await conversation.locator(".recovery-notice:visible").count()) === 0);
  const input = conversation.locator("textarea");
  check("the composer asks what is next", await until(async () => (await input.getAttribute("placeholder")) === "What would you like to do next?"));
  check("and has the keyboard", await until(async () => input.evaluate((n) => n === document.activeElement)),
    await page.evaluate(() => `${document.activeElement?.tagName}.${document.activeElement?.className}`));
  check("and is empty", (await input.inputValue()) === "");
  check("nothing was sent for the user", (await conversation.locator(".message.user, [data-role=user]").count()) <= 1);
  const history = await (await api(`/api/cards/${card}/runs`)).json();
  check("one run was made, however often Play was pressed", history.total === 2, JSON.stringify(history.total));
  check("and the source is unchanged", history.runs.some((run) => run.id === source && run.state === "ended"));

  step("Restart");
  const children = history.runs.filter((run) => run.id !== source && run.state !== "ended");
  const newRun = children.length === 1 ? children[0].id : undefined;
  check("the continuation is the one live run", Boolean(newRun), JSON.stringify(children.map((run) => run.id)));
  const eventsBefore = await api(`/api/cards/${card}/runs/${source}/events`);
  const archiveBefore = eventsBefore.ok ? await eventsBefore.text() : "";
  check("the source archive was read before the restart", eventsBefore.ok && archiveBefore.includes("Please look at the bug") && archiveBefore.includes("It is in the parser."));
  await server.stop();
  server = await startLunar(data, { PATH: process.env.PATH, HOME: work }, "127.0.0.1:0", join(dirname(binary), "lunar-fixture"));
  const token2 = (await (await fetch(`${server.url}/api/session`)).json()).token;
  const api2 = (path) => fetch(server.url + path, { headers: { "X-Lunar-Session": token2 } });
  const afterResponse = await api2(`/api/cards/${card}/runs`);
  const after = afterResponse.ok ? await afterResponse.json() : { total: -1, runs: [] };
  check("the same two runs survive", after.total === 2, JSON.stringify(after.total));
  const live2 = after.runs.filter((run) => run.state !== "ended");
  check("the exact continuation is still the sole live run", live2.length === 1 && live2[0].id === newRun, JSON.stringify(live2.map((run) => run.id)));
  check("the source is still ended", after.runs.some((run) => run.id === source && run.state === "ended"));
  const eventsAfter = await api2(`/api/cards/${card}/runs/${source}/events`);
  check("the read-only archive is byte-for-byte unchanged", eventsAfter.ok && (await eventsAfter.text()) === archiveBefore);
  await page.goto(server.url);
  await page.locator(`.card-open[data-id="${card}"]`).click();
  await dialog.waitFor();
  check("the card still lists both conversations", await until(async () => (await dialog.locator("li[data-run]").count()) === 2));
  check("no resume is offered beside the live one", (await dialog.getByRole("button", { name: /^(Resume|Change agent)/ }).count()) === 0);
  await entry(newRun).getByRole("link", { name: /Open conversation/ }).click();
  await conversation.waitFor();
  check("the exact continuation reopens", page.url().includes(`run=${newRun}`), page.url());
  check("with its inherited boundary", await until(async () => (await conversation.textContent()).includes("Continued with Codex · from Claude Code")));
  check("and the earlier turns", await inheritedShown());
  check("manual lineage still has no recovery notice on reopening", (await conversation.locator(".recovery-notice:visible").count()) === 0);
  const input2 = conversation.locator("textarea");
  check("with a ready, empty composer", await until(async () => (await input2.count()) === 1 && (await input2.getAttribute("placeholder")) === "What would you like to do next?" && !(await input2.isDisabled())));
  check("still empty", (await input2.inputValue()) === "");
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await browser?.close();
  await server?.stop();
  for (const id of started) try { seed("end", id); } catch { /* already ended */ }
  await stopTmux(data).catch(() => {});
  rmSync(work, { recursive: true, force: true });
}
finish();

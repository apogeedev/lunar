// The Report bug dialog against bin/lunar-fixture: the packaged app with scripted
// runtime adapters in real tmux panes, a scripted title, and stubbed runtime
// checks. No provider is contacted, and no folder is registered.
import { existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { chromium } from "playwright-core";
import { binary, chooseOption, findChrome, reporter, startLunar, until, settle, stopTmux } from "./harness.mjs";

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-bug-report-")));
const data = join(work, "data");
mkdirSync(data);
const scenario = (runtime, value) => writeFileSync(join(data, `fixture.${runtime}`), value);
const turns = () => {
  const dir = join(data, "fixture-runs");
  return existsSync(dir) ? readdirSync(dir).flatMap((f) => readFileSync(join(dir, f), "utf8").trim().split("\n").filter(Boolean).map((l) => JSON.parse(l))) : [];
};
const row = (id, name, auth) => ({ id, name, install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: auth } });
// Longer than the room a launch request has beside its prompt.
const longModel = "m".repeat(4608);
const claudeModels = { state: "listed", items: [
  { value: "opus", displayName: "Opus", supportedEffortLevels: ["low", "medium", "high"] },
  { value: "plain", displayName: "Plain" },
] };

let server, browser, api;
const errors = [];
try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: work }, "127.0.0.1:0", join(dirname(binary), "lunar-fixture"));
  const token = (await (await fetch(`${server.url}/api/session`)).json()).token;
  api = async (path, body, signal) => {
    const response = await fetch(server.url + path, {
      method: body ? "POST" : "GET", headers: { "X-Lunar-Session": token }, body: body && JSON.stringify(body), signal,
    });
    return response.json();
  };
  const version = await api("/api/version");
  const cards = async () => (await api("/api/board")).lanes.flatMap((lane) => lane.cells.flatMap((cell) => cell.cards));
  const runsOf = async (id) => (await api(`/api/cards/${id}/runs`)).runs;

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  let auth = "signed_in";
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [
    { ...row("claude", "Claude Code", auth), models: claudeModels }, row("codex", "Codex", auth),
  ] } }));
  await context.route("**/api/onboarding/runtimes/codex/models", (route) => route.fulfill({ json: { models: [
    { id: "gpt", name: "GPT", efforts: ["minimal", "xhigh"], defaultEffort: "minimal" },
    { id: longModel, name: "Long", efforts: [], defaultEffort: "" }] } }));
  const page = await context.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  // What the launcher remembers, as it stores it.
  const { instance } = await api("/api/settings");
  const prefs = { folderId: null, runtime: "codex", models: { codex: { model: "gpt", effort: "xhigh" }, claude: { model: "opus", effort: "high" } } };
  await context.addInitScript(([key, value]) => { localStorage.getItem(key) ?? localStorage.setItem(key, value); }, [`lunar.launch.${instance}`, JSON.stringify(prefs)]);
  await page.goto(server.url);

  const opener = page.getByRole("button", { name: "Report bug", exact: true });
  const dialog = page.getByRole("dialog", { name: "Report bug" });
  const text = dialog.getByPlaceholder("Describe the bug");
  const send = dialog.getByRole("button", { name: "Send bug report" });
  const notice = dialog.locator(".notice");
  const conversation = page.locator(".conversation");
  const value = (id) => dialog.locator(id).getAttribute("data-value");
  const focused = (locator) => locator.evaluate((node) => node === document.activeElement);
  const chosen = async () => (await Promise.all(["#launch-runtime", "#launch-model", "#launch-effort"].map(value))).join();
  const gone = () => until(async () => (await dialog.count()) === 0);
  const open = async () => {
    await opener.click();
    await dialog.waitFor();
    await until(async () => Boolean(await value("#launch-runtime")) && await dialog.locator(".launch-mode").isVisible());
  };
  const cardOf = () => decodeURIComponent(new URL(page.url()).hash.slice("#conversation=".length));

  step("The dialog");
  await open();
  check("it opens with focus in the textarea", await focused(text));
  check("on the launcher's runtime, model and effort", (await chosen()) === "codex,gpt,xhigh", await chosen());
  check("with the permission mode", (await dialog.locator(".launch-mode").getAttribute("aria-label")).startsWith("Permission mode: Auto."));
  check("and asks for no repository", (await dialog.getByText("Repository").count()) === 0);
  check("a blank report cannot be sent", await send.isDisabled());
  await text.fill(" \n ");
  await text.press("Enter");
  check("nor can white space, by Enter", await send.isDisabled() && await dialog.isVisible() && (await cards()).length === 0);
  await text.fill("one");
  check("a written one can", await send.isEnabled());
  await text.press("Shift+Enter");
  await page.keyboard.type("two");
  check("Shift+Enter adds a line", (await text.inputValue()) === "one\ntwo");
  const enter = (init) => text.evaluate((node, init) => node.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true, ...init })), init);
  check("Enter while composing is left to the input method", await enter({ isComposing: true }) && await enter({ keyCode: 229 }) && await text.isEditable());
  check("a held Enter does not send", !(await enter({ repeat: true })) && await text.isEditable());
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(process.env.SMOKE_SHOTS, "bug-report.png") });
  await page.setViewportSize({ width: 400, height: 700 });
  check("all of it fits a 400px window", await dialog.evaluate((node) => [node, ...node.querySelectorAll("button:not([hidden]), textarea")].every((part) => {
    const box = part.getBoundingClientRect();
    return box.left >= 0 && box.right <= innerWidth && box.bottom <= innerHeight;
  })));
  await page.setViewportSize({ width: 1280, height: 800 });
  await page.keyboard.press("Escape");
  check("Esc closes it", await gone());
  check("returning focus to the button", await until(() => focused(opener)));
  await open();
  check("the unsent text is kept, and can be sent", (await text.inputValue()) === "one\ntwo" && await until(() => send.isEnabled()));
  await page.mouse.click(5, 5);
  check("a click outside closes it", await gone() && await until(() => focused(opener)));
  await open();
  check("keeping the text", (await text.inputValue()) === "one\ntwo");
  await dialog.getByRole("button", { name: "Close" }).click();
  check("as does ×", await gone() && await until(() => focused(opener)));
  await open();
  check("which keeps it too", (await text.inputValue()) === "one\ntwo");
  await page.reload();
  await open();
  check("as does a reload", await until(async () => (await text.inputValue()) === "one\ntwo") && await until(() => send.isEnabled()));
  await text.fill("");
  const stored = () => page.evaluate((key) => localStorage.getItem(key), `lunar.bug-report.${instance}`);
  check("emptying the field clears it", (await stored()) === null);
  await page.keyboard.press("Escape");
  await gone();
  await open();
  check("for the next time", (await text.inputValue()) === "");
  await text.fill("Stored");
  await page.keyboard.press("Escape");
  await gone();

  step("Stored text that loads late");
  let release;
  let held = new Promise((resolve) => { release = resolve; });
  await page.route("**/api/settings", async (route) => { await held; await route.fallback(); });
  await page.reload();
  await opener.click();
  check("is not there at first", (await text.inputValue()) === "");
  release();
  check("fills a field nothing was typed in", await until(async () => (await text.inputValue()) === "Stored") && await until(() => send.isEnabled()));
  held = new Promise((resolve) => { release = resolve; });
  await page.reload();
  await opener.click();
  await text.fill("Typed");
  await page.keyboard.press("Escape");
  await gone();
  await opener.click();
  check("what was typed before it lasts a reopening", (await text.inputValue()) === "Typed");
  release();
  check("and takes its place", await until(() => send.isEnabled()) && (await text.inputValue()) === "Typed" && (await stored()) === '{"text":"Typed"}');
  await page.unroute("**/api/settings");
  await page.keyboard.press("Escape");
  await gone();

  step("No ready runtime");
  auth = "signed_out";
  await page.reload();
  // Settings opens by itself when no runtime is ready.
  await page.locator("dialog.settings").waitFor();
  await page.keyboard.press("Escape");
  await until(async () => (await page.locator("dialog").count()) === 0);
  await opener.click();
  await text.fill("Cannot go");
  check("it says so", await until(async () => (await dialog.locator(".launch-hint").textContent()).startsWith("No runtime is ready")));
  await text.press("Enter");
  check("and cannot be sent", await send.isDisabled() && (await cards()).length === 0);
  auth = "signed_in";
  await dialog.getByRole("button", { name: "Retry" }).click();
  check("until one is", await until(() => send.isEnabled()));
  await page.keyboard.press("Escape");
  await gone();

  step("A report from the board");
  await open();
  await chooseOption(dialog, "#launch-runtime", "claude");
  check("another runtime brings its own model and effort", (await chosen()) === "claude,opus,high", await chosen());
  const report = "The board is blank\n  after a reload";
  await text.fill(report);
  const from = page.url();
  scenario("claude", "trust"); // holds the message back until the folder is trusted
  await send.dblclick();
  await conversation.waitFor();
  check("sending closes the dialog", await gone());
  const [first, ...others] = await cards();
  check("makes one card", Boolean(first) && others.length === 0);
  check("in Unassigned, in Draft", first.project === "" && first.column === "draft");
  check("and opens its conversation", cardOf() === first.id);
  const detail = await api(`/api/cards/${first.id}`);
  check("the card says where the report is from", detail.description === `${report}\n\nReported from ${from} on lunar ${version.version} (commit ${version.commit}).`, detail.description);
  const [run, ...more] = await runsOf(first.id);
  check("one run has the chosen runtime, model and effort", more.length === 0 && [run.runtime, run.model, run.effort].join() === "claude,opus,high");
  check("in the data folder", run.cwd === data, run.cwd);
  // First the bubble of the message being sent, then its recorded round.
  const messages = conversation.locator(".turns .message.user");
  const shows = async () => (await messages.locator(".typed").allTextContents()).join("|");
  check("while it is being sent, the first message shows only the report", await until(async () => (await messages.count()) === 1)
    && (await messages.getAttribute("data-sent")) !== null && (await shows()) === report && turns().length === 0, await shows());
  await conversation.evaluate((root) => {
    window.shown = new Set();
    new MutationObserver(() => window.shown.add([...root.querySelectorAll(".turns .message.user .typed")].map((node) => node.textContent).join("|")))
      .observe(root, { subtree: true, childList: true });
  });
  scenario("claude", "");
  await conversation.getByRole("button", { name: "Trust", exact: true }).click();
  check("the agent is given the report, last", await until(() => turns().length === 1) && turns()[0].endsWith(`\n\n${report}`) && turns()[0].includes(`I was on ${from} when`));
  check("so does its recorded round, which takes its place", await until(async () => (await conversation.locator(".turns .message.user:not([data-sent])").count()) === 1)
    && (await page.evaluate(() => [...window.shown])).every((was) => was === report) && (await shows()) === report, await shows());
  const recorded = (await api(`/api/runs/${run.id}/events`)).events.filter((e) => e.kind === "message").map((e) => e.payload.text);
  check("while the turn and its record still have the instructions", [turns()[0], ...recorded].length === 2
    && [turns()[0], ...recorded].every((turn) => turn.startsWith("help me debug lunar. Investigate only.\n") && turn.endsWith(`\n\n${report}`)));
  check("the launcher's own selection is left alone", JSON.parse(await page.evaluate((key) => localStorage.getItem(key), `lunar.launch.${instance}`)).runtime === "codex");

  step("The generated title");
  const heading = conversation.locator("header h1");
  const agent = page.locator(`.rail-item[data-card="${first.id}"] .agent-title`);
  check("the report titles the card first", await until(async () => (await heading.textContent()) === "[debug] The board is blank after a reload")
    && await until(async () => (await agent.textContent()) === "[debug] The board is blank after a reload"));
  writeFileSync(join(data, "fixture.title"), "Blank board after a reload");
  check("the open conversation follows the new one", await until(async () => (await heading.textContent()) === "[debug] Blank board after a reload", 15000));
  check("as does the Agents list", (await agent.textContent()) === "[debug] Blank board after a reload");
  check("and the board", (await page.locator(`.card-open[data-id="${first.id}"]`).textContent()) === "[debug] Blank board after a reload");
  check("the data folder is not among the folders", (await api("/api/settings")).folders.length === 0);

  step("Over a conversation");
  const address = page.url();
  let interrupts = 0;
  page.on("request", (request) => { if (/\/(interrupt|inputs|end)/.test(request.url())) interrupts++; });
  await open();
  check("a report after a sent one starts blank", (await text.inputValue()) === "" && (await stored()) === null);
  await text.fill("Never sent");
  await page.keyboard.press("Escape");
  check("Esc closes only the dialog", await gone() && page.url() === address && await conversation.isVisible() && interrupts === 0);
  check("returning focus to the button", await until(() => focused(opener)));
  await open();
  check("the text is kept here too", (await text.inputValue()) === "Never sent");
  await text.fill("Wrong chip");
  await text.press("Enter");
  await until(() => page.url() !== address);
  const second = cardOf();
  check("a report names the whole address", address.includes("#conversation=") && (await api(`/api/cards/${second}`)).description.includes(`Reported from ${address} on`)
    && await until(() => turns().some((turn) => turn.includes(`I was on ${address} when`) && turn.endsWith("Wrong chip"))));

  step("A failed launch");
  scenario("claude", "fail");
  await open();
  await chooseOption(dialog, "#launch-runtime", "claude");
  await text.fill("Keep me");
  await send.click();
  check("is explained in the dialog", await until(async () => (await notice.textContent()).includes("couldn’t start")));
  check("with the text, which the card holds now", (await text.inputValue()) === "Keep me" && !(await text.isEditable()));
  const kept = (await cards()).map((card) => card.id).find((id) => id !== first.id && id !== second);
  check("and the card in Draft", (await api(`/api/cards/${kept}`)).column === "draft");
  scenario("claude", "");
  await chooseOption(dialog, "#launch-model", "plain");
  await send.click();
  await until(() => cardOf() === kept);
  check("another model starts it, on the same card", cardOf() === kept && (await cards()).length === 3);
  const tried = await runsOf(kept);
  check("with one live run", tried.filter((r) => r.state !== "ended").length === 1 && tried.find((r) => r.state !== "ended").model === "plain");
  check("which is given the report", await until(() => turns().filter((turn) => turn.endsWith("\n\nKeep me")).length === 1));
  scenario("claude", "fail");
  await open();
  await chooseOption(dialog, "#launch-runtime", "claude");
  await text.fill("Left failed");
  await send.click();
  await until(async () => (await notice.textContent()).includes("couldn’t start"));
  await page.keyboard.press("Escape");
  await gone();
  scenario("claude", "");
  await open();
  check("after one whose dialog is closed, the next report starts blank", (await text.inputValue()) === "" && await text.isEditable() && (await stored()) === null);
  await page.keyboard.press("Escape");
  await gone();

  step("A model whose ID is too long to launch with");
  const sent = [];
  const track = (request) => { if (request.method() === "POST" && /\/(bug-reports|run)$/.test(request.url())) sent.push(request.url()); };
  page.on("request", track);
  const had = (await cards()).length;
  await open();
  await chooseOption(dialog, "#launch-model", longModel);
  // Just under the longest report Lunar takes: 1 MiB, less 4 KiB for the rest of
  // the launch and the prompt around the report. It is too long for fill().
  const around = JSON.stringify(turns()[0]).length - JSON.stringify(report).length;
  await text.evaluate((node, size) => {
    node.value = "x".repeat(size);
    node.dispatchEvent(new Event("input", { bubbles: true }));
  }, 1024 * 1024 - 4096 - around - 300);
  await send.click();
  check("is refused before there is a card", await until(async () => (await notice.textContent()).includes("Choose another model"))
    && sent.length === 0 && (await cards()).length === had && await text.isEditable());
  await text.fill("Long model");
  scenario("codex", "fail");
  await chooseOption(dialog, "#launch-model", "gpt");
  await send.click();
  await until(async () => (await notice.textContent()).includes("couldn’t start"));
  check("another model gets as far as its launch", sent.length === 2 && (await cards()).length === had + 1);
  scenario("codex", "");
  await chooseOption(dialog, "#launch-model", longModel);
  await send.click();
  check("a retry with it is refused too", await until(async () => (await notice.textContent()).includes("Choose another model")) && sent.length === 2);
  await chooseOption(dialog, "#launch-model", "gpt");
  await send.click();
  check("and one with another model starts, on the same card", await gone() && (await cards()).length === had + 1
    && (await runsOf(cardOf())).filter((r) => r.state !== "ended").length === 1);
  page.off("request", track);

  // Each launch reaches Lunar, but the page hears back from none, nor can it
  // look one up until told.
  step("A lost response");
  const launches = /\/api\/cards\/[^/]+\/run(\?|$)/;
  let posts = 0;
  let deaf = true;
  await page.route(launches, async (route) => {
    const launch = route.request().method() === "POST";
    if (launch) {
      posts++;
      await route.fetch();
    }
    return launch || deaf ? route.abort() : route.fallback();
  });
  await open();
  await text.fill("Lost once");
  await send.click();
  check("is said to be unconfirmed", await until(async () => (await notice.textContent()).startsWith("Couldn’t confirm")));
  deaf = false;
  await chooseOption(dialog, "#launch-runtime", "claude");
  await send.click();
  await gone();
  const lost = cardOf();
  const found = await runsOf(lost);
  check("a retry opens the run it made, not a second one", posts === 1 && found.length === 1 && found[0].runtime === "codex" && (await cards()).length === had + 2);
  check("with the report delivered once", await until(() => turns().filter((turn) => turn.endsWith("\n\nLost once")).length === 1));
  await open();
  await text.fill("Lost at once");
  await send.click();
  check("and one that can be looked up is opened without a retry", await gone() && cardOf() !== lost && (await runsOf(cardOf())).length === 1 && posts === 2);
  await page.unroute(launches);

  // The launch is sent again, as Lunar never had it; meanwhile the card is taken.
  step("A card that is already busy");
  await page.route(launches, (route) => route.request().method() === "POST" ? route.abort() : route.fallback());
  await open();
  await text.fill("Taken");
  const created = page.waitForResponse((response) => response.url().endsWith("/api/bug-reports"));
  await send.click();
  const { card: taken, prompt } = await (await created).json();
  await until(async () => (await notice.textContent()).startsWith("Couldn’t confirm"));
  await page.unroute(launches);
  const winner = await api(`/api/cards/${taken.id}/run`, { key: "other", folderId: -1, runtime: "claude", model: "opus", effort: "low", prompt });
  await send.click();
  check("shows the run that has it", await gone() && cardOf() === taken.id && (await runsOf(taken.id)).map((r) => r.id).join() === winner.id);

  step("A refused report");
  const before = (await cards()).length;
  await page.route("**/api/bug-reports", (route) => route.fulfill({ status: 400, json: { error: "unsupported_tabs" } }));
  await open();
  await text.fill("With a tab");
  await send.click();
  check("is explained, and can be edited", await until(async () => (await notice.textContent()).includes("tabs")) && await text.isEditable() && (await cards()).length === before);
  await page.unroute("**/api/bug-reports");
  await page.keyboard.press("Escape");
  await gone();
  await open();
  check("its text is kept after the dialog is closed", (await text.inputValue()) === "With a tab");

  step("The permission mode changes under a send");
  await text.fill("Mode");
  await fetch(`${server.url}/api/settings/permission-mode`, { method: "PUT", body: JSON.stringify({ mode: "yolo" }) });
  check("the new mode is in place", (await api("/api/settings")).permissionMode === "yolo");
  await send.click();
  check("it is shown for review first", await until(async () => (await notice.textContent()).includes("mode has changed"))
    && (await dialog.locator(".launch-mode").getAttribute("data-mode")) === "yolo");
  await send.click();
  check("and then used", await gone() && (await runsOf(cardOf()))[0].mode === "yolo" && (await cards()).length === before + 1);

  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await settle(check, [
    ["its runs end", async () => {
      if (!api) return;
      const signal = AbortSignal.timeout(10000);
      for (const run of (await api("/api/runs", undefined, signal).catch(() => ({}))).runs ?? []) await api(`/api/runs/${run.id}/end`, {}, signal).catch(() => {});
    }],
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => server?.stop()],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(work, { recursive: true, force: true });
  finish();
}

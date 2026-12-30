// The card launcher against bin/lunar-fixture: the packaged app with scripted
// runtime adapters in real tmux panes, a scripted `osascript` for the chooser,
// and stubbed runtime checks. No provider is contacted.
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readdirSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { chromium } from "playwright-core";
import { binary, chooseOption, findChrome, quickMode, reporter, startLunar, until, settle, stopTmux } from "./harness.mjs";

const quick = quickMode();
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-launcher-")));
const data = join(work, "data");
const bin = join(work, "bin");
const repo = join(work, "my repo");
const answer = join(work, "answer"); // what the chooser returns; empty cancels
for (const dir of [data, bin, repo]) mkdirSync(dir);
writeFileSync(answer, "");
writeFileSync(join(bin, "osascript"), `#!/bin/sh\np=$(cat '${answer}')\n[ -z "$p" ] && { echo 'User canceled. (-128)' >&2; exit 1; }\necho "$p/"\n`);
chmodSync(join(bin, "osascript"), 0o755);
const scenario = (runtime, value) => writeFileSync(join(data, `fixture.${runtime}`), value);
const turns = () => {
  const dir = join(data, "fixture-runs");
  return existsSync(dir) ? readdirSync(dir).flatMap((f) => readFileSync(join(dir, f), "utf8").trim().split("\n").map((l) => JSON.parse(l))) : [];
};

const row = (id, name) => ({ id, name, install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" } });
const claudeModels = { state: "listed", items: [
  { value: "opus", displayName: "Opus", supportedEffortLevels: ["low", "medium", "high"] },
  { value: "plain", displayName: "Plain" },
  ...Array.from({ length: 10 }, (_, i) => ({ value: `extra-${i}`, displayName: `Extra ${i}` })),
] };

let server, browser, request, api;
const errors = [];
journey: try {
  server = await startLunar(data, { PATH: `${bin}:${process.env.PATH}`, HOME: work }, "127.0.0.1:0", join(dirname(binary), "lunar-fixture"));
  const token = (await (await fetch(`${server.url}/api/session`)).json()).token;
  request = (path, body, signal) => fetch(server.url + path, {
    method: body ? "POST" : "GET", headers: { "X-Lunar-Session": token }, body: body && JSON.stringify(body), signal,
  });
  api = async (path, body, signal) => (await request(path, body, signal)).json();
  const project = (await api("/api/projects", { name: "Atlas" })).slug;
  const card = async (prompt, column) => {
    const { id } = await api("/api/cards", { project, prompt });
    if (column) await fetch(`${server.url}/api/cards/${id}/move`, { method: "POST", body: JSON.stringify({ project, column }) });
    return id;
  };
  const draftCard = await card("Draft card");
  const doneCard = await card("Done card", "done");
  const failCard = await card("Failing card", "in_review");
  const trustCard = await card("Trust card", "in_progress");
  const tabsCard = await card("Two tabs card");
  const lostCard = await card("Lost response card");
  const retryCard = await card("Retried card");
  const bothCard = await card("Both open card");
  const staleCard = await card("Stale runtime card");
  const raceCard = await card("Racing starts card");
  const revisedCard = await card("Revised while reserved card");
  const replacedCard = await card("Replaced draft card");
  const modeCard = await card("Changed mode card");
  const silentCard = await card("Unanswered launch card");
  const unsentCard = await card("Unarrived launch card");
  const slowCard = await card("Slow check card");
  const heldCard = await card("Held trust card");

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  let claudeAuth = "signed_in";
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [
    { ...row("claude", "Claude Code"), models: claudeModels, auth: { state: claudeAuth } },
    row("codex", "Codex"),
    { ...row("opencode", "OpenCode"), auth: { state: "signed_out" } },
  ] } }));
  await context.route("**/api/onboarding/runtimes/codex/models", (route) => route.fulfill({ json: { models: [{ id: "gpt", name: "GPT", efforts: ["minimal", "xhigh"], defaultEffort: "xhigh" },
    { id: "mini", name: "Mini", efforts: ["minimal", "xhigh"], defaultEffort: "minimal" }] } }));
  await context.route("**/api/runtimes/opencode/signin", (route) => route.fulfill({ json: { signedIn: false } }));
  const page = await context.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const launcher = page.locator("dialog.launcher");
  const prompt = launcher.locator("#launch-prompt");
  const start = launcher.getByRole("button", { name: "Start conversation", exact: true });
  const value = (id) => id === "#launch-prompt" ? prompt.inputValue() : launcher.locator(id).getAttribute("data-value");
  const options = (id) => launcher.locator(`${id}-menu [role=option]`);
  const focused = (id) => launcher.locator(id).evaluate((node) => node === document.activeElement);
  const mode = launcher.locator(".launch-mode");
  const conversation = page.locator(".conversation");
  const banner = conversation.locator(".launch-banner");
  const open = async (id) => {
    await page.getByRole("link", { name: "Overview" }).click();
    await page.locator(`.card-open[data-id="${id}"]`).click();
  };
  const launcherFor = async (id, action) => {
    await open(id);
    await page.locator("dialog.card-detail").getByRole("button", { name: action, exact: true }).click();
    await until(() => prompt.isEditable());
    await until(async () => Boolean(await value("#launch-runtime")));
  };
  const column = async (id) => (await api(`/api/cards/${id}`)).column;
  const runOf = (id) => api(`/api/cards/${id}/run`);

  const noPageErrors = () => check("no page errors", errors.length === 0, errors.join("; "));

  step("Blank launcher and folders");
  await launcherFor(draftCard, "Refine");
  check("the prompt starts blank", (await value("#launch-prompt")) === "");
  check("the header names the conversation and card", (await launcher.locator(".launch-strip").innerText()).replace(/\s+/g, " ").toLowerCase() === `new conversation ${draftCard} draft card esc`);
  check("the mode is an icon, named with what it means", (await mode.textContent()) === ""
    && await launcher.getByRole("img", { name: "Permission mode: Auto. The runtime asks when an action needs your approval. Change it in Settings.", exact: true }).isVisible()
    && (await mode.getAttribute("title")) === (await mode.getAttribute("aria-label")));
  await prompt.fill("Look at this");
  check("Start needs a folder", await start.isDisabled());
  await prompt.press("Enter");
  check("nor does Enter send or add a line without one", (await value("#launch-prompt")) === "Look at this" && await launcher.isVisible());
  check("the selector says there is none", await launcher.getByRole("button", { name: "Repository: No folders yet" }).isVisible());
  const addFolder = async () => {
    const answered = page.waitForResponse((response) => response.request().method() === "POST" && response.url().endsWith("/api/folders/pick"));
    await chooseOption(launcher, "#launch-folder", "add");
    await answered;
    await until(async () => (await options("#launch-folder").last().getAttribute("aria-disabled")) === null);
  };
  check("Add folder… is offered without folders", (await options("#launch-folder").allTextContents()).join().startsWith("Add folder…"));
  await addFolder();
  check("a cancelled chooser changes nothing", (await value("#launch-folder")) === "" && (await launcher.locator(".notice").textContent()) === "");
  writeFileSync(answer, join(work, "nowhere"));
  await addFolder();
  check("a chooser error is shown", await until(async () => (await launcher.locator(".notice").textContent()) !== "") && (await value("#launch-folder")) === "");
  const notice = await launcher.locator(".notice").textContent();
  writeFileSync(answer, "");
  await addFolder();
  check("cancelling after it keeps the notice and the prompt", notice !== "" && (await launcher.locator(".notice").textContent()) === notice
    && (await value("#launch-folder")) === "" && (await value("#launch-prompt")) === "Look at this");
  writeFileSync(answer, repo);
  await addFolder();
  check("adding a folder clears it", await until(async () => (await launcher.locator(".notice").textContent()) === ""));
  check("the added folder is selected", await until(async () => (await launcher.locator("#launch-folder").getAttribute("aria-label")) === `Repository: my repo, ${repo}`));
  check("and checked, with its path", (await options("#launch-folder").first().getAttribute("aria-selected")) === "true" && (await options("#launch-folder").first().textContent()) === `my repo${repo}`);
  const addGroup = launcher.locator("#launch-folder-menu > :last-child [role=option]");
  check("the local and remote add actions share a group below the folders",
    (await addGroup.allTextContents()).join("|") === "Add folder…|Add remote target…"
    && (await launcher.locator("#launch-folder-menu > :nth-last-child(2)").getAttribute("class")) === "menu-separator");
  check("Start is enabled", await start.isEnabled());
  await prompt.fill(" \n ");
  check("a blank prompt cannot start", await start.isDisabled());

  step("Selections");
  check("signed-out runtimes cannot be chosen", (await launcher.locator('#launch-runtime-menu [data-value="opencode"][aria-disabled=true]').textContent()) === "OpenCodeSigned out Open Settings → Runtimes to sign in.");
  check("all models are offered", (await options("#launch-model").count()) === 12);
  await chooseOption(launcher, "#launch-effort", "high");
  await chooseOption(launcher, "#launch-runtime", "codex");
  await until(async () => (await value("#launch-model")) === "gpt");
  check("another runtime has its own efforts", (await value("#launch-effort")) === "xhigh");
  await chooseOption(launcher, "#launch-model", "mini");
  check("a defaulted effort survives a model change", (await value("#launch-model")) === "mini" && (await value("#launch-effort")) === "xhigh");
  check("with a dot for each level up to it", (await launcher.locator(".launch-meter i").count()) === 2);
  await chooseOption(launcher, "#launch-model", "gpt");
  await chooseOption(launcher, "#launch-effort", "minimal");
  await chooseOption(launcher, "#launch-runtime", "claude");
  check("switching back restores them", (await value("#launch-model")) === "opus" && (await value("#launch-effort")) === "high");
  await chooseOption(launcher, "#launch-model", "plain");
  check("a model without efforts has no effort control", await launcher.locator("#launch-effort").isHidden());
  await chooseOption(launcher, "#launch-model", "opus");
  check("and the effort comes back", (await value("#launch-effort")) === "high");

  step("Search across model providers");
  {
    const groups = [
      { provider: "gateway", name: "OpenRouter", models: [
        { key: "gateway/openai/gpt-large", name: "GPT Large" },
        { key: "gateway/another", name: "GPT Small" },
        ...Array.from({ length: 8 }, (_, i) => ({ key: `gateway/${i}`, name: `Extra ${i}` })),
      ] },
      { provider: "other", name: "Other Provider", models: [{ key: "other/gpt", name: "GPT Other" }] },
    ];
    const signedIn = "**/api/runtimes/opencode/signin";
    const serveCatalog = (route) => route.fulfill({ json: { signedIn: true, models: { groups } } });
    await context.route(signedIn, serveCatalog);
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    const opencode = launcher.locator('#launch-runtime-menu [data-value="opencode"]');
    check("the provider catalog is ready", await until(async () => (await opencode.getAttribute("aria-disabled")) === null));
    await chooseOption(launcher, "#launch-runtime", "opencode");
    await launcher.locator("#launch-model").click();
    const search = launcher.getByRole("combobox", { name: "Search models" });
    const matches = () => options("#launch-model").evaluateAll((nodes) => nodes.map((node) => node.dataset.value));
    await search.fill("small");
    check("a substring of the display name matches", (await matches()).join() === "gateway/another");
    await search.fill("ai/gp");
    check("a substring of the model key matches", (await matches()).join() === "gateway/openai/gpt-large");
    await search.fill("ROUTER");
    check("the provider name matches regardless of case", (await matches()).length === 10
      && (await launcher.locator("#launch-model-menu .menu-group").allTextContents()).join() === "OpenRouter");
    for (const query of ["  router   GPT ", "gpt router"]) {
      await search.fill(query);
      check(`all words match in catalog order for ${JSON.stringify(query)}`, (await matches()).join() === "gateway/openai/gpt-large,gateway/another");
    }
    await options("#launch-model").last().click();
    check("clicking a match chooses it and returns focus", (await value("#launch-model")) === "gateway/another"
      && await search.isHidden() && await focused("#launch-model"));
    await chooseOption(launcher, "#launch-runtime", "claude");
    await context.unroute(signedIn, serveCatalog);
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    check("the temporary provider catalog is withdrawn", await until(async () => (await opencode.getAttribute("aria-disabled")) === "true"));
  }

  step("Menus by keyboard");
  {
    const trigger = launcher.locator("#launch-model");
    const menu = launcher.locator("#launch-model-menu");
    const search = launcher.getByRole("combobox", { name: "Search models" });
    const active = (control = search) => control.evaluate((node) => document.getElementById(node.getAttribute("aria-activedescendant"))?.dataset.value);
    const press = async (...keys) => { for (const key of keys) await page.keyboard.press(key); };
    const refresh = () => page.evaluate(() => window.dispatchEvent(new Event("focus")));
    check("a button is named with its value", await launcher.getByRole("button", { name: "Model: Opus", exact: true }).isVisible());
    const later = claudeModels.items.splice(-2);
    await refresh();
    check("the catalog shrinks to ten", await until(async () => (await options("#launch-model").count()) === 10));
    await trigger.focus();
    await press("Enter");
    check("ten models use the original list", await search.isHidden() && await focused("#launch-model-menu") && (await active(menu)) === "opus");
    await press("End");
    check("End goes last", (await active(menu)) === "extra-7");
    await press("e", "x", "t", "r", "a", "Space", "3");
    check("short lists keep prefix type-ahead", (await active(menu)) === "extra-3");
    claudeModels.items.push(later[0]);
    await refresh();
    check("a short open menu keeps type-ahead as its catalog grows", await until(async () => (await options("#launch-model").count()) === 11)
      && await search.isHidden() && await focused("#launch-model-menu") && (await active(menu)) === "extra-3");
    await press("Escape");
    await trigger.focus();
    await press("Enter");
    check("eleven models open a labelled combobox on the current option", await search.isVisible() && (await active()) === "opus"
      && await search.evaluate((node) => node === document.activeElement && node.getAttribute("aria-expanded") === "true"
        && document.getElementById(node.getAttribute("aria-controls"))?.getAttribute("role") === "listbox"));
    claudeModels.items.push(later[1]);
    await refresh();
    check("the full catalog is back", await until(async () => (await options("#launch-model").count()) === 12));
    await press("ArrowDown");
    check("arrows move", (await active()) === "plain");
    await search.fill("Claude");
    check("a new query highlights the selected option when it matches", (await active()) === "opus");
    await search.fill("tra");
    check("search starts at the first match when the selection is hidden", (await active()) === "extra-0");
    await press("Home", "ArrowRight", "Space", "ArrowLeft", "Backspace", "End", "Space");
    check("caret keys and Space edit the query", (await search.inputValue()) === " ra " && (await active()) === "extra-0");
    await search.fill("tra");
    await press("ArrowDown", "ArrowDown", "ArrowUp");
    check("arrows move among matches while the box retains focus", (await active()) === "extra-1"
      && await search.evaluate((node) => node === document.activeElement));
    claudeModels.items.push({ value: "late", displayName: "Extra Late" });
    await refresh();
    check("a background repaint adds a matching option", await until(async () => (await options("#launch-model").count()) === 11));
    check("repaint keeps search text, focus, filter and highlight", (await search.inputValue()) === "tra"
      && (await active()) === "extra-1" && await search.evaluate((node) => node === document.activeElement));
    claudeModels.items.pop();
    await search.fill("no such model");
    await press("Enter");
    check("no matches gives a message and Enter chooses nothing", await search.isVisible()
      && await launcher.getByText("No models match", { exact: true }).isVisible()
      && (await options("#launch-model").count()) === 0 && (await active()) === undefined && (await value("#launch-model")) === "opus");
    await press("Escape");
    check("the first Escape clears search and keeps the menu open", await search.isVisible() && (await search.inputValue()) === "" && (await active()) === "opus");
    await press("Escape");
    check("the second Escape closes only the menu", await menu.isHidden() && await launcher.isVisible() && await focused("#launch-model") && (await value("#launch-model")) === "opus");
    await press("Enter");
    const reopened = await menu.isVisible();
    for (let i = 0; i < 3; i++) await page.keyboard.down("Escape"); // all but the first are repeats
    check("as does a held one", reopened && await menu.isHidden() && await launcher.isVisible() && await focused("#launch-model"));
    await page.keyboard.up("Escape");
    await press("Escape");
    check("a second press closes the launcher", await until(async () => (await launcher.count()) === 0));
    await launcherFor(draftCard, "Refine");
    await trigger.focus();
    await press("ArrowDown");
    await search.fill("plain");
    const composing = (init) => search.evaluate((node, init) => node.dispatchEvent(new KeyboardEvent("keydown", {
      key: "Enter", bubbles: true, cancelable: true, ...init,
    })), init);
    check("Enter confirming IME composition leaves the choice alone", await composing({ isComposing: true })
      && await composing({ keyCode: 229 }) && await search.isVisible() && (await value("#launch-model")) === "opus");
    await press("Enter");
    check("Enter chooses and returns focus", (await value("#launch-model")) === "plain" && await menu.isHidden() && await focused("#launch-model"));
    await press("Enter");
    check("reopening starts empty on the new selection", (await search.inputValue()) === "" && (await active()) === "plain");
    await press("Tab");
    check("Tab closes the model menu", await menu.isHidden() && await launcher.isVisible());
    await chooseOption(launcher, "#launch-model", "opus");
    await launcher.locator("#launch-runtime").click();
    await press("End");
    check("a disabled option is passed over", (await launcher.locator("#launch-runtime-menu .active").getAttribute("data-value")) === "codex");
    await options("#launch-runtime").last().click({ force: true });
    check("and cannot be clicked", (await value("#launch-runtime")) === "claude" && await launcher.locator("#launch-runtime-menu").isVisible());
    await launcher.locator("#launch-card").click();
    check("a click outside closes the menu", await launcher.locator("#launch-runtime-menu").isHidden() && await focused("#launch-runtime"));
    await trigger.click();
    await start.click({ force: true }); // disabled, as the prompt is blank
    check("as does one on the disabled send button", await menu.isHidden() && await focused("#launch-model"));
    await trigger.click();
    await prompt.click();
    check("and one into the prompt, which takes focus", await menu.isHidden() && await focused("#launch-prompt"));
    await trigger.click();
    await page.mouse.click(5, 5);
    check("a click outside the launcher closes only an open menu", await menu.isHidden() && await launcher.isVisible() && await focused("#launch-model"));
    await page.mouse.click(5, 5);
    check("and the next one the launcher", await until(async () => (await launcher.count()) === 0));
    check("returning focus to the card", await page.locator(`.card-open[data-id="${draftCard}"]`).evaluate((node) => node === document.activeElement));
    await launcherFor(draftCard, "Refine");
    await mode.click();
    check("the mode icon does nothing", await launcher.isVisible() && (await page.locator("dialog").count()) === 1);
    const shot = (name) => process.env.SMOKE_SHOTS && page.screenshot({ path: join(process.env.SMOKE_SHOTS, `launcher-${name}.png`) });
    await shot("closed");
    for (const name of ["folder", "model"]) {
      await launcher.locator(`#launch-${name}`).click();
      await shot(`${name}-menu`);
      await press("Escape");
    }
    await page.setViewportSize({ width: 400, height: 700 });
    const fits = () => launcher.evaluate((dialog) => dialog.querySelector(".launch-body").scrollWidth <= dialog.clientWidth
      && [dialog, ...dialog.querySelectorAll("button, .launch-mode, .launch-key, :popover-open")].every((node) => {
        const box = node.getBoundingClientRect();
        return box.left >= 0 && box.top >= 0 && box.right <= innerWidth && box.bottom <= innerHeight;
      }));
    const fit = [await fits()];
    for (const id of ["#launch-folder", "#launch-runtime", "#launch-model", "#launch-effort"]) {
      await launcher.locator(id).click();
      fit.push(await fits());
      await shot(`narrow${id.slice("#launch".length)}`);
      if (id === "#launch-model") {
        const gap = () => trigger.evaluate((node) => node.getBoundingClientRect().top
          - document.getElementById("launch-model-popup").getBoundingClientRect().bottom);
        const before = await gap();
        await search.fill("plain");
        check("filtering keeps the narrow menu anchored above its button", before > 0 && Math.abs((await gap()) - before) < 1 && await fits());
        await press("Escape");
      }
      await press("Escape");
    }
    check("all of it fits a 400px window", fit.every(Boolean), fit.join());
    await page.setViewportSize({ width: 1280, height: 800 });
  }

  step("Enter in the prompt");
  await prompt.fill("one");
  await prompt.press("Shift+Enter");
  await page.keyboard.type("two");
  check("Shift+Enter adds a line", (await value("#launch-prompt")) === "one\ntwo");
  const enter = (init) => prompt.evaluate((node, init) => node.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true, ...init })), init);
  check("Enter while composing is left to the input method", await enter({ isComposing: true }) && await enter({ keyCode: 229 }) && await prompt.isEditable());
  check("a held Enter does not send", !(await enter({ repeat: true })) && await prompt.isEditable());

  step("Drafts");
  await prompt.fill("Draft words\n  indented");
  await page.keyboard.press("Escape");
  await launcherFor(doneCard, "Start conversation");
  check("another card has its own prompt", (await value("#launch-prompt")) === "");
  check("which opens on the same selections", (await value("#launch-model")) === "opus" && (await value("#launch-effort")) === "high");
  await launcher.locator(".launch-strip").getByRole("button", { name: "Close" }).click();
  await page.reload();
  await launcherFor(draftCard, "Refine");
  check("the unsent prompt survives dismissal and reload", (await value("#launch-prompt")) === "Draft words\n  indented");
  check("as do the selections", (await value("#launch-runtime")) === "claude" && (await value("#launch-model")) === "opus" && (await value("#launch-effort")) === "high" && (await value("#launch-folder")) !== "");

  await chooseOption(launcher, "#launch-runtime", "codex");
  check("and those of the other runtime", (await value("#launch-model")) === "gpt" && (await value("#launch-effort")) === "minimal");
  await chooseOption(launcher, "#launch-runtime", "claude");

  step("Launch, then a fresh run");
  await start.dblclick();
  await conversation.waitFor();
  check("the prompt is delivered once", await until(() => turns().length === 1) && turns()[0] === "Draft words\n  indented");
  check("the banner clears on delivery", await until(() => banner.isHidden()));
  const first = await runOf(draftCard);
  check("with the chosen selections", first.model === "opus" && first.effort === "high" && first.mode === "auto" && first.cwd === repo);
  check("the delivered draft is cleared", await until(() => page.evaluate((id) => !Object.keys(localStorage).some((k) => k.startsWith("lunar.draft.") && k.endsWith(id)), draftCard)));
  await open(draftCard);
  await page.locator("dialog.card-detail").waitFor();
  check("a live card offers no second start", (await page.locator("dialog .primary").allTextContents()).join() === "Jump to conversation");
  await page.keyboard.press("Escape");
  check("the card has not moved", (await column(draftCard)) === "draft");
  await api(`/api/runs/${first.id}/end`, {});
  await page.getByRole("link", { name: "Overview" }).click();
  await until(async () => (await page.locator(".rail-item").count()) === 0);
  await launcherFor(draftCard, "Refine");
  check("a fresh run begins blank", (await value("#launch-prompt")) === "");
  await page.keyboard.press("Escape");

  // --quick ends here; the teardown below still runs.
  if (quick) {
    noPageErrors();
    break journey;
  }

  step("Launch failure");
  scenario("claude", "fail");
  await launcherFor(failCard, "Start conversation");
  await prompt.fill("Keep me");
  await start.click();
  check("the failure is explained", await until(async () => (await launcher.locator(".notice").textContent()).includes("couldn’t start")));
  check("the prompt stays", (await value("#launch-prompt")) === "Keep me");
  check("the card has not moved", (await column(failCard)) === "in_review");
  scenario("claude", "");
  await until(() => start.isEnabled());
  await prompt.press("Enter");
  await conversation.waitFor();
  check("a second try, by Enter, starts a new run", await until(() => turns().includes("Keep me")));

  const sent = (text) => turns().filter((t) => t === text).length;
  const delivered = (id) => until(async () => {
    const run = await runOf(id);
    return run && (await api(`/api/runs/${run.id}/interaction`)).kickoff?.state === "delivered";
  });
  const endRun = async (id) => {
    await api(`/api/runs/${(await runOf(id)).id}/end`, {});
    await page.getByRole("link", { name: "Overview" }).click();
    await until(async () => (await page.locator(`.rail-item[data-run="${(await runOf(id)).id}"]`).count()) === 0);
  };
  const settled = (id) => until(() => page.evaluate((id) => !Object.entries(localStorage)
    .some(([k, v]) => k.startsWith("lunar.draft.") && k.endsWith(id) && JSON.parse(v).pending?.length), id));

  step("A newer draft in another tab");
  await launcherFor(tabsCard, "Refine");
  const other = await context.newPage();
  other.on("pageerror", (e) => errors.push(String(e)));
  await other.goto(server.url);
  await other.locator(`.card-open[data-id="${tabsCard}"]`).click();
  await other.locator("dialog").getByRole("button", { name: "Refine" }).click();
  await until(() => other.locator("#launch-prompt").isEditable());
  let release;
  const held = new Promise((resolve) => { release = resolve; });
  const launches = `**/api/cards/${tabsCard}/run`;
  await page.route(launches, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    const response = await route.fetch();
    await held;
    await route.fulfill({ response });
  });
  await prompt.fill("Submitted words");
  await start.click();
  check("the held launch is delivered", await delivered(tabsCard));
  await other.locator("#launch-prompt").fill("New unsent words");
  release();
  await conversation.waitFor();
  await page.unroute(launches);
  await other.keyboard.press("Escape");
  await other.close();
  check("the submission is settled", await settled(tabsCard));
  await endRun(tabsCard);
  await launcherFor(tabsCard, "Refine");
  check("the newer text survives", (await value("#launch-prompt")) === "New unsent words");
  await page.keyboard.press("Escape");

  // The launch reaches Lunar, but the page never hears back.
  const lose = async (id, text) => {
    const url = `**/api/cards/${id}/run`;
    await page.route(url, async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      await route.fetch();
      await route.abort();
    });
    await launcherFor(id, "Refine");
    await prompt.fill(text);
    await start.click();
    await until(async () => (await launcher.locator(".notice").textContent()).includes("Couldn’t confirm"));
    await page.unroute(url);
    check("the launch is delivered all the same", await delivered(id));
  };

  const loseAtTrust = async (id, text) => {
    scenario("claude", "trust");
    const url = `**/api/cards/${id}/run`;
    await page.route(url, async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      await route.fetch();
      await route.abort();
    });
    await launcherFor(id, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await prompt.fill(text);
    await start.click();
    await until(async () => (await launcher.locator(".notice").textContent()).includes("Couldn’t confirm"));
    await page.unroute(url);
  };

  step("A lost response");
  await lose(lostCard, "Lost once");
  await page.keyboard.press("Escape");
  await endRun(lostCard);
  await launcherFor(lostCard, "Refine");
  check("a fresh launcher is blank", (await value("#launch-prompt")) === "");
  check("with one kickoff", sent("Lost once") === 1);
  await page.keyboard.press("Escape");
  await lose(retryCard, "Retried once");
  await api(`/api/runs/${(await runOf(retryCard)).id}/end`, {});
  check("the open launcher's attempt is settled", await settled(retryCard));
  await start.click();
  await conversation.waitFor();
  check("a retry opens the run that got the prompt", sent("Retried once") === 1);

  // Both launchers hold the draft before either starts. The second one is also
  // tried without hearing of the change, as if the event were late.
  for (const [name, deaf] of [["told of the change", false], ["not told of it", true]]) {
    step(`A draft sent from another open launcher, ${name}`);
    const text = `Shared draft ${name}`;
    await launcherFor(bothCard, "Refine");
    await prompt.fill(text);
    const second = await context.newPage();
    second.on("pageerror", (e) => errors.push(String(e)));
    if (deaf) await second.addInitScript(() => window.addEventListener("storage", (e) => e.stopImmediatePropagation(), true));
    await second.goto(server.url);
    await second.locator(`.card-open[data-id="${bothCard}"]`).click();
    await second.locator("dialog").getByRole("button", { name: "Refine" }).click();
    const copy = second.locator("#launch-prompt");
    const again = second.locator("dialog.launcher").getByRole("button", { name: "Start conversation", exact: true });
    check("both show the draft", await until(async () => (await copy.inputValue()) === text) && await until(() => again.isEnabled()));
    await start.click();
    await conversation.waitFor();
    check("it is delivered and settled", await delivered(bothCard) && await settled(bothCard));
    await endRun(bothCard);
    if (deaf) await again.click();
    check("the other copy is cleared", await until(async () => (await copy.inputValue()) === "") && await again.isDisabled());
    check("with one kickoff", sent(text) === 1);
    await second.close();
  }

  for (const [name, focus] of [["on return", true], ["at Start", false]]) {
    step(`A runtime signed out while the launcher is open, seen ${name}`);
    await launcherFor(staleCard, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await prompt.fill("Not for a signed-out runtime");
    claudeAuth = "signed_out";
    if (focus) await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    else await start.click();
    check("the selection moves to a ready runtime", await until(async () => (await value("#launch-runtime")) === "codex"));
    check("and says so", (await launcher.locator(".notice").textContent()).includes("Review the selection"));
    check("the prompt is kept", (await value("#launch-prompt")) === "Not for a signed-out runtime");
    check("nothing is launched", !(await runOf(staleCard))?.id && sent("Not for a signed-out runtime") === 0);
    claudeAuth = "signed_in";
    await page.keyboard.press("Escape");
  }

  // The second tab starts first, but its launch only arrives after the first
  // tab's run was delivered and has ended. Alike or not in its selections.
  for (const [name, effort] of [["alike", "high"], ["with another effort", "low"]]) {
    step(`Two Starts of one draft, ${name}`);
    const text = `Raced draft ${name}`;
    scenario("claude", "trust");
    await launcherFor(raceCard, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await chooseOption(launcher, "#launch-effort", "high");
    await prompt.fill(text);
    const second = await context.newPage();
    second.on("pageerror", (e) => errors.push(String(e)));
    await second.goto(server.url);
    await second.locator(`.card-open[data-id="${raceCard}"]`).click();
    await second.locator("dialog").getByRole("button", { name: "Refine" }).click();
    const again = second.locator("dialog.launcher").getByRole("button", { name: "Start conversation", exact: true });
    await until(() => again.isEnabled());
    await chooseOption(second.locator("dialog.launcher"), "#launch-effort", effort);
    let passCheck, post, checking = false, posting = false;
    const checked = new Promise((resolve) => { passCheck = resolve; });
    const posted = new Promise((resolve) => { post = resolve; });
    await second.route("**/api/runtimes", async (route) => { checking = true; await checked; await route.fallback(); });
    await second.route(`**/api/cards/${raceCard}/run`, async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      posting = true;
      await posted;
      await route.fallback();
    });
    await again.click();
    await until(() => checking);
    await start.click();
    const trusted = banner.getByRole("button", { name: "Trust", exact: true });
    await trusted.waitFor();
    passCheck();
    check("the second launch is on its way", await until(() => posting));
    await trusted.click();
    check("the first is delivered and settled", await delivered(raceCard) && await settled(raceCard));
    const firstRun = (await runOf(raceCard)).id;
    await endRun(raceCard);
    post();
    check("the late launch opens the first run", await until(() => second.locator(".conversation").isVisible()));
    check("with one run and one kickoff", (await runOf(raceCard)).id === firstRun && sent(text) === 1);
    await second.close();
  }

  step("A newer revision while the first is reserved");
  await loseAtTrust(revisedCard, "Same words");
  await prompt.fill("Other words");
  await prompt.fill("Same words");
  await start.click();
  const openIt = launcher.getByRole("button", { name: "Open conversation" });
  check("the newer revision is not sent to the busy card", await until(() => openIt.isVisible()));
  await openIt.click();
  await banner.getByRole("button", { name: "Trust", exact: true }).click();
  check("the first is delivered", await delivered(revisedCard));
  await endRun(revisedCard);
  await launcherFor(revisedCard, "Refine");
  check("the newer revision is still unsent", (await value("#launch-prompt")) === "Same words" && sent("Same words") === 1);
  await page.keyboard.press("Escape");

  step("A same-text replacement during a Start's checks");
  {
    const text = "Typed twice";
    scenario("claude", "");
    await launcherFor(replacedCard, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await prompt.fill(text);
    const second = await context.newPage();
    second.on("pageerror", (e) => errors.push(String(e)));
    await second.goto(server.url);
    await second.locator(`.card-open[data-id="${replacedCard}"]`).click();
    await second.locator("dialog").getByRole("button", { name: "Refine" }).click();
    const delayed = second.locator("dialog.launcher");
    const again = delayed.getByRole("button", { name: "Start conversation", exact: true });
    await until(() => again.isEnabled());
    let passCheck, checking = false;
    const checked = new Promise((resolve) => { passCheck = resolve; });
    await second.route("**/api/runtimes", async (route) => { checking = true; await checked; await route.fallback(); });
    await again.click();
    await until(() => checking);
    await start.click();
    check("the first is delivered and settled", await delivered(replacedCard) && await settled(replacedCard));
    const firstRun = (await runOf(replacedCard)).id;
    await endRun(replacedCard);
    await launcherFor(replacedCard, "Refine");
    await prompt.fill(text);
    await page.keyboard.press("Escape");
    passCheck();
    check("the delayed Start asks for review", await until(async () => (await delayed.locator(".notice").textContent()).includes("changed or sent elsewhere")));
    check("with one run and one kickoff", (await runOf(replacedCard)).id === firstRun && sent(text) === 1);
    await second.close();
    await launcherFor(replacedCard, "Refine");
    check("the replacement is still unsent", (await value("#launch-prompt")) === text);
    await page.keyboard.press("Escape");
  }

  step("The permission mode changes under a Start");
  {
    scenario("claude", "");
    const setMode = (mode) => fetch(`${server.url}/api/settings/permission-mode`, {
      method: "PUT", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ mode }),
    });
    const summary = () => mode.getAttribute("aria-label");
    const shape = () => mode.locator("path").getAttribute("d");
    const shapes = {}; // the icon of each mode
    const notice = () => launcher.locator(".notice").textContent();
    const text = "Only in the mode shown";
    await launcherFor(modeCard, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await prompt.fill(text);
    for (const [next, label, when] of [["yolo", "YOLO", "during the checks"], ["auto", "Auto", "before the click"]]) {
      let passCheck, checking = false;
      const checked = new Promise((resolve) => { passCheck = resolve; });
      await page.route("**/api/runtimes", async (route) => { checking = true; await checked; await route.fallback(); });
      if (when === "before the click") await setMode(next);
      await start.click();
      await until(() => checking);
      await page.keyboard.press("Escape");
      check("Escape does not close a start in progress", await launcher.isVisible() && await launcher.getByRole("button", { name: "Close" }).isDisabled());
      await page.mouse.click(5, 5);
      await page.waitForTimeout(100);
      check("nor does a click outside", await launcher.isVisible());
      if (when === "during the checks") await setMode(next);
      passCheck();
      check(`a change ${when} asks for review`, await until(async () => (await notice()).includes("permission mode has changed")));
      check("the new mode is shown", (await summary()).startsWith(`Permission mode: ${label}. `) && (await summary()).endsWith("Change it in Settings."));
      shapes[next] = await shape();
      check("the prompt is kept", (await value("#launch-prompt")) === text);
      check("nothing is launched", !(await runOf(modeCard))?.id && sent(text) === 0);
      await page.unroute("**/api/runtimes");
    }
    check("with an icon of its own shape", shapes.yolo !== shapes.auto);
    await setMode("yolo");
    await start.click();
    await until(async () => (await summary()).includes("YOLO") && await start.isEnabled());
    await start.click();
    check("a confirmed Start is delivered", await delivered(modeCard));
    check("in the mode shown, once", (await runOf(modeCard)).mode === "yolo" && sent(text) === 1);
    await endRun(modeCard);
    await setMode("auto");
  }

  step("Folder trust");
  scenario("claude", "trust");
  await launcherFor(trustCard, "Start conversation");
  await prompt.fill("After trust");
  await start.click();
  const trust = banner.getByRole("button", { name: "Trust", exact: true });
  await trust.waitFor();
  check("it names the runtime and folder", (await banner.textContent()).includes(`Claude Code needs your permission to open ${repo}`));
  check("nothing is sent while waiting", !turns().includes("After trust"));
  // The prompt is a message of the conversation from the start, not in a box.
  const said = conversation.locator(".turns .message.user").filter({ hasText: "After trust" });
  const boxes = conversation.locator('[data-slot="kickoff"]');
  check("the prompt shows as a message, which the banner says is waiting", await until(async () => (await said.count()) === 1)
    && (await boxes.count()) === 0 && (await banner.textContent()).includes("Your prompt will be sent after folder access is confirmed"));
  check("with nothing said about an empty conversation", await until(() => conversation.locator(".empty").isHidden()));
  await banner.getByRole("button", { name: "Cancel launch" }).click();
  await launcher.waitFor();
  await until(() => prompt.isEditable());
  check("cancelling returns to the kept prompt", (await value("#launch-prompt")) === "After trust");
  check("and sends nothing", !turns().includes("After trust"));
  await start.click();
  await trust.waitFor();
  await until(async () => (await said.count()) === 1);
  await conversation.evaluate((root) => {
    window.shown = new Set();
    new MutationObserver(() => {
      const typed = [...root.querySelectorAll(".turns .message.user")].filter((node) => node.textContent.includes("After trust"));
      window.shown.add(`${typed.length} ${root.querySelectorAll('[data-slot="kickoff"]').length}`);
    }).observe(root, { subtree: true, childList: true });
  });
  await trust.click();
  check("trusting delivers the prompt", await until(() => turns().includes("After trust")));
  check("the banner clears", await until(() => banner.isHidden()));
  check("its round takes the message's place, without a gap or a second one",
    await until(async () => (await said.count()) === 1 && (await said.getAttribute("data-sent")) === null)
      && (await page.evaluate(() => [...window.shown].join())) === "1 0", await page.evaluate(() => [...window.shown].join()));
  check("the card has not moved", (await column(trustCard)) === "in_progress");

  step("A trust answer that is held");
  {
    scenario("claude", "trust");
    const url = "**/api/runs/*/trust";
    const cancel = banner.getByRole("button", { name: "Cancel launch" });
    const notice = banner.locator(".notice");
    const unconfirmed = () => until(async () => (await notice.textContent()).includes("Couldn’t confirm"), 20000);
    const pending = async () => (await api(`/api/runs/${(await runOf(heldCard)).id}/interaction`)).trust;
    const posts = [];
    let hold = () => {}; // what happens to the next answer
    await page.route(url, (route) => {
      posts.push(route.request().postDataJSON());
      const held = hold;
      hold = null;
      return held ? held(route) : route.fallback();
    });
    const launch = async (text) => {
      await launcherFor(heldCard, "Refine");
      await chooseOption(launcher, "#launch-runtime", "claude");
      await prompt.fill(text);
      await start.click();
      await trust.waitFor();
    };

    await launch("Held, then trusted");
    await trust.click();
    check("the wait is shown", await until(async () => (await notice.textContent()).includes("Sending your answer")));
    await cancel.click();
    check("one answer is sent at a time", posts.length === 1);
    check("an answer that never arrives is reported", await unconfirmed());
    check("and not repeated", posts.length === 1 && (await pending())?.id === posts[0].request && sent("Held, then trusted") === 0);
    check("the button keeps its focus", await cancel.evaluate((b) => b === document.activeElement));
    await trust.click();
    check("another click delivers the prompt once", await delivered(heldCard) && posts.length === 2 && sent("Held, then trusted") === 1);
    await endRun(heldCard);

    await launch("Held, then cancelled");
    hold = () => {};
    await trust.click();
    await unconfirmed();
    await cancel.click();
    await launcher.waitFor();
    await until(() => prompt.isEditable());
    check("the launch can be cancelled instead", (await runOf(heldCard)).state === "ended" && sent("Held, then cancelled") === 0
      && (await value("#launch-prompt")) === "Held, then cancelled");
    await page.keyboard.press("Escape");

    await launch("Trusted, reply lost");
    hold = async (route) => { await route.fetch(); }; // Lunar answers; the page is never told
    const before = posts.length;
    await trust.click();
    check("an accepted answer shows without its reply", await delivered(heldCard) && await until(() => banner.isHidden()));
    check("and is sent once", posts.length === before + 1 && sent("Trusted, reply lost") === 1);
    await endRun(heldCard);

    await launch("Cancelled, reply lost");
    hold = async (route) => { await route.fetch(); };
    await cancel.click();
    const again = banner.getByRole("button", { name: "Try again" });
    check("a cancelled launch shows without its reply", await until(() => again.isVisible()) && await notice.isHidden());
    await again.click();
    await until(() => prompt.isEditable());
    check("with its prompt kept and unsent", (await value("#launch-prompt")) === "Cancelled, reply lost" && sent("Cancelled, reply lost") === 0);
    await page.keyboard.press("Escape");

    // The prompt is replaced while an answer to it is on its way.
    await launch("Replaced prompt");
    const { id } = await runOf(heldCard);
    let replaced = false;
    await page.route(`**/api/runs/${id}/interaction`, async (route) => {
      const response = await route.fetch();
      const view = await response.json();
      if (replaced && view.trust) view.trust = { ...view.trust, id: "trust-replacement" };
      await route.fulfill({ response, json: view });
    });
    hold = () => {};
    const first = posts.length;
    await trust.click();
    await until(async () => (await notice.textContent()).includes("Sending"));
    replaced = true;
    check("a replacement prompt is not shown as answered", await until(() => notice.isHidden()) && await trust.isVisible());
    check("and gets no answer by itself", posts.length === first + 1);
    await trust.click();
    check("a click answers the replacement at once", await until(() => posts.length === first + 2) && posts.at(-1).request === "trust-replacement");
    check("and Lunar refuses an answer to a prompt it does not show",
      await until(async () => (await notice.textContent()).includes("prompt has changed")) && sent("Replaced prompt") === 0);
    replaced = false;
    await until(async () => (await pending())?.id === posts[first].request);
    await page.waitForTimeout(1500); // the banner reads the current prompt again
    await trust.click();
    check("the current prompt still takes one", await delivered(heldCard) && sent("Replaced prompt") === 1);
    await page.unroute(`**/api/runs/${id}/interaction`);
    await page.unroute(url);
    await endRun(heldCard);
  }

  step("A launch that is never answered");
  {
    scenario("claude", "trust");
    const text = "Waiting on trust";
    const url = `**/api/cards/${silentCard}/run`;
    let posts = 0;
    await page.route(url, async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      posts++;
      await route.fetch(); // Lunar answers; the page is never told
    });
    await launcherFor(silentCard, "Refine");
    await chooseOption(launcher, "#launch-runtime", "claude");
    await prompt.fill(text);
    await start.click();
    check("the pending conversation opens", await until(() => trust.isVisible(), 20000));
    const run = (await runOf(silentCard)).id;
    await trust.click();
    check("trust delivers the prompt", await delivered(silentCard) && await settled(silentCard));
    check("with one launch, run and kickoff", posts === 1 && (await runOf(silentCard)).id === run && sent(text) === 1);
    await page.unroute(url);
    await endRun(silentCard);
  }

  step("A launch that never arrives");
  {
    scenario("claude", "");
    const text = "Held on the way";
    const url = `**/api/cards/${unsentCard}/run`;
    const keys = [];
    await page.route(url, async (route) => {
      if (route.request().method() !== "POST") return route.fallback();
      keys.push(route.request().postDataJSON().key);
      if (keys.length > 1) await route.fallback();
    });
    await launcherFor(unsentCard, "Refine");
    await prompt.fill(text);
    await start.click();
    check("the launcher becomes usable", await until(() => start.isEnabled(), 20000) && await prompt.isEditable()
      && (await launcher.locator(".notice").textContent()).includes("Couldn’t confirm"));
    check("with the prompt kept and nothing sent", (await value("#launch-prompt")) === text && sent(text) === 0);
    await start.click();
    check("a retry is delivered", await delivered(unsentCard));
    check("under the same key, once", keys.length === 2 && keys[0] === keys[1] && sent(text) === 1);
    await page.unroute(url);
    await endRun(unsentCard);
  }

  step("A runtime check that is never answered");
  {
    const slow = await context.newPage();
    slow.on("pageerror", (e) => errors.push(String(e)));
    await slow.clock.install();
    await slow.goto(server.url);
    await slow.locator(`.card-open[data-id="${slowCard}"]`).click();
    await slow.locator("dialog").getByRole("button", { name: "Refine" }).click();
    const dialog = slow.locator("dialog.launcher");
    const go = dialog.getByRole("button", { name: "Start conversation", exact: true });
    await until(() => dialog.locator("#launch-prompt").isEditable());
    await dialog.locator("#launch-prompt").fill("Unchecked");
    await until(() => go.isEnabled());
    let checking = false;
    await slow.route("**/api/runtimes", () => { checking = true; });
    await go.click();
    await until(() => checking);
    await slow.clock.fastForward(31000);
    check("the launcher becomes usable", await until(async () => (await dialog.locator(".notice").textContent()).includes("Couldn’t check"))
      && await dialog.getByRole("button", { name: "Close" }).isEnabled());
    check("nothing is launched", !(await runOf(slowCard))?.id && sent("Unchecked") === 0);
    await slow.close();
  }

  step("A warm first paint");
  {
    const warmCard = await card("Warm first paint card");
    const settings = await api("/api/settings");
    await page.evaluate(([key, prefs]) => localStorage.setItem(key, JSON.stringify(prefs)),
      [`lunar.launch.${settings.instance}`, {
        folderId: settings.folders.find((f) => f.available)?.id ?? null,
        runtime: "claude", models: { claude: { model: "opus", effort: "high" } },
      }]);
    // Hold the startup settings request as well as the dialog's own read.
    let release;
    const read = new Promise((resolve) => { release = resolve; });
    const hold = async (route) => { await read; await route.fallback(); };
    await page.route("**/api/settings", async (route) => {
      if (route.request().method() !== "GET") return route.fallback();
      await hold(route);
    });
    await page.reload();
    await until(async () => await page.evaluate(async () =>
      ((await import("/adapter.js")).liveRuntimes.peek()?.length ?? 0) > 0));
    await page.route("**/api/runtimes", hold);
    await open(warmCard);
    await page.locator("dialog.card-detail").getByRole("button", { name: "Refine", exact: true }).click();
    check("a warm selection is on screen at once", await until(async () =>
      (await value("#launch-runtime")) === "claude" && (await value("#launch-model")) === "opus"
      && (await value("#launch-effort")) === "medium"));
    check("without saying the runtimes are still being checked", (await launcher.locator(".launch-hint").textContent()) === "");
    check("with all menus enabled before settings answers", await launcher.locator("#launch-runtime").isEnabled()
      && await launcher.locator("#launch-model").isEnabled() && await launcher.locator("#launch-effort").isEnabled());
    release();
    await until(() => prompt.isEditable());
    check("saved effort arrives with settings", await until(async () => (await value("#launch-effort")) === "high"));
    await prompt.fill("Warm start");
    check("Start is ready once the reads behind the paint answer", await until(() => start.isEnabled()));
    await page.waitForResponse((response) => response.url().endsWith("/api/runtimes"));
    await page.unroute("**/api/settings");
    await page.unroute("**/api/runtimes");
    check("the revalidation behind it changes nothing", (await launcher.locator(".notice").textContent()) === "");
    await page.keyboard.press("Escape");
  }

  step("Malformed saved draft");
  scenario("claude", "");
  const { instance } = await api("/api/settings");
  for (const [i, pending] of [{}, [null]].entries()) {
    const text = `Keep this draft ${i}`;
    await page.evaluate(([key, value]) => localStorage.setItem(key, value),
      [`lunar.draft.${instance}.${modeCard}`, JSON.stringify({ text, pending })]);
    await launcherFor(modeCard, "Refine");
    check("the saved prompt is editable", (await value("#launch-prompt")) === text && await prompt.isEditable());
    await prompt.fill(`${text}, edited`);
    await start.click();
    check("and can be submitted", await until(() => sent(`${text}, edited`) === 1));
    await conversation.waitFor();
    await endRun(modeCard);
  }

  step("A prompt the runtime refuses");
  const refused = "Quote <pasted_content> literally";
  await launcherFor(modeCard, "Refine");
  await prompt.fill(refused);
  await start.click();
  await conversation.waitFor();
  check("the refusal is explained", await until(async () => (await banner.textContent()).includes("can’t receive this prompt unchanged")));
  check("nothing is sent", sent(refused) === 0);
  check("the prompt is in a box, not among the messages", await until(async () => (await conversation.locator('[data-slot="kickoff"]').count()) === 1)
    && (await conversation.locator(".turns .message.user").count()) === 0);
  await conversation.locator('[data-slot="kickoff"] .dismiss').click();
  check("dismissing it clears the banner", await until(async () => !(await banner.isVisible())));
  await endRun(modeCard);
  await launcherFor(modeCard, "Refine");
  check("the refused prompt is still there", (await value("#launch-prompt")) === refused);
  await page.keyboard.press("Escape");

  step("A runtime waiting on its own screen");
  scenario("claude", "blocked");
  const stuck = "Held by the runtime";
  await launcherFor(modeCard, "Refine");
  await prompt.fill(stuck);
  await start.click();
  await conversation.waitFor();
  check("the wait is explained", await until(async () => (await banner.textContent()).includes("waits for a choice in its terminal")));
  check("nothing is sent", sent(stuck) === 0);
  await endRun(modeCard);
  scenario("claude", "");
  await launcherFor(modeCard, "Refine");
  check("the held prompt is still there", (await value("#launch-prompt")) === stuck);
  await page.keyboard.press("Escape");

  step("Unavailable storage");
  const bare = await context.newPage();
  bare.on("pageerror", (e) => errors.push(String(e)));
  await bare.addInitScript(() => Object.defineProperty(window, "localStorage", { get() { throw new Error("denied"); } }));
  await bare.goto(server.url);
  const reopen = async () => {
    await bare.locator(`.card-open[data-id="${doneCard}"]`).click();
    await bare.locator("dialog").getByRole("button", { name: "Start conversation" }).click();
    await until(() => bare.locator("#launch-prompt").isEditable());
  };
  await reopen();
  await bare.locator("#launch-prompt").fill("Held in the page");
  await bare.keyboard.press("Escape");
  await reopen();
  check("the draft lasts as long as the page", (await bare.locator("#launch-prompt").inputValue()) === "Held in the page");

  noPageErrors();
} finally {
  await settle(check, [
    ["its runs end", async () => {
      if (!request) return;
      // One deadline for all of these requests, and their bodies: a stalled
      // response is aborted, not left holding the teardown. A rejected request
      // or a reply other than 2xx fails this step, though only after every
      // listed run has been asked to end; the steps below still run.
      const signal = AbortSignal.timeout(10000);
      const reply = async (path, body) => {
        const response = await request(path, body, signal);
        const text = await response.text();
        if (!response.ok) throw new Error(`${body ? "POST" : "GET"} ${path}: ${response.status} ${text.trim()}`);
        return text;
      };
      const failed = [];
      for (const run of JSON.parse(await reply("/api/runs")).runs ?? []) await reply(`/api/runs/${run.id}/end`, {}).catch((error) => failed.push(String(error?.message ?? error)));
      if (failed.length) throw new Error(`could not end ${failed.join("; ")}`);
    }],
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => server?.stop()],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(work, { recursive: true, force: true });
  finish();
}

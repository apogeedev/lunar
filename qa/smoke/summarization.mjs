// Settings > Summarization with real profile storage and fixture runtime catalogs.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

const { check, finish } = reporter();
const data = mkdtempSync(join(tmpdir(), "lunar-summarization-"));
let server, browser;
try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: data });
  browser = await chromium.launch({ executablePath: findChrome() });
  const page = await browser.newPage({ viewport: { width: 1000, height: 750 }, reducedMotion: "reduce" });
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  await page.addInitScript(() => {
    const setInterval = window.setInterval.bind(window);
    window.__pollRuntimes = [];
    window.setInterval = (fn, ms, ...args) => {
      if (ms === 30000) window.__pollRuntimes.push(fn);
      return setInterval(fn, ms, ...args);
    };
  });

  const payloads = [];
  let failSave = false;
  await page.route("**/api/settings/summarization", async (route) => {
    payloads.push(route.request().postDataJSON().summarization);
    if (failSave) return route.fulfill({ status: 500, body: "Fixture save failure" });
    await route.continue();
  });
  const read = async () => (await (await fetch(server.url + "/api/settings")).json()).summarization;
  const section = page.getByRole("region", { name: "Summarization" });
  const introText = "Lunar periodically summarizes conversations with the runtime you choose. By default, conversations never go to a different runtime.";
  const intro = section.getByText(introText, { exact: true });
  const dialog = page.getByRole("dialog", { name: "Settings" });
  const rail = dialog.getByRole("navigation", { name: "Jump to section" });
  const jump = rail.getByRole("link", { name: "Summarization" });
  const open = async () => {
    await page.getByRole("button", { name: "Settings" }).press("Enter");
    await jump.press("Enter");
    await section.getByRole("combobox", { name: "Codex", exact: true }).waitFor();
    assert.ok(await until(() => codex.isEnabled()));
  };
  const codex = section.getByRole("combobox", { name: "Codex", exact: true });
  const claude = section.getByRole("combobox", { name: "Claude", exact: true });
  const opencode = section.getByRole("combobox", { name: "OpenCode", exact: true });
  const trigger = section.getByRole("button", { name: /^OpenCode model/ });
  const alert = section.getByRole("alert");
  const search = section.getByRole("combobox", { name: "Search models" });
  const again = dialog.getByRole("button", { name: "Check again" });
  const values = () => Promise.all([codex.inputValue(), claude.inputValue(), opencode.inputValue()]);
  const ready = () => until(() => codex.isEnabled());
  const focused = (locator) => locator.evaluate((node) => node === document.activeElement);
  const fixture = (name) => page.evaluate((name) => window.__runtimes.set(name), name);
  const poll = () => page.evaluate(() => window.__pollRuntimes.forEach((fn) => fn()));
  const defaults = { codex: "codex", claude: "claude", opencode: "disabled", openCodeModel: "" };

  const checkLayout = async (width) => {
    check(`OpenCode model label fits on one line at ${width}px`,
      await section.locator("#summary-model-label").evaluate((node) => {
        const text = document.createRange();
        text.selectNodeContents(node);
        return text.getClientRects().length === 1;
      }));
    const modelButton = await trigger.boundingBox();
    const widths = [];
    for (const [name, select] of [["Codex", codex], ["Claude", claude], ["OpenCode", opencode]]) {
      const { x, width: rendered, natural } = await select.evaluate((node) => {
        const { x, width } = node.getBoundingClientRect();
        const copy = node.cloneNode(true);
        copy.removeAttribute("id");
        copy.style.cssText = "position: absolute; visibility: hidden; width: max-content";
        node.after(copy);
        const natural = copy.getBoundingClientRect().width;
        copy.remove();
        return { x, width, natural };
      });
      check(`${name} select fits its options at ${width}px`, rendered >= natural,
        `rendered ${rendered}px, natural ${natural}px`);
      check(`${name} select aligns with the model button at ${width}px`, x === modelButton.x);
      widths.push(rendered);
    }
    check(`the selects have equal widths at ${width}px`, widths.every((size) => size === widths[0]));
  };
  const shot = async (width) => {
    if (process.env.SMOKE_SHOTS) {
      await page.screenshot({ path: join(process.env.SMOKE_SHOTS, `summarization-${width}.png`) });
    }
  };

  await page.goto(server.url + "/?runtimes=summaryModels4");
  await open();
  check("the rail marks the jump to Summarization", await until(async () => await jump.getAttribute("aria-current") === "true"));
  check("the Summarization intro appears once directly after the section head",
    await intro.count() === 1 && await intro.isVisible() && await intro.evaluate((node) =>
      node.matches("#summarization > .section-head + p.settings-intro")));
  check("defaults match a new profile", (await values()).join(",") === "codex,claude,disabled" &&
    await section.getByText("Model: Luna", { exact: true }).isVisible() &&
    await section.getByText("Model: Haiku", { exact: true }).isVisible() &&
    await section.getByText("None chosen", { exact: true }).isVisible());
  await page.keyboard.press("Tab");
  check("Tab from the section heading reaches the first labelled select", await focused(codex));
  for (const select of [codex, claude, opencode]) {
    assert.deepEqual(await select.getByRole("option").allTextContents(), ["Disabled", "Codex", "Claude", "OpenCode"]);
  }

  await opencode.selectOption("opencode");
  await claude.selectOption("codex");
  check("an invalid draft keeps edits locally and announces the model error",
    (await values()).join(",") === "codex,codex,opencode" &&
    await alert.textContent() === "Choose an OpenCode model to use OpenCode for summaries." &&
    (await trigger.getAttribute("aria-describedby")).split(" ").includes(await alert.getAttribute("id")) &&
    await trigger.getAttribute("aria-invalid") === "true" && payloads.length === 0);
  assert.deepEqual(await read(), defaults);
  await page.keyboard.press("Escape");
  await page.locator("dialog.settings").waitFor({ state: "detached" });
  await open();
  check("closing an invalid draft restores stored choices", (await values()).join(",") === "codex,claude,disabled" &&
    !await alert.textContent() && payloads.length === 0);

  await codex.selectOption("opencode");
  await claude.selectOption("disabled");
  assert.equal(payloads.length, 0);
  await codex.selectOption("codex");
  check("moving off OpenCode saves the other draft edit in one request", await ready() && payloads.length === 1);
  assert.deepEqual(payloads[0], { ...defaults, claude: "disabled" });

  await opencode.selectOption("opencode");
  await claude.selectOption("claude");
  await trigger.press("Enter");
  const list = section.getByRole("listbox", { name: "OpenCode model" });
  check("a short catalog is a plain keyboard dropdown", await list.isVisible() && await focused(list) && !await search.isVisible());
  await page.keyboard.press("ArrowDown");
  await page.keyboard.press("Enter");
  const firstSaved = { ...defaults, opencode: "opencode", openCodeModel: "example/model-2" };
  check("choosing a model saves the whole draft in one request", await ready() && payloads.length === 2 &&
    !await alert.textContent() && await section.getByText("Model: Model 2", { exact: true }).isVisible());
  assert.deepEqual(payloads[1], firstSaved);
  assert.deepEqual(await read(), firstSaved);

  await page.reload();
  await open();
  check("saved choices and model survive a page reload", (await values()).join(",") === "codex,claude,opencode" &&
    await trigger.getByText("Model 2", { exact: true }).isVisible());
  await checkLayout(1000);
  await shot(1000);

  await fixture("summaryModels11");
  await poll();
  await trigger.press("ArrowDown");
  await search.fill("model 11");
  const searchNode = await search.elementHandle();
  const keptSearch = () => searchNode.evaluate((node) =>
    node === document.activeElement && node.value === "model 11" && node.closest("[popover]").matches(":popover-open"));
  check("eleven models enable search, including options folded away in Runtimes",
    await keptSearch() && await list.getByRole("option", { name: "Model 11", exact: true }).isVisible());
  await fixture("summaryModels12");
  await poll();
  check("a runtimes poll preserves the open menu, search and focus", await until(async () =>
    await dialog.getByRole("button", { name: "+3 more", exact: true }).isVisible() && await keptSearch()));

  // Start a real Check again, then open the menu while the check is pending.
  // The first Escape clears the search, and the second closes the menu.
  await page.keyboard.press("Escape");
  await page.keyboard.press("Escape");
  await rail.getByRole("link", { name: "Runtimes" }).press("Enter");
  await fixture("summaryModels11");
  await page.evaluate(() => window.__runtimes.hold());
  await again.click();
  await jump.press("Enter");
  await trigger.press("Enter");
  await search.fill("model 11");
  await page.evaluate(() => window.__runtimes.release());
  check("Check again preserves the open menu, search and focus", await until(async () =>
    await dialog.getByRole("button", { name: "+2 more", exact: true }).isVisible() && await keptSearch()));
  await page.keyboard.press("Enter");
  check("search results can be chosen by keyboard", await ready() &&
    await trigger.getByText("Model 11", { exact: true }).isVisible() && payloads.length === 3);

  await fixture("summaryModels4");
  await again.click();
  check("a model dropped from the catalog stays selected and is marked unavailable",
    await trigger.getByText("example/model-11 (unavailable)", { exact: true }).isVisible() && payloads.length === 3);
  await fixture("missingOptional");
  await poll();
  check("an empty catalog directs the user to Runtimes and keeps the stored model",
    await section.getByText("Set up OpenCode in Runtimes to choose a model.").isVisible() &&
    await trigger.getByText("example/model-11 (unavailable)", { exact: true }).isVisible() && await trigger.isDisabled());

  failSave = true;
  // Change the backing store directly to show that recovery uses a new GET.
  const longModel = "example/very-long-open-code-model-identifier-from-a-removed-provider";
  const external = { ...firstSaved, claude: "disabled", openCodeModel: longModel };
  const write = await fetch(server.url + "/api/settings/summarization", { method: "PUT", body: JSON.stringify({ summarization: external }) });
  assert.equal(write.status, 204);
  await codex.selectOption("disabled");
  check("a failed save reports failure and rereads the stored choices", await ready() &&
    (await values()).join(",") === "codex,disabled,opencode" &&
    await section.getByRole("status").getByText("Couldn’t save summarization settings. Try again.").isVisible());
  assert.deepEqual(await read(), external);

  await page.setViewportSize({ width: 375, height: 680 });
  check("the narrow layout includes a long unavailable caption",
    await section.getByText(`Model: ${longModel} (unavailable)`, { exact: true }).isVisible());
  await checkLayout(375);
  check("captions start below their selects at 375px", await section.evaluate((node) =>
    [...node.querySelectorAll(".summary-choice > select + .settings-intro:not(:empty)")].every((caption) => {
      const select = caption.previousElementSibling.getBoundingClientRect();
      const text = caption.getBoundingClientRect();
      return text.left === select.left && text.top >= select.bottom;
    })));
  check("an empty caption adds no row or gap at 375px", await claude.evaluate((node) =>
    node.parentElement.getBoundingClientRect().height === node.getBoundingClientRect().height));
  for (const colorScheme of ["light", "dark"]) {
    await page.emulateMedia({ colorScheme });
    await jump.press("Enter");
    check(`intro in view at 375px with ${colorScheme} preference`, await intro.evaluate((node) => {
      const text = node.getBoundingClientRect();
      const view = node.closest(".settings-content").getBoundingClientRect();
      return text.top >= view.top && text.bottom <= view.bottom && text.left >= view.left && text.right <= view.right;
    }));
    check(`no sideways overflow at 375px with ${colorScheme} preference`, await dialog.evaluate((node) =>
      [node, ...node.querySelectorAll(".settings-content, #summarization, .summary-choice")]
        .every((item) => item.scrollWidth <= item.clientWidth)));
    if (colorScheme === "light") await shot(375);
  }
  check("no uncaught page errors", errors.length === 0, errors.join("\n"));
} catch (error) {
  check("summarization journey", false, error.stack);
} finally {
  await browser?.close();
  await server?.stop();
  rmSync(data, { recursive: true, force: true });
  finish();
}

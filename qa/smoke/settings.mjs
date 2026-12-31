// Browser checks of Settings > Runtimes against fixture snapshots (?runtimes=<name>).
import { spawn } from "node:child_process";
import { existsSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const binary = join(root, "bin", "lunar");
let passed = 0;
const failures = [];
function check(name, ok, detail = "") {
  if (ok) { passed++; console.log(`  ok   ${name}`); } else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
}

function findChrome() {
  const candidates = [process.env.CHROME_PATH];
  for (const base of [join(homedir(), "Library/Caches/ms-playwright"), join(homedir(), ".cache/ms-playwright")]) {
    if (!existsSync(base)) continue;
    for (const dir of readdirSync(base).filter((d) => /^chromium-\d+$/.test(d)).sort().reverse()) {
      for (const sub of ["chrome-mac-arm64/Chromium.app/Contents/MacOS/Chromium", "chrome-mac/Chromium.app/Contents/MacOS/Chromium", "chrome-linux/chrome"]) candidates.push(join(base, dir, sub));
    }
  }
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome");
  const found = candidates.find((p) => p && existsSync(p));
  if (!found) throw new Error("no Chromium found; set CHROME_PATH");
  return found;
}

if (!existsSync(binary)) throw new Error("bin/lunar missing; run tools/build.sh");
const data = mkdtempSync(join(tmpdir(), "lunar-settings-"));
const child = spawn(binary, ["-addr", "127.0.0.1:0", "-data", data], { stdio: ["ignore", "pipe", "pipe"] });
const base = await new Promise((ok, fail) => {
  const timer = setTimeout(() => fail(new Error("lunar did not start")), 15000);
  let out = "";
  child.stdout.on("data", (d) => { out += d; const m = out.match(/https?:\/\/127\.0\.0\.1:\d+/); if (m) { clearTimeout(timer); ok(m[0]); } });
  child.once("exit", () => fail(new Error("lunar exited")));
});

let browser;
try {
  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const errors = [];
  const open = async (fixture) => {
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.goto(`${base}/?runtimes=${fixture}`);
    await page.locator("#board .matrix").waitFor();
    return page;
  };
  const dialog = (page) => page.locator("dialog.settings[open]");
  const focused = (page) => page.evaluate(() => document.activeElement?.id || document.activeElement?.className || document.activeElement?.tagName);
  const focusedOutline = (page) => page.evaluate(() => getComputedStyle(document.activeElement).outlineStyle);
  const settle = (page) => page.waitForTimeout(300);

  console.log("\nStill checking");
  let page = await open("checking");
  await settle(page);
  check("board renders immediately", await page.locator("#board .matrix").count() === 1);
  check("no auto-open while checking", await dialog(page).count() === 0);
  const settings = page.getByRole("button", { name: "Settings" });
  await settings.click();
  check("Settings says Checking runtimes…", await dialog(page).getByText("Checking runtimes…").count() > 0);
  check("opening with the mouse focuses Runtimes without a ring", await focused(page) === "runtimes-anchor" && await focusedOutline(page) === "none");
  await page.keyboard.press("Escape");
  await page.locator("dialog.settings").waitFor({ state: "detached" });
  check("Escape restores the mouse opener without a ring", await focused(page) === "settings-open" && await focusedOutline(page) === "none");
  await settings.press("Enter");
  check("opening with the keyboard focuses Runtimes without a ring", await focused(page) === "runtimes-anchor" && await focusedOutline(page) === "none");
  await page.keyboard.press("Tab");
  check("Tab goes on to Check again and draws its ring", await dialog(page).getByRole("button", { name: "Check again" }).evaluate((node) =>
    node === document.activeElement && getComputedStyle(node).outlineStyle === "solid"));
  await page.keyboard.press("Escape");
  await page.locator("dialog.settings").waitFor({ state: "detached" });
  check("Escape restores the keyboard opener with a ring", await focused(page) === "settings-open" && await focusedOutline(page) === "solid");
  await page.close();

  console.log("\nNone installed");
  page = await open("noneInstalled");
  await dialog(page).waitFor();
  check("auto-opens with install prompt", await dialog(page).getByText("Install an agent runtime to get started.").count() > 0);
  check("three install links", await dialog(page).locator("a.button-link").count() === 3);
  check("Check again offered", await dialog(page).getByRole("button", { name: "Check again" }).count() === 1);
  check("with no affected row, the heading takes focus", (await focused(page)) === "runtimes-anchor");
  check("the auto-opened heading matches :focus-visible but has no outline", await page.evaluate(() =>
    document.activeElement.matches("#runtimes-anchor:focus-visible") && getComputedStyle(document.activeElement).outlineStyle === "none"));
  check("dialog has Settings heading and Runtimes rail", await dialog(page).getByRole("heading", { name: "Settings" }).count() === 1 && await dialog(page).getByRole("link", { name: "Runtimes" }).count() === 1);
  await page.keyboard.press("Escape");
  check("dismissing leaves a Review runtimes banner", await page.locator("#attention").getByRole("link", { name: "Review runtimes" }).isVisible());
  await page.waitForFunction(() => document.activeElement?.id === "settings-open", null, { timeout: 2000 }).catch(() => {});
  check("focus restored to the opener", (await focused(page)) === "settings-open");
  await page.evaluate(() => window.__runtimes.set("noneInstalled"));
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await settle(page);
  check("recheck does not reopen a dismissed dialog", await dialog(page).count() === 0);
  await page.close();

  console.log("\nOne scrolling page");
  for (const reducedMotion of ["no-preference", "reduce"]) {
    page = await open("oneHealthyOneUnhealthy");
    await page.emulateMedia({ reducedMotion });
    await settle(page);
    await page.getByRole("button", { name: "Settings" }).click();
    const rail = dialog(page).getByRole("navigation", { name: "Jump to section" });
    const jump = (name) => rail.getByRole("link", { name }).click();
    const current = async () => (await rail.locator("[aria-current=true]").evaluateAll((links) => links.map((l) => l.dataset.section))).join();
    // Distance from the top of the scroller to a section's heading, once it rests.
    const top = async (id) => {
      let was, now;
      do {
        was = now;
        await page.waitForTimeout(100);
        now = await page.evaluate((name) => document.querySelector(`#${name}-anchor`).getBoundingClientRect().top - document.querySelector(".settings-content").getBoundingClientRect().top, id);
      } while (now !== was);
      return now;
    };
    const order = () => dialog(page).locator(".settings-content > section").evaluateAll((all) => all.map((s) => s.id).join());
    const expectedOrder = "runtimes,targets,notifications,summarization";
    const railOrder = await rail.getByRole("link").evaluateAll((links) => links.map((link) => link.dataset.section).join());
    check(`${reducedMotion}: all sections are in order on the page and rail, Runtimes current`,
      await order() === expectedOrder && railOrder === expectedOrder && await current() === "runtimes", `page: ${await order()} rail: ${railOrder}`);
    await page.evaluate(() => { for (const s of document.querySelectorAll(".settings-content > section")) s.__same = true; });
    await jump("Targets");
    check(`${reducedMotion}: jumping to Targets focuses its heading without a ring`, await focused(page) === "targets-anchor" && await focusedOutline(page) === "none");
    const folders = await top("targets");
    check(`${reducedMotion}: the rail brings Targets to the top and marks it`, folders >= 0 && folders < 40 && await current() === "targets", `${folders} ${await current()}`);
    await jump("Runtimes");
    const runtimes = await top("runtimes");
    check(`${reducedMotion}: and Runtimes again`, runtimes >= 0 && runtimes < 40 && await current() === "runtimes", `${runtimes} ${await current()}`);
    await rail.getByRole("link", { name: "Notifications" }).press("Enter");
    check(`${reducedMotion}: a keyboard rail jump focuses Notifications without a ring`, await focused(page) === "notifications-anchor" && await focusedOutline(page) === "none");
    const notifications = await top("notifications");
    check(`${reducedMotion}: the rail brings Notifications to the top and marks it`, notifications >= 0 && notifications < 40 && await current() === "notifications", `${notifications} ${await current()}`);
    await jump("Summarization");
    const summarization = await top("summarization");
    check(`${reducedMotion}: the rail brings Summarization to the top, focuses its heading and marks it`,
      summarization >= 0 && summarization < 40 && await focused(page) === "summarization-anchor" && await current() === "summarization",
      `${summarization} ${await current()}`);
    await jump("Runtimes");
    await top("runtimes");
    await dialog(page).locator(".settings-content").hover();
    await page.mouse.wheel(0, await top("targets") - 18);
    await top("targets");
    check(`${reducedMotion}: scrolling by hand moves the mark`, await current() === "targets");
    await page.mouse.wheel(0, 2000);
    await top("summarization");
    check(`${reducedMotion}: and on to the last section`, await current() === "summarization");
    check(`${reducedMotion}: no jump replaced a section or touched the address`, await order() === expectedOrder
      && await page.evaluate(() => [...document.querySelectorAll(".settings-content > section")].every((s) => s.__same) && location.hash === ""));
    const badge = (id) => rail.locator(`[data-section=${id}] .badge`);
    check(`${reducedMotion}: the rail counts what needs attention and the folders`, /^1\b/.test(await badge("runtimes").textContent()) && await badge("runtimes").locator(".dot").isVisible() && await badge("targets").textContent() === "0");
    await page.evaluate(() => { window.__runtimes.set("allReady"); window.dispatchEvent(new Event("focus")); });
    await settle(page);
    check(`${reducedMotion}: the attention count goes once all are ready`, await badge("runtimes").count() === 0);
    await page.close();
  }

  // A poll while the pointer is down on the attention count, which may remove it.
  for (const next of ["allReady", "oneHealthyOneUnhealthy"]) {
    page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.setViewportSize({ width: 1040, height: 740 });
    await page.emulateMedia({ reducedMotion: "reduce" });
    await page.clock.install();
    await page.goto(`${base}/?runtimes=oneHealthyOneUnhealthy`);
    await page.locator("#attention:not([hidden])").waitFor();
    await page.getByRole("button", { name: "Settings" }).click();
    const link = (id) => dialog(page).locator(`.settings-rail [data-section=${id}]`);
    const scrolled = () => dialog(page).locator(".settings-content").evaluate((n) => n.scrollTop);
    await link("targets").click();
    await dialog(page).locator(".settings-rail [data-section=targets][aria-current=true]").waitFor();
    await page.clock.runFor(100);
    await link("runtimes").evaluate((n) => { window.__clicks = 0; n.addEventListener("click", () => window.__clicks++); });
    const before = await scrolled();
    const box = await link("runtimes").locator(".badge").boundingBox();
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.down();
    await page.evaluate((name) => window.__runtimes.set(name), next);
    await page.clock.fastForward(31000);
    await page.waitForTimeout(150);
    const badges = await link("runtimes").locator(".badge").count();
    await page.mouse.up();
    await page.clock.runFor(100);
    await page.waitForTimeout(150);
    const after = { before, badges, clicks: await page.evaluate(() => window.__clicks), top: await scrolled(), current: await link("runtimes").getAttribute("aria-current") };
    check(`${next}: a press on the attention count jumps once across a poll`, before > 0 && badges === (next === "allReady" ? 0 : 1)
      && after.clicks === 1 && after.top === 0 && after.current === "true", JSON.stringify(after));
    await page.close();
  }

  // A jump while the sign-in panel shows leaves it alone, and Targets stays below it.
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  check("the sign-in panel replaces only the runtime list", await dialog(page).locator("#runtimes #login-title").count() === 1 && await dialog(page).locator(".runtime-rows").count() === 0
    && await dialog(page).locator("#runtimes").getByRole("button", { name: "YOLO" }).count() === 1 && await dialog(page).locator("#targets").getByRole("button", { name: "Add folder…" }).isVisible());
  await page.evaluate(() => window.__runtimes.holdActions());
  await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
  await dialog(page).getByRole("link", { name: "Targets" }).click();
  await settle(page);
  check("a rail jump keeps a running sign-in", await dialog(page).locator("#login-title").count() === 1 && await page.evaluate(() => window.__runtimeCalls.map((c) => c.kind).join()) === "login");
  await page.close();

  // Whether the focused control, and what matches `box` around it, is wholly in
  // the scroller's view.
  const inView = (box) => page.evaluate((selector) => {
    const view = document.querySelector(".settings-content").getBoundingClientRect();
    return [document.activeElement, document.activeElement.closest(selector)].every((node) => {
      const r = node?.getBoundingClientRect();
      return r && r.top >= view.top && r.bottom <= view.bottom;
    });
  }, box);
  const focusKey = () => page.evaluate(() => document.activeElement.dataset.focus);

  // Opening by itself goes to the first affected row, scrolling if it must.
  page = await context.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.setViewportSize({ width: 1280, height: 235 });
  await page.goto(`${base}/?runtimes=zeroLoggedIn`);
  await dialog(page).waitFor();
  await settle(page);
  check("opening by itself focuses the first affected row", await focusKey() === "row:claude", await focusKey());
  check("the focused runtime row has no outline", await focusedOutline(page) === "none");
  check("and scrolls to it in a short window", await inView(".runtime-row") && await page.evaluate(() => document.querySelector(".settings-content").scrollTop) > 0);
  await page.close();

  // A sign-in started far down a long list shows its panel, and leaving it the row.
  page = await open("models150CodexSignedOut");
  await page.setViewportSize({ width: 1040, height: 740 });
  await page.getByRole("button", { name: "Settings" }).click();
  await dialog(page).getByRole("button", { name: "+141 more" }).click();
  for (const leave of ["Back", "Cancel"]) {
    await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
    await settle(page);
    check(`the sign-in panel is in view (${leave})`, await focusKey() === "login-title" && await inView(".login"), await focusKey());
    check(`the focused sign-in heading has no outline (${leave})`, await focusedOutline(page) === "none");
    await dialog(page).getByRole("button", { name: leave }).click();
    await settle(page);
    check(`${leave} shows the row it came from`, await focusKey() === "codex:login" && await inView(".runtime-row"), await focusKey());
  }
  // So does a snapshot that ends the panel.
  await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
  await page.evaluate(() => { window.__runtimes.set("twoUnhealthy"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("an unchanged sign-in state keeps the panel in view", await focusKey() === "login-title" && await inView(".login"));
  await page.evaluate(() => { window.__runtimes.set("allReady"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("the Ready row that replaces the panel is in view", await focusKey() === "row:codex" && await inView(".runtime-row"), await focusKey());
  await page.close();

  // Many runtimes' worth of height: the banner brings the affected row into view.
  page = await open("oneHealthyOneUnhealthy");
  await page.setViewportSize({ width: 1280, height: 260 });
  await page.locator("#attention").getByRole("link", { name: "Review runtimes" }).click();
  check("the banner scrolls to the affected row", await page.evaluate(() => {
    const row = document.activeElement.getBoundingClientRect(), view = document.querySelector(".settings-content").getBoundingClientRect();
    return document.activeElement.dataset.id === "codex" && row.top >= view.top && row.bottom <= view.bottom;
  }));
  await page.close();

  // An unchanged poll and folders reload replace nothing in any section.
  page = await open("twoUnhealthy");
  await page.getByRole("button", { name: "Settings" }).click();
  await dialog(page).getByText("No folders yet.").waitFor();
  await dialog(page).locator("#summary-codex:enabled").waitFor();
  await page.evaluate(() => {
    window.__changes = 0;
    new MutationObserver((all) => { window.__changes += all.length; }).observe(document.querySelector("dialog.settings"), { childList: true, subtree: true, attributes: true, characterData: true });
    window.dispatchEvent(new Event("focus"));
  });
  await settle(page);
  check("an unchanged recheck changes no node", await page.evaluate(() => window.__changes) === 0);
  await page.close();

  console.log("\nZero logged in, login panel");
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  check("asks to log in", await dialog(page).getByText("Log in to a runtime to continue.").count() > 0);
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  check("login is the next panel", await dialog(page).getByRole("heading", { name: "Sign in to Claude Code" }).count() === 1);
  check("Back and Cancel present", await dialog(page).getByRole("button", { name: "Back" }).count() === 1 && await dialog(page).getByRole("button", { name: "Cancel" }).count() === 1);
  await dialog(page).getByRole("button", { name: "Back" }).click();
  check("Back returns to the list, focusing Sign in", await page.evaluate(() => document.activeElement.textContent) === "Sign in");
  await page.close();

  console.log("\nClick outside");
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await page.mouse.click(5, 5);
  await settle(page);
  check("an outside click closes Settings", await dialog(page).count() === 0);
  check("and focus returns to the opener", (await focused(page)) === "settings-open");
  for (const [how, leave] of [["Escape", () => page.keyboard.press("Escape")], ["×", () => dialog(page).getByRole("button", { name: "Close" }).click()]]) {
    await page.getByRole("button", { name: "Settings" }).click();
    await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
    await page.mouse.click(5, 5);
    await settle(page);
    check("it is ignored while the sign-in panel shows", await dialog(page).getByRole("heading", { name: "Sign in to Claude Code" }).count() === 1);
    await page.evaluate(() => window.__runtimes.holdActions());
    const before = await page.evaluate(() => window.__runtimeCalls?.length ?? 0);
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await page.mouse.click(5, 5);
    await settle(page);
    const calls = () => page.evaluate((from) => window.__runtimeCalls.slice(from).map((c) => c.kind).join(), before);
    check("and while a sign-in runs, which goes on", await dialog(page).getByRole("heading", { name: "Sign in to Claude Code" }).count() === 1 && (await calls()) === "login", await calls());
    await leave();
    await settle(page);
    check(`${how} still closes it and cancels the sign-in`, await dialog(page).count() === 0 && (await calls()) === "login,cancelLogin", await calls());
    await page.evaluate(() => window.__runtimes.failActions());
    await settle(page);
  }
  await page.close();

  {
    // Two quick taps on one spot count as a double click, but the first did not
    // open Settings.
    const touch = await browser.newContext({ viewport: { width: 1280, height: 800 }, hasTouch: true });
    const tab = await touch.newPage();
    tab.on("pageerror", (e) => errors.push(String(e)));
    await tab.goto(`${base}/?runtimes=noneInstalled&hold`);
    await tab.locator("#board .matrix").waitFor();
    await tab.evaluate(() => {
      window.taps = [];
      addEventListener("click", (e) => window.taps.push(`${e.target.matches("dialog") ? "dialog" : "page"} ${e.detail}`), true);
    });
    await tab.touchscreen.tap(5, 5);
    await tab.evaluate(() => window.__runtimes.release());
    await dialog(tab).waitFor();
    await tab.touchscreen.tap(5, 5);
    await settle(tab);
    const taps = await tab.evaluate(() => window.taps.join());
    check("a quick second tap closes Settings that opened by itself", taps === "page 1,dialog 2" && await dialog(tab).count() === 0, taps);
    await touch.close();
  }

  console.log("\nOutdated and failures");
  page = await open("allOutdated");
  await dialog(page).waitFor();
  check("Update required shown, no login offered", await dialog(page).getByText("Update required").count() > 0 && await dialog(page).getByRole("button", { name: /^Sign in/ }).count() === 0);
  await page.close();
  page = await open("checkFailed");
  await dialog(page).waitFor();
  check("failure and timeout are not Signed out", await dialog(page).getByText("Sign-in check failed").count() === 1 && await dialog(page).getByText("Sign-in check timed out").count() === 1 && await dialog(page).getByText("Signed out").count() === 0);
  await page.close();

  console.log("\nOne healthy, one unhealthy");
  page = await open("oneHealthyOneUnhealthy");
  await page.locator("#attention:not([hidden])").waitFor();
  await settle(page);
  check("board stays visible, dialog not opened", await dialog(page).count() === 0);
  check("banner names Codex", (await page.locator("#attention").textContent()).includes("Codex needs attention."));
  await page.setViewportSize({ width: 700, height: 800 });
  await page.locator("#board").evaluate((b) => { b.scrollLeft = 30; });
  await page.locator("#attention").getByRole("link", { name: "Review runtimes" }).click();
  check("banner focuses the first affected row", await page.evaluate(() => document.activeElement.dataset.id) === "codex");
  await page.keyboard.press("Escape");
  await page.locator("dialog.settings").waitFor({ state: "detached" }); // goes as focus returns, after [open] has
  check("closing restores board scroll", await page.locator("#board").evaluate((b) => b.scrollLeft) === 30);
  await page.getByRole("button", { name: "Settings" }).focus();
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await settle(page);
  check("polling/recheck does not steal focus", (await focused(page)) === "settings-open");
  await page.getByRole("button", { name: "Settings" }).click();
  check("Settings button focuses the anchor", (await focused(page)) === "runtimes-anchor");
  await page.keyboard.press("Tab");
  const before = await page.evaluate(() => document.activeElement.dataset.focus);
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await settle(page);
  check("recheck keeps the focused control focused", await page.evaluate(() => document.activeElement.dataset.focus) === before);
  await page.close();

  console.log("\nReview feedback regressions");
  // 1. Poll keeps banner link focus; activating and closing returns to it.
  page = await context.newPage();
  await page.clock.install();
  await page.goto(`${base}/?runtimes=oneHealthyOneUnhealthy`);
  await page.locator("#attention:not([hidden])").waitFor();
  const link = page.locator("#attention").getByRole("link", { name: "Review runtimes" });
  await link.focus();
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  check("interval poll keeps the banner link focused", await page.evaluate(() => document.activeElement?.textContent) === "Review runtimes");
  await page.keyboard.press("Enter");
  await dialog(page).waitFor();
  await page.clock.fastForward(31000);
  await page.keyboard.press("Escape");
  check("closing returns focus to the Review runtimes link", await page.evaluate(() => document.activeElement?.textContent) === "Review runtimes");
  // Changing the affected runtimes updates the message, not the link node.
  await link.focus();
  await page.evaluate(() => window.__runtimes.set("twoUnhealthy"));
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  check("changed banner text keeps the link focused", await page.evaluate(() => document.activeElement?.textContent) === "Review runtimes"
    && (await page.locator("#attention").textContent()).includes("Codex and OpenCode"));
  await page.keyboard.press("Enter");
  await dialog(page).waitFor();
  await page.evaluate(() => window.__runtimes.set("oneHealthyOneUnhealthy"));
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  await page.keyboard.press("Escape");
  check("opener restored after banner text changed under the dialog", await page.evaluate(() => document.activeElement?.textContent) === "Review runtimes");
  await page.close();

  // Landing check superseded by a passive refresh still auto-opens.
  page = await browser.newPage();
  await page.goto(`${base}/?runtimes=noneInstalled&hold`);
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await page.evaluate(() => window.__runtimes.release());
  await settle(page);
  check("passive refresh during landing does not suppress auto-open", await dialog(page).count() === 1);
  await page.close();

  // 2. Dismissal during a pending check, and passive focus after a changed state.
  page = await open("allReady");
  await page.evaluate(() => { window.__runtimes.set("noneInstalled"); window.__runtimes.hold(); window.dispatchEvent(new Event("focus")); });
  await page.getByRole("button", { name: "Settings" }).click();
  await page.keyboard.press("Escape");
  await page.evaluate(() => window.__runtimes.release());
  await settle(page);
  check("pending check does not reopen a dismissed dialog", await dialog(page).count() === 0);
  await page.close();
  page = await open("noneInstalled");
  await dialog(page).waitFor();
  await page.keyboard.press("Escape");
  await page.evaluate(() => { window.__runtimes.set("zeroLoggedIn"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  await settle(page);
  check("tab return after a changed state stays passive", await dialog(page).count() === 0);
  await page.close();

  // 3. A row's Check again refreshes without a false error.
  page = await open("checkFailed");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Check again Claude Code" }).click();
  await settle(page);
  check("row Check again shows no false failure", await dialog(page).getByText("Couldn’t finish").count() === 0);
  await page.close();

  // 4. Login panel closes when a return snapshot reports Ready.
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => { window.__runtimes.set("allReady"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("login panel gives way to the Ready row", await dialog(page).getByText("Sign in to Claude Code").count() === 0 && await page.evaluate(() => document.activeElement?.dataset.id) === "claude");
  await page.close();

  // Round 3: banner removal, failed refresh during login, out-of-order failure.
  page = await context.newPage();
  await page.clock.install();
  await page.goto(`${base}/?runtimes=oneHealthyOneUnhealthy`);
  await page.locator("#attention:not([hidden])").waitFor();
  await page.locator("#attention").getByRole("link", { name: "Review runtimes" }).focus();
  await page.evaluate(() => window.__runtimes.set("allReady"));
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  check("resolving a focused banner moves focus to Settings", await page.locator("#attention").isHidden() && (await focused(page)) === "settings-open");
  await page.evaluate(() => window.__runtimes.set("oneHealthyOneUnhealthy"));
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  await page.locator("#attention").getByRole("link", { name: "Review runtimes" }).focus();
  await page.keyboard.press("Enter");
  await dialog(page).waitFor();
  await page.evaluate(() => window.__runtimes.set("allReady"));
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  await page.keyboard.press("Escape");
  check("hidden opener falls back to Settings on close", (await focused(page)) === "settings-open");
  await page.close();

  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => { window.__runtimes.set("nonexistent"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("failed refresh keeps the login panel identity", await dialog(page).getByRole("heading", { name: "Sign in to Claude Code" }).count() === 1);
  await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
  await settle(page);
  check("Open sign-in still calls the action after a failed refresh", JSON.stringify(await page.evaluate(() => window.__runtimeCalls)) === JSON.stringify([{ kind: "login", id: "claude" }]) && await dialog(page).getByRole("button", { name: "Back" }).count() === 1);
  await page.close();

  page = await browser.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(`${base}/?runtimes=allReady&hold`);
  await page.locator("#board .matrix").waitFor();
  await page.getByRole("button", { name: "Settings" }).click();
  await page.evaluate(() => window.__runtimes.pass());
  await dialog(page).getByRole("button", { name: "Check again" }).click();
  await settle(page);
  await page.keyboard.press("Escape");
  await page.evaluate(() => window.__runtimes.failHeld());
  await settle(page);
  await page.getByRole("button", { name: "Settings" }).click();
  check("older failure does not overwrite a newer Ready snapshot", await dialog(page).getByText("Couldn’t check your runtimes").count() === 0 && await dialog(page).getByText("Ready").count() === 3);
  await page.close();

  console.log("\nRound 4 regressions");
  page = await open("twoUnhealthy");
  await settle(page);
  await page.getByRole("button", { name: "Settings" }).click();
  await page.evaluate(() => window.__runtimes.holdActions());
  const update = dialog(page).getByRole("button", { name: "Update OpenCode", exact: true });
  const upgrading = dialog(page).getByRole("button", { name: "Upgrading OpenCode", exact: true });
  await update.focus();
  await page.keyboard.press("Enter");
  check("OpenCode shows Upgrading… while its update is pending", (await upgrading.allTextContents()).join() === "Upgrading…");
  check("focus stays on the busy OpenCode update button", await upgrading.and(page.locator(':focus[aria-disabled="true"][aria-busy="true"]')).count() === 1);
  const signInCodex = dialog(page).getByRole("button", { name: "Sign in Codex", exact: true });
  check("Codex keeps its Sign in label during the OpenCode update", (await signInCodex.allTextContents()).join() === "Sign in");
  await page.keyboard.press("Enter");
  check("pressing Enter again starts no second update", JSON.stringify(await page.evaluate(() => window.__runtimeCalls)) === JSON.stringify([{ kind: "update", id: "opencode" }]));
  await page.evaluate(() => window.__runtimes.failActions());
  await settle(page);
  check("failed OpenCode update restores the Update label", (await update.allTextContents()).join() === "Update");
  check("failed OpenCode update shows the failure notice", await dialog(page).getByRole("status").getByText("Couldn’t finish. Try again.", { exact: true }).count() === 1);

  await page.evaluate(() => window.__runtimes.holdActions());
  await update.click();
  await page.keyboard.press("Escape");
  await settle(page);
  await page.evaluate(() => { window.__runtimes.set("zeroLoggedIn"); window.__runtimes.releaseActions(); });
  await settle(page);
  check("dismissal during a pending action holds", await dialog(page).count() === 0);
  await page.close();

  page = await open("oneHealthyOneUnhealthy");
  await settle(page);
  check("banner shown", await page.locator("#attention").isVisible());
  await page.evaluate(() => { window.__runtimes.set("nonexistent"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("failed refresh keeps the unresolved banner", await page.locator("#attention").isVisible());
  await page.getByRole("button", { name: "Settings" }).click();
  check("failure is surfaced in Settings", await dialog(page).getByText("Couldn’t check your runtimes").count() === 1);
  await page.evaluate(() => { window.__runtimes.set("allReady"); window.dispatchEvent(new Event("focus")); });
  await settle(page);
  check("a later Ready snapshot clears the banner", await page.locator("#attention").isHidden() && await dialog(page).getByText("Couldn’t check your runtimes").count() === 0);
  await page.close();

  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => window.__runtimes.set("allReady"));
  await dialog(page).getByRole("button", { name: "Cancel" }).click();
  await settle(page);
  check("Cancel rechecks and renders refreshed rows", await dialog(page).getByText("Ready").count() === 3);
  await page.close();

  console.log("\nRound 5 regressions");
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => window.__runtimes.holdActions());
  await dialog(page).getByRole("button", { name: "Cancel" }).click();
  await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
  await page.evaluate(() => window.__runtimes.releaseActions());
  await settle(page);
  check("older cancellation leaves the newer login panel alone", await dialog(page).getByRole("heading", { name: "Sign in to Codex" }).count() === 1);
  check("older cancellation leaves focus on the newer panel", (await page.evaluate(() => document.activeElement?.id)) === "login-title");
  await page.close();

  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => window.__runtimes.holdActions());
  await dialog(page).getByRole("button", { name: "Cancel" }).click();
  await page.keyboard.press("Escape");
  await settle(page);
  await page.evaluate(() => { window.__runtimes.set("allReady"); window.__runtimes.releaseActions(); });
  await settle(page);
  check("cancellation completing after close still rechecks", await page.locator("#attention").isHidden());
  check("dismissal holds after delayed cancellation", await dialog(page).count() === 0);
  await page.close();

  console.log("\nMissing optional and ready");
  page = await open("missingOptional");
  await settle(page);
  check("no banner, no dialog", await dialog(page).count() === 0 && await page.locator("#attention").isHidden());
  await page.getByRole("button", { name: "Settings" }).click();
  check("Ready shown and missing rows keep their place", await dialog(page).locator(".runtime-row").count() === 3 && await dialog(page).getByText("Ready").count() === 1);
  await page.close();
  page = await open("allReady");
  await settle(page);
  check("all ready: no banner", await page.locator("#attention").isHidden());
  await page.close();

  console.log("\nRoutine poll during a provider return");
  page = await context.newPage();
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.addInitScript(() => {
    const real = window.setInterval.bind(window);
    window.__ticks = [];
    window.setInterval = (fn, ms, ...rest) => { window.__ticks.push(fn); return real(fn, ms, ...rest); };
  });
  await page.goto(`${base}/?runtimes=allReady`);
  await page.locator("#board .matrix").waitFor();
  await settle(page);
  await page.evaluate(() => { window.__runtimeLoads.length = 0; window.__runtimes.hold(); window.dispatchEvent(new Event("focus")); });
  await page.evaluate(() => window.__ticks.forEach((fn) => fn()));
  const loadsDuring = await page.evaluate(() => window.__runtimeLoads.map((l) => l.refresh));
  check("a routine poll does not supersede a provider return in flight", JSON.stringify(loadsDuring) === "[true]");
  await page.evaluate(() => window.__runtimes.release());
  await settle(page);
  await page.evaluate(() => { window.__runtimeLoads.length = 0; window.__ticks.forEach((fn) => fn()); });
  check("routine polls resume once the return ends", await page.evaluate(() => window.__runtimeLoads.length) === 1);
  check("provider return leaves the dialog closed", await dialog(page).count() === 0);
  await page.close();

  console.log("\nModel catalog timeout");
  page = await open("modelTimeout");
  await settle(page);
  check("no banner for a model timeout", await page.locator("#attention").isHidden());
  await page.getByRole("button", { name: "Settings" }).click();
  await dialog(page).getByRole("button", { name: "Retry Claude Code" }).click();
  await settle(page);
  check("Retry calls the typed action", JSON.stringify(await page.evaluate(() => window.__runtimeCalls)) === JSON.stringify([{ kind: "retryModels", id: "claude" }]));
  await page.close();

  console.log("\nModel pills");
  for (const [fixture, total] of [["models9", 9], ["models10", 10], ["models12", 12]]) {
    page = await open(fixture);
    await page.getByRole("button", { name: "Settings" }).click();
    const row = dialog(page).locator('.runtime-row[data-id="claude"]');
    const pills = row.locator("li.pill");
    const more = row.getByRole("button", { name: /^\+\d+ more$/ });
    if (total === 9) {
      check("9 models: 9 pills, no disclosure", await pills.count() === 9 && await more.count() === 0);
    } else {
      check(`${total} models: 9 pills plus the rest`, await pills.count() === 9 && await more.count() === 1 && (await more.textContent()) === `+${total - 9} more`);
      await more.focus();
      await page.keyboard.press("Enter");
      check(`${total} models: all visible after keyboard activation`, await row.locator("li.pill").count() === total && await more.count() === 0);
      check("focus lands on first revealed model without a ring", await page.evaluate(() =>
        document.activeElement.textContent === "model-10" && getComputedStyle(document.activeElement).outlineStyle === "none"));
    }
    await page.close();
  }
  // Round 6: an unchanged poll keeps nodes so native activation completes.
  page = await context.newPage();
  await page.clock.install();
  await page.goto(`${base}/?runtimes=models10`);
  await page.getByRole("button", { name: "Settings" }).click();
  const polled = dialog(page).locator('.runtime-row [data-focus]', { hasText: "+1 more" }).first();
  await polled.focus();
  await page.evaluate(() => { document.activeElement.__same = true; });
  await page.keyboard.down("Space");
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  check("unchanged poll keeps the focused control node", await page.evaluate(() => document.activeElement?.__same === true));
  await page.keyboard.up("Space");
  await page.waitForTimeout(100);
  check("keyboard activation completes across a poll", await dialog(page).locator("li.pill").count() === 10);
  await page.close();

  // Round 7: a poll that changes a different row keeps this row's control.
  for (const mode of ["keyboard", "pointer"]) {
    page = await context.newPage();
    await page.clock.install();
    await page.goto(`${base}/?runtimes=models10`);
    await page.getByRole("button", { name: "Settings" }).click();
    const target = dialog(page).locator('.runtime-row[data-id="claude"]').getByRole("button", { name: /^\+\d+ more$/ });
    await page.evaluate(() => { window.__runtimes.set("models10CodexSignedOut"); });
    if (mode === "keyboard") { await target.focus(); await page.evaluate(() => { document.activeElement.__same = true; }); await page.keyboard.down("Space"); }
    else { await page.evaluate(() => { document.querySelector('[data-focus="more:claude"]').__same = true; }); const box = await target.boundingBox(); await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2); await page.mouse.down(); }
    await page.clock.fastForward(31000);
    await page.waitForTimeout(100);
    check(`${mode}: other-row poll shows Codex signed out`, /Signed out/.test(await dialog(page).locator('.runtime-row[data-id="codex"]').textContent()));
    check(`${mode}: other-row poll keeps the held control node`, await page.evaluate(() => document.querySelector('[data-focus="more:claude"]')?.__same === true));
    if (mode === "keyboard") await page.keyboard.up("Space"); else await page.mouse.up();
    await page.waitForTimeout(100);
    check(`${mode}: activation completes and shows all 10`, await dialog(page).locator('.runtime-row[data-id="claude"] li.pill').count() === 10);
    await page.close();
  }

  // Round 8: a poll that changes metadata in the focused row keeps its control.
  for (const mode of ["keyboard", "pointer"]) {
    page = await context.newPage();
    await page.clock.install();
    await page.goto(`${base}/?runtimes=models10`);
    await page.getByRole("button", { name: "Settings" }).click();
    const claude = dialog(page).locator('.runtime-row[data-id="claude"]');
    const before = await claude.locator(".runtime-version").textContent();
    const target = claude.getByRole("button", { name: /^\+\d+ more$/ });
    await page.evaluate(() => { window.__runtimes.set("models10NewerClaude"); });
    if (mode === "keyboard") { await target.focus(); await page.evaluate(() => { document.activeElement.__same = true; }); await page.keyboard.down("Space"); }
    else { await page.evaluate(() => { document.querySelector('[data-focus="more:claude"]').__same = true; }); const box = await target.boundingBox(); await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2); await page.mouse.down(); }
    await page.clock.fastForward(31000);
    await page.waitForTimeout(100);
    check(`${mode}: version updates in the focused row`, (await claude.locator(".runtime-version").textContent()) !== before);
    check(`${mode}: version update keeps the held control node`, await page.evaluate(() => document.querySelector('[data-focus="more:claude"]')?.__same === true));
    if (mode === "keyboard") await page.keyboard.up("Space"); else await page.mouse.up();
    await page.waitForTimeout(100);
    check(`${mode}: activation completes after version update and shows all 10`, await claude.locator("li.pill").count() === 10);
    await page.close();
  }

  // Round 9: a status change while the login panel is open closes the obsolete panel.
  page = await context.newPage();
  await page.clock.install();
  await page.goto(`${base}/?runtimes=zeroLoggedIn`);
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => { window.__runtimes.set("allOutdated"); });
  await page.clock.fastForward(31000);
  await page.waitForTimeout(100);
  check("outdated while login open: panel closes", await dialog(page).getByRole("button", { name: "Open sign-in" }).count() === 0);
  check("outdated while login open: shows Update required and its action", /Update required/.test(await dialog(page).locator('.runtime-row[data-id="claude"]').textContent()) && await dialog(page).getByRole("button", { name: "Update Claude Code" }).count() === 1);
  check("outdated while login open: no login dispatched", (await page.evaluate(() => window.__runtimeCalls)).every((c) => c.kind !== "login"));
  await page.close();

  // Round 9: a catalog refresh (10 -> 12) keeps the held control and reveals the current catalog.
  for (const mode of ["keyboard", "pointer"]) {
    page = await context.newPage();
    await page.clock.install();
    await page.goto(`${base}/?runtimes=models10`);
    await page.getByRole("button", { name: "Settings" }).click();
    const claude = dialog(page).locator('.runtime-row[data-id="claude"]');
    const target = claude.getByRole("button", { name: /^\+\d+ more$/ });
    await page.evaluate(() => { window.__runtimes.set("models12"); });
    if (mode === "keyboard") { await target.focus(); await page.evaluate(() => { document.activeElement.__same = true; }); await page.keyboard.down("Space"); }
    else { await page.evaluate(() => { document.querySelector('[data-focus="more:claude"]').__same = true; }); const box = await target.boundingBox(); await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2); await page.mouse.down(); }
    await page.clock.fastForward(31000);
    await page.waitForTimeout(100);
    check(`${mode}: title reads the new count`, await page.evaluate(() => document.querySelector('[data-focus="more:claude"]')?.title) === "Show 3 more models");
    check(`${mode}: catalog update keeps the held control node`, await page.evaluate(() => document.querySelector('[data-focus="more:claude"]')?.__same === true));
    if (mode === "keyboard") await page.keyboard.up("Space"); else await page.mouse.up();
    await page.waitForTimeout(100);
    check(`${mode}: activation shows all 12`, await claude.locator("li.pill").count() === 12);
    check(`${mode}: focus moves to the first newly revealed pill`, await page.evaluate(() => document.activeElement?.dataset.focus) === "pill:claude:9");
    await page.close();
  }

  // Opener is the control that was activated, even if activation leaves focus elsewhere.
  for (const [label, locator] of [["banner link", (pg) => pg.locator("#attention").getByRole("link", { name: "Review runtimes" })], ["Settings button", (pg) => pg.getByRole("button", { name: "Settings" })]]) {
    page = await open("oneHealthyOneUnhealthy");
    await page.waitForTimeout(100);
    await page.evaluate(() => document.getElementById("board").focus());
    await locator(page).evaluate((node) => node.click());
    await dialog(page).waitFor();
    await page.keyboard.press("Escape");
    await page.waitForTimeout(100);
    check(`${label}: focus returns to the activated control, not the board`, await page.evaluate(() => document.activeElement?.id !== "board" && document.activeElement !== document.body));
    await page.close();
  }

  // A delayed login rejection belongs to the panel that launched it.
  page = await open("zeroLoggedIn");
  await dialog(page).waitFor();
  await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
  await page.evaluate(() => window.__runtimes.holdActions());
  await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
  await dialog(page).getByRole("button", { name: "Back" }).click();
  await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
  await page.evaluate(() => window.__runtimes.failActions());
  await page.waitForTimeout(150);
  check("stale rejection leaves the Codex panel's notice alone", !(await dialog(page).textContent()).includes("Couldn’t finish"));
  check("Codex panel still open", await dialog(page).getByRole("heading", { name: "Sign in to Codex" }).count() === 1);
  await page.close();

  page = await open("multiProvider");
  await page.getByRole("button", { name: "Settings" }).click();
  const multi = dialog(page).locator('.runtime-row[data-id="opencode"]');
  check("multi-provider 6+5: nine pills and +2 more", await multi.locator("li.pill").count() === 9 && await multi.getByRole("button", { name: /^\+\d+ more$/ }).count() === 1);
  await multi.getByRole("button", { name: /^\+\d+ more$/ }).click();
  check("reveals all 11, grouping preserved", await multi.locator("li.pill").count() === 11 && (await multi.locator("p.provider").allTextContents()).join() === "OpenRouter,Anthropic");
  await page.close();

  check("no page errors", errors.length === 0, errors.join("; "));
} catch (error) {
  failures.push("harness error");
  console.log(`\nERROR ${error.stack ?? error}`);
} finally {
  await browser?.close().catch(() => {});
  child.kill("SIGINT");
  rmSync(data, { recursive: true, force: true });
}
console.log(`\n${passed} checks passed, ${failures.length} failed`);
if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exit(1); }

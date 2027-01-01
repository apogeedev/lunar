// Drive the packaged page with the Mac platform module and a stand-in update
// endpoint. No installer or AppKit quit is available in this fixture.
import assert from "node:assert/strict";
import { mkdirSync, mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";
import { FIXTURES } from "../../cmd/lunar/web/fixtures.js";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

const platform = readFileSync(new URL("../../cmd/lunar/desktop/platform.js", import.meta.url), "utf8");
const executablePath = findChrome();
const data = mkdtempSync(join(tmpdir(), "lunar-desktop-update-"));
const { check, finish } = reporter();
const manual = "lunar-install '/fixtures/Team Apps/Lunar.app'";
const ready = (token, previous, version = "2.2.10") => ({ state: "ready", version, token, manual, previous });
const dismissalKey = "lunar.desktop-update.dismissed-at";
const shots = process.env.SMOKE_SHOTS;
const focusBurst = (page) => page.evaluate(() => {
  for (let i = 0; i < 8; i++) window.dispatchEvent(new Event("focus"));
});

let lunar, browser;
try {
  lunar = await startLunar(data, { PATH: "/usr/bin:/bin", HOME: data, TMPDIR: tmpdir() });
  browser = await chromium.launch({ executablePath, headless: true });
  const url = `${lunar.url}/`;
  const page = await browser.newPage({ viewport: { width: 720, height: 600 } });
  page.setDefaultTimeout(5000);
  await page.route("**/api/runtimes", (route) => route.fulfill({ json: FIXTURES.allReady() }));
  const indicator = page.locator("#desktop-update");
  const popup = page.locator("#desktop-update-notice");
  const heading = popup.locator(".desktop-update-heading");
  const message = popup.locator("#desktop-update-message");
  const update = popup.getByRole("button", { name: "Update", exact: true });
  const dismiss = popup.getByRole("button", { name: "Dismiss update notice" });
  const announcement = page.locator("#desktop-update-status");
  const search = page.locator("#card-search-input");
  const build = page.locator("#build-version");
  const bug = page.locator("#report-bug");
  const dialog = page.locator("#desktop-update-dialog");
  const install = dialog.getByRole("button", { name: "Install and restart" });
  const later = dialog.getByRole("button", { name: "Later" });
  const notice = dialog.getByRole("alert");
  const errors = [];
  page.on("pageerror", (error) => errors.push(error.message));
  const requests = [];
  page.on("request", (request) => {
    if (new URL(request.url()).pathname === "/api/desktop/update") requests.push(request);
  });
  const count = (method) => requests.filter((request) => request.method() === method).length;
  const quiet = async () => await indicator.isHidden() && await popup.isHidden() && await dialog.isHidden();

  await page.goto(url);
  await page.waitForFunction(() => document.querySelector("#build-version").title);
  await focusBurst(page);
  await delay(250);
  check("browser keeps the build and Report bug with no update controls or request",
    await quiet() && await bug.isVisible() && requests.length === 0);
  await assert.rejects(page.evaluate(async () => {
    const { installDesktopUpdate } = await import("/adapter.js");
    await installDesktopUpdate(null, "browser");
  }), /unavailable/);
  check("the browser adapter refuses even a direct call", requests.length === 0);

  await page.addInitScript(() => { window.webkit = { messageHandlers: { external: { postMessage() {} } } }; });
  let profile = "p-default";
  let generation = 1;
  await page.route(url, async (route) => {
    const response = await route.fetch();
    const body = (await response.text()).replace("<head>", `<head>
      <meta name="lunar-profile" content="${profile}">
      <meta name="lunar-generation" content="${generation}">
      <meta name="lunar-binding" content="fixture-binding">`);
    await route.fulfill({ response, body });
  });
  await page.route("**/platform.js", (route) => route.fulfill({ contentType: "text/javascript", body: platform }));
  await page.route("**/api/desktop/state/open", (route) => route.fulfill({ json: { page: 1, records: [] } }));
  await page.route("**/api/desktop/profiles", (route) => route.fulfill({ json: { active: profile, profiles: [] } }));
  await page.route("**/api/desktop/notifications", (route) => route.fulfill({ json: { permission: "unsupported" } }));

  let status = { state: "idle" };
  let holdCheck;
  let reply;
  await page.route("**/api/desktop/update", async (route) => {
    const request = route.request();
    if (request.method() === "GET") {
      await holdCheck;
      if (!status) return route.fulfill({ status: 404 });
      return route.fulfill({ json: status });
    }
    const { token } = request.postDataJSON();
    await page.evaluate((token) => lunarHost.consumeUpdateClick(token), token);
    const { http, json } = await reply;
    await route.fulfill({ status: http, json });
  });

  async function refresh(next) {
    status = next;
    const response = page.waitForResponse((res) => res.url().endsWith("/api/desktop/update"));
    await focusBurst(page);
    await (await response).finished();
  }

  async function loadPage() {
    const startup = page.waitForResponse((res) => res.url().endsWith("/api/desktop/update"));
    await page.goto(url);
    await (await startup).finished();
  }

  await loadPage();
  check("idle Mac startup keeps the sidebar quiet", await quiet());
  await refresh(null);
  check("unsupported endpoint stays quiet", await quiet());
  await refresh({ state: "unknown" });
  check("unknown state stays quiet", await quiet());
  await refresh({ state: "pending" });
  check("pending status offers no action", await quiet());

  await search.focus();
  await announcement.evaluate((node) => {
    node.dataset.announcements = "0";
    new MutationObserver(() => {
      if (node.textContent) node.dataset.announcements = String(Number(node.dataset.announcements) + 1);
    }).observe(node, { childList: true });
  });
  const checksBeforeReady = count("GET");
  const probe = Promise.withResolvers();
  holdCheck = probe.promise;
  status = ready("first");
  await focusBurst(page);
  await until(() => count("GET") > checksBeforeReady);
  await focusBurst(page);
  await delay(250);
  holdCheck = null;
  probe.resolve();
  await indicator.waitFor({ state: "visible" });
  check("focus bursts coalesce during debounce and an in-flight read", count("GET") === checksBeforeReady + 1);
  check("ready status shows both controls and announces the version without shifting focus or opening a modal",
    await dialog.isHidden() && await popup.isVisible()
    && await heading.textContent() === "Update ready" && await message.textContent() === "v2.2.10"
    && await announcement.getAttribute("role") === "status"
    && await announcement.textContent() === "v2.2.10 is ready to update"
    && await search.evaluate((node) => node === document.activeElement));
  await refresh(ready("first"));
  check("another focus check does not repeat the announcement", await announcement.getAttribute("data-announcements") === "1");
  const sidebar = page.locator("nav");
  const pinned = () => sidebar.evaluate((nav) => {
    const popup = nav.querySelector("#desktop-update-notice").getBoundingClientRect();
    const footer = nav.querySelector("footer.build").getBoundingClientRect();
    return footer.bottom === nav.getBoundingClientRect().bottom && popup.bottom + 8 === footer.top;
  });
  check("the notice and footer sit at the bottom without any agents", await pinned());
  const checkNoticeLayout = async (width, version, truncated = false) => {
    const narrow = width <= 640;
    const layout = await popup.evaluate((node, margin) => {
      const box = node.getBoundingClientRect();
      const nav = node.parentElement;
      const sidebar = nav.getBoundingClientRect();
      const textLayout = (selector) => {
        const line = node.querySelector(selector);
        const frame = line.getBoundingClientRect();
        const range = document.createRange();
        range.selectNodeContents(line);
        const text = range.getBoundingClientRect();
        const { overflowX, textOverflow } = getComputedStyle(line);
        const singleLine = line.scrollHeight <= line.clientHeight
          && frame.top >= box.top && frame.bottom <= box.bottom;
        return {
          fits: singleLine && range.getClientRects().length === 1 && text.width > 0
            && text.left >= frame.left && text.right <= frame.right && line.scrollWidth <= line.clientWidth,
          ellipsis: singleLine && line.scrollWidth > line.clientWidth
            && overflowX === "hidden" && textOverflow === "ellipsis",
        };
      };
      const mark = node.querySelector(".desktop-update-mark").getBoundingClientRect();
      const [dismiss, action] = node.querySelectorAll("button");
      const actionBox = action.getBoundingClientRect();
      const style = getComputedStyle(node);
      const inset = parseFloat(style.paddingLeft) + parseFloat(style.borderLeftWidth);
      return {
        heading: textLayout(".desktop-update-heading"),
        version: textLayout("#desktop-update-message"),
        markWidth: mark.width,
        fillsSidebar: box.left === sidebar.left + margin && box.right === sidebar.left + nav.clientWidth - margin
          && box.top >= 0 && box.bottom <= document.documentElement.clientHeight
          && document.documentElement.scrollWidth === document.documentElement.clientWidth,
        fullAction: actionBox.left === box.left + inset && actionBox.right === box.right - inset
          && actionBox.height === 26,
        buttonsHit: [dismiss, action].every((button) => {
          const rect = button.getBoundingClientRect();
          const y = (rect.top + rect.bottom) / 2;
          return [rect.left + 1, rect.right - 1].every((x) => button.contains(document.elementFromPoint(x, y)));
        }),
      };
    }, narrow ? 6 : 8);
    const label = `at ${width}px with ${truncated ? "a long version" : `v${version}`}`;
    check(`${label}, the title fits on one line and the version ${truncated ? "ends in an ellipsis" : "fits on one line"}`,
      layout.heading.fits && (truncated ? layout.version.ellipsis : layout.version.fits));
    check(`${label}, the notice fills the sidebar between its margins without horizontal scrolling`, layout.fillsSidebar);
    check(`${label}, the mark is ${narrow ? "hidden" : "30px wide"} and both buttons are reachable`,
      layout.markWidth === (narrow ? 0 : 30) && layout.fullAction && layout.buttonsHit);
  };
  if (shots) mkdirSync(shots, { recursive: true });
  const background = (button) => button.evaluate((node) => getComputedStyle(node).backgroundColor);
  const hasFocusRing = (button, color) => button.evaluate((node, expectedColor) => {
    const { outlineColor, outlineOffset, outlineStyle, outlineWidth } = getComputedStyle(node);
    const card = node.closest(".desktop-update-notice").getBoundingClientRect();
    const rect = node.getBoundingClientRect();
    return node.matches(":focus-visible") && outlineStyle === "solid" && outlineColor === expectedColor
      && outlineOffset === "1px" && outlineWidth === "2px"
      && rect.left - 3 >= card.left && rect.right + 3 <= card.right
      && rect.top - 3 >= card.top && rect.bottom + 3 <= card.bottom;
  }, color);
  for (const width of [720, 620]) {
    await page.setViewportSize({ width, height: 600 });
    await checkNoticeLayout(width, "2.2.10");
    if (shots) await page.screenshot({ path: join(shots, `desktop-update-${width}.png`) });
    const work = await background(update);
    await update.hover();
    const updateHover = await background(update);
    await dismiss.hover();
    check(`at ${width}px, Update and dismiss use their hover fills`,
      updateHover === "rgb(70, 102, 80)" && await background(dismiss) === "rgb(227, 221, 206)");
    await page.mouse.move(width - 1, 0);
    await update.focus();
    await page.keyboard.press("Shift+Tab");
    const dismissRing = await hasFocusRing(dismiss, work);
    await page.keyboard.press("Tab");
    check(`at ${width}px, both keyboard focus rings fit inside the notice`, dismissRing && await hasFocusRing(update, work));
    await search.focus();
  }
  const longVersion = "10.20.30-prerelease.12345678901234567890";
  for (const version of ["10.20.30", longVersion]) {
    await refresh(ready("first", undefined, version));
    await until(async () => (await message.textContent()) === `v${version}`);
    for (const width of [720, 620]) {
      await page.setViewportSize({ width, height: 600 });
      await checkNoticeLayout(width, version, version === longVersion);
    }
  }
  await refresh(ready("first"));
  await until(async () => (await message.textContent()) === "v2.2.10");
  const runs = Array.from({ length: 30 }, (_, i) => ({
    id: `run-${i}`, cardId: "fixture-card", runtime: "codex", state: "live", activity: "idle",
  }));
  await page.route("**/api/runs", (route) => route.fulfill({ json: { runs } }));
  await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
  const rail = page.locator(".live-agents");
  await rail.waitFor();
  const noticeFits = await popup.evaluate((node) => {
    const box = node.getBoundingClientRect();
    const sidebar = node.parentElement.getBoundingClientRect();
    const rail = node.parentElement.querySelector(".live-agents");
    rail.scrollTop = rail.scrollHeight;
    return box.left >= sidebar.left && box.right <= sidebar.right
      && node.scrollWidth <= node.clientWidth && node.scrollHeight <= node.clientHeight
      && rail.getBoundingClientRect().bottom <= box.top && rail.scrollTop > 0;
  });
  check("at 620px the notice fits above the footer and below the scrolling agents", noticeFits && await pinned());
  const fits = await page.locator("footer.build").evaluate((footer) => {
    const [version, update, report] = [...footer.children];
    const rects = [footer, version, update, report].map((node) => node.getBoundingClientRect());
    const [frame, build, icon, bug] = rects;
    return build.width > 0 && version.scrollHeight <= version.clientHeight && version.scrollWidth <= version.clientWidth
      && build.right <= icon.left && icon.right <= bug.left && bug.right <= frame.right;
  });
  check("build text and both buttons fit the narrow sidebar", fits && await build.getAttribute("title") === await build.textContent());
  await page.setViewportSize({ width: 720, height: 600 });

  await search.fill("update fixture draft");
  await update.focus();
  await page.keyboard.press("Enter");
  await dialog.waitFor();
  check("Update opens the existing dialog with Later focused and sends no install request",
    await dialog.evaluate((node) => node.contains(document.activeElement) && document.activeElement.textContent === "Later")
    && (await dialog.textContent()).includes("Update to Lunar 2.2.10")
    && (await dialog.textContent()).includes("Your agents will keep running.") && count("POST") === 0);
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "detached" });
  check("Later restores focus and leaves the offer and current input in place",
    await indicator.evaluate((node) => node === document.activeElement)
    && await popup.isVisible() && await indicator.isVisible() && count("POST") === 0 && await search.inputValue() === "update fixture draft");

  await indicator.click();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "hidden" });
  check("Escape returns focus to the indicator with the notice still visible",
    await indicator.evaluate((node) => node === document.activeElement) && await popup.isVisible());

  await indicator.click();
  await install.evaluate((node) => node.click());
  await until(async () => (await notice.textContent()).includes("again"));
  check("an untrusted click sends no request", count("POST") === 0);

  const preflight = Promise.withResolvers();
  reply = preflight.promise;
  await later.focus();
  await page.keyboard.press("Tab");
  assert.equal(await install.evaluate((node) => node === document.activeElement), true);
  await page.keyboard.press("Space");
  await until(() => count("POST") === 1);
  const duringPost = count("GET");
  await page.keyboard.press("Space");
  await page.keyboard.press("Escape");
  await later.evaluate((node) => node.click());
  await focusBurst(page);
  await delay(250);
  check("pending blocks duplicate requests, dismissal and focus probes",
    await install.getAttribute("aria-disabled") === "true" && await dialog.isVisible()
    && count("POST") === 1 && count("GET") === duringPost);

  status = ready("second", "permission");
  preflight.resolve({ http: 503, json: { error: "permission", message: "fixture raw helper output" } });
  await until(async () => (await notice.textContent()).includes("permission"));
  check("preflight failure offers the exact destination command as text and keeps keyboard focus",
    await dialog.locator("code").textContent() === manual && await dialog.locator("code").isVisible()
    && /quit Lunar.*Terminal/.test(await dialog.locator("code").locator("..").textContent())
    && !(await dialog.textContent()).includes("fixture raw helper output")
    && await install.evaluate((node) => node === document.activeElement)
    && await popup.evaluate((node) => !node.hidden));

  reply = { http: 202, json: { state: "pending" } };
  const accepted = page.waitForResponse((res) => res.url().endsWith("/api/desktop/update") && res.status() === 202);
  await page.keyboard.press("Enter");
  await accepted;
  check("accepting the POST leaves install pending until native quit resolves", await install.getAttribute("aria-disabled") === "true");
  status = ready("third");
  await page.evaluate(async () => {
    await lunarHost.updateReceived("second");
    await lunarHost.saveUpdate("second");
    lunarHost.cancelUpdate("second");
  });
  await until(async () => (await notice.textContent()).includes("stayed open"));
  check("cancelled quit recovers the active view and enables a fresh retry",
    await search.inputValue() === "update fixture draft" && await install.getAttribute("aria-disabled") === "false");

  status = { state: "idle" };
  reply = { http: 409, json: { error: "stale_update" } };
  await page.keyboard.press("Enter");
  await until(async () => (await notice.textContent()).includes("no longer available"));
  check("stale offer hides the action and manual instructions",
    await indicator.isHidden() && await popup.isHidden() && await install.isHidden() && await dialog.locator("code").isHidden());
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "hidden" });
  check("closing a stale offer restores focus to Report bug", await bug.evaluate((node) => node === document.activeElement));
  const posts = requests.filter((request) => request.method() === "POST");
  check("each attempt sends exactly one compact token-only POST with the binding and session",
    JSON.stringify(posts.map((request) => request.postData())) === JSON.stringify(["first", "second", "third"].map((token) => JSON.stringify({ token })))
    && requests.every((request) => request.headers()["x-lunar-binding"] === "fixture-binding" && request.headers()["x-lunar-session"]));

  check("Later, Escape and install failures never record a dismissal",
    await page.evaluate((key) => localStorage.getItem(key), dismissalKey) === null);
  await refresh(ready("fourth", undefined, "2.2.11"));
  await popup.waitFor();
  check("a new version gets its own announcement", await announcement.textContent() === "v2.2.11 is ready to update");
  // WebKit can activate a clicked button without focusing it.
  await search.focus();
  await dismiss.evaluate((node) => node.click());
  check("dismissing hides the notice and focuses the still-visible update icon",
    await popup.isHidden() && await indicator.isVisible() && await indicator.evaluate((node) => node === document.activeElement));
  await refresh(ready("fourth", undefined, "2.2.11"));
  check("dismissal survives a focus check", await popup.isHidden() && await indicator.isVisible());
  await loadPage();
  await indicator.waitFor();
  check("dismissal survives a reload", await popup.isHidden());
  profile = "p-other";
  generation++;
  await loadPage();
  await indicator.waitFor();
  check("dismissal carries across profiles", await popup.isHidden()
    && await page.locator('meta[name="lunar-profile"]').getAttribute("content") === "p-other");
  await refresh(ready("fifth", undefined, "2.2.12"));
  check("a newer ready version stays quiet during dismissal", await popup.isHidden() && await indicator.isVisible());
  await page.evaluate((key) => localStorage.setItem(key, String(Date.now() - 72 * 60 * 60 * 1000)), dismissalKey);
  await refresh(ready("fifth", undefined, "2.2.12"));
  await popup.waitFor();
  check("the next focus check after expiry shows the latest version",
    await message.textContent() === "v2.2.12");
  await update.focus();
  assert.equal(await update.evaluate((node) => node === document.activeElement), true);
  await refresh(null);
  await indicator.waitFor({ state: "hidden" });
  check("a failed check clears both controls and moves focus from the notice to Report bug",
    await quiet() && await bug.evaluate((node) => node === document.activeElement));
  check("no page errors", errors.length === 0, errors.join("\n"));
} finally {
  await browser?.close();
  await lunar?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

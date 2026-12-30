// Drive the packaged page with the Mac platform module and a stand-in update
// endpoint. No installer or AppKit quit is available in this fixture.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until } from "./harness.mjs";

const platform = readFileSync(new URL("../../cmd/lunar/desktop/platform.js", import.meta.url), "utf8");
const executablePath = findChrome();
const data = mkdtempSync(join(tmpdir(), "lunar-desktop-update-"));
const { check, finish } = reporter();
const manual = "lunar-install '/fixtures/Team Apps/Lunar.app'";
const ready = (token, previous) => ({ state: "ready", version: "2.2.10", token, manual, previous });
const focusBurst = (page) => page.evaluate(() => {
  for (let i = 0; i < 8; i++) window.dispatchEvent(new Event("focus"));
});

let lunar, browser;
try {
  lunar = await startLunar(data, { PATH: "/usr/bin:/bin", HOME: data, TMPDIR: tmpdir() });
  browser = await chromium.launch({ executablePath, headless: true });
  const url = `${lunar.url}/?runtimes=allReady`;
  const page = await browser.newPage({ viewport: { width: 720, height: 600 } });
  page.setDefaultTimeout(5000);
  const indicator = page.locator("#desktop-update");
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

  await page.goto(url);
  await page.waitForFunction(() => document.querySelector("#build-version").title);
  await focusBurst(page);
  await delay(250);
  check("browser keeps the build and Report bug with no update control or request",
    await indicator.isHidden() && await bug.isVisible() && requests.length === 0);
  await assert.rejects(page.evaluate(async () => {
    const { installDesktopUpdate } = await import("/adapter.js");
    await installDesktopUpdate(null, "browser");
  }), /unavailable/);
  check("the browser adapter refuses even a direct call", requests.length === 0);

  await page.addInitScript(() => { window.webkit = { messageHandlers: { external: { postMessage() {} } } }; });
  await page.route(url, async (route) => {
    const response = await route.fetch();
    const body = (await response.text()).replace("<head>", `<head>
      <meta name="lunar-profile" content="p-default">
      <meta name="lunar-generation" content="1">
      <meta name="lunar-binding" content="fixture-binding">`);
    await route.fulfill({ response, body });
  });
  await page.route("**/platform.js", (route) => route.fulfill({ contentType: "text/javascript", body: platform }));
  await page.route("**/api/desktop/state/open", (route) => route.fulfill({ json: { page: 1, records: [] } }));
  await page.route("**/api/desktop/profiles", (route) => route.fulfill({ json: { active: "p-default", profiles: [] } }));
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
    await response;
  }

  const startup = page.waitForResponse((res) => res.url().endsWith("/api/desktop/update"));
  await page.goto(url);
  await startup;
  check("idle Mac startup keeps the footer quiet", await indicator.isHidden() && await dialog.isHidden());
  await refresh(null);
  check("unsupported endpoint stays quiet", await indicator.isHidden() && await dialog.isHidden());
  await refresh({ state: "unknown" });
  check("unknown state stays quiet", await indicator.isHidden() && await dialog.isHidden());
  await refresh({ state: "pending" });
  check("pending status offers no action", await indicator.isHidden() && await dialog.isHidden());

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
  check("ready status shows an indicator and opens no modal", await dialog.isHidden());
  await page.setViewportSize({ width: 620, height: 600 });
  const fits = await page.locator("footer.build").evaluate((footer) => {
    const [version, update, report] = [...footer.children];
    const rects = [footer, version, update, report].map((node) => node.getBoundingClientRect());
    const [frame, build, icon, bug] = rects;
    return build.width > 0 && version.scrollHeight <= version.clientHeight && version.scrollWidth <= version.clientWidth
      && build.right <= icon.left && icon.right <= bug.left && bug.right <= frame.right;
  });
  check("build text and both buttons fit the narrow sidebar", fits && await build.getAttribute("title") === await build.textContent());
  await page.setViewportSize({ width: 720, height: 600 });

  const search = page.locator("#card-search-input");
  await search.fill("update fixture draft");
  await indicator.focus();
  await page.keyboard.press("Enter");
  await dialog.waitFor();
  check("keyboard opens the named dialog with Later focused and restart copy",
    await dialog.evaluate((node) => node.contains(document.activeElement) && document.activeElement.textContent === "Later")
    && (await dialog.textContent()).includes("Update to Lunar 2.2.10")
    && (await dialog.textContent()).includes("Your agents will keep running."));
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "hidden" });
  check("Later restores focus and leaves the offer and current input in place",
    await indicator.evaluate((node) => node === document.activeElement)
    && await indicator.isVisible() && count("POST") === 0 && await search.inputValue() === "update fixture draft");

  await indicator.click();
  await page.keyboard.press("Escape");
  await dialog.waitFor({ state: "hidden" });
  check("Escape returns focus to the indicator", await indicator.evaluate((node) => node === document.activeElement));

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
    && await install.evaluate((node) => node === document.activeElement));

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
    await indicator.isHidden() && await install.isHidden() && await dialog.locator("code").isHidden());
  await page.keyboard.press("Enter");
  await dialog.waitFor({ state: "hidden" });
  check("closing a stale offer restores focus to Report bug", await bug.evaluate((node) => node === document.activeElement));
  const posts = requests.filter((request) => request.method() === "POST");
  check("each attempt sends exactly one compact token-only POST with the binding and session",
    JSON.stringify(posts.map((request) => request.postData())) === JSON.stringify(["first", "second", "third"].map((token) => JSON.stringify({ token })))
    && requests.every((request) => request.headers()["x-lunar-binding"] === "fixture-binding" && request.headers()["x-lunar-session"]));
  check("no page errors", errors.length === 0, errors.join("\n"));
} finally {
  await browser?.close();
  await lunar?.stop();
  rmSync(data, { recursive: true, force: true });
}
finish();

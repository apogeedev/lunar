// Settings > Notifications and the notifications themselves, in the packaged
// binary. window.Notification is a stub, /api/runs is answered from `state`, and
// the page only claims to be hidden. No agent runs and nothing is shown.
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, settle, startLunar, until } from "./harness.mjs";

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const work = mkdtempSync(join(tmpdir(), "lunar-notifications-"));
const ASKED = "Lunar will now notify you on events";

// Runs in the page before Lunar. `permission` survives a reload, as a browser's
// does; `answer` is what the person will say when asked.
function stubPage({ permission, answer, throws, noStorage }) {
  window.__shown = [];
  window.__asked = [];
  window.__page = { hidden: false, focused: true };
  Object.defineProperty(document, "hidden", { get: () => window.__page.hidden });
  Object.defineProperty(document, "visibilityState", { get: () => window.__page.hidden ? "hidden" : "visible" });
  document.hasFocus = () => window.__page.focused;
  window.focus = () => { window.__focused = true; };
  if (noStorage) Object.defineProperty(window, "localStorage", { get: () => { throw new DOMException("denied", "SecurityError"); } });
  if (permission === "unsupported") {
    delete window.Notification;
    return;
  }
  window.Notification = class {
    static permission = permission;
    static async requestPermission() {
      // Whether the click is still being handled, so that a browser would ask.
      window.__asked.push(window.event?.type ?? "no event");
      if (answer) this.permission = answer;
      return this.permission;
    }
    constructor(title, options) {
      if (throws) throw new TypeError("Illegal constructor");
      Object.assign(this, { title, ...options, closed: false });
      window.__shown.push(this);
    }
    close() { this.closed = true; }
  };
}

let server, other, browser;
const errors = [];
try {
  const env = { PATH: process.env.PATH, HOME: work };
  server = await startLunar(join(work, "a"), env);
  const card = await (await fetch(`${server.url}/api/cards`, {
    method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify({ project: "", prompt: "Water the plants" }),
  })).json();
  browser = await chromium.launch({ executablePath: findChrome() });

  // A fresh browser profile on Lunar at `url`.
  async function open(options, url = server.url) {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const state = { runs: [], fail: false, reads: 0 };
    await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [] } }));
    await context.route("**/api/runs", (route) => {
      state.reads++;
      return state.fail ? route.fulfill({ status: 500, json: { error: "internal" } }) : route.fulfill({ json: { runs: state.runs } });
    });
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.clock.install();
    await page.addInitScript(stubPage, options);
    await page.goto(url);
    await page.locator("#board .matrix").waitFor();
    const section = page.locator("dialog.settings #notifications");
    const p = {
      context, page, state, section,
      input: section.getByRole("switch", { name: "When an agent needs input" }),
      finish: section.getByRole("switch", { name: "When an agent finishes" }),
      notice: section.getByRole("status"),
      settings: async () => {
        if (!(await section.count())) await page.locator("#settings-open").click();
        await page.locator(".settings-rail").getByRole("link", { name: "Notifications" }).click();
        await section.locator("[role=switch]:not([aria-disabled])").first().waitFor();
      },
      on: async () => `${await p.input.getAttribute("aria-checked")},${await p.finish.getAttribute("aria-checked")}`,
      shown: () => page.evaluate(() => window.__shown.map(({ title, body, tag }) => [title, body, tag].filter(Boolean).join("|"))),
      asked: () => page.evaluate(() => window.__asked.join()),
      clear: () => page.evaluate(() => { window.__shown.length = 0; }),
      set: (hidden, focused) => page.evaluate(([h, f]) => {
        const was = window.__page.hidden;
        window.__page = { hidden: h, focused: f };
        if (was !== h) document.dispatchEvent(new Event("visibilitychange"));
      }, [hidden, focused]),
      // Answers the next read with `runs`, or a failure for null, and waits
      // until the page has taken it: a visible one within 2 s, a hidden one 15.
      read: async (runs, ms = 15000) => {
        state.fail = runs === null;
        if (runs) state.runs = runs;
        const before = state.reads;
        await page.clock.runFor(ms);
        const read = await until(() => state.reads > before, 3000);
        await page.waitForTimeout(150);
        return read;
      },
    };
    return p;
  }
  const run = (activity, id = "run-1") => ({ id, cardId: card.id, runtime: "claude", state: "ready", activity, createdAt: new Date().toISOString() });

  step("Turning notifications on");
  let p = await open({ permission: "default", answer: "granted" });
  await p.settings();
  check("the rail leads to Notifications, without a badge", await until(() => p.page.evaluate(() => document.querySelector(".settings-rail [data-section=notifications]").getAttribute("aria-current") === "true"), 3000)
    && await p.page.locator(".settings-rail [data-section=notifications] .badge").count() === 0);
  check("both switches start off, with their sublines", await p.on() === "false,false"
    && await p.section.getByText("A browser notification; clicking it opens the conversation").isVisible()
    && await p.section.getByText("Only while Lunar is in the background").isVisible());
  check("nothing was asked or said yet", await p.asked() === "" && await p.notice.textContent() === "");
  if (process.env.SMOKE_SHOTS) await p.page.screenshot({ path: join(process.env.SMOKE_SHOTS, "settings-notifications.png") });
  await p.input.click();
  check("the first switch turns on", await until(async () => await p.on() === "true,false", 3000));
  check("permission is asked for by the click itself", await p.asked() === "click", await p.asked());
  check("and a test notification shows at once", (await p.shown()).join() === `Lunar|${ASKED}`, (await p.shown()).join());
  check("the switch keeps focus", await p.input.evaluate((n) => n === document.activeElement));
  await p.finish.press("Space");
  check("the second switch sends no second one", await until(async () => await p.on() === "true,true", 3000) && (await p.shown()).length === 1);
  if (process.env.SMOKE_SHOTS) await p.page.screenshot({ path: join(process.env.SMOKE_SHOTS, "settings-notifications-on.png") });
  await p.input.click();
  await p.finish.click();
  check("both turn off", await p.on() === "false,false" && (await p.shown()).length === 1);
  await p.finish.click();
  check("turning one on again sends it again", await until(async () => await p.on() === "false,true", 3000) && (await p.shown()).length === 2);
  const { instance } = await (await fetch(`${server.url}/api/settings`)).json();
  check("they are stored by Lunar instance", await p.page.evaluate((key) => localStorage.getItem(key), `lunar.notify.${instance}`) === '{"input":false,"finish":true}');
  await p.page.reload();
  await p.settings();
  // The stub starts over at "default", as if the permission had been reset.
  check("without its permission a stored switch shows off and says why", await p.on() === "false,false" && /hasn’t allowed/.test(await p.notice.textContent()));
  await p.context.close();

  step("After a reload, and beside another Lunar");
  p = await open({ permission: "granted" });
  await p.settings();
  await p.finish.click();
  await until(async () => await p.on() === "false,true", 3000);
  await p.page.reload();
  await p.settings();
  check("the switches survive a reload", await p.on() === "false,true" && (await p.shown()).length === 0 && await p.asked() === "");
  await p.context.close();
  // Another data root at the same address.
  p = await open({ permission: "granted" });
  await p.settings();
  await p.input.click();
  await until(async () => await p.on() === "true,false", 3000);
  await server.stop();
  other = await startLunar(join(work, "b"), env, new URL(server.url).host);
  await p.page.reload();
  await p.settings();
  check("another data root at the address starts with both off", await p.on() === "false,false");
  await p.context.close();
  await other.stop();
  other = null;
  server = await startLunar(join(work, "a"), env, new URL(server.url).host);

  step("Refused, blocked, unsupported");
  for (const [name, options, asked, words] of [
    ["denied when asked", { permission: "default", answer: "denied" }, "click", /blocked for this site/],
    ["dismissed", { permission: "default" }, "click", /hasn’t allowed/],
    ["already denied", { permission: "denied" }, "", /blocked for this site/],
    ["unsupported", { permission: "unsupported" }, "", /doesn’t support/],
    ["unable to show from a page", { permission: "granted", throws: true }, "click", /doesn’t support/],
  ]) {
    p = await open(options);
    await p.settings();
    await p.input.click();
    const said = await until(async () => words.test(await p.notice.textContent()), 3000);
    check(`${name}: the switch stays off and the section says why`, said && await p.on() === "false,false" && await p.notice.isVisible(), await p.notice.textContent());
    check(`${name}: ${asked ? "asked once" : "not asked"}, nothing shown or stored`, await p.asked() === asked && (await p.shown()).length === 0
      && await p.page.evaluate(() => Object.keys(localStorage).every((key) => !key.startsWith("lunar.notify."))));
    await p.context.close();
  }
  p = await open({ permission: "granted", noStorage: true });
  await p.settings();
  check("without storage both are off", await p.on() === "false,false");
  await p.input.click();
  check("and a switch still works while the page lives", await until(async () => await p.on() === "true,false", 3000));
  await p.context.close();

  step("While hidden");
  p = await open({ permission: "granted" });
  await p.read([run("attention"), run("idle", "run-2")], 2000);
  await p.set(true, false);
  let reads = p.state.reads;
  await p.page.clock.runFor(60000);
  await p.page.waitForTimeout(200);
  check("with both off, a hidden page reads no runs", p.state.reads === reads, `${p.state.reads - reads}`);
  await p.set(false, true);
  await p.settings();
  await p.input.click();
  await p.finish.click();
  await until(async () => await p.on() === "true,true", 3000);
  await p.clear();
  await p.read([run("working")], 2000);
  await p.read([run("attention")], 2000);
  await p.read([run("working")], 2000);
  await p.read([run("idle")], 2000);
  check("nothing shows while Lunar is in front", (await p.shown()).length === 0, (await p.shown()).join());
  await p.read([run("working")], 2000);
  await p.set(true, false);
  check("a hidden page reads the runs itself", await p.read([run("attention")]));
  const needs = `Needs your input|Water the plants|run-1`;
  check("an agent that needs input notifies with the card's title", (await p.shown()).join() === needs, (await p.shown()).join());
  await p.read([run("attention")]);
  check("once", (await p.shown()).length === 1);
  await p.clear();
  await p.read([run("working")]);
  await p.read(null);
  await p.read([run("disconnected")]);
  check("a failed read or a lost run is no finish", (await p.shown()).length === 0, (await p.shown()).join());
  await p.read([run("working")]);
  await p.read([run("idle")]);
  check("a finished turn notifies", (await p.shown()).join() === "Agent finished|Water the plants|run-1", (await p.shown()).join());
  await p.read([run("working")]);
  await p.clear();
  await p.read([]);
  await p.read([]);
  check("so does a working run that ends, once", (await p.shown()).join() === "Agent finished|Water the plants|run-1", (await p.shown()).join());

  step("Clicking a notification");
  check("Settings is still open", await p.page.locator("dialog.settings[open]").count() === 1);
  await p.page.evaluate(() => window.__shown[0].onclick());
  check("it focuses Lunar and opens the run's conversation", await p.page.evaluate(() => window.__focused && window.__shown[0].closed)
    && new URL(p.page.url()).hash === `#conversation=${card.id}&run=run-1`, p.page.url());
  check("and Settings no longer covers it", await until(async () => await p.page.locator("dialog[open]").count() === 0, 3000) && await p.page.locator(".conversation").isVisible());

  step("Visible but not focused");
  await p.set(false, false);
  await p.read([run("working")], 2000);
  await p.clear();
  await p.read([run("idle")], 2000);
  check("a visible page behind another window notifies from its usual reads", (await p.shown()).join() === "Agent finished|Water the plants|run-1", (await p.shown()).join());
  await p.context.close();

  // The page as the Mac app serves it, with its platform.js. Its routes, which
  // the browser binary has not, are answered here as internal/desktop would.
  step("In the Mac app");
  async function openMac({ permission, answer, failSave }) {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const mac = { input: false, finish: false, permission, asked: 0, saved: [], runReads: 0 };
    await context.route("**/platform.js", (route) => route.fulfill({ path: macPlatform, contentType: "text/javascript" }));
    await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [] } }));
    await context.route("**/api/runs", (route) => { mac.runReads++; return route.fulfill({ json: { runs: mac.runs ?? [] } }); });
    await context.route("**/api/desktop/state/open", (route) => route.fulfill({ json: { page: 1, records: [] } }));
    await context.route("**/api/desktop/state", (route) => route.fulfill({ status: 204 }));
    await context.route("**/api/desktop/notifications/permission", (route) => {
      mac.asked++;
      if (mac.permission === "default" && answer) mac.permission = answer;
      return route.fulfill({ json: { permission: mac.permission } });
    });
    await context.route("**/api/desktop/notifications", async (route) => {
      const request = route.request();
      if (request.method() === "PUT") {
        if (failSave) return route.fulfill({ status: 500, json: { error: "internal" } });
        const body = request.postDataJSON();
        mac.saved.push(`${body.input},${body.finish}`);
        Object.assign(mac, { input: body.input, finish: body.finish });
        return route.fulfill({ status: 204 });
      }
      return route.fulfill({ json: { input: mac.input, finish: mac.finish, permission: mac.permission } });
    });
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.clock.install();
    await page.addInitScript(stubPage, { permission: "granted" });
    await page.addInitScript(() => { window.webkit = { messageHandlers: { external: { postMessage() {} } } }; });
    await page.goto(server.url);
    await page.locator("#board .matrix").waitFor();
    const section = page.locator("dialog.settings #notifications");
    const m = {
      context, page, mac, section,
      input: section.getByRole("switch", { name: "When an agent needs input" }),
      finish: section.getByRole("switch", { name: "When an agent finishes" }),
      notice: section.getByRole("status"),
      settings: async () => {
        if (!(await section.count())) await page.locator("#settings-open").click();
        await page.locator(".settings-rail").getByRole("link", { name: "Notifications" }).click();
        await section.locator("[role=switch]:not([aria-disabled])").first().waitFor();
      },
      on: async () => `${await m.input.getAttribute("aria-checked")},${await m.finish.getAttribute("aria-checked")}`,
      browserUsed: () => page.evaluate(() => window.__shown.length + window.__asked.length),
    };
    return m;
  }
  const macPlatform = fileURLToPath(new URL("../../cmd/lunar/desktop/platform.js", import.meta.url));

  let m = await openMac({ permission: "default", answer: "granted" });
  await m.settings();
  check("mac: both start off, and say what a click does", await m.on() === "false,false"
    && await m.section.getByText("A notification; clicking it opens the conversation").isVisible() && m.mac.asked === 0);
  await m.input.click();
  check("mac: the first switch asks macOS once and is stored in the profile", await until(async () => await m.on() === "true,false", 3000)
    && m.mac.asked === 1 && m.mac.saved.join() === "true,false", `${m.mac.asked} ${m.mac.saved}`);
  await m.finish.click();
  check("mac: the second asks nothing more", await until(async () => await m.on() === "true,true", 3000) && m.mac.asked === 1);
  check("mac: nothing uses the browser's notifications, nor localStorage", await m.browserUsed() === 0
    && await m.page.evaluate(() => Object.keys(localStorage).every((key) => !key.startsWith("lunar.notify."))));
  await m.page.reload();
  await m.settings();
  check("mac: the switches come from the profile after a reload", await m.on() === "true,true" && m.mac.asked === 1);

  m.mac.runs = [run("working")];
  await m.page.clock.runFor(4000);
  await m.page.evaluate(() => {
    window.__page = { hidden: true, focused: false };
    document.dispatchEvent(new Event("visibilitychange"));
  });
  let macReads = m.mac.runReads;
  m.mac.runs = [run("idle")];
  await m.page.clock.runFor(60000);
  await m.page.waitForTimeout(200);
  check("mac: a hidden page reads no runs and shows nothing; the app notifies", m.mac.runReads === macReads && await m.browserUsed() === 0,
    `${m.mac.runReads - macReads} reads`);
  await m.page.evaluate(() => {
    window.__page = { hidden: false, focused: false };
    document.dispatchEvent(new Event("visibilitychange"));
  });
  m.mac.runs = [run("working")];
  await m.page.clock.runFor(4000);
  m.mac.runs = [run("idle")];
  await m.page.clock.runFor(4000);
  await m.page.waitForTimeout(200);
  check("mac: nor does a visible page behind another window", await m.browserUsed() === 0);

  check("mac: Settings is open", await m.page.locator("dialog.settings[open]").count() === 1);
  await m.page.evaluate(([c]) => globalThis.lunarHost.open(c, "run-1"), [card.id]);
  check("mac: a click on a notification opens the run's conversation", await until(() => new URL(m.page.url()).hash === `#conversation=${card.id}&run=run-1`, 3000)
    && await until(async () => await m.page.locator("dialog[open]").count() === 0, 3000), m.page.url());
  await m.page.evaluate(([c]) => globalThis.lunarHost.open(c, null), [card.id]);
  check("mac: one whose run is gone opens the card's conversation", await until(() => new URL(m.page.url()).hash === `#conversation=${card.id}`, 3000), m.page.url());
  await m.context.close();

  for (const [name, options, asked, words] of [
    ["denied when asked", { permission: "default", answer: "denied" }, 1, /System Settings > Notifications/],
    ["dismissed", { permission: "default" }, 1, /macOS hasn’t allowed/],
    ["already denied", { permission: "denied" }, 1, /System Settings > Notifications/],
    ["unsupported", { permission: "unsupported" }, 0, /can’t show notifications/],
  ]) {
    m = await openMac(options);
    await m.settings();
    await m.input.click();
    const said = await until(async () => words.test(await m.notice.textContent()), 3000);
    check(`mac: ${name}: the switch stays off and says why`, said && await m.on() === "false,false", await m.notice.textContent());
    check(`mac: ${name}: ${asked ? "asked macOS" : "asked nothing"}, stored nothing`, m.mac.asked === asked && m.mac.saved.length === 0 && await m.browserUsed() === 0);
    await m.context.close();
  }
  m = await openMac({ permission: "granted", failSave: true });
  await m.settings();
  await m.input.click();
  check("mac: a switch that cannot be stored stays off and says so",
    await until(async () => /Couldn’t save/.test(await m.notice.textContent()), 3000) && await m.on() === "false,false", await m.notice.textContent());
  await m.context.close();
  check("no page errors", errors.length === 0, errors.join("; "));
} catch (error) {
  check("the script ran to its end", false, error?.stack ?? String(error));
} finally {
  await settle(check, [
    ["close the browser", () => browser?.close()],
    ["stop Lunar", () => server?.stop()],
    ["stop the other Lunar", () => other?.stop()],
    ["remove the data", () => rmSync(work, { recursive: true, force: true })],
  ]);
}
finish();

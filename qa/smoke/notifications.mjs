// Settings > Notifications and the notifications themselves, in the packaged
// binary. window.Notification is a stub, /api/runs is answered from `state`, and
// the page only claims to be hidden. No agent runs and nothing is shown.
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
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

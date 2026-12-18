// Browser checks of the Mac app's profile button, menu and creation form
// (web/profile-menu.js), on the packaged page. A browser serves one board and has
// no profiles, so the first part checks that nothing of them shows or is asked
// for. The second serves the page as the Mac app does, with its platform.js
// (cmd/lunar/desktop/platform.js) and a stand-in for the app's profiles API
// (GET and POST /api/desktop/profiles, POST .../commands/switch), and drives the
// real controls: badge, tooltip, menu, keyboard, creation, errors and switching,
// in the Overview and in a conversation, at the app's narrowest window (720px).
// The packaged app's own run is in qa/desktop.
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, settle, startLunar, until } from "./harness.mjs";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const macPlatform = readFileSync(join(root, "cmd/lunar/desktop/platform.js"), "utf8");
const { check, finish } = reporter();

const data = mkdtempSync(join(tmpdir(), "lunar-profiles-"));
const lunar = await startLunar(data, { PATH: "/usr/bin:/bin", HOME: data, TMPDIR: tmpdir() });
const base = lunar.url;

// The app's catalog, as the stand-in keeps it.
const LONG = "A profile with a very long name that goes on and on past the menu’s width";
const app = {
  active: "p-default",
  generation: 1,
  profiles: [
    { id: "p-default", name: "Default", available: true, reason: "" },
    { id: "p-work", name: "work", available: true, reason: "" },
    { id: "p-ete", name: "e\u0301te\u0301", available: true, reason: "" },
    { id: "p-lab", name: "👩‍💻 Lab", available: true, reason: "" },
    { id: "p-old", name: "Old archive", available: false, reason: "damaged" },
    { id: "p-long", name: LONG, available: true, reason: "" },
  ],
  switches: [],
  creates: [],
  createDelay: 0,
  switchReply: null, // [status, body] to answer the next switch with
};
for (let i = 1; i <= 14; i++) app.profiles.push({ id: `p-extra-${i}`, name: `Client ${String(i).padStart(2, "0")}`, available: true, reason: "" });
const listed = () => ({ active: app.active, generation: app.generation, profiles: app.profiles.map((p) => ({ ...p, active: p.id === app.active })) });
const fold = (name) => name.normalize("NFC").trim().toLowerCase();

async function asMac(context) {
  await context.addInitScript(() => { window.webkit = { messageHandlers: { external: { postMessage() {} } } }; });
  await context.route((url) => url.origin === base && url.pathname === "/", async (route) => {
    const response = await route.fetch();
    // Runtimes all ready (fixtures.js), so that no page, the one a switch loads
    // included, opens Settings to install one. The script runs before the modules.
    const html = (await response.text()).replace("<head>",
      `<head>\n  <meta name="lunar-profile" content="${app.active}">\n  <meta name="lunar-generation" content="${app.generation}">
  <script>if (!location.search) history.replaceState(null, "", "/?runtimes=allReady" + location.hash);</script>`);
    await route.fulfill({ response, body: html });
  });
  await context.route(`${base}/platform.js`, (route) => route.fulfill({ contentType: "text/javascript", body: macPlatform }));
  await context.route(`${base}/api/desktop/profiles`, async (route) => {
    const request = route.request();
    if (request.method() === "GET") return route.fulfill({ json: listed() });
    const { name } = request.postDataJSON();
    app.creates.push(name);
    if (app.createDelay) await new Promise((r) => setTimeout(r, app.createDelay));
    if (app.profiles.some((p) => fold(p.name) === fold(name))) return route.fulfill({ status: 409, json: { error: "name_exists" } });
    const made = { id: `p-new-${app.creates.length}`, name: name.normalize("NFC").trim(), available: true, reason: "" };
    app.profiles.push(made);
    return route.fulfill({ status: 201, json: { ...made, active: false } });
  });
  await context.route(`${base}/api/desktop/profiles/commands/switch`, (route) => {
    const { id } = route.request().postDataJSON();
    app.switches.push(id);
    if (app.switchReply) {
      const [status, json] = app.switchReply;
      app.switchReply = null;
      return route.fulfill({ status, json });
    }
    if (id === app.active) return route.fulfill({ json: { id, changed: false, generation: app.generation } });
    app.active = id;
    app.generation++;
    return route.fulfill({ json: { id, changed: true, generation: app.generation } });
  });
}

const browser = await chromium.launch({ executablePath: findChrome() });
const errors = [];
const watch = (page) => page.on("pageerror", (error) => errors.push(String(error)));
const button = (page, scope = ".content > header") => page.locator(`${scope} .profile-button`);
const menuOf = (page) => page.locator(".profile-menu:popover-open");
const focusedId = (page) => page.evaluate(() => document.activeElement?.id ?? "");

await settle(check, [
  ["browser: no profile controls and no profile requests", async () => {
    const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
    const asked = [];
    context.on("request", (request) => { if (request.url().includes("/api/desktop/profiles")) asked.push(request.url()); });
    const page = await context.newPage();
    watch(page);
    await page.goto(`${base}/?runtimes=allReady`);
    await page.locator("#board .matrix").waitFor();
    await page.waitForTimeout(500);
    check("browser: no profile button in the Overview", await page.locator(".profile-button, .profile-control").count() === 0);
    check("browser: Settings stays where it was", await page.locator(".content > header > #settings-open").isVisible());
    await page.goto(`${base}/#conversation=nope`);
    await page.locator(".conversation > header").waitFor();
    check("browser: no profile button in a conversation", await page.locator(".profile-button").count() === 0);
    check("browser: the profiles API is never asked", asked.length === 0, asked.join(", "));
    await context.close();
  }],
]);

const context = await browser.newContext({ viewport: { width: 720, height: 600 } });
await asMac(context);
const page = await context.newPage();
watch(page);

await settle(check, [
  ["mac: the badge, its tooltip and its place", async () => {
    await page.goto(base);
    await page.locator("#board .matrix").waitFor();
    const trigger = button(page);
    await trigger.waitFor();
    check("mac: tooltip is exactly “Default profile”", await trigger.getAttribute("title") === "Default profile");
    check("mac: the accessible name matches", await trigger.getAttribute("aria-label") === "Default profile");
    check("mac: the badge shows D", (await trigger.locator(".profile-badge").textContent()) === "D");
    const color = await trigger.locator(".profile-badge").evaluate((node) => getComputedStyle(node).backgroundColor);
    check("mac: the badge colour is Default's, rgb(77, 99, 102)", color === "rgb(77, 99, 102)", color);
    const round = await trigger.locator(".profile-badge").evaluate((node) => getComputedStyle(node).borderRadius);
    check("mac: the badge is round", round === "50%", round);
    const placed = await page.evaluate(() => {
      const header = document.querySelector(".content > header").getBoundingClientRect();
      const profile = document.querySelector(".content > header .profile-button").getBoundingClientRect();
      const settings = document.getElementById("settings-open").getBoundingClientRect();
      const totals = document.getElementById("totals").getBoundingClientRect();
      return { far: header.right - profile.right, after: profile.left >= settings.right, apart: totals.right <= settings.left, inside: profile.right <= innerWidth };
    });
    check("mac: at 720px the button is the last in the header, after Settings, without overlap", placed.after && placed.apart && placed.inside && placed.far <= 16, JSON.stringify(placed));
    check("mac: Settings still opens", await (async () => {
      await page.locator("#settings-open").click();
      const open = await page.locator("dialog.settings[open]").isVisible();
      await page.keyboard.press("Escape");
      await until(async () => (await page.locator("dialog.settings[open]").count()) === 0, 3000);
      return open;
    })());
  }],
  ["mac: the menu", async () => {
    const trigger = button(page);
    await trigger.click();
    const menu = menuOf(page);
    await menu.waitFor();
    const options = menu.locator("[role=option]");
    const labels = await options.locator(".menu-label").allTextContents();
    check("mac: every profile, in the catalog's order, then the action", JSON.stringify(labels) === JSON.stringify([...app.profiles.map((p) => p.name), "Create new profile..."]), JSON.stringify(labels));
    check("mac: the last action is exactly “Create new profile...”", labels.at(-1) === "Create new profile...");
    check("mac: only Default is checked", JSON.stringify(await menu.locator("[aria-selected=true] .menu-label").allTextContents()) === JSON.stringify(["Default"]));
    check("mac: the current one has the check mark", await menu.locator("[aria-selected=true] .menu-mark svg").count() === 1);
    const old = menu.locator("[role=option]", { hasText: "Old archive" });
    check("mac: an unavailable profile is listed, disabled, with why", await old.getAttribute("aria-disabled") === "true" && (await old.textContent()).includes("Its data is damaged"));
    const badges = await options.locator(".profile-badge").allTextContents();
    check("mac: each profile has its badge: É for “été”, the whole emoji for the lab", badges[2] === "É" && badges[3] === "👩‍💻" && badges[1] === "W", JSON.stringify(badges));
    const menuColor = await options.nth(0).locator(".profile-badge").evaluate((node) => getComputedStyle(node).backgroundColor);
    check("mac: the badge in the menu has the header's colour", menuColor === "rgb(77, 99, 102)", menuColor);
    const long = menu.locator("[role=option]", { hasText: "very long name" }).locator(".menu-label");
    const truncated = await long.evaluate((node) => ({ cut: node.scrollWidth > node.clientWidth, title: node.title }));
    check("mac: a long name is truncated, with the whole name as its tooltip", truncated.cut && truncated.title === LONG, JSON.stringify(truncated));
    const box = await menu.evaluate((node) => {
      const r = node.getBoundingClientRect();
      return { scrolls: node.scrollHeight > node.clientHeight, inside: r.left >= 0 && r.right <= innerWidth && r.bottom <= innerHeight };
    });
    check("mac: a long list scrolls inside the window", box.scrolls && box.inside, JSON.stringify(box));
    check("mac: the menu has the keyboard on the current profile", await page.evaluate(() => document.activeElement?.classList.contains("profile-menu")
      && document.activeElement.querySelector(".menu-item.active .menu-label")?.textContent === "Default"));
    await page.keyboard.press("End");
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "profiles-menu-720.png") });
    check("mac: End reaches the action", (await menu.locator(".menu-item.active .menu-label").textContent()) === "Create new profile...");
    await page.keyboard.press("Escape");
    check("mac: Escape closes it and gives focus back to the button", await menuOf(page).count() === 0 && await focusedId(page) === "profile-button");
    await page.keyboard.press("ArrowDown");
    await menuOf(page).waitFor();
    await page.locator(".content > header h1").click();
    check("mac: a click outside closes it", await until(async () => (await menuOf(page).count()) === 0, 2000));
    await trigger.click();
    await menuOf(page).locator("[role=option]", { hasText: "Old archive" }).click({ force: true });
    check("mac: an unavailable profile cannot be chosen", await menuOf(page).count() === 1 && app.switches.length === 0);
    await page.keyboard.press("Home");
    await page.keyboard.press("Enter");
    check("mac: choosing the current profile changes nothing", await menuOf(page).count() === 0 && app.switches.length === 0);
  }],
  ["mac: the creation form", async () => {
    const trigger = button(page);
    await trigger.click();
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    const dialog = page.locator("dialog.profile-create[open]");
    await dialog.waitFor();
    const input = dialog.locator("input");
    check("mac: the form opens with the name field focused", await input.evaluate((node) => node === document.activeElement));
    await page.keyboard.press("Enter");
    const error = dialog.locator(".profile-error");
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "profiles-create-blank.png") });
    check("mac: blank is refused inline", (await error.textContent()) === "Enter a name for the profile." && await input.getAttribute("aria-invalid") === "true");
    check("mac: nothing was sent for a blank name", app.creates.length === 0);
    await input.fill("  WORK ");
    await page.keyboard.press("Enter");
    check("mac: a duplicate is refused inline, the text kept", (await error.textContent()) === "A profile with that name already exists." && await input.inputValue() === "  WORK ");
    await input.fill("x".repeat(65));
    await page.keyboard.press("Enter");
    check("mac: too long is refused inline", (await error.textContent()).includes("64"));
    await input.fill("Été");
    await page.keyboard.press("Enter");
    check("mac: a duplicate in another Unicode form is refused too", (await error.textContent()) === "A profile with that name already exists." && app.creates.length === 0);
    await input.fill("Clients");
    check("mac: typing clears the error", (await error.textContent()) === "" && await input.getAttribute("aria-invalid") === null);
    // An input method's Enter chooses the text; it does not submit.
    await input.dispatchEvent("compositionstart");
    await input.evaluate((node) => node.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", keyCode: 229, bubbles: true, cancelable: true, isComposing: true })));
    await input.dispatchEvent("compositionend");
    await page.waitForTimeout(50);
    check("mac: Enter while composing does not submit", app.creates.length === 0 && await dialog.count() === 1);
    await page.keyboard.press("Escape");
    check("mac: Escape closes it and gives focus back to the button", await until(async () => (await dialog.count()) === 0, 2000) && await focusedId(page) === "profile-button");
    // A name the app refuses: the page did not know of it.
    await trigger.click();
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    await dialog.waitFor();
    app.profiles.push({ id: "p-late", name: "Late", available: true, reason: "" });
    await input.fill("Late");
    await page.keyboard.press("Enter");
    await until(async () => (await error.textContent()) !== "", 3000);
    check("mac: a name the app finds taken is refused inline, the text kept", (await error.textContent()) === "A profile with that name already exists." && await input.inputValue() === "Late");
    check("mac: focus is back in the field after a failure", await input.evaluate((node) => node === document.activeElement));
    await dialog.locator("button", { hasText: "Cancel" }).click();
    check("mac: Cancel closes it", await until(async () => (await dialog.count()) === 0, 2000) && await focusedId(page) === "profile-button");
    await trigger.click();
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    await dialog.waitFor();
    await input.fill("Kept");
    const box = await dialog.boundingBox();
    await page.mouse.click(box.x + box.width + 20, 20);
    check("mac: a click outside closes it", await until(async () => (await dialog.count()) === 0, 2000));
  }],
  ["mac: creating opens the new, empty board", async () => {
    await button(page).click();
    await page.keyboard.press("End");
    await page.keyboard.press("Enter");
    const dialog = page.locator("dialog.profile-create[open]");
    await dialog.waitFor();
    await dialog.locator("input").fill("Clients – 2027");
    app.createDelay = 600;
    const before = app.creates.length;
    await page.keyboard.press("Enter");
    await page.waitForTimeout(100);
    await page.keyboard.press("Enter");
    await dialog.locator("button[type=submit]").click({ force: true }).catch(() => {});
    check("mac: Create is disabled while it saves", await dialog.locator("button[type=submit]").isDisabled().catch(() => true));
    await page.keyboard.press("Escape");
    check("mac: Escape does not close it while it saves", await dialog.count() === 1 || app.active !== "p-default");
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await until(async () => app.active !== "p-default", 5000);
    app.createDelay = 0;
    check("mac: one profile was made for repeated submissions", app.creates.length === before + 1, JSON.stringify(app.creates.slice(before)));
    const made = app.profiles.at(-1);
    check("mac: and the window switched to it", app.active === made.id && made.name === "Clients – 2027");
    await page.locator("#board .matrix").waitFor();
    await until(async () => (await button(page).getAttribute("title")) === "Clients – 2027 profile", 5000);
    check("mac: the new page shows the new profile", await button(page).getAttribute("title") === "Clients – 2027 profile" && (await button(page).textContent()) === "C");
    check("mac: and is on its Overview", new URL(page.url()).hash === "");
  }],
  ["mac: switching from a conversation", async () => {
    // As the page's own links do: an entry of this page, which the Mac
    // platform stamps, so that it does not take it for one of another board.
    await page.evaluate(() => {
      history.pushState(null, "", "#conversation=card-1");
      dispatchEvent(new PopStateEvent("popstate", { state: history.state }));
    });
    const header = page.locator(".conversation > header");
    await header.waitFor();
    const trigger = button(page, ".conversation > header");
    await trigger.waitFor();
    check("mac: the conversation's header has the button too", await trigger.getAttribute("title") === "Clients – 2027 profile");
    const placed = await page.evaluate(() => {
      const head = document.querySelector(".conversation > header");
      const box = head.getBoundingClientRect();
      const kids = [...head.querySelectorAll(":scope > *, :scope > .profile-control > button")].filter((n) => n.getBoundingClientRect().width > 0);
      const profile = head.querySelector(".profile-button").getBoundingClientRect();
      const last = kids.every((n) => n.classList.contains("profile-button") || n.getBoundingClientRect().right <= profile.left + 0.5);
      return { last, inside: profile.right <= box.right };
    });
    check("mac: at 720px it is the last thing in the conversation's header", placed.last && placed.inside, JSON.stringify(placed));
    // A live run adds its facts and End session after the button is placed
    // (conversation.js compose()); the button stays last, and nothing overlaps.
    const crowded = await page.evaluate(() => {
      const head = document.querySelector(".conversation > header");
      head.querySelector("h1").textContent = "A card whose title is long enough to need the room of the whole header";
      const facts = head.querySelector(".facts");
      for (const text of ["claude · model-01", "~/projects/some/long/folder/name"]) facts.append(Object.assign(document.createElement("span"), { className: "fact", textContent: text }));
      const end = Object.assign(document.createElement("button"), { type: "button", className: "end-session", textContent: "End session" });
      head.append(end);
      const box = (node) => node.getBoundingClientRect();
      const profile = box(head.querySelector(".profile-button"));
      const shown = [...head.children].filter((n) => !n.classList.contains("profile-control") && box(n).width > 0);
      const overlaps = shown.filter((n) => box(n).right > profile.left + 0.5).map((n) => n.className || n.tagName);
      const pairs = shown.flatMap((a, i) => shown.slice(i + 1).filter((b) => box(a).right > box(b).left + 0.5 && box(b).right > box(a).left + 0.5).map((b) => `${a.className || a.tagName}/${b.className || b.tagName}`));
      return { overlaps, pairs, inside: profile.right <= box(head).right, endBefore: box(end).right <= profile.left };
    });
    check("mac: with a long title, facts and End session, the button stays last and nothing overlaps at 720px", crowded.overlaps.length === 0 && crowded.pairs.length === 0 && crowded.inside && crowded.endBefore, JSON.stringify(crowded));
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "profiles-conversation-720.png") });
    // Rapid selections: the first commits, the rest change nothing more.
    await trigger.click();
    await menuOf(page).locator("[role=option]", { hasText: "Client 01" }).click();
    await trigger.click({ timeout: 300 }).catch(() => {});
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await page.locator("#board .matrix").waitFor();
    await until(async () => (await button(page).getAttribute("title")) === "Client 01 profile", 5000);
    check("mac: choosing a profile in a conversation shows that profile's Overview", app.active === "p-extra-1" && new URL(page.url()).hash === "" && await button(page).getAttribute("title") === "Client 01 profile");
    check("mac: one switch was asked for", app.switches.filter((id) => id === "p-extra-1").length === 1, JSON.stringify(app.switches));
  }],
  ["mac: a refused switch stays put and says why", async () => {
    app.switchReply = [409, { error: "profile_unavailable" }];
    await button(page).click();
    await menuOf(page).locator("[role=option]", { hasText: "Default" }).click();
    const toast = page.locator("#toast");
    await until(async () => (await toast.textContent()).length > 0, 3000);
    check("mac: the page says it stayed", (await toast.textContent()).includes("stayed on this profile") && app.active === "p-extra-1");
    check("mac: the page is usable again", await page.evaluate(() => !document.documentElement.inert));
    check("mac: and the same choice works on retry", await (async () => {
      await button(page).click();
      await menuOf(page).locator("[role=option]", { hasText: "Default" }).click();
      await until(async () => app.active === "p-default", 3000);
      await page.locator("#board .matrix").waitFor();
      return until(async () => (await button(page).getAttribute("title")) === "Default profile", 5000);
    })());
  }],
]);

check("no page errors", errors.length === 0, errors.join("\n"));
await browser.close();
await lunar.stop();
rmSync(data, { recursive: true, force: true });
finish();

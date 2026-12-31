// Browser checks of the Mac app's profile button, menu and creation form
// (web/profile-menu.js), on the packaged page. A browser serves one board and has
// no profiles, so the first part checks that nothing of them shows or is asked
// for. The second serves the page as the Mac app does, with its platform.js
// (cmd/lunar/desktop/platform.js) and a stand-in for the app's profiles API
// (GET and POST /api/desktop/profiles, POST .../commands/switch), and drives the
// real controls: badge, tooltip, menu, keyboard, creation, errors and switching,
// on the Overview at the app's narrowest window (720px). It checks that a
// conversation has no profile controls, that switching works on return, and
// that each profile remembers its own collapsed lanes.
// The last part drives Settings > Profiles (web/profile-settings.js) against a
// stand-in for the import, export and delete commands: rows and why an action is
// off, creation, both transfers, deletion, cancelling at every prompt, failures
// and retries, repaints and a narrow window.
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
  commands: [], // every import, export and delete body
  replies: {}, // "command.action" -> [status, body] to answer the next such call with
  delay: {}, // "command.action" -> ms
  lists: 0,
  holdList: null, // a promise the next list answer waits for, holding what it read
  auth: null, // when set, answers the live runtime source: { starts: [], cancels: 0 }
};
for (let i = 1; i <= 14; i++) app.profiles.push({ id: `p-extra-${i}`, name: `Client ${String(i).padStart(2, "0")}`, available: true, reason: "" });
const listed = () => ({ active: app.active, generation: app.generation, profiles: app.profiles.map((p) => ({ ...p, active: p.id === app.active })) });
const fold = (name) => name.normalize("NFC").trim().toLowerCase();
const runtimeSnapshot = () => ({
  runtimes: [
    {
      id: "claude", name: "Claude Code", executable: "claude",
      install: { state: "installed" }, version: { state: "supported", value: "2.1.337", floor: "2.1.337" },
      auth: { state: "signed_in" }, models: { state: "listed", items: [{ value: "claude-01", displayName: "Claude 01", supportedEffortLevels: [] }] },
    },
    {
      id: "codex", name: "Codex", executable: "codex",
      install: { state: "installed" }, version: { state: "supported", value: "0.174.0", floor: "0.174.0" },
      auth: { state: "signed_out" }, models: { state: "not_probed", groups: [] },
    },
    {
      id: "opencode", name: "OpenCode", executable: "opencode",
      install: { state: "missing" }, version: { state: "unavailable", floor: "2.5.1" },
      auth: { state: "unknown" }, models: { state: "not_probed", groups: [] },
    },
  ],
});

async function asMac(context) {
  const profileState = new Map();
  let nextPage = 0;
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
  await context.route(`${base}/api/desktop/state/open`, (route) => {
    if (route.request().method() !== "POST") return route.fulfill({ status: 405 });
    const { records = new Map() } = profileState.get(app.active) ?? {};
    const page = ++nextPage;
    profileState.set(app.active, { page, records });
    return route.fulfill({ json: { page, records: [...records.values()] } });
  });
  await context.route(`${base}/api/desktop/state`, async (route) => {
    if (route.request().method() !== "PUT") return route.fulfill({ status: 405 });
    const { page, kind, id, value } = route.request().postDataJSON();
    // Let the menu selection overlap the lane write. A switch must wait for
    // the save before the old page loses access to its profile.
    if (kind === "lane") await new Promise((resolve) => setTimeout(resolve, 400));
    const state = profileState.get(app.active);
    if (state?.page !== page) return route.fulfill({ status: 409 });
    const key = `${kind}/${id}`;
    if (value === null) state.records.delete(key);
    else state.records.set(key, { kind, id, value });
    return route.fulfill({ status: 204 });
  });
  await context.route(`${base}/api/desktop/profiles`, async (route) => {
    const request = route.request();
    if (request.method() === "GET") {
      app.lists++;
      const snapshot = structuredClone(listed());
      if (app.holdList) {
        const release = app.holdList;
        app.holdList = null;
        await release;
      }
      return route.fulfill({ json: snapshot });
    }
    const { name } = request.postDataJSON();
    app.creates.push(name);
    if (app.createDelay) await new Promise((r) => setTimeout(r, app.createDelay));
    if (app.profiles.some((p) => fold(p.name) === fold(name))) return route.fulfill({ status: 409, json: { error: "name_exists" } });
    const made = { id: `p-new-${app.creates.length}`, name: name.normalize("NFC").trim(), available: true, reason: "" };
    app.profiles.push(made);
    return route.fulfill({ status: 201, json: { ...made, active: false } });
  });
  await context.route(/\/api\/desktop\/profiles\/commands\/(import|export|delete)$/, async (route) => {
    const command = route.request().url().split("/").at(-1);
    const body = route.request().postDataJSON();
    app.commands.push({ command, ...body });
    const key = `${command}.${body.action ?? (body.confirm ? "confirm" : "choose")}`;
    const delay = app.delay[key];
    if (typeof delay === "number") await new Promise((r) => setTimeout(r, delay));
    else if (delay) await delay;
    const reply = app.replies[key];
    if (reply) {
      delete app.replies[key];
      return route.fulfill({ status: reply[0], json: reply[1] });
    }
    if (body.action === "cancel") return route.fulfill({ status: 204 });
    if (key === "delete.choose") return route.fulfill({ json: { id: body.id, name: body.name, confirm: "token-1", expires_in: 60 } });
    if (key === "delete.confirm") {
      app.profiles = app.profiles.filter((p) => p.id !== body.id);
      return route.fulfill({ json: { deleted: true, id: body.id, cleanup: "complete" } });
    }
    const settings = { permissionMode: "yolo", yolo: true, folders: 2, projects: 1, cards: 3, runs: 4, events: 9, desktopData: true };
    if (key === "import.choose") {
      return route.fulfill({ json: { status: "ready", selection: "sel-i", expiresIn: 120, name: body.name.trim(), source: "/fixtures/old-board", settings, notes: ["The copy is independent of the source."] } });
    }
    if (key === "import.confirm") {
      const name = app.commands.filter((c) => c.command === "import" && c.action === "choose").at(-1).name;
      const made = { id: `p-imported-${app.commands.length}`, name, available: true, reason: "" };
      app.profiles.push(made);
      return route.fulfill({ status: 201, json: { ...made, active: false, settings } });
    }
    if (key === "export.choose") {
      return route.fulfill({ json: { status: "ready", selection: "sel-e", expiresIn: 120, profile: { id: body.profile }, parent: "/fixtures/out", destination: "/fixtures/out/Lunar export - X", notes: ["The copy holds private prompts."] } });
    }
    return route.fulfill({ status: 201, json: { status: "exported", path: "/fixtures/out/Lunar export - X", profile: {}, settings, notes: ["The folder is independent."] } });
  });
  await context.route((url) => url.origin === base && url.pathname === "/api/runtimes", (route) => {
    if (!app.auth) return route.continue();
    return route.fulfill({ json: runtimeSnapshot() });
  });
  await context.route((url) => url.origin === base && url.pathname.startsWith("/api/onboarding/"), (route) => {
    if (!app.auth) return route.continue();
    const { pathname } = new URL(route.request().url());
    const method = route.request().method();
    if (method === "POST" && pathname === "/api/onboarding/codex/start") {
      app.auth.starts.push(route.request().postDataJSON());
      return route.fulfill({ status: 201, json: { flow: "flow-1", nonce: "nonce-1", done: false, event: { detail: "A sign-in is waiting." } } });
    }
    if (method === "POST" && pathname === "/api/onboarding/flows/flow-1/cancel") {
      app.auth.cancels++;
      return route.fulfill({ status: 204 });
    }
    if (pathname === "/api/onboarding/flows/flow-1/open") return route.fulfill({ status: 204 });
    if (pathname === "/api/onboarding/flows/flow-1") {
      return route.fulfill({ json: { flow: "flow-1", nonce: "nonce-1", done: false, event: { detail: "A sign-in is waiting." } } });
    }
    return route.fulfill({ status: 404, json: { error: "not_found" } });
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
const button = (page) => page.locator(".content > header .profile-button");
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
    await page.locator("#settings-open").click();
    await page.locator("dialog.settings[open] #targets").waitFor();
    check("browser: Settings has no Profiles section or rail link", await page.locator("#profiles, .settings-rail [data-section=profiles]").count() === 0);
    await page.keyboard.press("Escape");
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
    const settings = page.locator("dialog.settings");
    await page.locator("#settings-open").click();
    check("mac: Settings still opens", await settings.isVisible());
    await page.keyboard.press("Escape");
    await settings.waitFor({ state: "detached" });
    await page.evaluate(() => window.lunarHost.settings());
    await settings.waitFor();
    check("mac: the Settings command focuses Runtimes without a ring", await settings.locator("#runtimes-anchor").evaluate((node) =>
      node === document.activeElement && getComputedStyle(node).outlineStyle === "none"));
    await page.keyboard.press("Escape");
    await settings.waitFor({ state: "detached" });
  }],
  ["mac: the menu", async () => {
    const trigger = button(page);
    await trigger.focus();
    await page.keyboard.press("Enter");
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
    await page.keyboard.press("ArrowDown");
    check("mac: ArrowDown highlights the next profile", (await menu.locator(".menu-item.active .menu-label").textContent()) === "work");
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
  ["mac: returning from a conversation and switching from the Overview", async () => {
    // As the page's own links do: an entry of this page, which the Mac
    // platform stamps, so that it does not take it for one of another board.
    await page.evaluate(() => {
      history.pushState(null, "", "#conversation=card-1");
      dispatchEvent(new PopStateEvent("popstate", { state: history.state }));
    });
    const conversation = page.locator(".conversation");
    const header = conversation.locator(":scope > header");
    await header.waitFor();
    check("mac: the conversation has no profile button or menu", await conversation.locator(".profile-control, .profile-button, .profile-menu").count() === 0);
    // Add the facts and End session of a live run to exercise the narrow header.
    const crowded = await header.evaluate((head) => {
      head.querySelector("h1").textContent = "A card whose title is long enough to need the room of the whole header";
      const facts = head.querySelector(".facts");
      for (const text of ["claude · model-01", "~/projects/some/long/folder/name"]) facts.append(Object.assign(document.createElement("span"), { className: "fact", textContent: text }));
      const end = Object.assign(document.createElement("button"), { type: "button", className: "end-session", textContent: "End session" });
      head.append(end);
      const box = (node) => node.getBoundingClientRect();
      const shown = [...head.children].filter((n) => box(n).width > 0);
      const pairs = shown.flatMap((a, i) => shown.slice(i + 1).filter((b) => box(a).right > box(b).left + 0.5 && box(b).right > box(a).left + 0.5).map((b) => `${a.className || a.tagName}/${b.className || b.tagName}`));
      const bounds = box(head);
      const inside = shown.every((n) => box(n).left >= bounds.left - 0.5 && box(n).right <= bounds.right + 0.5);
      return { pairs, inside };
    });
    check("mac: a long title, facts and End session fit without overlap at 720px", crowded.pairs.length === 0 && crowded.inside, JSON.stringify(crowded));
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "profiles-conversation-720.png") });
    await page.goBack();
    const trigger = button(page);
    await trigger.waitFor();
    check("mac: returning to the Overview restores the same badge", new URL(page.url()).hash === "" && await trigger.getAttribute("title") === "Clients – 2027 profile");
    // Rapid selections: the first commits, the rest change nothing more.
    const before = app.switches.length;
    await trigger.click();
    await menuOf(page).evaluate((menu) => {
      menu.querySelector('[data-value="profile:p-extra-1"]').click();
      menu.querySelector('[data-value="profile:p-default"]').click();
    });
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await page.locator("#board .matrix").waitFor();
    await until(async () => (await button(page).getAttribute("title")) === "Client 01 profile", 5000);
    check("mac: choosing a profile from the Overview opens that profile's Overview", app.active === "p-extra-1" && new URL(page.url()).hash === "" && await button(page).getAttribute("title") === "Client 01 profile");
    check("mac: one switch was asked for", app.switches.length === before + 1, JSON.stringify(app.switches.slice(before)));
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
  ["mac: collapsed lanes are remembered per profile", async () => {
    const created = await fetch(`${base}/api/projects`, {
      method: "POST", body: JSON.stringify({ name: "Atlas" }),
    });
    if (!created.ok) throw new Error(`create Atlas: ${created.status}`);
    await page.reload();
    const lane = page.getByRole("region", { name: "Atlas", exact: true }).getByRole("button", { name: "Atlas", exact: true });
    const switchTo = async (name) => {
      await button(page).click();
      await menuOf(page).getByRole("option", { name, exact: true }).click();
      await page.locator(`.profile-button[title="${name} profile"]`).waitFor({ timeout: 5000 });
    };
    check("lanes: Atlas starts expanded in Default", await lane.getAttribute("aria-expanded") === "true");
    await lane.click();
    // Choose work immediately, without waiting for the collapse to be saved.
    await switchTo("work");
    check("lanes: Atlas is expanded in work", await lane.getAttribute("aria-expanded") === "true");
    await switchTo("Default");
    check("lanes: Atlas is still collapsed on return to Default", await lane.getAttribute("aria-expanded") === "false");
  }],
]);

const settings = page.locator("dialog.settings[open]");
const section = settings.locator("#profiles");
const flow = section.locator(".profile-flow");
const rowOf = (name) => section.locator(".profile-row", { has: page.locator(".profile-name", { hasText: new RegExp(`^${name}$`) }) });
const act = (name, label) => rowOf(name).locator("button", { hasText: label });
const focused = () => page.evaluate(() => document.activeElement?.dataset?.focus ?? document.activeElement?.tagName ?? "");
const sent = (command, action) => app.commands.filter((c) => c.command === command && (action === "token" ? c.confirm : c.action === action)).length;
const noticeHas = (text) => until(async () => (await section.locator(":scope > [role=status]").textContent()).includes(text), 3000);
const shot = async (name) => { if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `profiles-settings-${name}.png`) }); };
const gone = () => until(async () => (await flow.count()) === 0, 3000);
const inlineRows = () => flow.evaluate((panel, ids) => {
  const list = panel.closest(".profile-inline")?.previousElementSibling;
  const rows = [...(list?.querySelectorAll(".profile-row") ?? [])];
  const top = panel.getBoundingClientRect().top;
  return rows.length === ids.length && rows.every((row, i) => {
    const box = row.getBoundingClientRect();
    const buttons = [...row.querySelectorAll(".profile-actions button")];
    return row.dataset.id === ids[i] && box.height > 0 && box.bottom <= top
      && buttons.length === 3 && buttons.every((button) => button.getAttribute("aria-disabled") === "true");
  });
}, app.profiles.map((p) => p.id));
const pressRowActions = async () => {
  const before = app.switches.length + app.commands.length;
  for (const label of ["Switch", "Export", "Delete"]) {
    await act("work", label).click({ force: true });
  }
  return await flow.count() === 1 && app.switches.length + app.commands.length === before;
};
const profilesFit = () => section.evaluate((node) => {
  const box = node.getBoundingClientRect();
  return box.right <= innerWidth && node.scrollWidth <= node.clientWidth
    && [...node.querySelectorAll("button, h3, input")].every((n) => {
      if (!n.getClientRects().length) return true;
      const control = n.getBoundingClientRect();
      return control.left >= box.left - 0.5 && control.right <= box.right + 0.5;
    });
});
const fitsAtBothWidths = async () => {
  const wide = await profilesFit();
  await page.setViewportSize({ width: 560, height: 600 });
  try {
    return await profilesFit() && wide;
  } finally {
    await page.setViewportSize({ width: 720, height: 600 });
  }
};
// Resolves once the page has applied the list read under way, or one made now.
const readProfiles = () => page.evaluate(async () => { await (await import("/profile-menu.js")).refreshProfiles(); });
// Opens Settings and waits for the read that doing so starts, so that a later
// change of the catalog is not answered by it.
const openSettings = async () => {
  await page.locator("#settings-open").click();
  await section.locator(".profile-row").first().waitFor();
  await readProfiles();
};

await settle(check, [
  ["settings: the section, its rows and why an action is off", async () => {
    await page.locator("#settings-open").click();
    await settings.waitFor();
    await settings.locator(".settings-rail [data-section=profiles]").click();
    await section.locator(".profile-row").first().waitFor();
    check("settings: the rail link focuses the Profiles heading without a ring", await section.locator("#profiles-anchor").evaluate((node) =>
      node === document.activeElement && getComputedStyle(node).outlineStyle === "none"));
    check("settings: the intro describes separate boards", await section.locator(".profile-intro").textContent() === "Profiles maintain separate boards");
    check("settings: every profile is listed", await section.locator(".profile-row").count() === app.profiles.length);
    check("settings: only the current one is marked", await section.locator(".profile-current").count() === 1 && await rowOf("Default").locator(".profile-current").count() === 1);
    const off = async (name, label) => (await act(name, label).getAttribute("aria-disabled")) === "true";
    check("settings: the current one can be exported, not switched to or deleted", await off("Default", "Switch") && await off("Default", "Delete") && !(await off("Default", "Export")));
    check("settings: and says how to delete it", await rowOf("Default").getByText("To delete, switch to another profile first.", { exact: true }).count() === 1);
    check("settings: an unavailable one offers nothing and says why", await off("Old archive", "Switch") && await off("Old archive", "Export") && await off("Old archive", "Delete") && (await rowOf("Old archive").textContent()).includes("Its data is damaged"));
    await act("Default", "Delete").click({ force: true });
    check("settings: a disabled Delete does nothing", await flow.count() === 0 && sent("delete") === 0 && app.commands.length === 0);
    check("settings: long names and buttons fit at 720px and 560px", await fitsAtBothWidths());
    await shot("list");
  }],
  ["settings: create, its form kept across repaints, and cancel", async () => {
    await section.locator("[data-focus=profile-new]").click();
    const input = flow.locator("input");
    check("create: the name field has the focus", await input.evaluate((n) => n === document.activeElement));
    await input.fill("Half typ");
    await input.evaluate((n) => { n.marker = true; });
    app.profiles.push({ id: "p-new-elsewhere", name: "Elsewhere", available: true, reason: "" });
    await page.evaluate(() => dispatchEvent(new Event("focus")));
    await until(async () => (await settings.locator(".settings-rail [data-section=profiles] .badge").textContent()) === String(app.profiles.length), 3000);
    await page.waitForTimeout(300);
    check("create: a refresh keeps the field, its text and its focus", await input.evaluate((n) => n.marker === true && n === document.activeElement && n.value === "Half typ"));
    check("create: all rows stay above the form with their actions off", await inlineRows());
    check("create: row actions do nothing", await pressRowActions());
    await input.focus();
    check("create: the rows and form fit at 720px and 560px", await fitsAtBothWidths());
    const box = await settings.boundingBox();
    await page.mouse.click(Math.max(2, box.x / 2), 300);
    check("create: a click outside keeps what is typed", await flow.count() === 1);
    await page.keyboard.press("Escape");
    check("create: Escape cancels the form and keeps Settings open", await gone() && await settings.count() === 1 && await focused() === "profile-new");
    check("create: Escape restores row actions", await rowOf("work").locator("button[aria-disabled=true]").count() === 0);
    await section.locator("[data-focus=profile-new]").click();
    await flow.locator("button", { hasText: "Cancel" }).click();
    check("create: Cancel returns to the list", await gone() && await focused() === "profile-new");
  }],
  ["settings: import, cancelled, failed, retried", async () => {
    const start = () => section.locator("[data-focus=profile-import]").click();
    await start();
    check("import: the name step shows only the title, Name, Cancel and Choose folder", (await flow.innerText()).replace(/\s+/g, " ").trim() === "Import from a folder Name Cancel Choose folder…");
    check("import: all rows stay above the form with their actions off", await inlineRows());
    check("import: row actions do nothing", await pressRowActions());
    check("import: the rows and name form fit at 720px and 560px", await fitsAtBothWidths());
    const input = flow.getByRole("textbox", { name: "Name", exact: true });
    await input.focus();
    await page.keyboard.press("Enter");
    check("import: a blank name is refused, nothing sent", (await flow.locator(".profile-error").textContent()).includes("Enter a name") && app.commands.length === 0);
    await input.fill("work");
    await page.keyboard.press("Enter");
    check("import: a duplicate name is refused, nothing sent", (await flow.locator(".profile-error").textContent()).includes("already exists") && app.commands.length === 0);
    await page.keyboard.press("Escape");
    check("import: Escape at the name cancels", await gone() && await settings.count() === 1 && await focused() === "profile-import");
    await start();
    await flow.locator("input").fill("Imported");
    app.replies["import.choose"] = [200, { status: "cancelled" }];
    let finishChoosing;
    app.delay["import.choose"] = new Promise((resolve) => { finishChoosing = resolve; });
    try {
      await page.keyboard.press("Enter");
      await flow.getByRole("status").filter({ hasText: "Choose the folder in the Mac panel" }).waitFor();
      check("import: all rows stay above the folder chooser step with their actions off", await inlineRows());
    } finally {
      finishChoosing();
      delete app.delay["import.choose"];
    }
    await until(async () => (await flow.textContent()).includes("No folder was chosen"), 3000);
    check("import: a cancelled panel keeps the name and says so", await flow.locator("input").inputValue() === "Imported");
    app.replies["import.choose"] = [422, { error: "source_not_lunar", message: "This is not a Lunar folder." }];
    await page.keyboard.press("Enter");
    await until(async () => (await flow.textContent()).includes("not a Lunar folder"), 3000);
    check("import: a refused folder is explained", await flow.locator("input").count() === 1);
    await page.keyboard.press("Enter");
    await flow.locator(".profile-facts").waitFor();
    const review = await flow.textContent();
    check("import: the review shows the source, YOLO and independence", review.includes("/fixtures/old-board") && review.includes("YOLO") && review.includes("without asking") && review.includes("independent copy") && review.includes("trust"));
    check("import: Cancel has the focus", await focused() === "profile-cancel");
    check("import: all rows stay above the review with their actions off", await inlineRows());
    check("import: the rows and review fit at 720px and 560px", await fitsAtBothWidths());
    await shot("import-review");
    await page.keyboard.press("Enter");
    check("import: cancelling the review gives up the selection", await gone() && await until(async () => sent("import", "cancel") === 1, 2000) && sent("import", "confirm") === 0);
    check("import: Cancel restores row actions and focus", await rowOf("work").locator("button[aria-disabled=true]").count() === 0 && await focused() === "profile-import");
    await start();
    await flow.locator("input").fill("Imported");
    await page.keyboard.press("Enter");
    await flow.locator(".profile-facts").waitFor();
    app.replies["import.confirm"] = [500, { error: "import_failed", message: "The disk is full. Nothing was changed." }];
    await flow.locator("[data-focus=profile-confirm]").click();
    await until(async () => (await flow.textContent()).includes("disk is full"), 3000);
    check("import: a failed copy says why and can be retried", await flow.locator("input").inputValue() === "Imported" && app.active === "p-default");
    await page.keyboard.press("Enter");
    await flow.locator(".profile-facts").waitFor();
    app.delay["import.confirm"] = 700;
    const before = sent("import", "confirm");
    await flow.locator("[data-focus=profile-confirm]").click();
    check("import: all rows stay above the copying step with their actions off",
      (await flow.locator(".profile-status").textContent()) === "Copying…" && await inlineRows());
    await flow.locator("[data-focus=profile-confirm]").click({ force: true });
    await page.keyboard.press("Escape");
    await page.keyboard.press("Escape");
    await flow.locator("[data-focus=profile-cancel]").click({ force: true });
    await settings.locator(".dialog-strip .icon-button").click();
    check("import: while copying, nothing dismisses Settings or the panel", await settings.count() === 1 && await flow.count() === 1);
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    app.delay = {};
    await page.locator("#board .matrix").waitFor();
    check("import: one copy, and the window shows the new profile", sent("import", "confirm") === before + 1 && app.active.startsWith("p-imported-")
      && await until(async () => (await button(page).getAttribute("title")) === "Imported profile", 5000));
  }],
  ["settings: export the current profile", async () => {
    await page.locator("#settings-open").click();
    await section.locator(".profile-row").first().waitFor();
    const start = () => act("Imported", "Export").click();
    const choose = flow.locator("[data-focus=profile-choose]");
    const status = flow.locator(".profile-status");
    await start();
    check("export: the first step shows only the title and buttons before choosing",
      await flow.locator("h3").textContent() === "Export “Imported”"
      && (await flow.locator("button").allTextContents()).join("|") === "Cancel|Choose destination folder…"
      && await flow.locator("p:visible").count() === 0 && sent("export", "choose") === 0
      && await focused() === "profile-choose");
    await shot("export-intro");
    await flow.locator("button", { hasText: "Cancel" }).click();
    check("export: cancel before the panel sends nothing", await gone() && sent("export", "choose") === 0 && (await focused()).startsWith("profile-export:"));
    await start();
    const commandsBeforeEscape = app.commands.length;
    await page.keyboard.press("Escape");
    check("export: Escape before the panel sends nothing", await gone() && app.commands.length === commandsBeforeEscape);
    await start();
    app.replies["export.choose"] = [200, { status: "cancelled" }];
    await choose.click();
    await choose.waitFor();
    check("export: a cancelled panel shows only the cancellation message below the title",
      await status.textContent() === "No folder was chosen. Nothing was copied."
      && await flow.locator("p:visible").count() === 1 && await focused() === "profile-choose");
    await shot("export-intro-cancelled");
    check("export: the current profile is sent as saved", app.commands.findLast((c) => c.command === "export").saved === true);
    app.replies["export.choose"] = [500, { error: "export_failed", message: "The destination is unavailable." }];
    await choose.click();
    await choose.waitFor();
    check("export: a chooser error is shown on the first step", (await status.textContent()).includes("The destination is unavailable."));
    await choose.click();
    await flow.locator(".profile-path").waitFor();
    check("export: the new folder is previewed, Cancel focused", (await flow.locator(".profile-path").textContent()) === "/fixtures/out/Lunar export - X" && await focused() === "profile-cancel");
    check("export: server notes appear before copying", (await flow.textContent()).includes("The copy holds private prompts.") && sent("export", "confirm") === 0);
    app.replies["export.confirm"] = [409, { error: "profile_live_runs", message: "Some agents are still running, idle ones included.", retry: true }];
    await flow.locator("[data-focus=profile-confirm]").click();
    await until(async () => (await flow.textContent()).includes("still running"), 3000);
    check("export: live agents are explained and it can be tried again", (await flow.locator("[data-focus=profile-confirm]").textContent()) === "Try again");
    await flow.locator("[data-focus=profile-confirm]").click();
    await until(async () => (await flow.textContent()).includes("Exported to:"), 3000);
    check("export: reports the exact path", (await flow.locator(".profile-path").textContent()) === "/fixtures/out/Lunar export - X" && await focused() === "profile-done");
    await shot("export-done");
    await page.keyboard.press("Enter");
    check("export: Done returns to the list", await gone() && app.active.startsWith("p-imported-"));
    await start();
    await flow.locator("[data-focus=profile-choose]").click();
    await flow.locator(".profile-path").waitFor();
    const before = sent("export", "cancel");
    await page.keyboard.press("Escape");
    check("export: Escape at the preview gives up the selection", await gone() && await until(async () => sent("export", "cancel") === before + 1, 2000));
    await start();
    await flow.locator("[data-focus=profile-choose]").click();
    await flow.locator(".profile-path").waitFor();
    await settings.locator(".dialog-strip .icon-button").click();
    check("export: closing Settings gives it up too", await until(async () => (await settings.count()) === 0 && sent("export", "cancel") === before + 2, 2000));
  }],
  ["settings: delete", async () => {
    await page.locator("#settings-open").click();
    await section.locator(".profile-row").first().waitFor();
    const confirm = flow.locator("[data-focus=profile-confirm]");
    app.replies["delete.choose"] = [409, { error: "profile_busy" }];
    await act("work", "Delete").click();
    check("delete: live agents are explained before any question", await noticeHas("idle ones included") && await gone());
    await act("work", "Delete").focus();
    await page.keyboard.press("Enter");
    await until(async () => (await confirm.getAttribute("aria-disabled")) === null, 3000);
    const text = await flow.textContent();
    check("delete: names the profile, the permanent loss and what is kept", text.includes("“work”") && text.includes("can’t be undone") && text.includes("Folders and exports remain"));
    check("delete: Cancel has the focus", await focused() === "profile-cancel");
    await shot("delete");
    await page.keyboard.press("Enter");
    check("delete: Enter cancels", await gone() && sent("delete", "token") === 0 && (await focused()) === "profile-delete:p-work");
    await page.keyboard.press("Enter");
    await flow.waitFor();
    await page.keyboard.press("Escape");
    check("delete: Escape cancels", await gone() && await settings.count() === 1 && sent("delete", "token") === 0);
    await act("work", "Delete").click();
    await flow.waitFor();
    await settings.locator(".dialog-strip .icon-button").click();
    check("delete: closing Settings deletes nothing", await settings.count() === 0 && sent("delete", "token") === 0 && app.profiles.some((p) => p.name === "work"));
    await page.locator("#settings-open").click();
    await act("work", "Delete").click();
    check("delete: a double click does not confirm", await (async () => {
      await until(async () => (await confirm.getAttribute("aria-disabled")) === null, 3000);
      await confirm.dispatchEvent("click", { detail: 2 });
      await page.waitForTimeout(100);
      return sent("delete", "token") === 0;
    })());
    app.replies["delete.confirm"] = [500, { error: "delete_failed" }];
    await confirm.click();
    check("delete: a failure says so and nothing is gone", await noticeHas("couldn’t finish deleting") && await gone() && await rowOf("work").count() === 1);
    const orphanWarning = [200, { confirm: "token-1", expires_in: 60, orphan_cleanup: true }];
    const confirmsBefore = sent("delete", "token");
    app.replies["delete.choose"] = orphanWarning;
    await act("work", "Delete").click();
    const abandon = flow.getByRole("checkbox", { name: "Abandon remote cleanup" });
    await abandon.waitFor();
    check("delete: orphan cleanup warns and requires opt-in", (await flow.textContent()).includes("sessions may still be running")
      && await confirm.getAttribute("aria-disabled") === "true");
    await flow.locator("[data-focus=profile-cancel]").click();
    check("delete: cancelling orphan abandonment preserves the profile", await gone()
      && sent("delete", "token") === confirmsBefore && await rowOf("work").count() === 1);
    app.replies["delete.choose"] = orphanWarning;
    await act("work", "Delete").click();
    await abandon.check();
    await confirm.click();
    check("delete: sends the explicit orphan cleanup opt-in", app.commands.findLast((c) => c.command === "delete")?.abandon_orphans === true
      || await until(async () => app.commands.findLast((c) => c.command === "delete")?.abandon_orphans === true, 2000));
    check("delete: a retry deletes, and the list, badge and focus follow", await noticeHas("was deleted") && await rowOf("work").count() === 0
      && (await settings.locator(".settings-rail [data-section=profiles] .badge").textContent()) === String(app.profiles.length) && await focused() === "profiles-anchor");
  }],
  ["settings: live agents turn Delete and Export off until they end", async () => {
    if (await settings.count()) await settings.locator(".dialog-strip .icon-button").click();
    await openSettings();
    const off = async (name, label) => (await act(name, label).getAttribute("aria-disabled")) === "true";
    const current = app.profiles.find((p) => p.id === app.active);
    const other = app.profiles.find((p) => p.name === "Client 03");
    current.liveAgents = other.liveAgents = true;
    const refresh = () => page.evaluate(() => dispatchEvent(new Event("focus")));
    await refresh();
    check("live: an inactive profile offers Switch only, and says why", await until(async () => await off("Client 03", "Delete"), 3000) && await off("Client 03", "Export")
      && !(await off("Client 03", "Switch")) && (await rowOf("Client 03").textContent()).includes("idle ones included"));
    check("live: the current one cannot be exported", await off(current.name, "Export") &&
      await rowOf(current.name).getByText("End all agents before exporting. To delete, switch to another profile first.", { exact: true }).count() === 1);
    const before = app.commands.length;
    await act("Client 03", "Delete").click({ force: true });
    await act(current.name, "Export").click({ force: true });
    check("live: neither starts a flow", await flow.count() === 0 && app.commands.length === before);
    current.liveAgents = other.liveAgents = false;
    await refresh();
    check("live: they are offered again once the agents end", await until(async () => !(await off("Client 03", "Delete")), 3000)
      && !(await off("Client 03", "Export")) && !(await off(current.name, "Export")));
    await settings.locator(".dialog-strip .icon-button").click();
  }],
  ["settings: a press and the focus survive late updates", async () => {
    await openSettings();
    const remove = act("Client 03", "Delete");
    await remove.scrollIntoViewIfNeeded();
    await remove.evaluate((n) => { n.marker = true; });
    const before = app.commands.length;
    const box = await remove.boundingBox();
    await page.mouse.move(box.x + box.width / 2, box.y + box.height / 2);
    await page.mouse.down();
    // Another row changes while the pointer is down.
    app.profiles.find((p) => p.name === "Client 02").available = false;
    app.profiles.find((p) => p.name === "Client 02").reason = "busy";
    await page.evaluate(() => dispatchEvent(new Event("focus")));
    check("press: another row is repainted meanwhile", await until(async () => (await rowOf("Client 02").textContent()).includes("In use"), 3000));
    check("press: the button is the same node", await remove.evaluate((n) => n.marker === true));
    await page.mouse.up();
    check("press: and releasing on it asks", await until(async () => app.commands.length === before + 1, 2000));
    await flow.waitFor();
    await page.keyboard.press("Escape");
    await gone();
    app.profiles.find((p) => p.name === "Client 02").available = true;
    app.profiles.find((p) => p.name === "Client 02").reason = "";

    app.delay["export.choose"] = 1200;
    await act("Client 03", "Export").click();
    await flow.locator("[data-focus=profile-choose]").click();
    await settings.locator(".settings-rail [data-section=runtimes]").click();
    const elsewhere = await focused();
    await flow.locator(".profile-path").waitFor({ state: "attached" });
    check("focus: a late preview does not take it from another section", elsewhere !== "profile-cancel" && await focused() === elsewhere, `${elsewhere} -> ${await focused()}`);
    app.delay = {};
    await settings.locator(".dialog-strip .icon-button").click();
  }],
  ["settings: a read under way does not undo a deletion", async () => {
    app.profiles.push({ id: "p-stale", name: "stale", available: true, reason: "" });
    await openSettings();
    await act("stale", "Delete").click();
    const confirm = flow.locator("[data-focus=profile-confirm]");
    await until(async () => (await confirm.getAttribute("aria-disabled")) === null, 3000);
    let release;
    app.holdList = new Promise((resolve) => { release = resolve; });
    const lists = app.lists;
    await page.evaluate(() => dispatchEvent(new Event("focus")));
    check("overlap: a read is under way", await until(async () => app.lists === lists + 1, 2000));
    await confirm.click();
    check("overlap: the deletion is reported with the profile gone", await noticeHas("was deleted") && await rowOf("stale").count() === 0);
    release();
    await page.waitForTimeout(300);
    check("overlap: and the older answer does not bring it back", await rowOf("stale").count() === 0
      && (await settings.locator(".settings-rail [data-section=profiles] .badge").textContent()) === String(app.profiles.length));
  }],
  ["settings: an export leaves no maintenance behind", async () => {
    await settings.locator(".dialog-strip .icon-button").click();
    await openSettings();
    const target = app.profiles.find((p) => p.name === "Client 04");
    const enabled = async () => {
      for (const label of ["Switch", "Export", "Delete"]) {
        if ((await act("Client 04", label).getAttribute("aria-disabled")) === "true") return false;
      }
      return !(await rowOf("Client 04").textContent()).includes("maintenance");
    };
    // The list is read while the copy holds the board, which is free again
    // before the copy is answered.
    const copyDuringRead = async () => {
      app.delay["export.confirm"] = 1500;
      const before = sent("export", "confirm");
      await flow.locator("[data-focus=profile-confirm]").click();
      await until(async () => sent("export", "confirm") === before + 1, 2000);
      Object.assign(target, { available: false, reason: "maintenance" });
      await readProfiles();
      Object.assign(target, { available: true, reason: "" });
    };
    const preview = async () => {
      await act("Client 04", "Export").click();
      await flow.locator("[data-focus=profile-choose]").click();
      await flow.locator(".profile-path").waitFor();
    };
    await preview();
    await copyDuringRead();
    await flow.locator("[data-focus=profile-done]").click();
    check("export: the row is free again after a copy", await until(enabled, 3000));
    await preview();
    app.replies["export.confirm"] = [409, { error: "profile_busy", message: "Try again in a moment.", retry: true }];
    await copyDuringRead();
    await until(async () => (await flow.textContent()).includes("Try again in a moment."), 3000);
    await flow.locator("[data-focus=profile-cancel]").click();
    check("export: and after a refusal", await until(enabled, 3000));
    app.delay = {};
  }],
  ["settings: switch from a row", async () => {
    if (await settings.count()) await settings.locator(".dialog-strip .icon-button").click();
    await openSettings();
    app.switchReply = [409, { error: "profile_unavailable" }];
    await act("Default", "Switch").click();
    check("switch: a refusal stays, says why and keeps the focus", await noticeHas("stayed on this profile") && await settings.count() === 1 && (await focused()) === "profile-switch:p-default");
    await act("Default", "Switch").click();
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await page.locator("#board .matrix").waitFor();
    check("switch: and switches on retry", app.active === "p-default" && await until(async () => (await button(page).getAttribute("title")) === "Default profile", 5000));
  }],
  ["settings: create opens the new board", async () => {
    await page.locator("#settings-open").click();
    await section.locator("[data-focus=profile-new]").click();
    await flow.locator("input").fill("From Settings");
    const before = app.creates.length;
    await page.keyboard.press("Enter");
    await page.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await page.locator("#board .matrix").waitFor();
    check("create: one profile, shown in the same window", app.creates.length === before + 1
      && await until(async () => (await button(page).getAttribute("title")) === "From Settings profile", 5000));
  }],
]);

const authPage = await context.newPage();
watch(authPage);
await settle(check, [
  ["settings: a running sign-in stops Create and Import, and they retry once it ends", async () => {
    app.auth = { starts: [], cancels: 0 };
    const open = async () => {
      await authPage.goto(`${base}/?signin=1`);
      await authPage.locator("#board .matrix").waitFor();
      await button(authPage).waitFor();
      await authPage.locator("#settings-open").click();
      const dialog = authPage.locator("dialog.settings[open]");
      await dialog.waitFor();
      const profiles = dialog.locator("#profiles");
      await profiles.locator(".profile-row").first().waitFor();
      return { dialog, profiles };
    };
    const beginSignIn = async (dialog) => {
      const before = app.auth.starts.length;
      await dialog.locator(".settings-rail [data-section=runtimes]").click();
      await dialog.locator('.runtime-row[data-id=codex] button[aria-label="Sign in Codex"]').click();
      await dialog.locator("[data-focus=login-open]").click();
      await until(async () => app.auth.starts.length === before + 1, 3000);
      await until(async () => (await dialog.locator(".login-step").textContent()).includes("A sign-in is waiting."), 3000);
    };
    const endSignIn = async (dialog) => {
      const before = app.auth.cancels;
      await dialog.locator(".settings-rail [data-section=runtimes]").click();
      await dialog.locator("[data-focus=login-cancel]").click();
      await until(async () => app.auth.cancels === before + 1, 3000);
      await until(async () => (await dialog.locator(".login").count()) === 0, 3000);
      // The sign-in finishes cancelling in the background; the row is offered again once it has.
      await until(async () => {
        const b = dialog.locator('.runtime-row[data-id=codex] button[aria-label="Sign in Codex"]');
        return await b.count() === 1 && await b.getAttribute("aria-disabled") !== "true";
      }, 5000);
    };
    let { dialog, profiles } = await open();
    await beginSignIn(dialog);
    await dialog.locator(".settings-rail [data-section=profiles]").click();
    await profiles.locator("[data-focus=profile-new]").click();
    let flow = profiles.locator(".profile-flow");
    await flow.locator("input").fill("Blocked create");
    const createsBefore = app.creates.length;
    const switchesBefore = app.switches.length;
    const activeBefore = app.active;
    await flow.locator("input").press("Enter");
    await until(async () => (await flow.locator(".profile-status").textContent()).includes("A runtime sign-in is still open"), 3000);
    check("sign-in first: Create is refused before making a profile, keeps the name, and changes nothing",
      (await flow.locator(".profile-status").textContent()).includes("No profile was created.")
      && app.creates.length === createsBefore && app.switches.length === switchesBefore && app.active === activeBefore
      && await flow.locator("input").inputValue() === "Blocked create");
    await endSignIn(dialog);
    await dialog.locator(".settings-rail [data-section=profiles]").click();
    check("sign-in first: the creation form and name stay for retry", await flow.count() === 1 && await flow.locator("input").inputValue() === "Blocked create");
    await flow.locator("input").press("Enter");
    await authPage.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await authPage.locator("#board .matrix").waitFor();
    check("sign-in first: Create retries after the sign-in ends and opens the new profile",
      app.creates.length === createsBefore + 1 && app.active !== activeBefore
      && await until(async () => (await button(authPage).getAttribute("title")) === "Blocked create profile", 5000));

    ({ dialog, profiles } = await open());
    await beginSignIn(dialog);
    await dialog.locator(".settings-rail [data-section=profiles]").click();
    await profiles.locator("[data-focus=profile-import]").click();
    flow = profiles.locator(".profile-flow");
    await flow.locator("input").fill("Blocked import");
    await flow.locator("input").press("Enter");
    await flow.locator(".profile-facts").waitFor();
    const confirmsBefore = sent("import", "confirm");
    const switchesBeforeImport = app.switches.length;
    const activeBeforeImport = app.active;
    await flow.locator("[data-focus=profile-confirm]").click();
    await until(async () => (await flow.locator(".profile-status").textContent()).includes("A runtime sign-in is still open"), 3000);
    check("sign-in first: Import is refused before copying, keeps its review, and changes nothing",
      (await flow.locator(".profile-status").textContent()).includes("Nothing was imported.")
      && sent("import", "confirm") === confirmsBefore && app.switches.length === switchesBeforeImport
      && app.active === activeBeforeImport && await flow.locator(".profile-facts").count() === 1);
    await endSignIn(dialog);
    await dialog.locator(".settings-rail [data-section=profiles]").click();
    await flow.locator("[data-focus=profile-confirm]").click();
    await authPage.waitForEvent("load", { timeout: 5000 }).catch(() => {});
    await authPage.locator("#board .matrix").waitFor();
    check("sign-in first: Import retries after the sign-in ends and opens the imported profile",
      sent("import", "confirm") === confirmsBefore + 1 && app.active !== activeBeforeImport
      && await until(async () => (await button(authPage).getAttribute("title")) === "Blocked import profile", 5000));

    ({ dialog, profiles } = await open());
    await dialog.locator(".settings-rail [data-section=profiles]").click();
    await profiles.locator("[data-focus=profile-import]").click();
    flow = profiles.locator(".profile-flow");
    await flow.locator("input").fill("Deferred import");
    await flow.locator("input").press("Enter");
    await flow.locator(".profile-facts").waitFor();
    let finishImport;
    app.delay["import.confirm"] = new Promise((resolve) => { finishImport = resolve; });
    app.replies["import.confirm"] = [500, { error: "import_failed", message: "The disk is full. Nothing was changed." }];
    const startsBefore = app.auth.starts.length;
    try {
      await flow.locator("[data-focus=profile-confirm]").click();
      await dialog.locator(".settings-rail [data-section=runtimes]").click();
      await dialog.locator('.runtime-row[data-id=codex] button[aria-label="Sign in Codex"]').click();
      await dialog.locator("[data-focus=login-open]").click();
      await until(async () => (await dialog.locator(".login-step").textContent()).includes("Sign-in starts once the new profile is ready."), 3000);
      check("import first: a sign-in asked during the copy waits and starts no flow yet",
        app.auth.starts.length === startsBefore && await dialog.locator(".login-step").textContent().then((t) => t.includes("Sign-in starts once the new profile is ready.")));
    } finally {
      finishImport();
    }
    await until(async () => app.auth.starts.length === startsBefore + 1, 5000);
    await until(async () => (await dialog.locator(".login-step").textContent()).includes("A sign-in is waiting."), 3000);
    check("import first: the sign-in starts once the failed import settles, and the name stays for retry",
      app.auth.starts.length === startsBefore + 1 && await profiles.locator(".profile-flow input").inputValue() === "Deferred import"
      && (await profiles.locator(".profile-flow .profile-status").textContent()).includes("The disk is full"));
    await endSignIn(dialog);
    app.delay = {};
    await dialog.locator(".dialog-strip .icon-button").click();
  }],
]);

check("no page errors", errors.length === 0, errors.join("\n"));
await browser.close();
await lunar.stop();
rmSync(data, { recursive: true, force: true });
finish();

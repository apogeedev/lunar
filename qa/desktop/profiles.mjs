// Several profiles in the packaged Mac app: an existing single board upgraded,
// the header's profile button and menu, switching, agents and notifications of
// the boards not shown, drafts and late writes, cold and second launches, and
// Quit with work queued on two boards. See README.md.
//   node qa/desktop/profiles.mjs [--fail=timeout|interrupt]
import { execFileSync } from "node:child_process";
import { cpSync, existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { processesNaming, reporter, startLunar, tmuxSocket, until } from "../smoke/harness.mjs";
import { badgeColor } from "../../cmd/lunar/web/profile-model.js";
import { alive, checkout, commandOf, Desktop, inAgent, listeners, unsupported } from "./harness.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
const args = process.argv.slice(2);
const fail = args[0]?.match(/^--fail=(timeout|interrupt)$/)?.[1];
if (args.length > 1 || (args.length && !fail)) {
  console.error("usage: node qa/desktop/profiles.mjs [--fail=timeout|interrupt]");
  process.exit(2);
}
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check: report, finish } = reporter();
let failures = 0;
const check = (name, ok, detail) => { if (!ok) failures++; report(name, ok, detail); };
// Set once an asked-for failure is about to be made, after a setup without one.
let injected = false;
const step = (name) => console.log(`\n${name}`);
const evidence = (text) => console.log(`       ${text}`);
const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));
// Long enough for the notification watchers, or a delivery that should not
// happen, to have shown themselves.
const quiet = 5000;

// What the page shows.
const meta = (app, name) => app.evaluate((n) => document.querySelector(`meta[name="${n}"]`)?.content ?? null, name);
const hash = (app) => app.evaluate(() => location.hash);
const value = (app, selector) => app.evaluate((s) => document.querySelector(s)?.value ?? null, selector);
const lanes = (app) => app.evaluate(() => [...document.querySelectorAll("section.lane")].map((node) => node.getAttribute("aria-label")).join("|"));
const dialogs = (app) => app.evaluate(() => [...document.querySelectorAll("dialog[open]")].map((node) => node.classList[0]).join());
const session = async (app) => ({ "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token });
const profiles = async (app) => (await app.request("GET", "/api/desktop/profiles", { headers: await session(app) })).body;
const readRun = async (app, card) => (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body;
const watchErrors = (app) => app.evaluate(() => {
  if (window.qaErrors) return;
  const errors = window.qaErrors = [];
  window.addEventListener("error", (event) => errors.push(String(event.message)));
  window.addEventListener("unhandledrejection", (event) => errors.push(String(event.reason)));
});
const noPageErrors = async (app) => {
  const errors = await app.evaluate(() => window.qaErrors ?? []);
  if (errors.length) check("no page errors", false, errors.join("; "));
};

// Waits until the page is that of the board `id`, loaded.
async function shows(app, id, ms = 30000) {
  await app.wait("the board of the profile", (profile) => document.querySelector('meta[name="lunar-profile"]')?.content === profile
    && document.documentElement.dataset.profileReady === "true", id, ms);
  await watchErrors(app);
}

// The profile button in the Overview header, when it is on screen.
const button = (app, fn = "click") => app.evaluate((what) => {
  const node = [...document.querySelectorAll("button.profile-button")].find((b) => b.checkVisibility());
  if (!node) return null;
  if (what === "click") node.click();
  if (what === "focus") node.focus();
  const badge = node.querySelector(".profile-badge");
  const box = node.getBoundingClientRect();
  const others = [...node.closest("header").querySelectorAll("button, a")].filter((b) => b !== node && b.checkVisibility() && !b.closest(".menu"));
  return {
    title: node.title, label: node.getAttribute("aria-label"), text: badge?.textContent, color: badge && getComputedStyle(badge).backgroundColor,
    expanded: node.getAttribute("aria-expanded"), focused: document.activeElement === node, last: others.every((b) => b.getBoundingClientRect().right <= box.left + 1),
  };
}, fn);
const menu = (app) => app.evaluate(() => [...document.querySelectorAll(".profile-menu:popover-open [role=option]")].map((node) => ({
  value: node.dataset.value, label: node.querySelector(".menu-label").textContent, checked: node.getAttribute("aria-selected") === "true",
  highlighted: node.classList.contains("active"), badge: node.querySelector(".profile-badge")?.textContent ?? "",
})));

// A posted key is handled after the driver has answered: nothing else may be
// touched before the menu is gone, or the Escape closes what was opened since.
const menuClosed = (app) => until(async () => {
  const b = await button(app, "read");
  return b.expanded === "false" && b.focused && (await menu(app)).length === 0;
}, 5000);

async function choose(app, id) {
  await noPageErrors(app);
  await app.wait("the profile button", () => [...document.querySelectorAll("button.profile-button")].some((b) => b.checkVisibility()));
  await button(app);
  await app.click(`.profile-menu:popover-open [data-value="profile:${id}"]`);
}
async function switchTo(app, id) {
  await choose(app, id);
  await shows(app, id);
}

const rgb = (hex) => `rgb(${[1, 3, 5].map((i) => Number.parseInt(hex.slice(i, i + 2), 16)).join(", ")})`;

// Command-W and posted keys go to the key window, which an app opened behind
// others has not.
async function front(desktop, app) {
  if (!(await app.window()).key) await desktop.reopen();
  if (!(await until(async () => (await app.window()).key === 1, 10000))) throw new Error(`the window did not become key: ${JSON.stringify(await app.window())}`);
}
async function hide(app) {
  await app.commandW();
  check("Command-W hides the window", await until(async () => (await app.window()).visible === 0, 10000), JSON.stringify(await app.window()));
}

// The app's processes, leaving out those in the agent's role.
const appProcesses = (desktop) => desktop.processes().filter((pid) => commandOf(pid) === desktop.binary && !inAgent(pid));
const noListener = (desktop, when) => {
  const pids = desktop.processes();
  const open = pids.length ? listeners(pids) : [];
  check(`no process of the run listens on a TCP port (${when})`, open.length === 0, open.join());
};

const readTurns = (file) => { try { return readFileSync(file, "utf8").trim().split("\n").map((line) => JSON.parse(line)); } catch { return []; } };
const delivered = (run, ...texts) => JSON.stringify(readTurns(run.record)) === JSON.stringify(texts);
const notices = (desktop) => readTurns(join(desktop.notices, "log.jsonl"));
const shown = (desktop) => notices(desktop).filter((entry) => entry.op === "deliver");
// A click on the recorded notification, reporting only what it carries.
const clickOn = (app, entry) => app.notificationClick(entry.card, entry.run, entry.profile);
// Whether the click opened the conversation of exactly that run, `said` being in it.
async function opens(app, name, entry, said, ms = 10000) {
  await shows(app, entry.profile);
  const want = `#conversation=${entry.card}&run=${entry.run}`;
  const read = () => app.evaluate(() => ({ hash: location.hash, card: document.querySelector(".conversation .card-link")?.textContent ?? null, text: document.querySelector(".conversation")?.textContent ?? "" }));
  let page;
  const found = await until(async () => { page = await read(); return page.hash === want && page.card === entry.card && page.text.includes(said); }, ms);
  check(name, found, `wanted ${want} with "${said}", got ${page?.hash} of ${page?.card}`);
}

async function newCard(app, project, text) {
  const lane = `section.lane[aria-label="${project}"]`;
  if (!(await app.evaluate((s) => Boolean(document.querySelector(s)), lane))) {
    await app.click(".add-project");
    await app.fill("#project-name", project);
    await app.evaluate(() => document.querySelector("form.new-project").requestSubmit());
  }
  const before = await app.evaluate(() => [...document.querySelectorAll(".card-open")].map((n) => n.dataset.id));
  await app.click(`${lane} .new-card-button`);
  await app.fill("#card-prompt", text);
  await app.click("dialog.new-card button[type=submit]");
  await app.wait("the new card", (n) => !document.querySelector("dialog.new-card") && document.querySelectorAll(".card-open").length > n, before.length);
  return app.evaluate((old) => [...document.querySelectorAll(".card-open")].map((n) => n.dataset.id).find((id) => !old.includes(id)), before);
}

// Starts the fixture agent on the card, through the launcher, in a real tmux pane
// of the board's own server.
async function launchAgent(desktop, app, root, card, prompt) {
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [role=option][data-value="add"]');
  await app.chooseFolder(desktop.folder);
  await app.wait("the chosen folder", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, desktop.folder);
  await app.fill("#launch-prompt", prompt);
  await app.wait("the runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude", null, 30000);
  await app.click("dialog.launcher .launch-send", 30000);
  await app.wait("the composer", () => document.querySelector(".composer .send")?.getAttribute("aria-label") === "Send", null, 30000);
  const run = await readRun(app, card);
  const agent = { card, id: run.id, root, record: join(root, "fixture-runs", `${run.id}.jsonl`), prompt };
  if (!(await until(() => delivered(agent, prompt), 20000))) throw new Error(`the agent did not get its prompt: ${JSON.stringify(readTurns(agent.record))}`);
  return agent;
}

const panes = (root) => {
  const { TMUX, TMUX_PANE, ...clean } = process.env;
  try {
    return execFileSync("tmux", ["-S", tmuxSocket(root), "list-panes", "-a", "-F", "#{pid} #{pane_id} #{pane_pid} #{pane_dead}"], { env: clean, encoding: "utf8", timeout: 5000, stdio: ["ignore", "pipe", "ignore"] }).trim();
  } catch { return ""; }
};

async function queue(app, text) {
  await app.wait("the Queue button", () => document.querySelector(".composer .send")?.getAttribute("aria-label") === "Queue", null, 20000);
  await app.fill(".composer textarea", text);
  await app.click(".composer .send");
  await app.wait("the queued message", (t) => document.querySelector('.input-slot[data-slot="queue"] .typed')?.textContent === t, text);
}
const conversation = async (app, card) => {
  await app.openConversation(card);
  await app.wait("the conversation", (id) => document.querySelector(".conversation .card-link")?.textContent === id && document.querySelector(".composer textarea"), card, 20000);
};
const overview = async (app) => {
  await app.evaluate(() => document.querySelector("nav a").click());
  await app.wait("the Overview", () => location.hash === "" && !document.querySelector(".conversation"));
};
async function newCardText(app, lane) {
  await app.click(`section.lane[aria-label="${lane}"] .new-card-button`);
  await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
  await sleep(500);
  const text = await value(app, "#card-prompt");
  await app.key("Escape");
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  return text;
}
async function launcherText(app, card, text) {
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await app.wait("the launcher", () => document.querySelector("#launch-prompt:not([readonly])") !== null);
  if (text !== undefined) await app.fill("#launch-prompt", text);
  await sleep(500);
  const found = await value(app, "#launch-prompt");
  await app.key("Escape");
  await app.wait("the launcher to close", () => !document.querySelector("dialog.launcher"));
  if (await app.evaluate(() => Boolean(document.querySelector("dialog.card-detail[open]")))) await app.click("dialog.card-detail .card-close");
  await app.wait("no dialog", () => !document.querySelector("dialog[open]"));
  return found;
}

// An existing board of the builds before profiles: the data root as the command
// line left it, with a project, a card and an ended run.
async function legacy(desktop, cli, seed) {
  step("An existing single board, made by the command line");
  const server = await startLunar(desktop.data, { PATH: `${desktop.tools}:/usr/bin:/bin`, HOME: desktop.home, TMPDIR: process.env.TMPDIR ?? "/tmp" }, "127.0.0.1:0", cli);
  const post = async (path, body) => {
    const response = await fetch(`${server.url}${path}`, { method: "POST", headers: { "Content-Type": "application/json" }, body: JSON.stringify(body), signal: AbortSignal.timeout(10000) });
    if (!response.ok) throw new Error(`${path}: ${response.status} ${await response.text()}`);
    return response.json();
  };
  let card;
  try {
    const project = await post("/api/projects", { name: "Legacy" });
    card = (await post("/api/cards", { project: project.slug, prompt: "A card from before profiles" })).id;
    const page = await (await fetch(server.url, { signal: AbortSignal.timeout(10000) })).text();
    check("the command line's page is bound to no profile", !/lunar-binding|lunar-profile/.test(page));
    const platform = await (await fetch(`${server.url}/platform.js`, { signal: AbortSignal.timeout(10000) })).text();
    check("and has the browser's platform, which draws no profile controls", platform.includes('export const host = "browser"'));
    const answers = [];
    for (const [method, path] of [["GET", "/api/desktop/profiles"], ["POST", "/api/desktop/profiles"], ["POST", "/api/desktop/profiles/commands/switch"]]) {
      answers.push((await fetch(`${server.url}${path}`, { method, signal: AbortSignal.timeout(10000) })).status);
    }
    check("it serves no profiles API", answers.every((status) => status === 404 || status === 405), answers.join());
  } finally { await server.stop(); }
  const run = seed(desktop.data, "start", card);
  seed(desktop.data, "end", run);
  return { card, run };
}

async function upgrade(desktop, app, old) {
  step("The upgrade: the existing board is Default, its history kept");
  await app.wait("the old card", (id) => Boolean(document.querySelector(`.card-open[data-id="${id}"]`)), old.card, 20000);
  const list = await profiles(app);
  check("one profile, named Default, shown", list.profiles.length === 1 && list.profiles[0].name === "Default" && list.active === list.profiles[0].id, JSON.stringify(list));
  const id = list.active;
  await shows(app, id);
  await app.click(`.card-open[data-id="${old.card}"]`);
  check("its ended run is in the card's history", await until(() => app.evaluate((run) => Boolean(document.querySelector(`dialog.card-detail .history a[href*="run=${run}"]`)), old.run), 10000));
  await app.click("dialog.card-detail .card-close");
  await app.wait("no dialog", () => !document.querySelector("dialog[open]"));
  await app.wait("the profile button", () => [...document.querySelectorAll("button.profile-button")].some((b) => b.checkVisibility()));
  return id;
}

async function headerAndForm(desktop, app, main) {
  step("The header's badge, menu and creation form, by keyboard");
  await front(desktop, app);
  let badge = await button(app, "read");
  check("a badge D at the far right, with the name as tooltip and label", badge.text === "D" && badge.title === "Default profile" && badge.label === "Default profile" && badge.last, JSON.stringify(badge));
  check("in the colour its name hashes to", badge.color === rgb(badgeColor("Default")), `${badge.color} ${rgb(badgeColor("Default"))}`);
  await button(app, "focus");
  await app.key("Enter");
  check("Return on the button opens the menu", await until(async () => (await menu(app)).length > 0, 5000));
  let items = await menu(app);
  check("Default is checked, and the last action is Create new profile...", items.length === 2 && items[0].label === "Default" && items[0].checked && items[0].badge === "D"
    && items[1].label === "Create new profile..." && !items[1].checked, JSON.stringify(items));
  await app.key("ArrowDown");
  check("↓ moves the highlight", await until(async () => (await menu(app))[1]?.highlighted, 5000));
  await app.key("Escape");
  check("Escape closes the menu and returns the focus", await menuClosed(app));

  const open = async () => {
    await app.key("Enter");
    await app.wait("the menu", () => Boolean(document.querySelector(".profile-menu:popover-open")));
    await app.key("ArrowDown");
    await app.key("Enter");
    await app.wait("the form, focused", () => document.activeElement?.matches("dialog.profile-create input"));
  };
  const error = () => app.evaluate(() => document.querySelector("dialog.profile-create .profile-error")?.textContent ?? null);
  await open();
  await app.key("Enter");
  check("a blank name is refused in the form", await until(async () => (await error()) === "Enter a name for the profile.", 5000), await error());
  await app.type("default");
  await app.key("Enter");
  check("so is a duplicate, whatever its case", await until(async () => (await error()) === "A profile with that name already exists.", 5000), await error());
  check("and the text stays", (await value(app, "dialog.profile-create input")) === "default");
  await app.fill("dialog.profile-create input", "x".repeat(65));
  await app.key("Enter");
  check("so is a name too long", await until(async () => (await error())?.startsWith("Use at most 64"), 5000), await error());
  check("no profile was made", (await profiles(app)).profiles.length === 1);
  await app.key("Escape");
  check("Escape closes the form and returns the focus", await until(async () => (await dialogs(app)) === "" && (await button(app, "read")).focused, 5000), await dialogs(app));
  await open();
  await app.type("Work");
  await app.key("Enter");
  await app.wait("the new board", (old) => {
    const now = document.querySelector('meta[name="lunar-profile"]')?.content;
    return Boolean(now) && now !== old && document.documentElement.dataset.profileReady === "true";
  }, main, 30000);
  await watchErrors(app);
  const work = await meta(app, "lunar-profile");
  check("Return creates the profile and opens its blank board", (await lanes(app)) === "Unassigned" && (await app.evaluate(() => document.querySelectorAll(".card-open").length)) === 0, await lanes(app));
  badge = await button(app, "read");
  check("its badge and tooltip", badge.text === "W" && badge.title === "Work profile" && badge.color === rgb(badgeColor("Work")), JSON.stringify(badge));
  await button(app);
  items = await menu(app);
  check("the menu lists both in order, Work checked, creation last", items.map((i) => i.label).join("|") === "Default|Work|Create new profile..." && !items[0].checked && items[1].checked, JSON.stringify(items));
  await app.key("Escape");
  if (!(await menuClosed(app))) throw new Error("Escape did not close Work's menu");
  return work;
}

// A copy of the old board, imported as a third profile: it has the same card and
// run IDs as Default.
async function importCopy(desktop, app, source) {
  step("A copy of the old board imported, with the same card and run IDs (setup, by the app's import command)");
  const headers = { ...(await session(app)), "Content-Type": "application/json" };
  await app.evaluate((h) => {
    window.qaChoose = fetch("/api/desktop/profiles/commands/import", {
      method: "POST", headers: { ...h, "X-Lunar-Binding": document.querySelector('meta[name="lunar-binding"]').content },
      body: JSON.stringify({ action: "choose", name: "Copy" }),
    }).then((r) => r.json());
  }, headers);
  await app.chooseFolder(source);
  const chosen = await app.evaluate(() => window.qaChoose, null, 30);
  const made = await app.request("POST", "/api/desktop/profiles/commands/import", { headers: await session(app), body: { action: "confirm", selection: chosen.selection } });
  if (made.status !== 201) throw new Error(`import: ${JSON.stringify(chosen)} ${JSON.stringify(made)}`);
  return made.body.id;
}

async function setSwitches(app, wanted) {
  await app.key(",", ["cmd"]);
  await app.wait("Settings", () => Boolean(document.querySelector("dialog.settings[open]")));
  await app.click('.settings-rail [data-section="notifications"]');
  await app.wait("the switches", () => document.querySelectorAll("#notifications [role=switch]:not([aria-disabled])").length === 2);
  const state = () => app.evaluate(() => [...document.querySelectorAll("#notifications [role=switch]")].map((node) => node.getAttribute("aria-checked") === "true"));
  const before = await state();
  for (const [i, on] of wanted.entries()) {
    if (before[i] === on) continue;
    await app.evaluate((n) => document.querySelectorAll("#notifications [role=switch]")[n].click(), i);
    await app.wait("the switch", ([n, to]) => document.querySelectorAll("#notifications [role=switch]")[n].getAttribute("aria-checked") === String(to), [i, on]);
  }
  await app.key("Escape");
  await app.wait("Settings to close", () => !document.querySelector("dialog[open]"));
  return before;
}
const switches = async (app) => {
  const { input, finish } = (await app.request("GET", "/api/desktop/notifications", { headers: await session(app) })).body;
  return `${input},${finish}`;
};

async function preferences(desktop, app, ids) {
  step("Each profile's own notification switches, one permission");
  await front(desktop, app);
  await switchTo(app, ids.main);
  await front(desktop, app);
  check("Default's start off", String(await setSwitches(app, [true, true])) === "false,false");
  await switchTo(app, ids.work);
  await front(desktop, app);
  check("turning them on leaves Work's off", String(await setSwitches(app, [false, true])) === "false,false");
  check("Work keeps its own", (await switches(app)) === "false,true", await switches(app));
  await switchTo(app, ids.copy);
  check("the imported copy has both off", (await switches(app)) === "false,false", await switches(app));
  await switchTo(app, ids.main);
  check("Default keeps its own", (await switches(app)) === "true,true", await switches(app));
  check("the system was asked once, for the whole app", notices(desktop).filter((e) => e.op === "request").length === 1, JSON.stringify(notices(desktop)));
}

async function sameIDs(desktop, app, ids, old) {
  step("The same card and run IDs on two profiles");
  await front(desktop, app);
  await launcherText(app, old.card, "a draft of Default's");
  await switchTo(app, ids.copy);
  await front(desktop, app);
  check("the copy has the card", await app.evaluate((id) => Boolean(document.querySelector(`.card-open[data-id="${id}"]`)), old.card));
  check("but not Default's unsent launcher text", (await launcherText(app, old.card)) === "");
  await launcherText(app, old.card, "a draft of the copy's");
  await switchTo(app, ids.main);
  await front(desktop, app);
  check("and Default's is as it was", (await launcherText(app, old.card)) === "a draft of Default's");

  // Clicks as the system would report them, the IDs being the same on both.
  for (const [name, id] of [["the copy's", ids.copy], ["Default's", ids.main]]) {
    await app.notificationClick(old.card, old.run, id);
    await shows(app, id);
    check(`a click on a notification of that run opens ${name}`, await until(async () => (await hash(app)) === `#conversation=${old.card}&run=${old.run}`, 10000), await hash(app));
    await overview(app);
  }
  for (const [name, profile] of [["a profile that is gone", "0".repeat(32)], ["no profile (an earlier build)", ""]]) {
    await app.notificationClick(old.card, old.run, profile);
    await sleep(2000);
    check(`a click naming ${name} opens nothing on any board`, (await meta(app, "lunar-profile")) === ids.main && (await hash(app)) === "", `${await meta(app, "lunar-profile")} ${await hash(app)}`);
  }
}

async function drafts(desktop, app, ids) {
  step("Unsent text across a switch, a save that fails or is late, and writes of an old page");
  await front(desktop, app);
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await app.fill("#card-prompt", "typed right before the switch");
  await app.evaluate(() => window.lunarProfiles.switchProfile(document.querySelector('meta[name="lunar-profile"]').content));
  const busy = await app.evaluate((id) => window.lunarProfiles.switchProfile(id).then(() => "switched", (e) => e.code), ids.work);
  check("a switch is refused while a dialog is open", busy === "busy", busy);
  await app.key("Escape");
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  await switchTo(app, ids.work);
  await front(desktop, app);
  check("Work does not have Default's New card text", (await newCardText(app, "Beta")) === "");
  await switchTo(app, ids.main);
  await front(desktop, app);
  check("Default has it on return", (await newCardText(app, "Alpha")) === "typed right before the switch");

  // Saves of the page's records fail, then are held, by wrapping its fetch.
  await app.evaluate(() => {
    const native = window.fetch.bind(window);
    window.qaSaves = { mode: "fail", seen: 0, release: null };
    window.fetch = async (path, options) => {
      if (path === "/api/desktop/state" && options?.method === "PUT") {
        window.qaSaves.seen++;
        if (window.qaSaves.mode === "fail") throw new TypeError("qa: the save is lost");
        if (window.qaSaves.mode === "hold") await new Promise((ok) => { window.qaSaves.release = ok; });
      }
      return native(path, options);
    };
  });
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await app.fill("#card-prompt", "not stored at first");
  await app.key("Escape");
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  await choose(app, ids.work);
  check("a failed save refuses the switch and says why", await until(() => app.evaluate(() => document.querySelector("#toast")?.textContent.includes("couldn’t save your changes")), 15000),
    await app.text("#toast"));
  check("and stays on the same page", (await meta(app, "lunar-profile")) === ids.main && (await app.evaluate(() => Boolean(window.qaSaves))));
  await app.evaluate(() => { window.qaSaves.mode = "hold"; });
  const binding = await app.binding();
  await choose(app, ids.work);
  await app.wait("the held save", () => Boolean(window.qaSaves.release), null, 15000);
  await sleep(1500);
  check("a save under way holds the switch back", (await meta(app, "lunar-profile")) === ids.main && (await profiles(app)).active === ids.main);
  await app.evaluate(() => { window.qaSaves.mode = "pass"; window.qaSaves.release(); });
  await shows(app, ids.work);

  const late = async (when) => {
    const headers = await session(app);
    const card = await app.request("POST", "/api/projects", { binding, body: { name: "Late" } });
    const state = await app.request("PUT", "/api/desktop/state", { binding, headers, body: { page: 1, seq: 99, kind: "prefs", id: "", value: null } });
    check(`a late write of the old page is refused as stale (${when})`, card.status === 409 && card.body.error === "stale_profile" && state.status === 409 && state.body.error === "stale_profile",
      JSON.stringify([card, state]));
    check(`and changes no board (${when})`, !(await lanes(app)).includes("Late") && !JSON.stringify((await app.request("GET", "/api/board")).body).includes('"Late"'));
  };
  await late("on Work");
  await front(desktop, app);
  await switchTo(app, ids.main);
  await front(desktop, app);
  await late("back on Default, A, B, A");
  check("what was not stored at first is there", (await newCardText(app, "Alpha")) === "not stored at first");
}

async function background(desktop, app, ids, a, b, report) {
  step("Default's agent goes on while Work is shown; Work alone is quiet in front");
  await front(desktop, app);
  await conversation(app, a.card);
  report(a, "working");
  await sleep(3000);
  await queue(app, "queued on Default");
  await app.fill(".composer textarea", "typed on Default, not sent");
  check("the open conversation has no profile badge", await app.evaluate(() => !document.querySelector(".conversation .profile-control, .conversation .profile-button")));
  await overview(app);
  await switchTo(app, ids.work);
  check("switching from the Overview opens Work's Overview", (await hash(app)) === "" && (await app.evaluate(() => !document.querySelector(".conversation"))) && (await lanes(app)) === "Unassigned|Beta", `${await hash(app)} ${await lanes(app)}`);
  await front(desktop, app);
  await app.key("[", ["cmd"]);
  await sleep(1500);
  check("Back does not bring Default's conversation here", (await hash(app)) === "" && (await meta(app, "lunar-profile")) === ids.work && (await app.evaluate(() => !document.querySelector(".conversation"))), await hash(app));
  const before = shown(desktop).length;
  check("nothing was delivered to the busy agent", delivered(a, a.prompt), JSON.stringify(readTurns(a.record)));
  report(a, "idle");
  check("Default's queued message is delivered while Work is shown", await until(() => delivered(a, a.prompt, "queued on Default"), 20000), JSON.stringify(readTurns(a.record)));
  await sleep(quiet);
  check("exactly once", delivered(a, a.prompt, "queued on Default"), JSON.stringify(readTurns(a.record)));
  check("and Work's agent got nothing of it", delivered(b, b.prompt), JSON.stringify(readTurns(b.record)));
  const mine = shown(desktop).slice(before);
  check("Default, not shown, notifies with Lunar in front", mine.length === 1 && mine[0].profile === ids.main && mine[0].subtitle === "Default" && mine[0].title === "Agent finished"
    && mine[0].card === a.card && mine[0].run === a.id && mine[0].id === `${ids.main}:${a.id}`, JSON.stringify(mine));
  const finished = mine[0];
  const window = await app.window();
  check("Lunar is in front", window.key === 1 && window.active === 1, JSON.stringify(window));
  report(b, "working");
  await sleep(3000);
  report(b, "idle");
  await sleep(quiet);
  check("Work, shown in front, does not notify", shown(desktop).length === before + 1, JSON.stringify(shown(desktop).slice(before)));
  return finished;
}

async function hidden(desktop, app, ids, a, b, seed, report, finished) {
  step("Window hidden: every profile with a switch on notifies, by its own switches");
  const askA = seed(a.root, "start", a.other);
  const askB = seed(b.root, "start", b.other);
  await front(desktop, app);
  await hide(app);
  await sleep(quiet);
  const before = shown(desktop).length;
  report(b, "working");
  await sleep(3000);
  for (const [agent, run] of [[a, askA], [b, askB]]) seed(agent.root, "append", run, [["request", { id: "q1", type: "selection", title: "Which one?", options: [{ label: "A" }] }]]);
  report(b, "idle");
  check("two notifications", await until(() => shown(desktop).length >= before + 2, 20000), JSON.stringify(shown(desktop).slice(before)));
  await sleep(quiet);
  const now = shown(desktop).slice(before);
  const summary = now.map((e) => `${e.profile === ids.main ? "Default" : e.profile === ids.work ? "Work" : e.profile}:${e.title}`).sort().join();
  check("Default asks for input; Work, with input off, only says it finished", summary === "Default:Needs your input,Work:Agent finished", summary);
  const asked = now.find((e) => e.profile === ids.main);
  const done = now.find((e) => e.profile === ids.work);
  check("Default's is of the card and run that ask", asked?.card === a.other && asked?.run === askA, JSON.stringify(asked));
  check("Work's is of its agent's card and run", done?.card === b.card && done?.run === b.id, JSON.stringify(done));
  const all = shown(desktop);
  check("each identifier carries its profile and run, none repeated", all.every((e) => e.id === `${e.profile}:${e.run}`) && new Set(all.map((e) => e.id + e.title)).size === all.length, JSON.stringify(all));
  if (!asked) throw new Error("Default's notification of the hidden window was not recorded");

  step("A click on Default's notification while Work is shown and the window hidden");
  await clickOn(app, asked);
  check("shows the window", await until(async () => (await app.window()).visible === 1, 10000));
  await opens(app, "switches to Default and the conversation of the run that asks", asked, "Which one?");
  check("which is the selection now", (await profiles(app)).active === ids.main);

  step("A click on the notification Default sent while Work was in front");
  await overview(app);
  await front(desktop, app);
  await switchTo(app, ids.work);
  await front(desktop, app);
  await clickOn(app, finished);
  await opens(app, "switches back to Default and exactly that run", finished, a.prompt);
  await app.wait("the composer", () => Boolean(document.querySelector(".composer textarea")));
  check("with the text typed there before", await until(async () => (await value(app, ".composer textarea")) === "typed on Default, not sent", 5000), String(await value(app, ".composer textarea")));
  seed(a.root, "end", askA);
  seed(b.root, "end", askB);
  await app.fill(".composer textarea", "");
  await overview(app);
}

async function relaunch(desktop, app, ids, a, b, finished) {
  step("The last selection after a relaunch, then a click that starts the app");
  await front(desktop, app);
  await switchTo(app, ids.work);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
  check("and both boards' agents stay in tmux", panes(a.root).endsWith(" 0") && panes(b.root).endsWith(" 0"), `${panes(a.root)} / ${panes(b.root)}`);
  app = await desktop.launch();
  await shows(app, ids.work);
  check("Work is shown again", (await lanes(app)) === "Unassigned|Beta" && (await button(app, "read")).title === "Work profile");
  await app.quit();
  const before = shown(desktop).length;
  app = await desktop.launch();
  if (!(await until(async () => (await app.window()).window === 1, 15000))) throw new Error("no window");
  await clickOn(app, finished);
  await opens(app, "a click as the app starts opens Default's conversation of that run", finished, a.prompt, 15000);
  await sleep(quiet);
  check("and notifies nothing again", shown(desktop).length === before, JSON.stringify(shown(desktop).slice(before)));
  noListener(desktop, "after the relaunch");
  return app;
}

async function secondLaunch(desktop, app, ids, a, b) {
  step("A second launch with the window hidden");
  await overview(app);
  await front(desktop, app);
  await switchTo(app, ids.work);
  await front(desktop, app);
  await hide(app);
  const turns = JSON.stringify([readTurns(a.record), readTurns(b.record)]);
  const before = shown(desktop).length;
  await desktop.secondLaunch();
  check("shows the running window", await until(async () => (await app.window()).visible === 1, 15000));
  check("in the same one process", alive(app.pid) && appProcesses(desktop).join() === String(app.pid), appProcesses(desktop).join());
  check("on the same profile", (await meta(app, "lunar-profile")) === ids.work);
  await sleep(quiet);
  check("delivering and notifying nothing again", JSON.stringify([readTurns(a.record), readTurns(b.record)]) === turns && shown(desktop).length === before);
}

async function restartBoth(desktop, app, ids, a, b, report) {
  step("Quit with a message queued on both boards, and restart both supervisors");
  await front(desktop, app);
  await conversation(app, b.card);
  report(b, "working");
  await queue(app, "Work's, queued before Quit");
  await app.fill(".composer textarea", "");
  await overview(app);
  await switchTo(app, ids.main);
  await front(desktop, app);
  await conversation(app, a.card);
  report(a, "working");
  await queue(app, "Default's, queued before Quit");
  await app.fill(".composer textarea", "");
  await overview(app);
  await switchTo(app, ids.work);
  await app.quit();
  const before = [readTurns(a.record), readTurns(b.record)];
  report(a, "idle");
  report(b, "idle");
  await sleep(quiet);
  check("nothing is delivered while the app is closed", JSON.stringify([readTurns(a.record), readTurns(b.record)]) === JSON.stringify(before));
  app = await desktop.launch();
  await shows(app, ids.work);
  const want = [[...before[0], "Default's, queued before Quit"], [...before[1], "Work's, queued before Quit"]];
  const got = () => JSON.stringify([readTurns(a.record), readTurns(b.record)]);
  check("both are delivered, Default's without its being shown", await until(() => got() === JSON.stringify(want), 30000), got());
  await sleep(quiet);
  check("each exactly once", got() === JSON.stringify(want), got());
  check("Work still shown", (await meta(app, "lunar-profile")) === ids.work);
  noListener(desktop, "with both agents resumed");
  return app;
}

async function journey(desktop) {
  step("Build (fixture app with the driver and the doubles)");
  await desktop.build({ doubles: true });
  const cli = join(desktop.work, "lunar-cli");
  execFileSync("go", ["build", "-tags", "fixture", "-o", cli, "./cmd/lunar"], { cwd: checkout, timeout: 240000 });
  const seedBin = join(desktop.work, "seed");
  execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: checkout, timeout: 240000 });
  const seed = (root, command, id, events) => execFileSync(seedBin, [root, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim();
  const report = (agent, state) => seed(agent.root, "append", agent.id, [["status", { state }]]);

  const old = await legacy(desktop, cli, seed);
  const source = join(desktop.work, "old board copy");
  cpSync(desktop.data, source, { recursive: true });

  let app = await desktop.launch();
  const main = await upgrade(desktop, app, old);
  noListener(desktop, "after the upgrade");
  const work = await headerAndForm(desktop, app, main);
  const workRoot = join(desktop.catalog, "profiles", work);
  check("the new board is in the run's catalog", existsSync(workRoot));

  step("A real tmux agent on each of two boards");
  await front(desktop, app);
  const bCard = await newCard(app, "Beta", "Work's card");
  const bOther = await newCard(app, "Beta", "Work's card that asks");
  const b = { ...(await launchAgent(desktop, app, workRoot, bCard, "Work's first prompt")), other: bOther };
  await overview(app);
  await switchTo(app, main);
  await front(desktop, app);
  const aCard = await newCard(app, "Alpha", "Default's card");
  const aOther = await newCard(app, "Alpha", "Default's card that asks");
  const a = { ...(await launchAgent(desktop, app, desktop.data, aCard, "Default's first prompt")), other: aOther };
  await overview(app);
  const servers = [panes(a.root), panes(b.root)];
  check("each board has its own tmux server with one live agent", servers.every((s) => s.endsWith(" 0") && s.split("\n").length === 1) && servers[0].split(" ")[0] !== servers[1].split(" ")[0], servers.join(" / "));
  noListener(desktop, "with two agents running");

  if (fail) {
    await front(desktop, app);
    await hide(app);
    const live = [panes(a.root), panes(b.root)].filter((s) => s.endsWith(" 0"));
    const window = await app.window();
    if (failures || live.length !== 2 || window.visible !== 0) {
      throw new Error(`--fail=${fail} not made: the setup is not whole (${failures} failed checks, ${live.length} live agents, window ${JSON.stringify(window)})`);
    }
    injected = true;
    if (fail === "interrupt") { process.kill(process.pid, "SIGINT"); await sleep(60000); }
    await app.wait("something that never comes (--fail=timeout)", () => false, null, 3000);
    throw new Error(`--fail=${fail} did not make the run fail`);
  }

  const copy = await importCopy(desktop, app, source);
  const ids = { main, work, copy };
  evidence(`profiles: Default ${main}, Work ${work}, Copy ${copy}`);
  await preferences(desktop, app, ids);
  await sameIDs(desktop, app, ids, old);
  await drafts(desktop, app, ids);
  const finished = await background(desktop, app, ids, a, b, report);
  await hidden(desktop, app, ids, a, b, seed, report, finished);
  app = await relaunch(desktop, app, ids, a, b, finished);
  await secondLaunch(desktop, app, ids, a, b);
  app = await restartBoth(desktop, app, ids, a, b, report);
  check("the same two tmux servers and agents throughout", panes(a.root) === servers[0] && panes(b.root) === servers[1], `${panes(a.root)} / ${panes(b.root)}`);
  await noPageErrors(app);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
}

const desktop = new Desktop();
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([journey(desktop), stopped]);
} catch (error) {
  // all.mjs takes an expected-failure run only with this line.
  const asked = fail === "interrupt" ? "interrupted by SIGINT" : "waited 3000 ms for something that never comes";
  if (injected && !failures && error.message?.startsWith(asked)) console.log(`injected --fail=${fail}, with two live agents and the window hidden`);
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("Cleanup");
const began = Date.now();
// Read before the cleanup removes the catalog that names the boards.
const roots = desktop.roots();
const sockets = roots.map(tmuxSocket);
evidence(`${roots.length} board roots, ${sockets.filter((socket) => existsSync(socket)).length} tmux sockets`);
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)));
check("no process of the run is left", desktop.processes().length === 0);
check("no tmux server or socket of any board is left", sockets.every((socket) => !existsSync(socket) && processesNaming(socket).length === 0),
  sockets.filter((socket) => existsSync(socket) || processesNaming(socket).length).join());
const { files, kept } = desktop.leftovers();
check("and no file", files.length === 0, desktop.sanitized(files.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
process.exit();

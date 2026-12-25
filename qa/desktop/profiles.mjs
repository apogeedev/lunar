// Several profiles in the packaged Mac app: an existing single board upgraded,
// switching, agents and notifications of the boards not shown, drafts and late
// writes, a second launch, and Quit with work queued on two boards. See README.md.
//   node qa/desktop/profiles.mjs --interactive [--fail=timeout|interrupt]
import { execFileSync } from "node:child_process";
import { cpSync, existsSync, readFileSync } from "node:fs";
import { join } from "node:path";
import { reporter, startLunar, tmuxSocket, until } from "../smoke/harness.mjs";
import { alive, checkout, commandOf, Desktop, inAgent, listeners, unsupported } from "./harness.mjs";
import { buildSeed, checkBoardSockets, seedFolder, startFixtureAgent } from "./failure-fixture.mjs";
import { desktopInvocation } from "./mode.mjs";

const limit = 8 * 60 * 1000; // of everything before the cleanup
const { mode, option } = desktopInvocation(["--fail=timeout", "--fail=interrupt"]);
const fail = option?.slice("--fail=".length);
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check, finish } = reporter();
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

// Chromium owns the menu and form assertions. Drive just the selections
// that need a real Wails reload onto another board.
const openMenu = (app) => app.wait("the profile menu trigger", () => {
  const button = [...document.querySelectorAll("button.profile-button")].find((node) => node.checkVisibility());
  if (!button) return false;
  button.click();
  return true;
});

async function choose(app, id) {
  await noPageErrors(app);
  await openMenu(app);
  await app.click(`.profile-menu:popover-open [data-value="profile:${id}"]`);
}
async function switchTo(app, id) {
  await choose(app, id);
  await shows(app, id);
}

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

async function agentCards(app, name, prompt) {
  const post = async (path, body) => {
    const reply = await app.request("POST", path, { body, headers: { "Content-Type": "application/json" } });
    if (reply.status !== 201) throw new Error(`${path}: ${JSON.stringify(reply)}`);
    return reply.body;
  };
  const { slug: project } = await post("/api/projects", { name });
  const { id: card } = await post("/api/cards", { project, prompt });
  const { id: other } = await post("/api/cards", { project, prompt: `${prompt} that asks` });
  return { card, other };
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
  await app.click('dialog.new-card button[aria-label="Close"]');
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
  await app.click('dialog.launcher button[aria-label="Close"]');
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
  return id;
}

async function createWork(app, main) {
  step("Create Work and reload onto its own blank board");
  const before = await app.binding();
  await openMenu(app);
  await app.click('.profile-menu:popover-open [data-value="create"]');
  await app.fill("dialog.profile-create input", "Work");
  await app.click('dialog.profile-create button[type="submit"]');
  await app.wait("the new board", (old) => {
    const now = document.querySelector('meta[name="lunar-profile"]')?.content;
    return Boolean(now) && now !== old && document.documentElement.dataset.profileReady === "true";
  }, main, 30000);
  await watchErrors(app);
  const work = await meta(app, "lunar-profile");
  const binding = await app.binding();
  const list = await profiles(app);
  check("Work is the new active board, with a fresh binding",
    list.active === work && list.profiles.some((p) => p.id === work && p.name === "Work") && binding && binding !== before);
  check("Work starts blank", (await lanes(app)) === "Unassigned" &&
    await app.evaluate(() => document.querySelectorAll(".card-open").length === 0));
  return work;
}

// A copy of the old board, imported as a third profile: it has the same card and
// run IDs as Default.
async function importCopy(app, source) {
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
  await app.click("#settings-open");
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
  await app.click("dialog.settings .dialog-strip .icon-button");
  await app.wait("Settings to close", () => !document.querySelector("dialog[open]"));
  return before;
}
const switches = async (app) => {
  const { input, finish } = (await app.request("GET", "/api/desktop/notifications", { headers: await session(app) })).body;
  return `${input},${finish}`;
};

async function preferences(desktop, app, ids) {
  step("Each profile's own notification switches, one permission");
  await switchTo(app, ids.main);
  check("Default's start off", String(await setSwitches(app, [true, true])) === "false,false");
  await switchTo(app, ids.work);
  check("turning them on leaves Work's off", String(await setSwitches(app, [false, true])) === "false,false");
  check("Work keeps its own", (await switches(app)) === "false,true", await switches(app));
  await switchTo(app, ids.copy);
  check("the imported copy has both off", (await switches(app)) === "false,false", await switches(app));
  await switchTo(app, ids.main);
  check("Default keeps its own", (await switches(app)) === "true,true", await switches(app));
  check("the system was asked once, for the whole app", notices(desktop).filter((e) => e.op === "request").length === 1, JSON.stringify(notices(desktop)));
}

async function draftsWithSameIDs(app, ids, old) {
  step("Independent drafts for the same card ID");
  await launcherText(app, old.card, "a draft of Default's");
  await switchTo(app, ids.copy);
  check("the copy has the card", await app.evaluate((id) => Boolean(document.querySelector(`.card-open[data-id="${id}"]`)), old.card));
  check("but not Default's unsent launcher text", (await launcherText(app, old.card)) === "");
  await launcherText(app, old.card, "a draft of the copy's");
  await switchTo(app, ids.main);
  check("and Default's is as it was", (await launcherText(app, old.card)) === "a draft of Default's");
}

async function routeNotificationsWithSameIDs(app, ids, old) {
  step("Native notification callbacks for identical card and run IDs");
  for (const [name, id] of [["the copy's", ids.copy], ["Default's", ids.main]]) {
    await app.notificationClick(old.card, old.run, id);
    await shows(app, id);
    check(`the notification callback opens ${name} run`, await until(async () => (await hash(app)) === `#conversation=${old.card}&run=${old.run}`, 10000), await hash(app));
    await overview(app);
  }
}

async function drafts(app, ids) {
  step("Unsent text across a switch, a save that fails or is late, and writes of an old page");
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await app.fill("#card-prompt", "typed right before the switch");
  await app.evaluate(() => window.lunarProfiles.switchProfile(document.querySelector('meta[name="lunar-profile"]').content));
  const busy = await app.evaluate((id) => window.lunarProfiles.switchProfile(id).then(() => "switched", (e) => e.code), ids.work);
  check("a switch is refused while a dialog is open", busy === "busy", busy);
  await app.click('dialog.new-card button[aria-label="Close"]');
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  await switchTo(app, ids.work);
  check("Work does not have Default's New card text", (await newCardText(app, "Beta")) === "");
  await switchTo(app, ids.main);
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
  await app.click('dialog.new-card button[aria-label="Close"]');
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
  await switchTo(app, ids.main);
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

  step("The notification callback while Work is selected and the window hidden");
  await clickOn(app, asked);
  check("AppKit reports a visible key window in the active app", await until(async () => {
    const state = await app.window();
    return state.visible === 1 && state.key === 1 && state.active === 1;
  }, 10000), JSON.stringify(await app.window()));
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

async function secondLaunch(desktop, app, ids, a, b) {
  step("A second launch with the window hidden");
  await overview(app);
  await front(desktop, app);
  await shows(app, ids.work);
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
  await overview(app);
  await switchTo(app, ids.work);
  await conversation(app, b.card);
  report(b, "working");
  await queue(app, "Work's, queued before Quit");
  await app.fill(".composer textarea", "");
  await overview(app);
  await switchTo(app, ids.main);
  await conversation(app, a.card);
  report(a, "working");
  await queue(app, "Default's, queued before Quit");
  await app.fill(".composer textarea", "");
  await overview(app);
  await switchTo(app, ids.work);
  await app.quit();
  check("Quit ends Lunar but leaves both agents in tmux", !alive(app.pid) &&
    [a, b].every(({ root }) => panes(root).endsWith(" 0")));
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
  check("Work still shown after restart", (await lanes(app)) === "Unassigned|Beta" &&
    (await profiles(app)).active === ids.work);
  noListener(desktop, "with both agents resumed");
  return app;
}

// The success journey opens a native folder sheet for each profile.
async function startTwoAgents(desktop, app, { main, work }) {
  step("A real tmux agent on each of two boards");
  const start = async (name, cardText, root, prompt) => {
    const { card, other } = await agentCards(app, name, cardText);
    const agent = await launchAgent(desktop, app, root, card, prompt);
    await overview(app);
    return { ...agent, other };
  };
  const b = await start("Beta", "Work's card", join(desktop.catalog, "profiles", work), "Work's first prompt");
  await switchTo(app, main);
  const a = await start("Alpha", "Default's card", desktop.data, "Default's first prompt");
  const servers = [panes(a.root), panes(b.root)];
  check("each board has its own tmux server with one live agent", servers.every((pane) => pane.endsWith(" 0") &&
    pane.split("\n").length === 1) && servers[0].split(" ")[0] !== servers[1].split(" ")[0], servers.join(" / "));
  noListener(desktop, "with two agents running");
  return { a, b, servers };
}

async function failureProbe(desktop) {
  step("Seed two profiles and start their independent fixture agents");
  await desktop.build();
  const seed = buildSeed(desktop);
  const work = execFileSync(seed, [desktop.data, "profile", "Work"], { encoding: "utf8", timeout: 30000 }).trim();
  if (!/^[a-z0-9-]+$/.test(work)) throw new Error("seeding Work returned no valid profile ID");
  const workRoot = join(desktop.catalog, "profiles", work);
  const mainFolder = seedFolder(seed, desktop.data, desktop.folder);
  const workFolder = seedFolder(seed, workRoot, desktop.folder);

  const app = await desktop.launch();
  const a = await startFixtureAgent(desktop, app, desktop.data, mainFolder, "Default's first prompt");
  await a.kickoff();
  const list = await profiles(app);
  if (list.active === work || !list.profiles.some((profile) => profile.id === work && profile.name === "Work")) {
    throw new Error("the fixture did not start on Default with Work available");
  }
  await app.evaluate((id) => {
    window.lunarProfiles.switchProfile(id).catch((error) => {
      window.qaSwitchError = error.code ?? "failed";
    });
  }, work);
  await app.wait("the seeded Work profile", (id) => {
    if (window.qaSwitchError) return true;
    const ready = document.documentElement.dataset.profileReady === "true";
    return ready && document.querySelector('meta[name="lunar-profile"]')?.content === id;
  }, work, 15000);
  if ((await meta(app, "lunar-profile")) !== work) throw new Error("the app refused the switch to Work");
  const b = await startFixtureAgent(desktop, app, workRoot, workFolder, "Work's first prompt");
  await b.kickoff();

  await front(desktop, app);
  await hide(app);
  const bothHidden = async () => {
    const window = await app.window();
    return a.socket !== b.socket && a.server !== b.server && a.live() && b.live()
      && window.window === 1 && window.visible === 0;
  };
  if (!(await bothHidden())) throw new Error("two independent live agents and a hidden window were not established");
  if (fail === "interrupt") {
    injected = true;
    process.kill(process.pid, "SIGINT");
    return new Promise(() => {}); // The signal handler drives cleanup.
  }
  try {
    await app.wait("something that never comes (--fail=timeout)", () => false, null, 3000);
  } catch (error) {
    if (error.message === "waited 3000 ms for something that never comes (--fail=timeout)" && await bothHidden()) injected = true;
    throw error;
  }
  throw new Error("the profile wait unexpectedly completed");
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
  const work = await createWork(app, main);
  const workRoot = join(desktop.catalog, "profiles", work);
  check("the new board is in the run's catalog", existsSync(workRoot));

  const { a, b, servers } = await startTwoAgents(desktop, app, { main, work });

  const copy = await importCopy(app, source);
  const ids = { main, work, copy };
  evidence(`profiles: Default ${main}, Work ${work}, Copy ${copy}`);
  await preferences(desktop, app, ids);
  await draftsWithSameIDs(app, ids, old);
  await routeNotificationsWithSameIDs(app, ids, old);
  await drafts(app, ids);
  const finished = await background(desktop, app, ids, a, b, report);
  await hidden(desktop, app, ids, a, b, seed, report, finished);
  app = await restartBoth(desktop, app, ids, a, b, report);
  await secondLaunch(desktop, app, ids, a, b);
  check("the same two tmux servers and agents throughout", panes(a.root) === servers[0] && panes(b.root) === servers[1], `${panes(a.root)} / ${panes(b.root)}`);
  await noPageErrors(app);
  await app.quit();
  check("Quit ends the app", !alive(app.pid));
}

const desktop = new Desktop({ mode });
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([fail ? failureProbe(desktop) : journey(desktop), stopped]);
} catch (error) {
  // all.mjs takes an expected-failure run only with this line.
  const asked = fail === "interrupt" ? "interrupted by SIGINT" : "waited 3000 ms for something that never comes (--fail=timeout)";
  if (injected && error.message === asked) console.log(`injected --fail=${fail}, with two live agents and the window hidden`);
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  if (!injected || error.message !== asked) console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("Cleanup");
const began = Date.now();
// Read before the cleanup removes the catalog that names the boards.
const roots = desktop.roots();
const sockets = roots.map(tmuxSocket);
evidence(`${roots.length} board roots, ${sockets.filter((socket) => existsSync(socket)).length} tmux sockets`);
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)), { failOnForced: Boolean(fail) });
check("no process of the run is left", desktop.processes().length === 0);
checkBoardSockets(desktop, sockets, check);
const { files, kept } = desktop.leftovers();
check("and no file", files.length === 0, desktop.sanitized(files.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
// Flush the proof and cleanup report before ending an interrupted journey.
await new Promise((resolve) => process.stdout.write("", resolve));
process.exit();

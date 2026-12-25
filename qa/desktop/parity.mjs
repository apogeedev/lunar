// Packaged Mac checks for WebKit, native integration and bundle replacement.
// Run only in a separately agreed operator session:
//   node qa/desktop/parity.mjs --interactive [--hardened]
import { execFileSync } from "node:child_process";
import { existsSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { reporter, until } from "../smoke/harness.mjs";
import { alive, checkout, Desktop, unsupported } from "./harness.mjs";
import { scenarioInvocation } from "./mode.mjs";

const limit = 10 * 60 * 1000; // of everything before the cleanup
const { mode, option } = scenarioInvocation("parity");
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));
const keptDraft = "Line one\nline two";
const retriedDraft = "shortened after the refusal";
const newCardButton = (lane) => `section.lane[aria-label="${lane}"] .new-card-button`;
const cardButton = (card) => `.card-open[data-id="${card}"]`;

async function ready(app) {
  await app.wait("the board", () => Boolean(document.querySelector('section.lane[aria-label="Unassigned"]')), null, 30000);
  await app.evaluate(() => {
    const errors = window.qaErrors = [];
    window.addEventListener("error", (event) => errors.push(String(event.message)));
    window.addEventListener("unhandledrejection", (event) => errors.push(String(event.reason)));
  });
}
const noPageErrors = async (app) => {
  const errors = await app.evaluate(() => window.qaErrors);
  check("no page errors", errors.length === 0, errors.join("; "));
};
const lanes = (app) => app.evaluate(() => [...document.querySelectorAll("section.lane")].map((node) => node.getAttribute("aria-label")).join("|"));
const dialogs = (app) => app.evaluate(() => [...document.querySelectorAll("dialog[open]")].map((node) => node.className.split(" ")[0]).join());
const value = (app, selector) => app.evaluate((s) => document.querySelector(s)?.value ?? null, selector);
const session = async (app) => ({ "X-Lunar-Session": (await app.request("GET", "/api/session")).body.token });

// Command-W goes to the key window, which an app opened behind others has not.
async function front(desktop, app) {
  if (!(await app.window()).key) await desktop.reopen();
  if (!(await until(async () => (await app.window()).key === 1, 10000))) throw new Error(`the window did not become key: ${JSON.stringify(await app.window())}`);
}

// Focuses a field, as a click in it would, and types into it with key presses,
// which WebKit takes in its own time: waits until the field has them all.
async function typeInto(app, selector, text) {
  await app.wait(`${selector} to focus`, (s) => { const node = document.querySelector(s); node?.focus(); return document.activeElement === node && node !== null; }, selector);
  const before = await value(app, selector);
  await app.type(text);
  await app.wait(`the typed text in ${selector}`, ([s, t]) => document.querySelector(s)?.value === t, [selector, before + text]);
}
const shows = (app, selector, text) => until(async () => (await value(app, selector)) === text, 5000);

async function seedBoard(desktop, app) {
  const create = async (path, body, field) => {
    const result = await app.request("POST", path, { body });
    if (result.status !== 201 || !result.body[field]) throw new Error(`seeding ${path} returned ${JSON.stringify(result)}`);
    return result.body[field];
  };
  const alpha = await create("/api/projects", { name: "Alpha" }, "slug");
  await create("/api/projects", { name: "Beta" }, "slug");
  const card = (prompt) => create("/api/cards", { project: alpha, prompt }, "id");
  const linked = await card(`See [the notes](${encodeURI(join(desktop.folder, "notes.md"))}) and [the site](https://example.invalid/docs).`);
  const ask = await card("A card that asks");
  const work = await card("A card that works");
  await app.wait("the seeded board", (id) => Boolean(
    document.querySelector(`.card-open[data-id="${id}"]`) && document.querySelector('section.lane[aria-label="Beta"]')),
    linked, 30000);
  return { linked, ask, work };
}

async function webkitDrag(app, card) {
  step("WebKit DataTransfer and DragEvent through the board's card move handlers");
  const item = cardButton(card);
  const cell = 'div.cell[aria-label="Beta, In progress"]';
  // Construct events in WebKit. This exercises the DOM drag path only.
  await app.evaluate(([item, cell]) => {
    const source = document.querySelector(item).closest("li.card");
    const target = document.querySelector(cell);
    const at = { bubbles: true, cancelable: true, dataTransfer: new DataTransfer() };
    source.dispatchEvent(new DragEvent("dragstart", at));
    target.dispatchEvent(new DragEvent("dragenter", at));
    target.dispatchEvent(new DragEvent("dragover", at));
    target.dispatchEvent(new DragEvent("drop", at));
    source.dispatchEvent(new DragEvent("dragend", at));
  }, [item, cell]);
  await app.wait("the dragged card in Beta / In progress", (selector) => Boolean(document.querySelector(selector)), `${cell} ${item}`);
  check("WebKit's drop persists the move", (await app.request("GET", `/api/cards/${card}`)).body.column === "in_progress");
}

async function textEditing(app) {
  step("AppKit key routing into the WebKit textarea");
  await app.click(newCardButton("Alpha"));
  await typeInto(app, "#card-prompt", "abc");
  await app.key("Backspace");
  check("typing and Backspace edit the text", await shows(app, "#card-prompt", "ab"), await value(app, "#card-prompt"));
  await app.key("a", ["cmd"]);
  // Select All travels through the native edit menu. Wait before replacing it.
  await app.wait("all text selected", () => {
    const node = document.querySelector("#card-prompt");
    return node.selectionStart === 0 && node.selectionEnd === node.value.length;
  });
  await app.type(keptDraft);
  check("Command-A and typing replace it; Shift-Return adds a line", await shows(app, "#card-prompt", keptDraft), JSON.stringify(await value(app, "#card-prompt")));
  await app.key("Escape");
  await app.wait("the New card dialog to close", () => !document.querySelector("dialog.new-card"));
}

async function navigation(app, card) {
  step("Menus: Settings (Command-,), Back and Forward (Command-[ and Command-])");
  await app.key(",", ["cmd"]);
  check("Command-, opens Settings", await until(async () => (await dialogs(app)) === "settings", 5000), await dialogs(app));
  await app.key("Escape");
  check("Escape closes it", await until(async () => (await dialogs(app)) === "", 5000), await dialogs(app));
  await app.openConversation(card);
  await app.wait("the conversation", (id) => document.querySelector(".conversation .card-link")?.textContent === id, card);
  await app.key("[", ["cmd"]);
  check("Command-[ goes back to the board", await until(async () => (await app.evaluate(() => location.hash)) === "", 5000), await app.evaluate(() => location.hash));
  await app.key("]", ["cmd"]);
  check("Command-] forward to the conversation", await until(async () => (await app.evaluate(() => location.hash)).startsWith(`#conversation=${card}`), 5000));
  await app.key("[", ["cmd"]);
  await app.wait("the board", () => location.hash === "");
}

const opened = (desktop) => existsSync(desktop.opened) ? readFileSync(desktop.opened, "utf8").trim().split("\n").filter(Boolean).map((line) => JSON.parse(line)) : [];

async function links(desktop, app) {
  step("WebKit navigation policy (system opener recorder and an unused PATH decoy)");
  const before = opened(desktop).length;
  const follow = (href, target) => app.evaluate(([h, t]) => {
    const a = Object.assign(document.createElement("a"), { href: h, textContent: "qa" });
    if (t) a.target = t;
    document.body.append(a);
    a.click();
    a.remove();
    return true;
  }, [href, target]);
  const settle = () => sleep(1500);
  const stays = async () => (await app.evaluate(() => location.href)) === "wails://localhost/" && Boolean(await app.evaluate(() => document.querySelector("#board")));
  await follow("https://example.invalid/page?x=1", "_blank");
  await follow("mailto:someone@example.invalid?subject=Hello", "_blank");
  check("a web link and a mail link opening a new window go to the system", await until(() => opened(desktop).length === before + 2, 5000)
    && JSON.stringify(opened(desktop).slice(before).map(String).sort()) === JSON.stringify(["https://example.invalid/page?x=1", "mailto:someone@example.invalid?subject=Hello"]), JSON.stringify(opened(desktop).slice(before)));
  const refused = [
    ["a link in the same window", () => follow("https://example.invalid/same")],
    ["a link with credentials", () => follow("https://user:secret@example.invalid/", "_blank")],
    ["window.open", () => app.evaluate(() => window.open("https://example.invalid/popup") === null)],
    ["location.href", () => app.evaluate(() => { location.href = "https://example.invalid/away"; return true; })],
  ];
  for (const [name, act] of refused) {
    const count = opened(desktop).length;
    const result = await act();
    await settle();
    check(`${name}: refused, the page stays`, result !== false && opened(desktop).length === count && await stays(), JSON.stringify(opened(desktop).slice(count)));
  }
  const frames = await app.evaluate(async () => {
    const remote = Object.assign(document.createElement("iframe"), { src: "https://example.invalid/frame" });
    const local = document.createElement("iframe");
    document.body.append(remote, local);
    // Write into the initial same-origin document so the probe actually
    // attempts a popup even when policy denies all iframe navigations.
    const doc = local.contentDocument;
    const link = Object.assign(doc.createElement("a"), { href: "https://example.invalid/from-frame", target: "_blank" });
    doc.body.append(link);
    link.click();
    await new Promise((ok) => setTimeout(ok, 1000));
    // A refused frame keeps its first, empty document, of this origin.
    const result = { remote: remote.contentDocument?.URL ?? "cross-origin" };
    remote.remove();
    local.remove();
    return result;
  });
  check("a frame from elsewhere is not loaded, and a link in a frame opens nothing", frames.remote === "about:blank" && opened(desktop).length === before + 2 && await stays(), JSON.stringify({ frames, opened: opened(desktop).slice(before + 2) }));
}

async function fileLink(desktop, app, card) {
  step("Card details link through the Mac file opener recorder");
  const notes = join(desktop.folder, "notes.md");
  writeFileSync(notes, "# notes\n");
  const count = opened(desktop).length;
  await app.click(cardButton(card));
  await app.click('dialog.card-detail button[aria-controls="card-description"]');
  await app.click("dialog.card-detail button.file-link");
  check("the linked file reaches the host opener", await until(() => opened(desktop).length === count + 1, 5000)
    && JSON.stringify(opened(desktop).at(-1)) === JSON.stringify([notes]));
  await app.click("dialog.card-detail a[target=_blank]");
  check("the details web link reaches the host opener", await until(() => opened(desktop).length === count + 2, 5000)
    && JSON.stringify(opened(desktop).at(-1)) === JSON.stringify(["https://example.invalid/docs"]));
  await app.click("dialog.card-detail .card-close");
}

async function chooser(desktop, app) {
  step("The folder panel: cancel, and one panel at a time");
  const folders = async () => (await app.request("GET", "/api/settings")).body.folders?.length ?? 0;
  const before = await folders();
  await app.evaluate(() => { window.qaPick = fetch("/api/folders/pick", { method: "POST", headers: { "X-Lunar-Binding": document.querySelector('meta[name="lunar-binding"]').content } }).then((r) => r.status); });
  check("Add folder opens one panel on the window", await until(async () => (await app.panels()) === 1, 10000));
  const second = await app.request("POST", "/api/folders/pick");
  check("a second request is refused while it is open", second.status === 409 && second.body.error === "picker_busy" && (await app.panels()) === 1, JSON.stringify(second));
  await app.cancelFolder();
  check("Cancel closes it and adds nothing", (await app.evaluate(() => window.qaPick)) === 204 && (await app.panels()) === 0 && (await folders()) === before);
  await app.evaluate(() => { window.qaPick = fetch("/api/folders/pick", { method: "POST", headers: { "X-Lunar-Binding": document.querySelector('meta[name="lunar-binding"]').content } }).then((r) => r.json()); });
  if (!(await until(async () => (await app.panels()) === 1, 10000))) throw new Error("the second folder panel did not open");
  await app.chooseFolder(desktop.folder);
  const added = await app.evaluate(() => window.qaPick);
  check("a folder chosen in it is registered", added.path === desktop.folder && (await folders()) === before + 1, desktop.sanitized(JSON.stringify(added)));
}

async function composerBeforeQuit(app, card) {
  await app.openConversation(card);
  await app.fill(".composer textarea", "session only");
  await app.evaluate(() => { location.hash = ""; });
  await app.wait("Overview after leaving the composer", () => location.hash === "" && !document.querySelector(".content").hidden);
}

async function savedDraft(app, lane, expected) {
  await app.click(newCardButton(lane));
  await app.wait("the saved New card text", (text) => document.querySelector("#card-prompt")?.value === text, expected);
  await app.click("dialog.new-card [aria-label='Close']");
  await app.wait("the New card dialog to close", () => !document.querySelector("dialog.new-card"));
}

async function afterQuit(app, card, run) {
  step("WebKit drafts after a native Quit and restart");
  await savedDraft(app, "Alpha", keptDraft);
  await savedDraft(app, "Beta", retriedDraft);
  await app.openConversation(card);
  await app.wait("the reopened composer", () => document.querySelector(".composer textarea") !== null, null, 20000);
  const latest = (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body;
  check("the same run is live, with no unsent composer text", latest?.id === run && latest.state !== "ended"
    && (await value(app, ".composer textarea")) === "");
  await app.evaluate(() => { location.hash = ""; });
  await app.wait("Overview after checking the reopened composer", () => location.hash === "" && !document.querySelector(".content").hidden);
}

async function retry(desktop, app) {
  step("Quit when unsent text cannot be saved: Cancel, then Quit again");
  await app.click(newCardButton("Beta"));
  await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
  await app.evaluate(() => {
    const input = document.querySelector("#card-prompt");
    input.value = "x".repeat((1 << 20) + 16);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  let refused = "";
  try {
    await app.quit();
  } catch (error) {
    refused = error.message;
  }
  const shown = await app.alert();
  check("normal Quit fails and says what could not be saved",
    refused === `unexpected alert on Quit: ${shown}` && shown?.includes("Some changes could not be saved") &&
    shown.includes("too long to keep"), refused || String(shown));
  await app.alert(1);
  check("Cancel keeps the app and its page", await until(async () => (await app.alert()) === null, 5000) && alive(app.pid)
    && (await app.evaluate(() => document.querySelector("#card-prompt")?.value.length)) === (1 << 20) + 16);
  await front(desktop, app);
  await app.fill("#card-prompt", retriedDraft.slice(0, -1));
  await app.evaluate(() => {
    const field = document.querySelector("#card-prompt");
    field.setSelectionRange(field.value.length, field.value.length);
  });
  await typeInto(app, "#card-prompt", retriedDraft.at(-1));
  const pid = app.pid;
  await app.quit();
  check("then Quit saves and ends it", !alive(pid));
}

async function signIn(desktop, app) {
  step("Sign-in through a fixture CLI (the page opens with the fake `open`)");
  rmSync(join(desktop.work, "cli", "claude.signed"));
  await app.key(",", ["cmd"]);
  await app.wait("Settings", () => Boolean(document.querySelector("dialog.settings[open]")));
  const button = (name) => app.wait(`the button ${name}`, (n) => {
    const found = [...document.querySelectorAll("dialog.settings button")].find((b) => (b.getAttribute("aria-label") ?? b.textContent.trim()) === n && b.checkVisibility());
    found?.click();
    return Boolean(found);
  }, name, 20000);
  await app.wait("Check again", () => [...document.querySelectorAll("dialog.settings button")].some((b) => b.textContent.trim() === "Check again" || b.getAttribute("aria-label") === "Sign in Claude Code"), null, 20000);
  if (!(await app.evaluate(() => [...document.querySelectorAll("dialog.settings button")].some((b) => b.getAttribute("aria-label") === "Sign in Claude Code")))) await button("Check again");
  const count = opened(desktop).length;
  await button("Sign in Claude Code");
  await button("Open sign-in");
  check("Open sign-in hands the provider's page to the system", await until(() => opened(desktop).some((args, i) => i >= count && args[0] === "https://claude.ai/oauth/authorize?fixture=1"), 15000), JSON.stringify(opened(desktop).slice(count)));
  await app.click('dialog.settings [data-focus="login-cancel"]');
  await app.key("Escape");
  await app.wait("Settings to close", () => !document.querySelector("dialog[open]"));
}

const notices = (desktop) => existsSync(join(desktop.notices, "log.jsonl")) ? readFileSync(join(desktop.notices, "log.jsonl"), "utf8").trim().split("\n").filter(Boolean).map((line) => JSON.parse(line)) : [];
const delivered = (desktop) => notices(desktop).filter((entry) => entry.op === "deliver");

async function notifications(desktop, app, seed, cards) {
  step("Notifications while hidden (a stand-in for the system's center; in front or not is AppKit's)");
  await app.key(",", ["cmd"]);
  await app.wait("Settings", () => Boolean(document.querySelector("dialog.settings[open]")));
  await app.click('.settings-rail [data-section="notifications"]');
  const switches = () => app.evaluate(() => [...document.querySelectorAll("#notifications [role=switch]")].map((node) => node.getAttribute("aria-checked")).join());
  await app.wait("the switches", () => document.querySelectorAll("#notifications [role=switch]:not([aria-disabled])").length === 2);
  check("both are off until turned on", (await switches()) === "false,false");
  const flip = (index) => app.wait(`switch ${index}`, (i) => { const node = document.querySelectorAll("#notifications [role=switch]")[i]; node?.click(); return Boolean(node); }, index);
  await flip(0);
  check("turning one on asks the system once", await until(async () => (await switches()) === "true,false", 5000) && notices(desktop).filter((e) => e.op === "request").length === 1);
  await flip(1);
  check("the second asks nothing more", await until(async () => (await switches()) === "true,true", 5000) && notices(desktop).filter((e) => e.op === "request").length === 1, await switches());
  const stored = (await app.request("GET", "/api/desktop/notifications", { headers: await session(app) })).body;
  check("they are kept in the profile", stored.input === true && stored.finish === true && stored.permission === "granted", JSON.stringify(stored));
  await app.key("Escape");

  const asking = seed("start", cards.ask);
  const working = seed("start", cards.work);
  seed("append", working, [["status", { state: "working" }]]);
  await sleep(5000);
  check("nothing is shown while Lunar is in front", delivered(desktop).length === 0, JSON.stringify(delivered(desktop)));
  await app.commandW();
  check("Command-W hides the window", await until(async () => (await app.window()).visible === 0, 5000));
  await sleep(5000);
  seed("append", asking, [["request", { id: "q1", type: "selection", title: "Which one?", options: [{ label: "A" }] }]]);
  seed("append", working, [["status", { state: "idle" }]]);
  check("an agent that needs input and one that finishes each notify while hidden", await until(() => delivered(desktop).length >= 2, 15000), JSON.stringify(delivered(desktop)));
  await sleep(5000);
  const shown = delivered(desktop);
  const byRun = Object.fromEntries(shown.map((entry) => [entry.run, entry]));
  const profile = await app.evaluate(() => document.querySelector('meta[name="lunar-profile"]')?.content);
  check("once each, with the right title, card and profile", shown.length === 2 && byRun[asking]?.title === "Needs your input" && byRun[asking]?.card === cards.ask
    && byRun[working]?.title === "Agent finished" && byRun[working]?.card === cards.work && byRun[working]?.id === `${profile}:${working}`
    && shown.every((entry) => entry.profile === profile && entry.subtitle), JSON.stringify(shown));

  await app.notificationClick(cards.work, working, byRun[working]?.profile);
  check("a click shows the window", await until(async () => (await app.window()).visible === 1, 10000));
  const target = `#conversation=${encodeURIComponent(cards.work)}&run=${encodeURIComponent(working)}`;
  check("with that exact run's conversation", await until(async () => (await app.evaluate(() => location.hash)) === target, 10000), await app.evaluate(() => location.hash));
  await front(desktop, app);
  seed("append", working, [["status", { state: "working" }]]);
  await sleep(3000);
  seed("append", working, [["status", { state: "idle" }]]);
  await sleep(5000);
  check("back in front, a finish shows nothing", delivered(desktop).length === 2, JSON.stringify(delivered(desktop)));
  seed("end", asking);
  seed("end", working);
  await app.evaluate(() => { location.hash = ""; });
  await app.wait("Overview after the notification click", () => location.hash === "" && !document.querySelector(".content").hidden);
}

async function buildFixture(desktop) {
  step(`Build the Mac fixture with recorders${desktop.hardened ? " and ad hoc hardened signing" : ""}`);
  await desktop.build({ doubles: true });
  if (desktop.hardened) {
    // codesign describes the signature on stderr.
    const shown = execFileSync("/bin/sh", ["-c", '/usr/bin/codesign -dv "$1" 2>&1', "sh", desktop.bundle], { encoding: "utf8", timeout: 10000 });
    check("the app has the hardened runtime", /flags=0x10002\(adhoc,runtime\)/.test(shown), desktop.sanitized(shown));
  }
  const seedBin = join(desktop.work, "seed");
  desktop.buildHelper("seed build", ["-o", seedBin, "./qa/smoke/seed"], { timeout: 240000 });
  return (command, id, events) => execFileSync(seedBin, [desktop.data, command, id], {
    input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL",
  }).trim();
}

async function webkitChecks(desktop, app, card) {
  await webkitDrag(app, card);
  await links(desktop, app);
}

async function nativeChecks(desktop, app, seed, cards) {
  await front(desktop, app);
  await navigation(app, cards.linked);
  await chooser(desktop, app);
  await fileLink(desktop, app, cards.linked);
  await notifications(desktop, app, seed, cards);
  await signIn(desktop, app);
  await textEditing(app);
  const run = seed("start", cards.linked);
  await composerBeforeQuit(app, cards.linked);
  await noPageErrors(app);
  await retry(desktop, app);
  return run;
}

const versionText = async (app) => {
  await app.wait("the version", () => !document.querySelector("#build-version").textContent.includes("…"));
  return app.text("#build-version");
};

const boardSnapshot = async (app) => ({
  lanes: await lanes(app),
  totals: await app.text("#totals"),
  cards: await app.evaluate(() => [...document.querySelectorAll(".card-open")].map((node) => node.dataset.id).sort()),
});

async function replacement(desktop, app) {
  step("Bundle replacement on the same profile");
  const before = await boardSnapshot(app);
  const oldVersion = await versionText(app);
  await app.quit();
  const version = `${readFileSync(join(checkout, "cmd/lunar/version.go"), "utf8").match(/^var Version = "(.*)"$/m)[1]}-qa.next`;
  await desktop.replace({ doubles: true, version });

  const updated = await desktop.launch();
  await ready(updated);
  const shown = await versionText(updated);
  check("the version changes to the replacement build", shown !== oldVersion && shown.startsWith(`v${version} `), shown);
  const after = await boardSnapshot(updated);
  check("the replacement keeps the same lanes, cards and totals", JSON.stringify(after) === JSON.stringify(before), JSON.stringify(after));
  await savedDraft(updated, "Alpha", keptDraft);
  const stored = (await updated.request("GET", "/api/desktop/notifications", { headers: await session(updated) })).body;
  check("the replacement keeps the notification switches", stored.input === true && stored.finish === true, JSON.stringify(stored));
  await noPageErrors(updated);
  await updated.quit();
}

async function journey(desktop) {
  const seed = await buildFixture(desktop);
  const first = await desktop.launch();
  await ready(first);
  const cards = await seedBoard(desktop, first);
  await webkitChecks(desktop, first, cards.linked);
  const run = await nativeChecks(desktop, first, seed, cards);

  const reopened = await desktop.launch();
  await ready(reopened);
  await afterQuit(reopened, cards.linked, run);
  seed("end", run);
  await noPageErrors(reopened);
  await replacement(desktop, reopened);
}

const desktop = new Desktop({ mode });
desktop.hardened = option === "--hardened";
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => {
  process.exitCode = 1;
  stop(new Error(`interrupted by ${signal}`));
});
const timer = setTimeout(() => stop(new Error(`not finished within ${limit} ms`)), limit);
try {
  await Promise.race([journey(desktop), stopped]);
} catch (error) {
  check("the journey finishes", false, desktop.sanitized(error.stack ?? String(error)));
  console.log(await desktop.diagnose());
}
clearTimeout(timer);
stopped.catch(() => {}); // a signal from here on does not stop the cleanup

step("The open on PATH");
check("the decoy `open` ahead on PATH was never run, by a link or a sign-in", !existsSync(desktop.decoyOpened) || readFileSync(desktop.decoyOpened, "utf8").trim() === "");
step("Cleanup");
const began = Date.now();
await desktop.close((name, ok, detail) => check(name, ok, detail && desktop.sanitized(detail)));
check("no process of the run is left", desktop.processes().length === 0);
const { files: left, kept } = desktop.leftovers();
check("and no file", left.length === 0, desktop.sanitized(left.join()));
console.log(`  cleaned up in ${((Date.now() - began) / 1000).toFixed(1)} s; macOS keeps ${kept} empty directories of WebKit's`);
finish();
process.exit();

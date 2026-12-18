// What the browser checks of qa/smoke cover, done again in the packaged Mac app's
// window and WebKit, with what only the app has: its menus, its folder panel,
// links leaving the window, Quit with unsaved text, notifications while hidden,
// and an update of the app. See README.md.
//   node qa/desktop/parity.mjs [--hardened]
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, readFileSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { join } from "node:path";
import { reporter, until } from "../smoke/harness.mjs";
import { alive, checkout, Desktop, unsupported } from "./harness.mjs";

const limit = 10 * 60 * 1000; // of everything before the cleanup
const args = process.argv.slice(2);
if (args.length > 1 || (args.length && args[0] !== "--hardened")) {
  console.error("usage: node qa/desktop/parity.mjs [--hardened]");
  process.exit(2);
}
const obstacle = unsupported();
if (obstacle) {
  console.error(`qa/desktop: not run: ${obstacle}`);
  process.exit(2);
}

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const sleep = (ms) => new Promise((ok) => setTimeout(ok, ms));
const markdown = "# Plan heading\n\n- first item\n- second `code` item\n\nSee [the notes](NOTES) and [the site](https://example.invalid/docs).";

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
const focused = (app, selector) => app.evaluate((s) => document.activeElement === document.querySelector(s), selector);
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

async function newCard(app, lane, text) {
  await app.click(`section.lane[aria-label="${lane}"] .new-card-button`);
  await app.fill("#card-prompt", text);
  await app.click("dialog.new-card button[type=submit]");
  await app.wait("the new card", (l) => !document.querySelector("dialog.new-card") && Boolean(document.querySelector(`section.lane[aria-label="${l}"] .card-open`)), lane);
  return app.evaluate((l) => [...document.querySelectorAll(`section.lane[aria-label="${l}"] .card-open`)].at(-1).dataset.id, lane);
}

// Drags with the page's own drag events: WebKit's DataTransfer and the page's
// handlers, not the system's drag session.
const drag = (app, from, to, half) => app.evaluate(([f, t, h]) => {
  const source = document.querySelector(f);
  const target = document.querySelector(t);
  const data = new DataTransfer();
  const box = target.getBoundingClientRect();
  const at = { bubbles: true, cancelable: true, dataTransfer: data, clientX: box.left + 10, clientY: h === "upper" ? box.top + 4 : box.bottom - 4 };
  source.dispatchEvent(new DragEvent("dragstart", at));
  target.dispatchEvent(new DragEvent("dragenter", at));
  target.dispatchEvent(new DragEvent("dragover", at));
  target.dispatchEvent(new DragEvent("drop", at));
  source.dispatchEvent(new DragEvent("dragend", at));
  return true;
}, [from, to, half]);

const projectOrder = async (app) => (await app.request("GET", "/api/board")).body.lanes.map((lane) => lane.name).join("|");

async function board(desktop, app) {
  step("Board: projects, drag, reorder and collapse (script-made drag events)");
  await front(desktop, app);
  for (const name of ["Alpha", "Beta", "Gamma"]) {
    await app.click(".add-project");
    await typeInto(app, "#project-name", name);
    await app.key("Enter");
    await app.wait(`the lane ${name}`, (n) => Boolean(document.querySelector(`section.lane[aria-label="${n}"]`)), name);
  }
  check("projects typed and entered with the keyboard get lanes", (await lanes(app)) === "Unassigned|Alpha|Beta|Gamma", await lanes(app));
  await app.click(".add-project");
  await typeInto(app, "#project-name", "Never");
  await app.key("Escape");
  await app.wait("the name field to go", () => !document.querySelector("#project-name"));
  check("Escape cancels a new project", (await projectOrder(app)) === "Unassigned|Alpha|Beta|Gamma");

  const card = await newCard(app, "Alpha", markdown.replace("NOTES", encodeURI(join(desktop.folder, "notes.md"))));
  const item = `.card-open[data-id="${card}"]`;
  await drag(app, `li.card:has(${item})`, 'div.cell[aria-label="Beta, In progress"]');
  const moved = async () => (await app.request("GET", `/api/cards/${card}`)).body;
  check("a card dragged to another lane and column moves there", await until(async () => (await moved()).column === "in_progress", 10000)
    && await app.evaluate((s) => Boolean(document.querySelector(`div.cell[aria-label="Beta, In progress"] ${s}`)), item), JSON.stringify(await moved()));

  await drag(app, 'section.lane[aria-label="Gamma"] .reorder', 'section.lane[aria-label="Alpha"]', "upper");
  check("a project dragged by its handle goes where it is dropped", await until(async () => (await projectOrder(app)) === "Unassigned|Gamma|Alpha|Beta", 10000), await projectOrder(app));
  await app.wait("the handle to focus", () => { const node = document.querySelector('section.lane[aria-label="Gamma"] .reorder'); node.focus(); return document.activeElement === node; });
  await app.key("ArrowDown");
  check("↓ on a focused handle moves it one place", await until(async () => (await projectOrder(app)) === "Unassigned|Alpha|Gamma|Beta", 10000), await projectOrder(app));
  await app.wait("the handle to focus", () => { const node = document.querySelector('section.lane[aria-label="Gamma"] .reorder'); node.focus(); return document.activeElement === node; });
  await app.key("ArrowUp");
  check("and ↑ back", await until(async () => (await projectOrder(app)) === "Unassigned|Gamma|Alpha|Beta", 10000), await projectOrder(app));
  check("the page shows the stored order", (await lanes(app)) === "Unassigned|Gamma|Alpha|Beta", await lanes(app));

  const hidden = () => app.evaluate(() => document.querySelector('section.lane[aria-label="Beta"] .cells').hidden);
  await app.click('section.lane[aria-label="Beta"] .band');
  check("a click on a lane's header collapses it", await hidden());
  await app.click('section.lane[aria-label="Beta"] .band');
  check("and another expands it", !(await hidden()));

  step("Card details: Markdown and the ways out of a modal");
  await app.click(item);
  await app.wait("the details", () => Boolean(document.querySelector("dialog.card-detail .markdown")));
  const rendered = await app.evaluate(() => {
    const md = document.querySelector("dialog.card-detail .markdown");
    return { heading: md.querySelector("h3")?.textContent, items: md.querySelectorAll("li").length, code: md.querySelector("li code")?.textContent,
      web: md.querySelector("a")?.getAttribute("target"), file: md.querySelector("button.file-link")?.textContent };
  });
  check("the description shows as Markdown", rendered.heading === "Plan heading" && rendered.items === 2 && rendered.code === "code" && rendered.web === "_blank" && rendered.file === "the notes", JSON.stringify(rendered));
  await app.key("Escape");
  check("Escape closes it", await until(async () => (await dialogs(app)) === "", 5000), await dialogs(app));
  await app.click(item);
  await app.click("dialog.card-detail .card-close");
  check("so does ×", await until(async () => (await dialogs(app)) === "", 5000));
  await app.click(item);
  await app.wait("the details", () => Boolean(document.querySelector("dialog.card-detail[open]")));
  await app.evaluate(() => {
    const dialog = document.querySelector("dialog.card-detail");
    const box = dialog.getBoundingClientRect();
    const at = { bubbles: true, cancelable: true, clientX: Math.max(2, box.left - 20), clientY: Math.max(2, box.top - 20), button: 0 };
    dialog.dispatchEvent(new PointerEvent("pointerdown", at));
    dialog.dispatchEvent(new MouseEvent("mousedown", at));
    dialog.dispatchEvent(new PointerEvent("pointerup", at));
    dialog.dispatchEvent(new MouseEvent("mouseup", at));
    dialog.dispatchEvent(new MouseEvent("click", at));
  });
  check("and a click outside it (script-made)", await until(async () => (await dialogs(app)) === "", 5000), await dialogs(app));

  step("Editing with the keyboard");
  await app.click('section.lane[aria-label="Gamma"] .new-card-button');
  await typeInto(app, "#card-prompt", "abc");
  await app.key("Backspace");
  check("typing and Backspace edit the text", await shows(app, "#card-prompt", "ab"), await value(app, "#card-prompt"));
  await app.key("a", ["cmd"]);
  // Select All takes another way into WebKit than keys, which can overtake it.
  await app.wait("all of it to be selected", () => { const node = document.querySelector("#card-prompt"); return node.selectionStart === 0 && node.selectionEnd === node.value.length; });
  await app.type("Line one\nline two");
  check("Command-A and typing replace it; Shift-Return adds a line", await shows(app, "#card-prompt", "Line one\nline two"), JSON.stringify(await value(app, "#card-prompt")));
  await app.click("dialog.new-card .actions button:not([type=submit])"); // cancel: clears it
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  await noPageErrors(app);
  return card;
}

async function navigation(desktop, app, card) {
  step("Menus: Settings (Command-,), Back and Forward (Command-[ and Command-])");
  await front(desktop, app);
  await app.key(",", ["cmd"]);
  check("Command-, opens Settings", await until(async () => (await dialogs(app)) === "settings", 5000), await dialogs(app));
  await app.key("Escape");
  check("Escape closes it", await until(async () => (await dialogs(app)) === "", 5000), await dialogs(app));
  await app.evaluate((id) => { location.hash = `#conversation=${id}`; }, card);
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
  step("Links and frames (fake system open; a decoy `open` on PATH; nothing leaves the Mac)");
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
    ["a mail link with an attachment", () => follow("mailto:someone@example.invalid?attach=/etc/hosts", "_blank")],
    ["a file link", () => follow("file:///etc/hosts", "_blank")],
    ["another scheme", () => follow("vscode://file/etc/hosts", "_blank")],
    ["window.open", () => app.evaluate(() => window.open("https://example.invalid/popup") === null)],
    ["location.href", () => app.evaluate(() => { location.href = "https://example.invalid/away"; return true; })],
  ];
  for (const [name, act] of refused) {
    const count = opened(desktop).length;
    await act();
    await settle();
    check(`${name}: refused, the page stays`, opened(desktop).length === count && await stays(), JSON.stringify(opened(desktop).slice(count)));
  }
  const frames = await app.evaluate(async () => {
    const remote = Object.assign(document.createElement("iframe"), { src: "https://example.invalid/frame" });
    const local = Object.assign(document.createElement("iframe"), { srcdoc: '<a href="https://example.invalid/from-frame" target="_blank">x</a>' });
    document.body.append(remote, local);
    await new Promise((ok) => setTimeout(ok, 1000));
    local.contentDocument?.querySelector("a")?.click();
    await new Promise((ok) => setTimeout(ok, 1000));
    // A refused frame keeps its first, empty document, of this origin.
    const result = { remote: remote.contentDocument?.URL ?? "cross-origin" };
    remote.remove();
    local.remove();
    return result;
  });
  check("a frame from elsewhere is not loaded, and a link in a frame opens nothing", frames.remote === "about:blank" && opened(desktop).length === before + 2 && await stays(), JSON.stringify({ frames, opened: opened(desktop).slice(before + 2) }));
}

async function files(desktop, app) {
  step("Linked files (a stand-in for /usr/bin/open, in this build only)");
  const folder = desktop.folder;
  writeFileSync(join(folder, "notes.md"), "# notes\n");
  writeFileSync(join(folder, "run.command"), "#!/bin/sh\necho hi\n");
  writeFileSync(join(folder, "data.bin"), Buffer.from([0, 1, 2, 3]));
  mkdirSync(join(folder, "sub"));
  writeFileSync(join(desktop.work, "outside.md"), "outside\n");
  symlinkSync(join(desktop.work, "outside.md"), join(folder, "escape.md"));
  const headers = await session(app);
  const open = (target, h = headers) => app.request("POST", "/api/files/open", { body: { target, run: "" }, headers: h });
  const count = opened(desktop).length;
  const answers = [];
  for (const name of ["notes.md", "run.command", "data.bin", "sub"]) answers.push((await open(join(folder, name))).status);
  check("each linked file opens", answers.every((status) => status === 204), answers.join());
  check("documents in their app, text and scripts in the editor, the rest shown in Finder",
    JSON.stringify(opened(desktop).slice(count)) === JSON.stringify([[join(folder, "notes.md")], ["-t", join(folder, "run.command")], ["-R", join(folder, "data.bin")], ["-R", join(folder, "sub")]]),
    desktop.sanitized(JSON.stringify(opened(desktop).slice(count))));
  const outcomes = {
    symlink: await open(join(folder, "escape.md")),
    dotdot: await open(`${folder}/../outside.md`),
    missing: await open(join(folder, "missing.md")),
    relative: await open("notes.md"),
  };
  const codes = Object.fromEntries(Object.entries(outcomes).map(([name, out]) => [name, `${out.status} ${out.body?.error}`]));
  check("escapes by symlink and .. are refused, as are a missing file and a relative path without a run",
    codes.symlink === "403 file_not_allowed" && codes.dotdot === "403 file_not_allowed" && codes.missing === "404 file_not_found" && codes.relative.startsWith("400"), JSON.stringify(codes));
  const without = await open(join(folder, "notes.md"), {});
  const stale = await open(join(folder, "notes.md"), { "X-Lunar-Session": "0".repeat(headers["X-Lunar-Session"].length) });
  check("without the page's session nothing opens", without.status === 403 && stale.status === 403 && opened(desktop).length === count + 4, `${without.status} ${stale.status}`);
  // The link in a card's details, clicked in the page.
  const card = await app.evaluate(() => document.querySelector('div.cell[aria-label="Beta, In progress"] .card-open').dataset.id);
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail button.file-link");
  check("a file link in card details opens the file", await until(() => opened(desktop).length === count + 5, 5000)
    && JSON.stringify(opened(desktop).at(-1)) === JSON.stringify([join(folder, "notes.md")]));
  await app.click("dialog.card-detail a[target=_blank]");
  check("and its web link goes to the system", await until(() => JSON.stringify(opened(desktop).at(-1)) === JSON.stringify(["https://example.invalid/docs"]), 5000));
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
  await app.chooseFolder(desktop.folder);
  const added = await app.evaluate(() => window.qaPick);
  check("a folder chosen in it is registered", added.path === desktop.folder && (await folders()) === before + 1, desktop.sanitized(JSON.stringify(added)));
}

async function conversation(desktop, app, card) {
  step("Launcher and conversation (fixture agent in a real tmux pane)");
  await app.click(`.card-open[data-id="${card}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await app.click("#launch-folder");
  await app.click('#launch-folder-menu [role=option][data-value="add"]');
  await app.chooseFolder(desktop.folder);
  await app.wait("the chosen folder", (path) => document.querySelector("#launch-folder")?.getAttribute("aria-label") === `Repository: my repo, ${path}`, desktop.folder);
  await app.wait("the runtime", () => document.querySelector("#launch-runtime")?.dataset.value === "claude", null, 30000);
  await typeInto(app, "#launch-prompt", "First line\nsecond line");
  check("Shift-Return adds a line in the prompt", (await value(app, "#launch-prompt")) === "First line\nsecond line");
  await app.key("Enter");
  const readRun = async () => (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body;
  check("Return starts the conversation", await until(async () => Boolean(await readRun()), 15000));
  const run = await readRun();
  const record = join(desktop.data, "fixture-runs", `${run.id}.jsonl`);
  const turns = () => { try { return readFileSync(record, "utf8").trim().split("\n").map((line) => JSON.parse(line)); } catch { return []; } };
  check("the agent gets the prompt", await until(() => turns().length === 1, 20000) && turns()[0] === "First line\nsecond line", JSON.stringify(turns()));
  await app.wait("the composer", () => document.querySelector(".composer .send")?.getAttribute("aria-label") === "Send", null, 20000);
  await typeInto(app, ".composer textarea", "A follow-up");
  await app.key("Enter");
  check("Return in the composer sends a follow-up", await until(() => turns().length === 2, 20000) && turns()[1] === "A follow-up", JSON.stringify(turns()));
  return { run, turns };
}

async function draftsBeforeQuit(desktop, app, card, other) {
  step("Unsent text, typed right before Quit");
  await typeInto(app, ".composer textarea", "session only");
  await app.evaluate(() => { location.hash = ""; });
  await app.wait("the board", () => Boolean(document.querySelector('section.lane[aria-label="Alpha"] .new-card-button')?.checkVisibility()));
  // A cleared draft: kept first, then cancelled.
  await app.click('section.lane[aria-label="Alpha"] .new-card-button');
  await typeInto(app, "#card-prompt", "to be cleared");
  await sleep(1000);
  await app.click("dialog.new-card .actions button:not([type=submit])");
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
  // A launcher prompt for another card, closed unsent.
  await app.click(`.card-open[data-id="${other}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await typeInto(app, "#launch-prompt", "launcher draft");
  await app.key("Escape");
  await app.wait("the launcher to close", () => !document.querySelector("dialog.launcher"));
  // And New card text, with Quit straight after the last key.
  await app.click('section.lane[aria-label="Gamma"] .new-card-button');
  await typeInto(app, "#card-prompt", "typed just before Quit");
  const pid = app.pid;
  await app.quit();
  check("Quit ends the app", !alive(pid));
}

async function draftsAfterQuit(app, card, other, first) {
  step("After reopening");
  const cardText = async (lane) => {
    await app.click(`section.lane[aria-label="${lane}"] .new-card-button`);
    await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
    await sleep(500);
    const text = await value(app, "#card-prompt");
    await app.key("Escape");
    await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));
    return text;
  };
  check("New card text typed just before Quit is kept", (await cardText("Gamma")) === "typed just before Quit");
  check("a cleared one stays gone", (await cardText("Alpha")) === "");
  await app.click(`.card-open[data-id="${other}"]`);
  await app.click("dialog.card-detail .card-action button.primary");
  await app.wait("the launcher", () => document.querySelector("#launch-prompt") !== null);
  check("so is a launcher prompt, and the folder chosen", (await value(app, "#launch-prompt")) === "launcher draft"
    && await app.evaluate(() => document.querySelector("#launch-folder")?.getAttribute("aria-label")?.startsWith("Repository: my repo")));
  await app.key("Escape");
  await app.wait("the launcher to close", () => !document.querySelector("dialog.launcher"));
  await app.evaluate((id) => { location.hash = `#conversation=${id}`; }, card);
  await app.wait("the composer", () => document.querySelector(".composer textarea") !== null, null, 20000);
  check("unsent text in a conversation lasts only until Quit", (await value(app, ".composer textarea")) === "");
  check("the run is still live", (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body.id === first.id);

  step("End session, history and its link");
  await app.click(".end-session");
  check("End session ends the run", await until(async () => (await app.request("GET", `/api/cards/${card}/run`, { headers: await session(app) })).body.state === "ended", 20000));
  await app.evaluate(() => { location.hash = ""; });
  await app.wait("the board", () => location.hash === "" && !document.querySelector(".conversation:not([hidden]) .composer"));
  await app.click(`.card-open[data-id="${card}"]`);
  await app.wait("the history entry", (id) => Boolean(document.querySelector(`dialog.card-detail .history a[href*="run=${id}"]`)), first.id);
  await app.click(`dialog.card-detail .history a[href*="run=${first.id}"]`);
  check("the entry opens exactly that run", await until(async () => (await app.evaluate(() => location.hash)) === `#conversation=${card}&run=${first.id}`, 5000), await app.evaluate(() => location.hash));
  await app.wait("the transcript", (text) => document.querySelector(".conversation")?.textContent.includes(text), "A follow-up");
  await app.key("[", ["cmd"]);
  check("Back returns to the card", await until(async () => (await dialogs(app)) === "card-detail", 5000), await dialogs(app));
  await app.key("Escape");
  await app.wait("no dialog", () => !document.querySelector("dialog[open]"));
}

async function retry(desktop, app) {
  step("Quit when unsent text cannot be saved: Cancel, then Quit again");
  await app.click('section.lane[aria-label="Beta"] .new-card-button');
  await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
  await app.evaluate(() => {
    const input = document.querySelector("#card-prompt");
    input.value = "x".repeat((1 << 20) + 16);
    input.dispatchEvent(new Event("input", { bubbles: true }));
  });
  await sleep(1000);
  await app.askToQuit();
  let shown = null;
  await until(async () => (shown = await app.alert()) !== null, 15000);
  check("Quit says what could not be saved", shown?.includes("Some changes could not be saved") && shown.includes("too long to keep"), String(shown));
  await app.alert(1);
  check("Cancel keeps the app and its page", await until(async () => (await app.alert()) === null, 5000) && alive(app.pid)
    && (await app.evaluate(() => document.querySelector("#card-prompt")?.value.length)) === (1 << 20) + 16);
  await app.fill("#card-prompt", "shortened after the refusal");
  await sleep(1000);
  const pid = app.pid;
  await app.quit();
  check("then Quit saves and ends it", !alive(pid));
}

async function decisions(desktop, app, seed, card) {
  step("A decision on a run (seeded request; the seeded run takes no answer)");
  const run = seed("start", card);
  seed("append", run, [["request", { id: "sel", type: "selection", title: "Pick a model", options: [{ label: "Fast" }, { label: "Careful" }] }]]);
  await app.evaluate((id) => { location.hash = `#conversation=${id}`; }, card);
  await app.wait("the request", () => document.querySelector(".conversation .decision .request")?.textContent.includes("Pick a model"), null, 20000);
  check("the form shows its choices", await app.evaluate(() => [...document.querySelectorAll(".conversation .decision .request button")].map((b) => b.textContent).join("|").includes("Fast|Careful")));
  await app.evaluate(() => [...document.querySelectorAll(".conversation .decision .request button")].find((b) => b.textContent === "Fast").click());
  check("an answer nobody takes stays in view as a failure", await until(() => app.evaluate(() => Boolean(document.querySelector(".conversation .decision .decision-failure")?.checkVisibility())), 10000));
  seed("end", run);
  await app.evaluate(() => { location.hash = ""; });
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
  await app.fill("dialog.settings input.login-input", "fixture-code");
  await button("Submit");
  check("the code signs it in", await until(() => app.evaluate(() => document.querySelector('dialog.settings .runtime-row[data-id="claude"]')?.textContent.includes("Ready")), 20000));
  await app.key("Escape");
  await app.wait("Settings to close", () => !document.querySelector("dialog[open]"));
}

const notices = (desktop) => existsSync(join(desktop.notices, "log.jsonl")) ? readFileSync(join(desktop.notices, "log.jsonl"), "utf8").trim().split("\n").filter(Boolean).map((line) => JSON.parse(line)) : [];
const delivered = (desktop) => notices(desktop).filter((entry) => entry.op === "deliver");

async function notifications(desktop, app, seed, cards) {
  step("Notifications while hidden (a stand-in for the system's center; in front or not is AppKit's)");
  await front(desktop, app);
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
  check("with that run's conversation", await until(async () => (await app.evaluate(() => location.hash)).startsWith(`#conversation=${cards.work}`), 10000), await app.evaluate(() => location.hash));
  await front(desktop, app);
  seed("append", working, [["status", { state: "working" }]]);
  await sleep(3000);
  seed("append", working, [["status", { state: "idle" }]]);
  await sleep(5000);
  check("back in front, a finish shows nothing", delivered(desktop).length === 2, JSON.stringify(delivered(desktop)));
  seed("end", asking);
  seed("end", working);
  await app.evaluate(() => { location.hash = ""; });
}

async function journey(desktop) {
  step(`Build (fixture app with the driver and the doubles${desktop.hardened ? ", signed ad hoc with the hardened runtime" : ""})`);
  await desktop.build({ doubles: true });
  if (desktop.hardened) {
    // codesign describes a signature on its standard error.
    const shown = execFileSync("/bin/sh", ["-c", '/usr/bin/codesign -dv "$1" 2>&1', "sh", desktop.bundle], { encoding: "utf8" });
    check("the app has the hardened runtime", /flags=0x10002\(adhoc,runtime\)/.test(shown), desktop.sanitized(shown));
  }
  const seedBin = join(desktop.work, "seed");
  execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: checkout, timeout: 240000 });
  const seed = (command, id, events) => execFileSync(seedBin, [desktop.data, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim();

  let app = await desktop.launch();
  await ready(app);
  const card = await board(desktop, app);
  await navigation(desktop, app, card);
  await links(desktop, app);
  await chooser(desktop, app);
  await files(desktop, app);
  const other = await newCard(app, "Gamma", "A card with a launcher draft");
  const { run } = await conversation(desktop, app, card);
  await draftsBeforeQuit(desktop, app, card, other);

  app = await desktop.launch();
  await ready(app);
  await front(desktop, app);
  await draftsAfterQuit(app, card, other, run);
  await retry(desktop, app);
  app = await desktop.launch();
  await ready(app);
  await front(desktop, app);
  await app.click('section.lane[aria-label="Beta"] .new-card-button');
  await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
  check("the text saved at the second Quit is there", await until(async () => (await value(app, "#card-prompt")) === "shortened after the refusal", 5000), String((await value(app, "#card-prompt"))?.length));
  await app.key("Escape");
  await app.wait("the dialog to close", () => !document.querySelector("dialog.new-card"));

  await decisions(desktop, app, seed, await newCard(app, "Alpha", "A card with a decision"));
  await signIn(desktop, app);
  await notifications(desktop, app, seed, { ask: await newCard(app, "Alpha", "A card that asks"), work: await newCard(app, "Alpha", "A card that works") });
  await noPageErrors(app);

  step("An unrelated data root");
  const otherRoot = join(desktop.work, "other root");
  mkdirSync(otherRoot, { mode: 0o700 });
  const beside = await desktop.launch({ env: { LUNAR_DESKTOP_ROOT: otherRoot } });
  await ready(beside);
  check("a second app on its own root shows none of the first's board", beside.pid !== app.pid && alive(app.pid) && (await lanes(beside)) === "Unassigned");
  await beside.quit();

  step("Replacing the app, as an update does");
  const before = { lanes: await lanes(app), totals: await app.text("#totals") };
  await app.quit();
  const version = `${readFileSync(join(checkout, "cmd/lunar/version.go"), "utf8").match(/^var Version = "(.*)"$/m)[1]}-qa.next`;
  await desktop.replace({ doubles: true, version });
  app = await desktop.launch();
  await ready(app);
  await app.wait("the version", () => !document.querySelector("#build-version").textContent.includes("…"));
  check("the new build runs", (await app.text("#build-version")).startsWith(`v${version} `), await app.text("#build-version"));
  check("on the same board", (await lanes(app)) === before.lanes && (await app.text("#totals")) === before.totals, `${await lanes(app)} ${await app.text("#totals")}`);
  await app.click('section.lane[aria-label="Gamma"] .new-card-button');
  await app.wait("the New card text", () => document.querySelector("#card-prompt") !== null);
  check("with the unsent text", await until(async () => (await value(app, "#card-prompt")) === "typed just before Quit", 5000));
  await app.key("Escape");
  const stored = (await app.request("GET", "/api/desktop/notifications", { headers: await session(app) })).body;
  check("and the notification switches", stored.input === true && stored.finish === true, JSON.stringify(stored));
  await noPageErrors(app);
  await app.quit();
}

const desktop = new Desktop();
desktop.hardened = args[0] === "--hardened";
let stop;
const stopped = new Promise((_, reject) => { stop = reject; });
for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) process.on(signal, () => stop(new Error(`interrupted by ${signal}`)));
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

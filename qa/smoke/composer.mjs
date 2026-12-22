// The live composer, queue, interrupt and End session: bin/lunar, a temporary
// data root, real tmux sessions and a real browser. The seeded runs show no
// runtime screen, so a queued message stays queued and no request is offered;
// delivery and requests changing under a send or interrupt are covered by the
// internal/launch tests. Interrupts, requests, stale refusals, acknowledgments
// and unresolved deliveries are scripted. The seeded first prompt is never sent
// either, so it stays at the end of each transcript as a message.
import { execFileSync } from "node:child_process";
import { mkdtempSync, realpathSync, rmSync } from "node:fs";
import { createServer } from "node:http";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, quickMode, reporter, startLunar, until, settle, stopTmux } from "./harness.mjs";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const quick = quickMode();
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = mkdtempSync(join(tmpdir(), "lunar-composer-"));
const data = realpathSync(work);
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, events) => execFileSync(seedBin, [data, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim(); // bounded, as teardown calls it too
const working = ["status", { state: "working" }];

let server, browser, scrolling;
const started = [];
journey: try {
  server = await startLunar(data, { PATH: process.env.PATH, HOME: data });
  const api = async (path, body) => (await fetch(server.url + path, body && { method: "POST", body: JSON.stringify(body) })).json();
  const project = (await api("/api/projects", { name: "Atlas" })).slug;
  const first = (await api("/api/cards", { project, prompt: "First card" })).id;
  const second = (await api("/api/cards", { project, prompt: "Second card" })).id;
  const one = seed("start", first);
  const two = seed("start", second);
  started.push(one, two);
  seed("append", one, [["status", { state: "idle" }]]);
  seed("append", two, [["status", { state: "idle" }]]);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const errors = [];
  const open = async (card) => {
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.goto(`${server.url}/#conversation=${card}`);
    await page.locator(".composer textarea").waitFor();
    return page;
  };
  const page = await open(first);
  const box = page.locator(".composer textarea");
  const send = page.locator(".composer .send");
  const queued = page.locator('.input-slot[data-slot="queue"]');
  const label = (text) => until(async () => (await send.getAttribute("aria-label")) === text && (await send.getAttribute("title")) === `${text} (↵) · ⇧↵ new line`);
  const value = (text) => until(async () => (await box.inputValue()) === text);
  const queuedText = (text) => until(async () => (await queued.count()) === 1 && (await queued.locator(".typed").textContent()) === text);
  const noQueue = () => until(async () => (await queued.count()) === 0);
  const view = async (run) => page.evaluate(async (id) => {
    const { loadInteraction } = await import("/adapter.js");
    return loadInteraction(id);
  }, run);
  // Adds an outstanding request to what the page reads, until `request` is null.
  let request = null;
  const asking = async (route) => {
    const json = await (await route.fetch()).json();
    await route.fulfill({ json: { ...json, request } });
  };
  const type = async (text) => { await box.fill(text); await until(() => send.isEnabled()); };

  const noPageErrors = () => check("no page errors", errors.length === 0, errors.join("; "));

  step("Composing");
  const asks = async (text) => (await box.getAttribute("placeholder")) === text;
  check("an idle agent offers Send", await label("Send") && await asks("Send a follow-up…"));
  check("Stop turn names its key", (await page.locator(".stop-turn").getAttribute("title")) === "Stop turn (Esc)" && (await page.locator(".stop-turn").getAttribute("aria-label")) === "Stop turn");
  const height = () => box.evaluate((n) => n.getBoundingClientRect().height);
  const resting = await height();
  await box.pressSequentially("one");
  await box.press("Shift+Enter");
  await box.pressSequentially("  two");
  await box.press("Shift+Enter");
  await box.press("Shift+Enter");
  await box.pressSequentially("-- $(three) ✓");
  const typed = "one\n  two\n\n-- $(three) ✓";
  check("Shift+Enter inserts a newline", (await box.inputValue()) === typed && (await height()) > resting);
  seed("append", one, [working]);
  check("a working agent offers Queue", await label("Queue") && await asks("Queue a follow-up…"));
  await box.press("Enter");
  check("the message is queued as typed", await queuedText(typed) && (await view(one)).queue.text === typed);
  check("the composer returns to rest", await value("") && (await height()) === resting);

  const gap = () => page.locator(".reading").evaluate((n) => n.scrollHeight - n.scrollTop - n.clientHeight);
  seed("append", one, Array.from({ length: 40 }, (_, i) => ["notice", { text: `Notice ${i}` }]));
  await page.getByText("Notice 39").waitFor();
  await until(async () => (await gap()) < 2);
  await box.fill("a\nb\nc\nd\ne\nf");
  check("a growing composer keeps the end in view", await until(async () => (await gap()) < 2), `${await gap()}px`);
  await box.fill("one\ntwo\nsix");
  await until(async () => (await gap()) < 2);
  await page.waitForTimeout(200);
  // The furthest any painted frame moves the last row, or leaves the end.
  await page.locator(".reading").evaluate((n) => {
    const last = () => [...n.querySelectorAll(".turns > *")].filter((row) => row.checkVisibility()).at(-1).getBoundingClientRect().bottom;
    const from = last();
    window.strayed = 0;
    const look = () => {
      window.strayed = Math.max(window.strayed, Math.abs(last() - from), n.scrollHeight - n.scrollTop - n.clientHeight);
      window.looking = requestAnimationFrame(look);
    };
    look();
  });
  for (let i = 0; i < 5; i++) {
    await box.press("x");
    await page.waitForTimeout(40);
    await box.press("Backspace");
    await page.waitForTimeout(40);
  }
  const strayed = await page.evaluate(() => { cancelAnimationFrame(window.looking); return window.strayed; });
  check("editing within a line leaves the transcript still", strayed < 2, `${strayed}px`);
  const sized = await height();
  await page.reload();
  check("a restored draft has the height it had", await value("one\ntwo\nsix") && await until(async () => (await height()) === sized), `${await height()}px, not ${sized}px`);
  await until(async () => (await gap()) < 2);

  await box.fill("");

  // Scrollbars that take up room, in a window so short that the composer scrolls
  // too: seven lines that only just fit, so a scrollbar in the input wraps each.
  // Playwright hides scrollbars unless told not to, hence a browser of its own.
  scrolling = await chromium.launch({ executablePath: findChrome(), ignoreDefaultArgs: ["--hide-scrollbars"] });
  const short = await scrolling.newPage({ viewport: { width: 605, height: 450 } });
  short.on("pageerror", (e) => errors.push(String(e)));
  await short.addInitScript(() => document.addEventListener("DOMContentLoaded", () => {
    document.head.append(Object.assign(document.createElement("style"), { textContent: "::-webkit-scrollbar { width: 15px; }" }));
  }));
  await short.goto(`${server.url}/#conversation=${first}`);
  const draft = short.locator(".composer textarea");
  await draft.waitFor();
  const wide = `${"W".repeat(30)}\n`.repeat(7) + "z";
  const fits = () => until(() => draft.evaluate((n) => n.offsetHeight === 176 && n.scrollHeight === 176 && n.clientWidth === n.offsetWidth));
  const size = () => draft.evaluate((n) => `${n.offsetHeight}px for ${n.scrollHeight}px, ${n.clientWidth}px of ${n.offsetWidth}px wide`);
  await draft.fill(wide);
  check("the composer scrolls in a short window", await short.locator(".composer").evaluate((n) => n.scrollHeight > n.clientHeight && n.clientWidth < n.offsetWidth));
  check("a pasted draft fits without a scrollbar", await fits(), await size());
  await draft.press("x");
  await draft.press("Backspace");
  check("and once edited", await fits(), await size());
  await short.reload();
  check("and once restored", await until(async () => (await draft.inputValue()) === wide) && await fits(), await size());
  await scrolling.close();

  step("Replace, cancel and edit");
  await type("second thought");
  check("the button says it replaces", await label("Replace queued") && await asks("Replace the queued message…"));
  await send.click();
  check("the second message replaces the first", await queuedText("second thought"));
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  check("cancelling restores the text", await value("second thought") && await noQueue() && (await view(one)).queue.state === "cancelled");

  // --quick ends here; the teardown below still runs.
  if (quick) {
    noPageErrors();
    break journey;
  }

  step("Escape");
  const interrupts = [];
  await page.route("**/interrupt", async (route) => {
    interrupts.push(route.request().postDataJSON());
    await route.fulfill({ json: await view(one) });
  });
  await box.press("Enter");
  await queuedText("second thought");
  await box.press("Escape");
  check("the first takes the queued message back", await value("second thought") && await noQueue() && interrupts.length === 0);
  await box.press("Escape");
  check("the second interrupts the turn", await until(() => interrupts.length === 1) && interrupts[0].request === "");
  check("and keeps the session and draft", (await box.inputValue()) === "second thought" && (await page.locator(".rail-item").count()) === 2);
  await page.locator(".stop-turn").click();
  check("Stop turn interrupts too", await until(() => interrupts.length === 2));
  seed("append", one, [["status", { state: "idle" }]]);
  await until(async () => (await page.locator(".stop-turn").isHidden()));
  await box.press("Escape");
  await page.waitForTimeout(500);
  check("an idle agent is not interrupted", interrupts.length === 2);
  request = { id: "q1" };
  await page.route("**/interaction", asking);
  seed("append", one, [working]);
  await until(() => page.locator(".stop-turn").isVisible());
  await page.waitForTimeout(1500);
  await box.press("Escape");
  check("a pending request is named", await until(() => interrupts.length === 3) && interrupts[2].request === "q1");
  await until(() => page.locator(".stop-turn").isEnabled()); // answered, before unrouting
  request = null;
  await page.unroute("**/interrupt");

  step("Remote interrupt refusals");
  const stop = page.locator(".stop-turn");
  const notice = page.locator(".composer .notice");
  for (const [error, status, message] of [
    ["remote_unreachable", 503, "The machine can’t be reached. Nothing was interrupted."],
    ["remote_machine_changed", 409, "The SSH destination leads to another machine now. Nothing was interrupted."],
    ["remote_relay_unsupported", 409, "The relay on the machine is too old to interrupt the turn. Nothing was interrupted."],
  ]) {
    const refuse = (route) => route.fulfill({ status, json: { error } });
    await page.route("**/interrupt", refuse);
    await stop.click();
    check(error + " explains why nothing was interrupted",
      await until(async () => (await notice.textContent()) !== "") && (await notice.textContent()) === message);
    await until(() => stop.isEnabled());
    await page.unroute("**/interrupt", refuse);
  }
  // Another tab queues after Escape was pressed and before it reaches Lunar.
  seed("append", one, [working]);
  await until(() => page.locator(".stop-turn").isVisible());
  await box.fill("");
  let parked;
  await page.route("**/interrupt", (route) => { parked = route; });
  await box.press("Escape");
  await until(() => parked);
  await page.evaluate(async (run) => {
    const { sendFollowUp } = await import("/adapter.js");
    await sendFollowUp(run, { id: "raced", replaces: "", request: "", text: "queued meanwhile" });
  }, one);
  const reply = page.waitForResponse("**/interrupt");
  await parked.continue();
  const answer = await (await reply).json();
  check("Escape does not interrupt over a follow-up queued meanwhile", answer.error === "queued"
    && await value("queued meanwhile") && await noQueue(), answer.error);
  await page.unroute("**/interrupt");
  await box.fill("");

  step("A refused or unconfirmed send");
  await page.route("**/queue", (route) => route.fulfill({ status: 409, json: { error: "conflict" } }));
  await type("keep me");
  await box.press("Enter");
  check("a rejected send keeps the text", await until(async () => (await page.locator(".composer").textContent()).includes("changed elsewhere")) && (await box.inputValue()) === "keep me");
  await page.unroute("**/queue");
  await page.route("**/queue", (route) => route.abort());
  await box.press("Enter");
  const doubt = page.locator(".unconfirmed");
  check("a failed send keeps the text and says so", await until(() => doubt.isVisible()) && (await box.inputValue()) === "keep me");
  await page.reload();
  check("across a reload", await value("keep me") && await until(() => doubt.isVisible()));
  await box.fill("something else");
  check("and blocks sending anything else", await send.isDisabled());
  await page.unroute("**/queue");
  await page.locator(".retry-send").click();
  check("until it is retried", await queuedText("keep me") && await until(() => doubt.isHidden()) && (await box.inputValue()) === "something else");
  await box.fill("");
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await value("keep me");

  step("A retry that is refused");
  for (const [i, draft] of ["typed since", ""].entries()) {
    await page.route("**/queue", (route) => route.abort());
    await type("do not lose me");
    await box.press("Enter");
    await until(() => doubt.isVisible());
    await box.fill(draft);
    request = { id: `r${i}` };
    await page.unroute("**/queue");
    // As Lunar answers a send that names no request while one is outstanding.
    const named = [];
    await page.route("**/queue", (route) => {
      named.push(route.request().postDataJSON().request);
      return route.fulfill({ status: 409, json: { error: "stale" } });
    });
    await page.locator(".retry-send").click();
    check(`keeps its text beside ${draft ? "an edited" : "a cleared"} draft`,
      await value(draft ? `do not lose me\n\n${draft}` : "do not lose me") && await until(() => doubt.isHidden()) && await noQueue()
        && named.join("|") === "" && named.length === 1);
    await page.unroute("**/queue");
    request = null;
    await page.waitForTimeout(1500); // for the page to read that too
    await box.fill("");
  }
  await page.unroute("**/interaction", asking);

  step("An unconfirmed send that was delivered is not queued again");
  const ids = [];
  await page.route("**/interaction", (route) => route.abort());
  await page.route("**/queue", async (route) => {
    ids.push(route.request().postDataJSON().id);
    await route.fetch();
    await route.abort();
  });
  await type("only once");
  await box.press("Enter");
  await until(() => doubt.isVisible());
  // Delivered, as far as the slot goes: it is free again.
  await page.evaluate(async ([run, id]) => {
    const { cancelInput } = await import("/adapter.js");
    await cancelInput(run, id, "stand-in");
  }, [one, ids[0]]);
  await box.fill("a different one");
  await box.press("Enter");
  await box.fill("only once");
  await page.unroute("**/queue");
  page.on("request", (r) => { if (r.method() === "PUT") ids.push(r.postDataJSON().id); });
  await box.press("Enter");
  const settled = await until(() => doubt.isHidden());
  await page.unroute("**/interaction");
  check("the retry keeps its id and queues nothing", settled && ids.length === 2 && ids[0] === ids[1] && (await view(one)).queue.state === "cancelled");

  step("A lost acknowledgment");
  const puts = [];
  await page.route("**/queue", async (route) => {
    puts.push(route.request().postDataJSON());
    await route.fetch();
    await route.abort();
  });
  await type("arrived once");
  await box.press("Enter");
  check("the view settles it without resending", await value("") && await queuedText("arrived once") && puts.length === 1 && await until(() => doubt.isHidden()));
  await page.unroute("**/queue");

  step("A lost or failed cancel");
  await page.route("**/inputs/*", (route) => route.abort());
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  check("a failed cancel leaves it queued", await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel")) && await queuedText("arrived once") && (await box.inputValue()) === "");
  await page.unroute("**/inputs/*");
  check("and is retried", await value("arrived once") && await noQueue());

  await box.press("Enter");
  await queuedText("arrived once");
  await page.route("**/inputs/*", async (route) => { await route.fetch(); await route.abort(); });
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  // Another tab fills the freed slot before this one hears back.
  await page.evaluate(async (run) => {
    const { sendFollowUp } = await import("/adapter.js");
    await sendFollowUp(run, { id: "elsewhere", replaces: "", request: "", text: "someone else's" });
  }, one);
  await page.reload();
  await page.unroute("**/inputs/*");
  check("a lost cancel returns the text after the slot is reused", await value("arrived once") && await queuedText("someone else's"));
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await value("someone else's\n\narrived once");
  await box.fill("");

  step("Two tabs");
  const other = await open(first);
  await type("from tab one");
  await box.press("Enter");
  await queuedText("from tab one");
  const theirs = other.locator('.input-slot[data-slot="queue"] .typed');
  check("both see the one queued message", await until(async () => (await theirs.count()) === 1 && (await theirs.textContent()) === "from tab one"));
  const theirBox = other.locator(".composer textarea");
  await box.fill("tab one's draft");
  await theirBox.fill("tab two's draft");
  await page.waitForTimeout(2500);
  check("each tab keeps its own draft", (await box.inputValue()) === "tab one's draft" && (await theirBox.inputValue()) === "tab two's draft");
  await theirBox.fill("");
  await box.fill("");

  // Both withdraw at once: the DELETEs are held until both have been asked for.
  const held = [];
  for (const tab of [page, other]) await tab.route("**/inputs/*", (route) => { held.push(route); });
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await other.getByRole("button", { name: "Cancel and edit" }).click();
  await until(() => held.length === 2);
  for (const route of held) await route.continue();
  for (const tab of [page, other]) await tab.unroute("**/inputs/*");
  await until(async () => (await box.inputValue()) + (await theirBox.inputValue()) !== "");
  await page.waitForTimeout(1500);
  check("only one tab takes the text back", (await box.inputValue()) + (await theirBox.inputValue()) === "from tab one");
  await theirBox.fill("");
  await type("from tab one");
  await box.press("Enter");
  await queuedText("from tab one");
  await until(async () => (await theirs.count()) === 1);

  // The second tab stops hearing about changes, then acts on what it last saw.
  await other.route("**/interaction", (route) => route.abort());
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await value("from tab one");
  await type("tab one again");
  await box.press("Enter");
  await queuedText("tab one again");
  await other.locator(".composer textarea").fill("from tab two");
  await other.locator(".composer .send").click();
  check("a stale tab cannot overwrite it", await until(async () => (await other.locator(".composer").textContent()).includes("changed elsewhere")) && (await view(one)).queue.text === "tab one again");
  await other.unroute("**/interaction");
  await other.close();

  step("A tab that inherits this one's storage");
  const spare = await open(first);
  const spareBox = spare.locator(".composer textarea");
  await spareBox.fill("");
  await type("withdraw me once");
  await box.press("Enter");
  await queuedText("withdraw me once");
  await spare.close();
  const offline = (route) => route.abort();
  await context.route("**/inputs/*", offline);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  const copy = async () => {
    const [child] = await Promise.all([context.waitForEvent("page"), page.evaluate(() => { window.open(location.href); })]);
    child.on("pageerror", (e) => errors.push(String(e)));
    await child.locator(".composer textarea").waitFor();
    return child;
  };
  const pendingCancel = async () => {
    await box.press("Enter");
    await queuedText("withdraw me once");
    await context.route("**/inputs/*", offline);
    await queued.getByRole("button", { name: "Cancel and edit" }).click();
    await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  };
  const onlyOriginal = async (child, when) => {
    await child.waitForTimeout(2000);
    await context.unroute("**/inputs/*", offline);
    await value("withdraw me once");
    await child.waitForTimeout(2500);
    check(`only the original takes the text back ${when}`,
      (await box.inputValue()) === "withdraw me once" && (await child.locator(".composer textarea").inputValue()) === "");
    await child.close();
  };
  await onlyOriginal(await copy(), "from a copy made while it is open");

  await context.unroute("**/inputs/*", offline);
  await pendingCancel();
  const early = await copy();
  await page.reload();
  await onlyOriginal(early, "after reloading beside its copy");

  // The copy is made after the old document has gone and before the new one has
  // run the composer.
  await pendingCancel();
  let release;
  const unblocked = new Promise((resolve) => { release = resolve; });
  const slow = async (route) => { await unblocked; await route.continue(); };
  await page.route("**/composer.js", slow);
  const requested = page.waitForRequest("**/composer.js");
  await page.reload({ waitUntil: "commit" });
  await requested;
  const between = await copy();
  release();
  await box.waitFor();
  await page.unroute("**/composer.js", slow);
  await onlyOriginal(between, "from a copy made during its reload");

  // Likewise from another page of this origin, which never claims the storage.
  await pendingCancel();
  const conversation = page.url();
  await page.goto(`${server.url}/style.css`);
  const [away] = await Promise.all([context.waitForEvent("page"), page.evaluate((url) => { window.open(url); }, conversation)]);
  away.on("pageerror", (e) => errors.push(String(e)));
  await away.locator(".composer textarea").waitFor();
  await page.goto(conversation);
  await onlyOriginal(away, "from a copy made on another page");

  await box.press("Enter");
  await queuedText("withdraw me once");
  await context.route("**/inputs/*", offline);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  await page.reload();
  await context.unroute("**/inputs/*", offline);
  check("while a reload still recovers it", await value("withdraw me once") && await noQueue());

  // The DELETE commits but its answer is lost, and the tab leaves for another
  // origin that takes its window.name away.
  const elsewhere = createServer((_, response) => {
    response.writeHead(200, { "Content-Type": "text/html", "Cross-Origin-Opener-Policy": "same-origin" });
    response.end("<p>elsewhere</p>");
  });
  await new Promise((resolve) => elsewhere.listen(0, "::1", resolve));
  const lose = async (route) => { await route.fetch(); await route.abort(); };
  const recoverButton = page.getByRole("button", { name: "Take text back" });
  await box.press("Enter");
  await queuedText("withdraw me once");
  await context.route("**/inputs/*", lose);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  const back = page.url();
  await page.goto(`http://[::1]:${elsewhere.address().port}/`);
  await context.unroute("**/inputs/*", lose);
  await page.goto(back);
  elsewhere.close();
  const offered = await until(() => recoverButton.isVisible());
  const [twin] = await Promise.all([context.waitForEvent("page"), page.evaluate(() => { window.open(location.href); })]);
  const theirRecover = twin.getByRole("button", { name: "Take text back" });
  await theirRecover.waitFor();
  if (offered) {
    await recoverButton.click();
    await page.getByRole("button", { name: "Take it here" }).click();
  }
  check("the text can be taken back after visiting another origin", offered && await value("withdraw me once"));
  check("and then in no other tab", await until(async () => (await theirRecover.count()) === 0)
    && (await twin.locator(".composer textarea").inputValue()) === "");
  await twin.close();

  // A copy asks for the text while the original has yet to retry.
  await box.press("Enter");
  await queuedText("withdraw me once");
  await page.route("**/inputs/*", offline);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  const eager = await copy();
  await eager.getByRole("button", { name: "Take text back" }).click();
  check("a copy cannot take it while the original is open",
    await until(async () => (await eager.locator(".composer").textContent()).includes("Another open tab"))
    && (await eager.locator(".composer textarea").inputValue()) === "" && (await view(one)).queue.state === "queued");
  await page.unroute("**/inputs/*", offline);
  check("and the original still gets it", await value("withdraw me once") && await noQueue());
  await eager.close();

  // A copy asks, by each control that can, while the original is reloading, for
  // longer than any wait.
  const controls = {
    "Take text back": (tab) => tab.getByRole("button", { name: "Take text back" }).click(),
    "Cancel and edit": (tab) => tab.getByRole("button", { name: "Cancel and edit" }).click(),
    Escape: (tab) => tab.locator(".composer textarea").press("Escape"),
  };
  for (const [control, press] of Object.entries(controls)) {
    await pendingCancel();
    const impatient = await copy();
    await impatient.getByRole("button", { name: "Cancel and edit" }).waitFor();
    let resume;
    const stalled = new Promise((resolve) => { resume = resolve; });
    const hang = async (route) => { await stalled; await route.continue(); };
    await page.route("**/composer.js", hang);
    const asked = page.waitForRequest("**/composer.js");
    await page.reload({ waitUntil: "commit" });
    await asked;
    await context.unroute("**/inputs/*", offline);
    await press(impatient);
    const question = impatient.locator("dialog.take-confirm");
    const questioned = await until(() => question.isVisible());
    await impatient.waitForTimeout(3000);
    check(`${control} in a copy asks before taking it from a tab that is reloading`, questioned
      && (await impatient.locator(".composer textarea").inputValue()) === "" && (await view(one)).queue?.state === "queued");
    if (questioned && control === "Escape") {
      await impatient.mouse.click(5, 5);
      check("a click outside the question takes nothing", await until(async () => (await question.count()) === 0)
        && await impatient.locator(".composer textarea").evaluate((node) => node === document.activeElement && node.value === "") && (await view(one)).queue?.state === "queued");
    } else if (questioned) await question.getByRole("button", { name: "Keep waiting" }).click();
    resume();
    await box.waitFor();
    await page.unroute("**/composer.js", hang);
    check(`and the original gets it once loaded, after ${control}`, await value("withdraw me once") && await noQueue()
      && (await impatient.locator(".composer textarea").inputValue()) === "");
    await impatient.close();
  }

  // A copy that was away while many later withdrawals were recorded.
  await pendingCancel();
  const stale = await copy();
  const staleAt = stale.url();
  await stale.goto(`${server.url}/style.css`);
  await context.unroute("**/inputs/*", offline);
  await value("withdraw me once");
  await page.evaluate(() => {
    const ops = JSON.parse(localStorage.getItem("lunar.taken"));
    const later = Array.from({ length: 250 }, (_, i) => `later-${i}`);
    localStorage.setItem("lunar.taken", JSON.stringify([...ops, ...later]));
  });
  await box.press("Enter");
  await queuedText("withdraw me once");
  await box.fill("");
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await value("withdraw me once");
  await stale.goto(staleAt);
  await stale.locator(".composer textarea").waitFor();
  await stale.waitForTimeout(2500);
  check("an old copy is never offered text already returned",
    (await stale.getByRole("button", { name: "Take text back" }).count()) === 0
    && (await stale.locator(".composer textarea").inputValue()) === "");
  await stale.close();

  // The claim that keeps a withdrawal to one tab cannot be written.
  await box.press("Enter");
  await queuedText("withdraw me once");
  await context.route("**/inputs/*", lose);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  const blocked = await copy();
  const fill = () => {
    const { setItem } = Storage.prototype;
    Storage.prototype.setItem = function (name, value) {
      if (name === "lunar.taken") throw new DOMException("full", "QuotaExceededError");
      setItem.call(this, name, value);
    };
    window.unfill = () => { Storage.prototype.setItem = setItem; };
  };
  for (const tab of [page, blocked]) await tab.evaluate(fill);
  await context.unroute("**/inputs/*", lose);
  const unstored = (tab) => until(async () => (await tab.locator(".composer").textContent()).includes("browser storage is full"));
  check("an unrecorded claim returns no text and says so", await unstored(page) && (await box.inputValue()) === "");
  await blocked.getByRole("button", { name: "Take text back" }).click();
  await blocked.waitForTimeout(3000);
  check("in neither tab", (await box.inputValue()) === "" && (await blocked.locator(".composer textarea").inputValue()) === "");
  for (const tab of [page, blocked]) await tab.evaluate(() => window.unfill());
  check("until it can be recorded", await value("withdraw me once")
    && (await blocked.locator(".composer textarea").inputValue()) === "");
  await blocked.close();

  // Storage with no room for what a send would need after a reload.
  await box.fill("");
  const long = "  line of a long follow-up\n".repeat(1900);
  const sent = [];
  const count = (request) => { if (request.method() === "PUT") sent.push(request.url()); };
  page.on("request", count);
  await page.evaluate(() => {
    let chunk = "x".repeat(1 << 20), n = 0;
    while (chunk.length) {
      try { sessionStorage.setItem(`pad${n++}`, chunk); } catch { chunk = chunk.slice(0, chunk.length >> 1); }
    }
    const last = Object.keys(sessionStorage).find((name) => name.startsWith("pad") && sessionStorage.getItem(name).length > 8192);
    sessionStorage.setItem(last, sessionStorage.getItem(last).slice(8192));
  });
  await type(long);
  await box.press("Enter");
  check("a send that could not be recovered is not made",
    await until(async () => (await page.locator(".composer").textContent()).includes("so this wasn’t sent")) && sent.length === 0);
  check("and keeps the text", (await box.inputValue()) === long);
  page.off("request", count);
  await page.evaluate(() => {
    for (const name of Object.keys(sessionStorage).filter((name) => name.startsWith("pad"))) sessionStorage.removeItem(name);
  });
  await box.fill("");

  // Storage that refuses a newer draft must not bring the older one back.
  await box.fill("old text");
  await page.evaluate(() => {
    const { setItem } = Storage.prototype;
    Storage.prototype.setItem = function (name, value) {
      if (value.includes('"text":"too big"') && !value.includes('"attempt":{') && !value.includes('"cancels":[{')) throw new DOMException("full", "QuotaExceededError");
      setItem.call(this, name, value);
    };
    window.unfill = () => { Storage.prototype.setItem = setItem; };
  });
  await box.fill("too big");
  await page.waitForTimeout(2500);
  check("a draft storage refuses survives polling", (await box.inputValue()) === "too big");
  await page.route("**/queue", (route) => route.abort());
  await box.press("Enter");
  check("with its unconfirmed send", await until(() => doubt.isVisible()));
  await page.unroute("**/queue");
  await page.locator(".retry-send").click();
  await queuedText("too big");
  await box.fill("");
  await page.route("**/inputs/*", offline);
  await queued.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await page.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
  await page.unroute("**/inputs/*", offline);
  check("and keeps a cancel pending while its text can't be stored",
    await until(async () => (await page.locator(".composer").textContent()).includes("browser storage is full"))
    && (await box.inputValue()) === "" && await noQueue());
  await page.evaluate(() => window.unfill());
  check("then returns it", await value("too big"));
  await box.fill("tab one again");
  await box.press("Enter");
  await queuedText("tab one again");

  step("Drafts stay with their run");
  await box.fill("draft for one");
  await page.locator(".rail-item").filter({ hasText: "Second card" }).click();
  check("another agent has its own composer", await value("") && await noQueue());
  await box.fill("draft for two");
  await page.locator(".rail-item").filter({ hasText: "First card" }).click();
  check("and its own queued message and draft", await value("draft for one") && await queuedText("tab one again") && (await view(two)).queue === null);

  step("An unresolved delivery");
  let state = "unknown";
  const dismissed = [];
  await page.route("**/interaction", async (route) => {
    const json = await (await route.fetch()).json();
    if (state) json.queue = { id: "lost", state, text: "did it arrive?" };
    await route.fulfill({ json });
  });
  await page.route("**/inputs/lost*", async (route) => {
    dismissed.push(route.request().method());
    state = "";
    await route.fulfill({ json: { id: "lost", state: "cancelled", text: "did it arrive?" } });
  });
  check("the doubt is shown", await until(async () => (await queued.textContent()).includes("Delivery unconfirmed")));
  check("and nothing can silently replace it", await send.isDisabled());
  await queued.getByRole("button", { name: "Move to composer" }).click();
  check("it moves back on request", await value("did it arrive?\n\ndraft for one") && dismissed.join() === "DELETE");
  await page.unroute("**/interaction");
  await page.unroute("**/inputs/lost*");

  step("End session");
  const onOverview = (tab) => new URL(tab.url()).hash === "" && tab.locator(".content").isVisible();
  await queuedText("tab one again");
  await box.fill("never sent");
  const end = page.getByRole("button", { name: "End session" });
  const running = async () => (await view(one)).run.state !== "ended" && (await page.locator(".rail-item").count()) === 2;
  // Escape has a queued message to take back here, and never ends the session.
  await box.press("Escape");
  check("Escape takes the queued message back and ends nothing", await value("tab one again\n\nnever sent") && await noQueue() && await running());
  await box.fill("tab one again");
  await box.press("Enter");
  await queuedText("tab one again");
  await box.fill("never sent");
  // The first request fails, the second is held until let go.
  const stopping = "**/api/runs/*/end";
  const endings = [];
  let letFail, letEnd;
  const failing = new Promise((resolve) => { letFail = resolve; });
  const ending = new Promise((resolve) => { letEnd = resolve; });
  await page.route(stopping, async (route) => {
    endings.push(`${route.request().method()} ${new URL(route.request().url()).pathname}`);
    if (endings.length === 1) {
      await failing;
      await route.abort();
    } else {
      await ending;
      await route.continue();
    }
  });
  // A send that stays pending does not hold up the end of the session.
  let letSend;
  const sending = new Promise((resolve) => { letSend = resolve; });
  const holdSend = async (route) => { await sending; await route.continue(); };
  await page.route("**/queue", holdSend);
  await box.fill("sent meanwhile");
  await box.press("Enter");
  await until(() => send.isDisabled());
  await end.dblclick();
  check("one click asks Lunar to end this run, without a dialog, while a send is pending", await until(() => endings.length === 1)
    && endings[0] === `POST /api/runs/${one}/end` && (await page.locator("dialog[open]").count()) === 0);
  check("the button is disabled meanwhile", await end.isDisabled());
  letSend();
  await queuedText("sent meanwhile");
  await page.unroute("**/queue", holdSend);
  await box.fill("never sent");
  await page.waitForTimeout(300);
  check("so a double click asks once", endings.length === 1);
  letFail();
  const failure = page.locator(".composer .notice");
  check("a failure says so in the composer", await until(async () => (await failure.textContent()) === "Couldn’t confirm the session ended. Try again."));
  check("and keeps the session, its queued message and the draft", await running() && (await box.inputValue()) === "never sent" && await queuedText("sent meanwhile"));
  check("the button can be used again", await until(() => end.isEnabled()));
  await end.click();
  check("another click tries again", await until(() => endings.length === 2) && endings[1] === endings[0]
    && (await end.isDisabled()) && (await failure.textContent()) === "" && (await page.locator("dialog[open]").count()) === 0);
  letEnd();
  check("End returns to Overview", await until(() => onOverview(page)));
  check("Overview receives keyboard focus", await page.getByRole("link", { name: "Overview" }).evaluate((link) => link === document.activeElement));
  check("only this run ends", await until(async () => (await page.locator(".rail-item").count()) === 1 && (await page.locator(".rail-item").textContent()).includes("Second card")));
  await page.goBack();
  await page.locator(".conversation.ended").waitFor();
  check("the view loses its controls", await until(async () => (await page.locator(".conversation :is(textarea, .send, .stop-turn, .end-session, .composer button)").count()) === 0));
  const left = page.locator(".conversation .composer");
  const undelivered = async (text) => (await left.locator(".input-slot").filter({ hasText: text }).allTextContents()).map((t) => t.includes("Not delivered")).join() === "true";
  check("Back stays on the ended transcript with undelivered text", await until(async () => await undelivered("never sent") && await undelivered("sent meanwhile")), (await left.locator(".input-slot").allTextContents()).join(" | "));
  const refused = await page.evaluate(async (id) => {
    const { sendFollowUp } = await import("/adapter.js");
    return sendFollowUp(id, { id: "late", replaces: "", request: "", text: "late" }).then(() => "", (e) => e.code);
  }, one);
  check("an ended run takes no input", refused === "conflict", refused);

  step("What an ended run leaves behind");
  // `lose` leaves something unconfirmed on a fresh run, which then ends.
  const endedWith = async (title, lose) => {
    const card = (await api("/api/cards", { project, prompt: title })).id;
    const run = seed("start", card);
    started.push(run);
    seed("append", run, [working]);
    const tab = await open(card);
    await until(async () => (await tab.locator(".composer .send").getAttribute("aria-label")) === "Queue");
    await lose(tab, run);
    seed("end", run);
    await until(async () => (await tab.locator(".composer textarea").count()) === 0);
    check("an end from outside this view stays on its transcript", await tab.locator(".conversation.ended").isVisible());
    return { tab, run };
  };
  const lostSend = (draft) => async (tab) => {
    await tab.route("**/queue", (route) => route.abort());
    await tab.locator(".composer textarea").fill("was it sent?");
    await tab.locator(".composer textarea").press("Enter");
    await tab.locator(".unconfirmed").waitFor();
    await tab.locator(".composer textarea").fill(draft);
  };
  for (const draft of ["typed since", ""]) {
    const { tab } = await endedWith(`Lost send ${draft}`, lostSend(draft));
    await tab.reload();
    const attempt = tab.locator('.input-slot[data-slot="attempt"]');
    const kept = tab.locator('.input-slot[data-slot="draft"] .typed');
    check(`an unconfirmed send stays readable beside ${draft ? "an edited" : "a cleared"} draft`,
      await until(async () => (await attempt.count()) === 1 && (await attempt.textContent()).includes("Delivery unconfirmed")
        && (await attempt.locator(".typed").textContent()) === "was it sent?"
        && (draft ? (await kept.textContent()) === draft : (await kept.count()) === 0)));
    await tab.close();
  }
  for (const committed of [false, true]) {
    const lose = async (tab) => {
      await tab.locator(".composer textarea").fill("take me back");
      await tab.locator(".composer textarea").press("Enter");
      await tab.route("**/inputs/*", async (route) => { if (committed) await route.fetch(); await route.abort(); });
      await tab.getByRole("button", { name: "Cancel and edit" }).click();
      await until(async () => (await tab.locator(".composer").textContent()).includes("Couldn’t confirm the cancel"));
    };
    const { tab, run } = await endedWith(`Lost cancel ${committed}`, lose);
    const answered = tab.waitForResponse((r) => r.request().method() === "DELETE");
    await tab.unroute("**/inputs/*");
    const status = (await answered).status();
    const state = (await view(run)).queue.state;
    if (committed) {
      const kept = tab.locator('.input-slot[data-slot="draft"] .typed');
      check("a cancel made while live is still recovered", status === 200 && state === "cancelled"
        && await until(async () => (await kept.count()) === 1 && (await kept.textContent()) === "take me back"), `${status} ${state}`);
    } else {
      check("an ended run's queue cannot be cancelled", status === 409 && state !== "cancelled", `${status} ${state}`);
    }
    await tab.close();
  }

  step("A message to an idle agent");
  const third = (await api("/api/cards", { project, prompt: "Third card" })).id;
  const three = seed("start", third);
  started.push(three);
  let seq = 0; // of the last event
  const append = (...events) => { seed("append", three, events); seq += events.length; };
  append(["status", { state: "idle" }]);
  const tab = await open(third);
  const field = tab.locator(".composer textarea");
  const act = tab.locator(".composer .send");
  const slot = tab.locator('.input-slot[data-slot="queue"]');
  const unsure = tab.locator(".unconfirmed");
  // What the interaction view is made to say of the queue, if anything.
  let slotted = null;
  const scripted = async (changes = slotted) => ({ ...(await view(three)), ...changes });
  let reads = null; // while set, the reads of the interaction view that are held
  await tab.route("**/interaction", async (route) => {
    if (reads) reads.push(route);
    else await route.fulfill({ json: await scripted() });
  });
  const enter = async (text) => { await field.fill(text); await until(() => act.isEnabled()); await field.press("Enter"); };
  // How a text shows now: as a message not recorded yet, as a round, in a box.
  const watch = () => tab.evaluate(() => {
    window.look = (text) => {
      const named = (selector) => [...document.querySelectorAll(selector)]
        .filter((node) => node.checkVisibility() && node.querySelector(".typed")?.textContent === text).length;
      return { sent: named(".turns .message.user[data-sent]"), round: named(".turns .message.user:not([data-sent])"), box: named(".composer .input-slot") };
    };
    // Keeps every way it showed, at each change of the page.
    window.follow = (text) => {
      window.seen = [];
      window.watcher?.disconnect();
      window.watcher = new MutationObserver(() => {
        const now = JSON.stringify(window.look(text));
        if (window.seen.at(-1) !== now) window.seen.push(now);
      });
      window.watcher.observe(document.body, { subtree: true, childList: true, attributes: true, characterData: true });
    };
  });
  await watch();
  const look = (text) => tab.evaluate((wanted) => window.look(wanted), text);
  const shows = (text, sent, round, box) => until(async () => JSON.stringify(await look(text)) === JSON.stringify({ sent, round, box }));
  const history = async () => (await tab.evaluate(() => window.seen)).map((entry) => Object.values(JSON.parse(entry)).join("")).join(" ");
  let put = null; // a send on its way, held
  const holdPut = (route) => { put = route; };
  const answerPut = async (more) => {
    slotted = { activity: "idle", queue: { id: put.request().postDataJSON().id, text: put.request().postDataJSON().text, state: "sending", afterSeq: seq, ...more } };
    await put.fulfill({ json: await scripted() });
    put = null;
  };
  const acknowledge = (ackSeq) => { slotted = { activity: "working", queue: { ...slotted.queue, state: "delivered", ackSeq } }; };
  const round = (text) => ["message", { id: `u${seq + 1}`, role: "user", text }];
  const readOnce = (path) => tab.waitForResponse((response) => response.url().includes(path));

  await until(async () => (await act.getAttribute("aria-label")) === "Send");
  await tab.route("**/queue", holdPut);
  await field.fill("hello there");
  await until(() => act.isEnabled());
  const atOnce = await field.evaluate((node) => {
    window.follow("hello there");
    node.dispatchEvent(new KeyboardEvent("keydown", { key: "Enter", bubbles: true, cancelable: true }));
    return { ...window.look("hello there"), text: node.value, readOnly: node.readOnly, last: document.querySelector(".turns").lastChild.querySelector(".typed").textContent };
  });
  check("shows at the end of the transcript as Enter is pressed", JSON.stringify(atOnce)
    === JSON.stringify({ sent: 1, round: 0, box: 0, text: "", readOnly: false, last: "hello there" }), JSON.stringify(atOnce));
  await until(() => put);
  await field.pressSequentially("typed meanwhile");
  await tab.waitForTimeout(2500);
  check("and stays so for as long as Lunar takes", await shows("hello there", 1, 0, 0) && await unsure.isHidden() && await act.isDisabled());
  await answerPut();
  await readOnce("/interaction");
  append(round("hello there"));
  check("its round takes its place, events first", await shows("hello there", 0, 1, 0));
  acknowledge(seq);
  await readOnce("/interaction");
  append(["status", { state: "idle" }]);
  await tab.waitForTimeout(1500);
  check("showing once at every change", (await history()) === "100 010", await history());
  check("what was typed meanwhile is kept", (await field.inputValue()) === "typed meanwhile");

  slotted = { ...slotted, activity: "idle" };
  await enter("hello there");
  await tab.evaluate(() => window.follow("hello there"));
  await until(() => put);
  await answerPut();
  acknowledge(seq + 1);
  await readOnce("/interaction");
  await tab.waitForTimeout(1200);
  check("the same text again is another message, beside the older round", await shows("hello there", 1, 1, 0));
  append(round("hello there"));
  check("which its own round replaces, acknowledgment first", await shows("hello there", 0, 2, 0));
  check("again with no gap or overlap", (await history()).split(" ").every((entry) => ["110", "020"].includes(entry)), await history());
  await tab.reload();
  await field.waitFor();
  await tab.waitForTimeout(1500);
  check("a reload shows neither again", (await tab.locator(".turns .message.user").filter({ hasText: "hello there" }).count()) === 2);

  // Sent before the transcript has loaded, which then comes without its round or
  // with it: either way the two older rounds of the same text are not taken for it.
  for (const [i, recorded] of [false, true].entries()) {
    slotted = { ...slotted, activity: "idle" };
    let events = null;
    const holdEvents = (route) => { events ??= route; };
    await tab.route("**/events?*", holdEvents);
    await tab.reload();
    await field.waitFor();
    await watch();
    await until(() => events);
    await enter("hello there");
    await tab.evaluate(() => window.follow("hello there"));
    await until(() => put);
    check("a message shows before the transcript has loaded", await shows("hello there", 1, 0, 0));
    if (recorded) append(round("hello there"));
    const older = 2 + i;
    const firstRead = events;
    await tab.unroute("**/events?*", holdEvents);
    await firstRead.continue();
    if (!recorded) {
      check("beside older rounds of its text once they load", await shows("hello there", 1, older, 0));
      append(round("hello there"));
    }
    check(`and its round takes its place, ${recorded ? "loaded with them" : "read later"}, before Lunar answers`,
      await shows("hello there", 0, older + 1, 0));
    const wanted = recorded ? ["100", `0${older + 1}0`] : ["100", `1${older}0`, `0${older + 1}0`];
    check("with no gap or overlap", (await history()).split(" ").every((entry) => wanted.includes(entry)), await history());
    await answerPut({ afterSeq: seq - 1 });
    acknowledge(seq);
    append(["status", { state: "idle" }]);
    await readOnce("/interaction");
    await tab.waitForTimeout(1200);
    check("nor once it has", await shows("hello there", 0, older + 1, 0)
      && (await history()).split(" ").every((entry) => wanted.includes(entry)), await history());
  }

  // The runtime alters the text, and its round is read before Lunar says which
  // event that is: with the send unanswered, then answered but unacknowledged.
  slotted = { ...slotted, activity: "idle" };
  await enter("hello from QA");
  await tab.evaluate(() => {
    window.follow("hello from QA");
    const count = (text) => [...document.querySelectorAll(".turns .message.user")]
      .filter((node) => node.checkVisibility() && node.querySelector(".typed")?.textContent === text).length;
    window.pairs = [];
    const note = () => {
      const now = `${count("hello from QA")}${count("Hello from QA")}`;
      if (window.pairs.at(-1) !== now) window.pairs.push(now);
    };
    note();
    new MutationObserver(note).observe(document.body, { subtree: true, childList: true, attributes: true, characterData: true });
  });
  await until(() => put);
  const pairs = async () => (await tab.evaluate(() => window.pairs)).join(" ");
  append(round("Hello from QA"), ["message", { id: "reply", role: "assistant", text: "Good day, QA" }]);
  await readOnce("/events");
  await tab.waitForTimeout(1500);
  check("a round with altered text does not show beside the message, before the answer", (await pairs()) === "10", await pairs());
  await answerPut({ afterSeq: seq - 2 });
  await readOnce("/interaction");
  await tab.waitForTimeout(1500);
  check("nor before the acknowledgment", (await pairs()) === "10" && (await tab.getByText("Good day, QA").count()) === 0, await pairs());
  acknowledge(seq - 1);
  check("which puts it in the message's place, with what follows", await until(async () => (await pairs()) === "10 01")
    && await tab.getByText("Good day, QA").isVisible(), await pairs());
  append(["status", { state: "idle" }]);
  await tab.waitForTimeout(1500);
  check("for good", (await pairs()) === "10 01", await pairs());

  step("A message to an idle agent that goes wrong");
  const bubble = (text) => tab.locator(".turns .message.user[data-sent]").filter({ hasText: text });
  const boxed = async (text) => (await slot.count()) === 1 && (await slot.locator(".typed").textContent()) === text;
  slotted = { ...slotted, activity: "idle" };
  await enter("refuse me");
  await until(() => put);
  await field.pressSequentially("typed since");
  await put.fulfill({ status: 409, json: { error: "conflict" } });
  put = null;
  check("a refusal gives the text back, with the reason", await until(async () => (await field.inputValue()) === "refuse me\n\ntyped since")
    && (await bubble("refuse me").count()) === 0 && (await tab.locator(".composer .notice").first().textContent()).includes("changed elsewhere"));

  await enter("lost answer");
  await until(() => put);
  const lostID = put.request().postDataJSON().id;
  reads = [];
  await put.abort();
  put = null;
  await until(() => reads.length);
  check("a lost answer shows at once, while Lunar is still being asked", await until(() => unsure.isVisible(), 1000)
    && (await bubble("lost answer").count()) === 0 && await tab.locator(".retry-send").isEnabled());
  const waiting = reads;
  reads = null;
  for (const route of waiting) await route.fulfill({ json: await scripted() });
  check("a lost answer leaves it unconfirmed", await until(() => unsure.isVisible()) && (await bubble("lost answer").count()) === 0
    && (await unsure.locator(".typed").textContent()) === "lost answer" && (await field.inputValue()) === "");
  await tab.reload();
  check("across a reload", await until(() => unsure.isVisible()));
  await tab.locator(".retry-send").click();
  await until(() => put);
  check("the retry is the same send", put.request().postDataJSON().id === lostID);
  await answerPut();
  check("and then shows as sent", await until(async () => (await bubble("lost answer").count()) === 1 && await unsure.isHidden()));
  await tab.reload();
  check("also across a reload", await until(async () => (await bubble("lost answer").count()) === 1));
  append(round("lost answer"), ["status", { state: "idle" }]);
  acknowledge(seq - 1);
  check("until its round is there, once", await until(async () => (await bubble("lost answer").count()) === 0
    && (await tab.locator(".turns .message.user").filter({ hasText: "lost answer" }).count()) === 1));
  await tab.unroute("**/queue");

  // From here on Lunar answers. It holds what it is sent, as no composer shows.
  slotted = null;
  await readOnce("/interaction");
  await enter("held for you");
  check("one that Lunar still holds after 2 s moves to the queued box", await until(async () => (await bubble("held for you").count()) === 1)
    && (await slot.count()) === 0 && await until(() => boxed("held for you"), 5000) && (await bubble("held for you").count()) === 0);
  // Every way it shows from the first view after a reload on.
  await tab.addInitScript(() => {
    window.ways = [];
    new MutationObserver(() => {
      const named = (selector) => [...document.querySelectorAll(selector)].filter((node) => node.querySelector(".typed")?.textContent === "held for you").length;
      const now = `${named(".turns .message.user")}${named(".composer [data-slot=queue]")}`;
      if (window.ways.at(-1) !== now) window.ways.push(now);
    }).observe(document, { subtree: true, childList: true });
  });
  const ways = async () => (await tab.evaluate(() => window.ways)).filter((way) => way !== "00").join(" ");
  await tab.reload();
  check("where a reload leaves it, from the first view", await until(() => boxed("held for you"))
    && await slot.getByRole("button", { name: "Cancel and edit" }).isVisible(), await ways());
  await tab.waitForTimeout(2500);
  check("and from then on", (await ways()) === "01", await ways());
  await until(() => slot.getByRole("button", { name: "Cancel and edit" }).isEnabled());
  await slot.getByRole("button", { name: "Cancel and edit" }).click();
  check("and can be taken back", await until(async () => (await field.inputValue()) === "held for you") && (await slot.count()) === 0);

  // Reloaded within the hold, it goes on showing as sent until that is over.
  await until(() => act.isEnabled());
  await field.press("Enter");
  await until(async () => (await view(three)).queue?.state === "queued");
  await tab.reload();
  check("a reload just after sending does not call it queued early", await until(() => boxed("held for you"), 5000)
    && (await ways()) === "10 01", await ways());
  await until(() => slot.getByRole("button", { name: "Cancel and edit" }).isEnabled());
  await slot.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await field.inputValue()) === "held for you" && (await slot.count()) === 0);

  // The same text typed again while the first is on its way is a second message,
  // whichever way the first is retried.
  const repeated = "keep both occurrences";
  for (const how of ["Enter", "Retry send"]) {
    await tab.route("**/queue", holdPut);
    await enter(repeated);
    await until(() => put);
    const firstID = put.request().postDataJSON().id;
    await field.pressSequentially(repeated);
    await put.abort();
    put = null;
    await until(async () => await unsure.isVisible() && await tab.locator(".retry-send").isEnabled());
    if (how === "Enter") await field.press("Enter");
    else await tab.locator(".retry-send").click();
    await until(() => put);
    const sameID = put.request().postDataJSON().id === firstID;
    await put.continue();
    put = null;
    check(`${how} repeats a lost send and keeps the same text typed since`, sameID && await until(() => boxed(repeated), 5000)
      && await unsure.isHidden() && (await field.inputValue()) === repeated && (await view(three)).queue.id === firstID);
    await tab.unroute("**/queue", holdPut);
    await field.fill("");
    await until(() => slot.getByRole("button", { name: "Cancel and edit" }).isEnabled());
    await slot.getByRole("button", { name: "Cancel and edit" }).click();
    await until(async () => (await field.inputValue()) === repeated && (await slot.count()) === 0);
  }
  await field.fill("held for you");

  // Lunar holds it from the start, but its answer takes longer than the hold.
  let stored = null;
  const tardy = async (route) => { stored = { route, response: await route.fetch() }; };
  await tab.route("**/queue", tardy);
  await until(() => act.isEnabled());
  await field.press("Enter");
  await until(() => stored);
  await tab.waitForTimeout(2600);
  const answered = await stored.response.json();
  check("a slow answer leaves it shown as sent", answered.queue.state === "queued" && answered.activity === "idle"
    && (await bubble("held for you").count()) === 1 && (await slot.count()) === 0);
  await stored.route.fulfill({ response: stored.response });
  await tab.waitForTimeout(350);
  check("and then puts it in the queued box at once", await boxed("held for you") && (await bubble("held for you").count()) === 0
    && await slot.getByRole("button", { name: "Cancel and edit" }).isVisible());
  await tab.unroute("**/queue", tardy);
  await until(() => slot.getByRole("button", { name: "Cancel and edit" }).isEnabled());
  await slot.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await field.inputValue()) === "held for you" && (await slot.count()) === 0);

  // The page has yet to hear that the agent is working.
  const before = await (await tab.waitForResponse("**/api/runs")).json();
  await tab.route("**/api/runs", (route) => route.fulfill({ json: before }));
  append(working);
  check("the page still offers Send", (await act.getAttribute("aria-label")) === "Send");
  const asOf = Date.now();
  await field.press("Enter");
  check("one sent to an agent that is busy after all is queued", await until(() => boxed("held for you"), 1500)
    && (await bubble("held for you").count()) === 0, `${Date.now() - asOf} ms`);
  await tab.unroute("**/api/runs");
  await slot.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await act.getAttribute("aria-label")) === "Queue" && await act.isEnabled());
  await field.press("Enter");
  check("and one sent to a busy agent is only ever in the box", await until(() => boxed("held for you")) && (await bubble("held for you").count()) === 0);
  await slot.getByRole("button", { name: "Cancel and edit" }).click();
  await until(async () => (await slot.count()) === 0);

  append(...Array.from({ length: 60 }, (_, i) => ["notice", { text: `Line ${i}` }]), ["status", { state: "idle" }]);
  await tab.getByText("Line 59").waitFor();
  await until(async () => (await act.getAttribute("aria-label")) === "Send" && await act.isEnabled());
  const below = () => tab.locator(".reading").evaluate((n) => n.scrollHeight - n.scrollTop - n.clientHeight);
  check("a reader at the end stays there", await until(async () => (await below()) < 2));
  await tab.locator(".reading").evaluate((n) => { n.scrollTop = 0; });
  await tab.locator(".jump").waitFor();
  await field.press("Enter");
  check("sending while scrolled up goes to the end", await until(async () => (await below()) < 2) && await tab.locator(".jump").isHidden());
  await tab.close();

  step("A new run of the same card");
  const next = seed("start", first);
  started.push(next);
  seed("append", next, [["status", { state: "idle" }]]);
  await page.getByRole("link", { name: "Overview" }).click();
  await page.locator(".rail-item").filter({ hasText: "First card" }).click();
  check("it starts blank", await value("") && await noQueue() && (await view(next)).queue === null);

  step("A run the live list has not caught up with");
  await page.getByRole("link", { name: "Overview" }).click();
  await page.route("**/api/runs", (route) => route.fulfill({ json: { runs: [] } }));
  await page.reload();
  await page.locator(`.card-open[data-id="${first}"]`).click();
  // The card still finds its live run, which the empty list does not end.
  await page.getByRole("button", { name: "Jump to conversation" }).click();
  const composes = async () => (await box.count()) === 1 && (await end.count()) === 1;
  check("gets its composer", await until(composes));
  await page.waitForResponse("**/api/runs");
  check("keeps it while unlisted", await composes() && !(await page.locator(".conversation .working").textContent()).includes("read-only"));
  await page.unroute("**/api/runs");
  check("and once listed", await until(async () => (await page.locator(".rail-item").count()) > 0) && await composes());

  {
    step("A remote conversation through a lost connection");
    // Script the relay-facing state at the browser boundary. The local fixture still
    // supplies events and the real queue endpoints, even while the target is offline.
    async function remoteFixture(title) {
      const card = (await api("/api/cards", { project, prompt: title })).id;
      const id = seed("start", card);
      started.push(id);
      seed("append", id, [working, ["message", { id: "partial", role: "assistant", text: "Already synchronized", partial: true }]]);
      const remote = await context.newPage();
      remote.on("pageerror", (error) => errors.push(String(error)));
      const state = { offline: false, stop: undefined, stopCalls: 0, decisions: [], answers: 0, request: null, slow: false, failEnd: false, listEndsFirst: false };
      const decorate = (run) => ({ ...run, disconnected: state.offline,
        remote: { machine: "machine-1", cwd: "/srv/project", stop: state.stop } });
      await remote.route("**/api/ssh/machines", (route) => route.fulfill({ json: { machines: [{
        id: "machine-1", label: "Fixture Linux", connected: !state.offline, state: state.offline ? "disconnected" : "reachable",
        lastSync: "2025-04-01T12:00:00Z", nextRetry: state.offline ? "2025-04-01T12:01:00Z" : undefined,
      }] } }));
      await remote.route("**/api/runs", async (route) => {
        const { runs } = await (await route.fetch()).json();
        await route.fulfill({ json: { runs: runs.map((run) => run.id === id
          ? { ...decorate(run), activity: state.offline ? "disconnected" : run.activity } : run) } });
      });
      const interaction = async (route) => {
        const response = await route.fetch();
        const json = await response.json();
        if (!response.ok()) return route.fulfill({ response });
        const { request } = state;
        // hasEnded can still confirm exit, but the composer ignores a run
        // without remote metadata when observing the remote stop.
        const run = state.listEndsFirst && json.run.state === "ended" ? json.run : decorate(json.run);
        return route.fulfill({ json: { ...json, run,
          activity: state.offline ? "disconnected" : json.activity,
          request: state.offline ? null : request, awaiting: state.offline ? request : null } });
      };
      await remote.route(`**/api/runs/${id}/interaction`, interaction);
      await remote.route(`**/api/runs/${id}/queue`, interaction);
      await remote.route(`**/api/runs/${id}/requests/*`, async (route) => {
        state.answers++;
        await route.fulfill({ status: 409, json: { error: "stale" } });
      });
      await remote.route(`**/api/runs/${id}/end`, async (route) => {
        state.stopCalls++;
        if (state.failEnd) return route.abort();
        if (state.slow) {
          await new Promise((resolve) => setTimeout(resolve, 300));
          state.stop = { acknowledged: true };
          await route.fulfill({ json: decorate({ id, state: "ready" }) });
        } else {
          state.stop = { orphanOffered: true };
          await route.fulfill({ status: 409, json: { error: "remote_orphan_offer", offer: { runId: id }, run: decorate({ id, state: "ready" }) } });
        }
      });
      await remote.route(`**/api/runs/${id}/end/orphan`, async (route) => {
        const { decision } = route.request().postDataJSON();
        state.decisions.push(decision);
        if (decision === "yes") seed("end", id);
        await route.fulfill({ json: decorate({ id, cardId: card, runtime: "claude", state: decision === "yes" ? "ended" : "ready" }) });
      });
      await remote.goto(`${server.url}/#conversation=${card}`);
      await remote.getByText("Already synchronized").waitFor();
      return { card, id, remote, state, end: remote.locator(".end-session"), prompt: remote.locator("dialog.orphan-session") };
    }

    const offline = await remoteFixture("Remote queue");
    const { remote, state, prompt } = offline;
    await remote.getByText("Fixture Linux").waitFor();
    check("the remote machine and canonical directory are shown", await remote.getByText("/srv/project", { exact: true }).isVisible());
    state.request = { id: "permission", payload: { id: "permission", type: "permission", title: "Permission", command: "echo fixture", options: [{ id: "once", label: "Allow" }] } };
    const choices = remote.locator(".decision .decision-choices button");
    await choices.first().waitFor();
    state.offline = true;
    const connection = remote.locator(".remote-connection");
    await connection.getByText("Target offline", { exact: true }).waitFor();
    await connection.focus();
    check("offline keeps the cached transcript and reveals connection times on focus", await remote.getByText("Already synchronized").isVisible()
      && await until(async () => (await connection.locator(".remote-connection-details").textContent()).split("\n")[1] !== "Next retry · None scheduled"
        && await connection.locator(".remote-connection-details").evaluate((node) => getComputedStyle(node).opacity === "1")));
    check("an offline permission is visible but disabled", await until(() => choices.first().isDisabled()) && state.answers === 0);
    const remoteBox = remote.locator(".composer textarea");
    const remoteQueue = remote.locator('.input-slot[data-slot="queue"]');
    await remoteBox.fill("offline draft");
    await remote.getByRole("button", { name: "Queue", exact: true }).click();
    await remoteQueue.getByText("offline draft").waitFor();
    check("offline queue reports when it can send", (await remoteQueue.textContent()).includes("when the target is back"));
    await remoteBox.fill("replacement draft");
    await remote.getByRole("button", { name: "Replace queued" }).click();
    await remoteQueue.getByText("replacement draft").waitFor();
    await remoteQueue.getByRole("button", { name: "Cancel and edit" }).click();
    check("offline queue can be replaced and withdrawn", await until(async () => (await remoteBox.inputValue()) === "replacement draft"
      && (await remoteQueue.count()) === 0));

    state.offline = false;
    check("a fresh interaction response re-enables a verified request", await until(() => choices.first().isEnabled()));
    await choices.first().click();
    check("a stale answer is refused without clearing the transcript", await until(async () => state.answers === 1
      && await remote.locator(".decision-failure").isVisible()) && await remote.getByText("Already synchronized").isVisible());

    state.offline = true;
    await offline.end.dblclick();
    await prompt.waitFor();
    check("repeated End opens one offer and explains release and cleanup", state.stopCalls === 1
      && (await prompt.textContent()).includes("Remote work might continue, and Lunar will retry cleanup."));
    await prompt.getByRole("button", { name: "No", exact: true }).click();
    await prompt.waitFor({ state: "hidden" });
    check("No keeps the stop pending", state.decisions.join() === "no" && await offline.end.isEnabled());
    await offline.end.click();
    await remote.keyboard.press("Escape");
    await prompt.waitFor({ state: "hidden" });
    check("Escape dismisses without releasing the run", state.decisions.join() === "no,dismiss" && state.stopCalls === 1);
    await offline.end.click();
    state.stop.acknowledged = true;
    await prompt.waitFor({ state: "hidden" });
    check("late acknowledgement withdraws the prompt", await offline.end.isDisabled() && state.decisions.join() === "no,dismiss");
    seed("end", offline.id);
    check("the stop still returns to Overview after No and dismissal", await until(() => onOverview(remote)));
    await remote.close();

    const slow = await remoteFixture("Slow remote acknowledgement");
    slow.state.slow = true;
    await slow.end.dblclick();
    check("a slow acknowledgement leaves the transcript live without offering to orphan", await until(async () => (await slow.end.textContent()) === "Stop pending")
      && slow.state.stopCalls === 1 && (await slow.prompt.count()) === 0 && await slow.remote.locator(".composer textarea").isVisible());
    seed("end", slow.id);
    check("exit after acknowledgement returns to Overview", await until(() => onOverview(slow.remote)));
    await slow.remote.close();

    const orphaned = await remoteFixture("Orphan this session");
    await orphaned.end.click();
    await orphaned.prompt.getByRole("button", { name: "Yes", exact: true }).click();
    check("Yes releases the original run and returns to Overview", await until(() => onOverview(orphaned.remote))
      && orphaned.state.decisions.join() === "yes");
    await orphaned.remote.close();

    const terminal = await remoteFixture("Terminal while offered");
    terminal.state.listEndsFirst = true;
    await terminal.end.click();
    await terminal.prompt.waitFor();
    seed("end", terminal.id);
    const replacement = seed("start", terminal.card);
    started.push(replacement);
    await terminal.prompt.waitFor({ state: "hidden" });
    check("the run list can close the offer and return to Overview while keeping the replacement", await until(() => onOverview(terminal.remote))
      && terminal.state.decisions.length === 0 && await until(() => terminal.remote.locator(`.rail-item[data-run="${replacement}"]`).isVisible()));
    await terminal.remote.goBack();
    await terminal.remote.locator(".conversation.ended").waitFor();
    check("Back opens the original run even when the card has a replacement", new URL(terminal.remote.url()).hash === `#conversation=${terminal.card}&run=${terminal.id}`);
    await terminal.remote.close();

    const failed = await remoteFixture("Failed End request");
    failed.state.failEnd = true;
    await failed.end.click();
    await failed.remote.getByText("Couldn’t confirm the session ended. Try again.").waitFor();
    check("a failed End leaves the live controls usable", await failed.end.isEnabled());
    seed("end", failed.id);
    await failed.remote.locator(".conversation.ended").waitFor();
    check("a later exit stays on the conversation after a failed End", new URL(failed.remote.url()).hash === `#conversation=${failed.card}`);
    await failed.remote.close();

    const moved = await remoteFixture("Leave before end");
    moved.state.slow = true;
    await moved.end.click();
    await moved.remote.getByRole("button", { name: "Stop pending", exact: true }).waitFor();
    await moved.remote.locator(`.rail-item[data-run="${replacement}"]`).click();
    seed("end", moved.id);
    await moved.remote.locator(`.rail-item[data-run="${moved.id}"]`).waitFor({ state: "hidden" });
    check("a pending stop cannot navigate away from another conversation", new URL(moved.remote.url()).hash === `#conversation=${terminal.card}`);
    await moved.remote.close();
  }

  if (process.env.SMOKE_SHOTS) {
    await box.fill("A queued follow-up");
    seed("append", next, [working]);
    await label("Queue");
    await box.press("Enter");
    await queuedText("A queued follow-up");
    await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "composer.png") });
  }
  noPageErrors();
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["the browser with scrollbars closes", () => scrolling?.close()],
    ["Lunar stops", () => server?.stop()],
    ["its runs end", () => {
      // Every run is asked to end, even after one fails; then any failure fails
      // this step. Ending a run that already ended succeeds.
      const failed = [];
      for (const id of started) try { seed("end", id); } catch (error) { failed.push(`${id}: ${String(error.stderr || error.message).trim()}`); }
      if (failed.length) throw new Error(`could not end ${failed.join("; ")}`);
    }],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(work, { recursive: true, force: true });
}
finish();

// Live sidebar, transcript and read-only view: bin/lunar, a temporary data root,
// real tmux sessions seeded with scripted events, and a real browser.
import { execFileSync } from "node:child_process";
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { basename, dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, reporter, startLunar, until, settle, stopTmux } from "./harness.mjs";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const work = mkdtempSync(join(tmpdir(), "lunar-conversation-"));
const data = realpathSync(work);
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, events) => execFileSync(seedBin, [data, command, id], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim(); // bounded, as teardown calls it too
const say = (id, text, role = "assistant") => ["message", { id, role, text }];

// Stands in for macOS `open`: records its arguments and opens nothing.
const bin = join(data, "bin");
const openedLog = join(data, "opened");
mkdirSync(bin);
writeFileSync(join(bin, "open"), `#!/bin/sh\nprintf '%s\\n' "$@" >> '${openedLog}'\n`);
chmodSync(join(bin, "open"), 0o755);
const openArgs = () => existsSync(openedLog) ? readFileSync(openedLog, "utf8").split("\n").slice(0, -1) : [];
const outside = realpathSync(mkdtempSync(join(tmpdir(), "lunar-outside-")));

let server, browser;
const started = [];
try {
  const env = { PATH: `${bin}:${process.env.PATH}`, HOME: data };
  server = await startLunar(data, env);
  const api = async (path, body) => (await fetch(server.url + path, body && { method: "POST", body: JSON.stringify(body) })).json();
  const project = (await api("/api/projects", { name: "Atlas" })).slug;
  const first = (await api("/api/cards", { project, prompt: "First card" })).id;
  const second = (await api("/api/cards", { project, prompt: "Second card" })).id;
  const one = seed("start", first);
  const two = seed("start", second);
  started.push(one, two);

  seed("append", one, [
    ...Array.from({ length: 230 }, (_, i) => say(`old${i}`, `Earlier turn number ${i}`)),
    say("u", "Please <b>look</b>", "user"),
    ["status", { state: "working" }],
    say("a", "Reading **the file** <img src=x onerror=\"window.pwned=1\"> [bad](javascript:alert(1)) [good](https://example.com)"),
    ["tool_call", { id: "t1", name: "Bash", input: { command: "ls -la" } }],
    ["tool_result", { id: "t1", output: "total 0" }],
    ["message", { id: "s", role: "assistant", delta: "Stream", partial: true }],
  ]);
  seed("append", two, [say("b", "Second agent here", "user"), ["request", { id: "q", type: "question", questions: [{ question: "Which?", options: [{ label: "A" }, { label: "B" }] }] }]]);

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const rail = page.locator(".rail-item");
  const boardState = (id) => page.locator(`.card:has(.card-open[data-id="${id}"]) .state`);
  const view = page.locator(".conversation");
  const reading = page.locator(".reading");
  const header = view.locator("header .state");
  const gap = () => reading.evaluate((n) => n.scrollHeight - n.scrollTop - n.clientHeight);
  const shows = (text, ms = 6000) => view.getByText(text).first().waitFor({ timeout: ms }).then(() => true, () => false);
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);

  // How many visible elements within a node are animated.
  const pulsing = (n) => n.getAnimations({ subtree: true }).filter((a) => a.effect.target.checkVisibility()).length;

  // Holds the requests for earlier events of a run until released, one by one.
  // While `failing`, they fail instead.
  const holdPages = async (run) => {
    const url = new RegExp(`/api/runs/${run}/events\\?.*before=`);
    const waiting = [];
    const pages = { count: 0, most: 0, failing: false };
    await page.route(url, async (route) => {
      pages.count++;
      if (pages.failing) return route.abort();
      const response = await route.fetch();
      await new Promise((done) => {
        waiting.push(done);
        pages.most = Math.max(pages.most, waiting.length);
      });
      await route.fulfill({ response });
    });
    pages.asked = async (n) => { if (!await until(() => waiting.length > 0 && pages.count === n)) throw new Error(`${pages.count} requests for earlier events, not ${n}`); };
    pages.release = () => waiting.shift()();
    pages.stop = () => page.unroute(url);
    return pages;
  };
  const atTop = () => reading.evaluate((n) => n.scrollTop === 0);

  step("Sidebar and board");
  check("both agents are listed", await until(async () => (await rail.count()) === 2));
  check("board states are worded", await until(async () => (await boardState(first).textContent()) === "Working" && (await boardState(second).textContent()).includes("Needs input")));

  step("Open, reload mid-stream");
  await page.locator(`.card-open[data-id="${first}"]`).click();
  const dialog = page.locator("dialog.card-detail");
  await dialog.waitFor();
  check("a live card opens its details", !(await view.isVisible()) && (await dialog.locator(".primary").allTextContents()).join() === "Jump to conversation");
  await dialog.getByRole("button", { name: "Jump to conversation" }).click();
  check("which jump to its conversation", await shows("Stream") && (await dialog.count()) === 0);
  check("header names folder, model and effort", (await view.locator(".fact").allTextContents()).join() === `Claude Code,fixture-model,high,${basename(data)}`
    && (await view.locator(".fact").last().getAttribute("title")) === data);
  check("an auto run shows no permission warning", (await view.locator(".run-mode").isHidden()));
  await page.reload();
  seed("append", one, [["message", { id: "s", delta: "ing done", partial: true }]]);
  check("the stream continues after reload", await shows("Streaming done"));
  check("as one bubble", (await view.getByText("Stream").count()) === 1);
  check("starts at the end", await until(async () => (await gap()) < 2));
  check("elapsed work is shown", await until(async () => /^Working · \d/.test(await view.locator(".working").textContent()) && /^Working · \d/.test(await view.locator(".run-state").textContent())));
  check("but not announced every second", (await view.locator("[role=status]:visible").allTextContents()).every((text) => !/\d/.test(text)));
  check("no start is claimed while older events are missing", await view.locator(".opening").isHidden());
  check("HTML is inert", (await view.locator("img").count()) === 0 && await page.evaluate(() => !window.pwned));
  check("only the safe link is a link", (await view.locator(".markdown a").allTextContents()).join() === "good");

  step("Page older events");
  const pager = view.locator(".earlier");
  const olderPage = await holdPages(one);
  await reading.hover();
  await page.mouse.wheel(0, -20000);
  await olderPage.asked(1);
  check("at the top, a line says that more is on its way", await until(() => atTop()) && (await pager.textContent()) === "Loading earlier messages…" && await pager.isVisible());
  check("and there is no button for it", (await view.getByRole("button", { name: /earlier/i }).count()) === 0);
  const oldest = view.getByText("Earlier turn number 36", { exact: true });
  const firstRow = (await view.locator(".turns > article").first().textContent());
  const anchor = view.locator(".turns > article").filter({ hasText: firstRow }).first();
  const y = (await anchor.boundingBox()).y;
  await olderPage.release();
  check("older turns arrive", await until(async () => (await view.getByText("Earlier turn number 0", { exact: true }).count()) === 1));
  check("none dropped", (await oldest.count()) === 1 && (await view.locator(".message:not([data-sent])").count()) === 233);
  check("the first visible row stays", Math.abs((await anchor.boundingBox()).y - y) < 2, `${(await anchor.boundingBox()).y} vs ${y}`);
  check("the start is dated once it is loaded", /^[A-Z][a-z]{2} \d+ · \d\d:\d\d · session started$/.test(await view.locator(".opening").textContent()) && await view.locator(".opening").isVisible());
  check("no loading line is left after the final page", await pager.isHidden());
  await olderPage.stop();
  await page.keyboard.press("Tab");
  await reading.focus();
  check("the focused transcript shows no outline", await reading.evaluate((n) => n.matches(":focus-visible") && getComputedStyle(n).outlineStyle === "none"));

  step("Scrolled up while output arrives");
  const tool = view.locator(".tool summary").first();
  await tool.click();
  check("the tool result expands", await shows("total 0"));
  await reading.evaluate((n) => { n.scrollTop -= 300; });
  await tool.focus({ preventScroll: true });
  const top = await reading.evaluate((n) => n.scrollTop);
  seed("append", one, [["tool_call", { id: "t2", name: "apply_patch", input: "*** Begin Patch\n*** Update File: a.js\n+new line\n*** End Patch" }], say("late", "A later turn")]);
  check("the turn arrives", await shows("A later turn"));
  check("the viewport stays", Math.abs((await reading.evaluate((n) => n.scrollTop)) - top) < 2);
  seed("append", one, [["tool_result", { id: "t1", output: "total 1" }]]);
  check("an updated row stays expanded and focused", await shows("total 1") && await focused(tool) && await view.locator(".tool").first().evaluate((n) => n.open));
  await view.getByRole("button", { name: "Jump to latest" }).click();
  seed("append", one, [say("next", "Followed turn")]);
  check("Jump to latest follows again", await shows("Followed turn") && await until(async () => (await gap()) < 2));

  step("Switch between cards");
  await rail.filter({ hasText: "Second card" }).click();
  check("the other transcript shows", await shows("Second agent here") && (await view.getByText("Followed turn").count()) === 0);
  check("a short transcript loads no earlier page", await view.locator(".earlier").isHidden());
  check("its status follows", await until(async () => (await header.textContent()).includes("Needs input")));
  seed("append", two, [["resolved", { id: "q", answers: [{ selected: ["B"] }] }], ["message", { id: "i", role: "user", content: [{ type: "image" }] }]]);
  check("the answered question is recapped", await shows("✓ B") && await shows("[Image"));
  await rail.filter({ hasText: "First card" }).click();
  check("back to the first", await shows("Followed turn") && await until(async () => (await header.textContent()) === "Working"));

  step("Focus inside a streaming message");
  seed("append", one, [["message", { id: "f", delta: "See [the docs](https://example.com/docs).", partial: true }]]);
  const link = view.getByRole("link", { name: "the docs" });
  await link.waitFor();
  // Far enough to stop following, near enough that focusing does not scroll.
  await reading.evaluate((n) => { n.scrollTop -= 40; });
  await link.focus();
  const held = await reading.evaluate((n) => n.scrollTop);
  seed("append", one, [["message", { id: "f", delta: " More text.", partial: true }]]);
  check("the link keeps focus", await shows("More text.") && await focused(link));
  check("and the viewport stays", Math.abs((await reading.evaluate((n) => n.scrollTop)) - held) < 2);

  step("Links to local files");
  mkdirSync(join(data, "my repo"));
  writeFileSync(join(data, "my repo", "README.md"), "# Read me\n");
  writeFileSync(join(data, "run.command"), "#!/bin/sh\n");
  const secret = join(outside, "secret.md");
  writeFileSync(secret, "secret\n");
  writeFileSync(join(data, "Board.md"), "# Board\n"); // the run's folder is the data root
  symlinkSync(secret, join(data, "out.md"));
  const readme = join(data, "my repo", "README.md");
  const mac = process.platform === "darwin";
  const toast = page.locator("#toast");
  const outsideWarning = "Lunar only opens files in the conversation’s own folder and in folders added to Lunar. Open anyway";
  const openAnyway = (inToast) => inToast.getByRole("button", { name: "Open anyway", exact: true });
  const sentOpens = [];
  page.on("request", (r) => { if (r.url().endsWith("/api/files/open")) sentOpens.push(r.postDataJSON()); });
  seed("append", one, [["message", { id: "files", partial: true, delta:
    `Files: [the readme](<${readme}:12>), [the script](${data}/run.command), [the secret](${secret}), [nothing](${data}/none.md), [View board](./Board.md), [the way out](out.md) and [an anchor](#a).` }]]);
  const file = (name, within = view) => within.getByRole("button", { name, exact: true });
  await file("the readme").waitFor();
  check("a file link shows only its label", (await view.locator(".message").filter({ hasText: "Files:" }).textContent()).includes("Files: the readme, the script, the secret, nothing, View board, the way out and [an anchor](#a)."));
  check("and its whole target on hover", (await file("the readme").getAttribute("title")) === `${readme}:12`);
  await file("the readme").focus();
  seed("append", one, [["message", { id: "files", delta: " Still [writing](/x).", partial: true }]]);
  check("a focused file link keeps focus while its message streams", await file("writing").waitFor().then(() => focused(file("the readme"))));
  if (mac) {
    await page.keyboard.press("Enter");
    check("Enter opens the file in its default app", await until(() => openArgs().length > 0) && openArgs().join("|") === readme, openArgs().join("|"));
    await file("the script").click();
    check("a script opens as text", await until(() => openArgs().length > 1) && openArgs().slice(1).join("|") === `-t|${data}/run.command`, openArgs().join("|"));
    check("the page names the run, and no folder", JSON.stringify(sentOpens[0]) === JSON.stringify({ target: `${readme}:12`, run: one }), JSON.stringify(sentOpens[0]));
    await file("the secret").click();
    check("an outside file warns and offers Open anyway", await until(async () => (await toast.textContent()) === outsideWarning));
    check("the warning opens nothing", openArgs().length === 3, openArgs().join("|"));
    await openAnyway(toast).click();
    check("Open anyway opens the file once and clears the warning", await until(async () => openArgs().length === 4 && (await toast.textContent()) === "") && openArgs().at(-1) === secret, openArgs().join("|"));
    check("only the retry asks to open outside", JSON.stringify(sentOpens.at(-1)) === JSON.stringify({ target: secret, run: one, outside: true }), JSON.stringify(sentOpens.at(-1)));
    await file("the secret").click();
    check("another click warns again and opens nothing", await until(async () => (await toast.textContent()) === outsideWarning) && openArgs().length === 4, openArgs().join("|"));
    check("the ordinary request omits outside", JSON.stringify(sentOpens.at(-1)) === JSON.stringify({ target: secret, run: one }), JSON.stringify(sentOpens.at(-1)));
    await file("nothing").click();
    check("a missing file has a message of its own", await until(async () => (await toast.textContent()).includes("doesn’t exist")));
    check("a missing file offers no override and opens nothing", (await openAnyway(toast).count()) === 0 && openArgs().length === 4, openArgs().join("|"));
    const address = page.url();
    await file("View board").click();
    check("a relative link opens from the run's folder", await until(() => openArgs().length > 4) && openArgs().slice(4).join("|") === join(data, "Board.md"), openArgs().join("|"));
    check("the page sends it as written", JSON.stringify(sentOpens.at(-1)) === JSON.stringify({ target: "./Board.md", run: one }), JSON.stringify(sentOpens.at(-1)));
    check("and stays at its address", page.url() === address, page.url());
    const refused = page.waitForResponse((r) => r.url().endsWith("/api/files/open") && r.request().postDataJSON().target === "out.md");
    await file("the way out").click();
    check("a relative link that leads outside is refused", (await refused).status() === 403 && await until(async () => (await toast.textContent()) === outsideWarning));
    check("and opens nothing", openArgs().length === 5, openArgs().join("|"));
    await openAnyway(toast).press("Enter");
    check("Enter on Open anyway opens the symlink's destination once", await until(async () => openArgs().length === 6 && (await toast.textContent()) === "") && openArgs().at(-1) === secret, openArgs().join("|"));
  } else {
    console.log("  skip opening files: macOS only");
    await page.keyboard.press("Enter");
    check("a click says that opening is not supported", await until(async () => (await toast.textContent()).includes("not supported")));
    check("unsupported opening offers no override", (await openAnyway(toast).count()) === 0);
    check("and runs nothing", openArgs().length === 0, openArgs().join("|"));
  }
  // A card's text comes from no run; the folder is registered.
  const linked = (await api("/api/cards", { project, prompt: `Linked card\n\nSee [the readme](<${readme}>) and [the board](./Board.md). Also see [the secret](${secret}).` })).id;
  const openedBefore = openArgs().length;
  await page.evaluate(() => { location.hash = ""; });
  await page.locator(`.card-open[data-id="${linked}"]`).click({ timeout: 15000 });
  await dialog.getByRole("button", { name: "Description" }).click();
  await file("the readme", dialog).waitFor();
  check("a relative link in a card's description stays text", (await dialog.locator(".markdown").first().textContent()).includes("See the readme and [the board](./Board.md).") && (await file("the board", dialog).count()) === 0);
  await file("the readme", dialog).click();
  const dialogToast = dialog.locator(".toast");
  if (mac) {
    check("a link in a card's description opens too", await until(() => openArgs().length === openedBefore + 1) && openArgs().at(-1) === readme && !("run" in sentOpens.at(-1)), openArgs().join("|"));
    await file("the secret", dialog).click();
    check("the card's warning appears in its dialog", await until(async () => (await dialogToast.textContent()) === outsideWarning) && openArgs().length === openedBefore + 1);
    await openAnyway(dialogToast).click();
    check("the card's Open anyway opens the file once", await until(async () => openArgs().length === openedBefore + 2 && (await dialogToast.textContent()) === "") && openArgs().at(-1) === secret, openArgs().join("|"));
    check("the card's retry needs no run", JSON.stringify(sentOpens.at(-1)) === JSON.stringify({ target: secret, outside: true }), JSON.stringify(sentOpens.at(-1)));
  } else check("a link in a card's description says so too", await until(async () => (await dialogToast.textContent()).includes("not supported")));
  await page.keyboard.press("Escape");
  await rail.filter({ hasText: "First card" }).click();
  await shows("Files: ");

  step("Restart Lunar with tmux alive");
  const addr = new URL(server.url).host;
  await server.stop();
  seed("append", one, [say("missed", "Written while Lunar was down")]);
  server = await startLunar(data, env, addr);
  check("missed output is picked up", await shows("Written while Lunar was down", 10000));

  step("End a session");
  seed("end", one);
  check("only its live entry disappears", await until(async () => (await rail.count()) === 1 && (await rail.textContent()).includes("Second card")));
  check("the open view turns read-only", await shows("Transcript is read-only") && (await header.textContent()) === "Ended");
  await page.getByRole("link", { name: "Overview" }).click();
  check("its board state is gone", (await boardState(first).count()) === 0 && (await boardState(second).count()) === 1);
  await page.locator(`.card-open[data-id="${first}"]`).click();
  check("its card offers a new conversation", await dialog.getByRole("button", { name: "Refine" }).waitFor().then(() => true));
  await page.keyboard.press("Escape");
  await page.evaluate((id) => { location.hash = `conversation=${id}`; }, first);
  check("the transcript reads back at its address", await shows("Followed turn"));
  check("with no composer or actions", (await view.locator("textarea, input").count()) === 0);
  check("nothing pulses or runs", (await view.locator(".reading").evaluate(pulsing)) === 0 && (await view.locator(".mark[data-status=running]").count()) === 0);
  check("Card details and Hide tool calls are gone", (await view.getByRole("button", { name: /Card details|tool calls/ }).count()) === 0);
  await view.getByRole("button", { name: first, exact: true }).click();
  check("details open over the conversation", await dialog.getByRole("heading", { name: "First card" }).waitFor().then(() => true));
  await page.keyboard.press("Escape");
  check("focus returns", await until(() => focused(view.getByRole("button", { name: first, exact: true }))));

  step("A later run of the same card");
  const third = (await api("/api/cards", { project, prompt: "Third card" })).id;
  const a = seed("start", third);
  started.push(a);
  seed("append", a, [say("m", "Turn of run A")]);
  await page.getByRole("link", { name: "Overview" }).click();
  await page.reload();
  const entry = rail.filter({ hasText: "Third card" });
  await entry.click();
  await shows("Turn of run A");
  seed("end", a);
  await shows("Transcript is read-only");
  const b = seed("start", third);
  started.push(b);
  seed("append", b, [
    ["message", { id: "long", delta: "Opening words. ", partial: true }],
    ...Array.from({ length: 201 }, (_, i) => ["message", { id: "long", delta: `w${i} `, partial: true }]),
    ["status", { state: "working" }],
  ]);
  await entry.click();
  check("the rail opens the new run", await shows("Opening words.") && (await view.getByText("Turn of run A").count()) === 0);
  check("with its own state", await until(async () => (await header.textContent()) === "Working"));
  await page.reload();
  check("a turn longer than a page reloads whole", await shows("Opening words. w0 ") && await shows("w200"));

  // The latest-run answer is held while the live poll finds a newer run.
  seed("end", b);
  await page.getByRole("link", { name: "Overview" }).click();
  let release, asked = false;
  const gate = new Promise((done) => { release = done; });
  await page.route("**/api/runs", (route) => route.fulfill({ json: { runs: [] } }));
  await page.route(`**/api/cards/${third}/run`, async (route) => {
    const response = await route.fetch();
    asked = true;
    await gate;
    await route.fulfill({ response });
  });
  await page.reload();
  await page.evaluate((id) => { location.hash = `conversation=${id}`; }, third);
  await until(() => asked);
  const c = seed("start", third);
  started.push(c);
  seed("append", c, [say("n", "Turn of run C")]);
  await page.unroute("**/api/runs");
  await shows("Turn of run C");
  release();
  await page.waitForTimeout(1500);
  check("a late answer changes nothing", (await header.textContent()) !== "Ended" && (await view.getByText("Opening words.").count()) === 0 && await shows("Turn of run C"));

  // The rail still lists the run before the one the card has now.
  await page.getByRole("link", { name: "Overview" }).click();
  await entry.waitFor();
  const stale = await (await page.waitForResponse("**/api/runs")).json();
  check("the held list has the old run", stale.runs?.some((run) => run.id === c), JSON.stringify(stale));
  await page.route("**/api/runs", (route) => route.fulfill({ json: stale }));
  seed("end", c);
  const newer = seed("start", third);
  started.push(newer);
  seed("append", newer, [say("o", "Turn of run D")]);
  await page.locator(`.card-open[data-id="${third}"]`).click();
  await dialog.getByRole("button", { name: "Jump to conversation" }).click();
  check("a stale rail does not redirect the jump", await shows("Turn of run D") && (await view.getByText("Turn of run C").count()) === 0);
  await page.unroute("**/api/runs");

  step("Items split across pages");
  const fourth = (await api("/api/cards", { project, prompt: "Fourth card" })).id;
  const d = seed("start", fourth);
  started.push(d);
  const filler = Array.from({ length: 201 }, (_, i) => ["notice", { text: `Notice ${i}` }]);
  seed("append", d, [
    ["message", { id: "s2", role: "assistant", delta: "Saved beginning. ", partial: true }],
    ["tool_call", { id: "t2", name: "Read", input: { file_path: "known.txt" } }],
    ...filler,
    ["tool_result", { id: "t2", output: "contents" }],
  ]);
  await rail.filter({ hasText: "Fourth card" }).click();
  await shows("Notice 200");
  check("a result on the latest page has its call", await until(async () => /Read\s+known\.txt/.test(await view.locator(".tool summary").textContent())));
  seed("append", d, [...filler, say("end", "Past the page")]);
  await page.reload();
  await shows("Past the page");
  check("the opening is not yet loaded", (await view.getByText("Saved beginning.").count()) === 0);
  seed("append", d, [["message", { id: "s2", delta: "New continuation.", partial: true }]]);
  check("a continuation brings its opening", await shows("Saved beginning. New continuation."));

  step("Focus through a backfilled alias");
  const fifth = (await api("/api/cards", { project, prompt: "Fifth card" })).id;
  const e = seed("start", fifth);
  started.push(e);
  const part = (id, delta, more) => ["message", { id, role: "assistant", delta, partial: true, ...more }];
  seed("append", e, [
    part("alias", "From the alias. "),
    ["tool_call", { id: "ta", name: "Bash", input: { command: "ls" } }],
    ...filler,
    part("canon", "Read [the guide](https://example.com/guide). "),
    ["tool_call", { id: "tc", name: "Bash", input: { command: "pwd" } }],
    ...filler.slice(0, 20),
  ]);
  await rail.filter({ hasText: "Fifth card" }).click();
  await shows("Notice 200");
  await page.reload();
  const guide = view.getByRole("link", { name: "the guide" });
  await guide.waitFor();
  const row = view.locator(".tool summary").last();
  await row.click();
  await reading.evaluate((n) => { n.scrollTop -= 100; });
  await guide.focus();
  seed("append", e, [part("canon", "Merged.", { replaces: "alias" })]);
  check("the merged bubble is whole", await shows("From the alias.") && await shows("Merged."));
  check("and its link keeps focus", await focused(guide));
  await row.focus();
  seed("append", e, [["tool_call", { id: "tc", replaces: "ta" }], say("after", "Tools merged")]);
  await shows("Tools merged");
  check("a merged tool row stays expanded and focused", await view.locator(".tool").evaluateAll((n) => n.length === 1 && n[0].open && n[0].contains(document.activeElement) && !n[0].closest(".cluster")));
  await row.click();
  seed("append", e, [say("later", "Still collapsed")]);
  await shows("Still collapsed");
  check("a merged row closed again stays closed", await view.locator(".tool").evaluate((n) => !n.open));

  step("Groups of tool calls");
  const grouped = (await api("/api/cards", { project, prompt: "Grouped card with a title far too long for the header of a narrow window" })).id;
  const g = seed("start", grouped);
  started.push(g);
  const call = (id, name, input) => ["tool_call", { id, name, input }];
  const result = (id, output, error) => ["tool_result", { id, output, error }];
  seed("append", g, [["status", { state: "working" }], ...Array.from({ length: 30 }, (_, i) => say(`g${i}`, `Message ${i}`)),
    call("a", "Bash", { command: "first" })]);
  await rail.filter({ hasText: "Grouped card" }).click();
  const group = view.locator(".cluster");
  const rows = view.locator(".tool");
  const opened = () => view.locator("details[open]").count();
  const preview = () => group.last().locator(".preview").innerText().then((text) => text.replace(/\s+/g, " ").trim());
  const head = () => group.last().locator(".group-head").evaluate((n) => [...n.querySelectorAll(".group-count, [aria-hidden]:not(svg)")].map((m) => m.textContent).join(" "));
  await rows.first().waitFor();
  check("a lone call is a plain row", (await group.count()) === 0 && (await rows.count()) === 1 && (await opened()) === 0);
  check("which pulses while it runs", (await rows.first().evaluate(pulsing)) === 1);
  await rows.first().locator("summary").focus();
  seed("append", g, [call("b", "Bash", { command: "second" })]);
  check("a second call makes a group", await until(async () => (await group.count()) === 1) && (await rows.count()) === 2);
  check("the focused first keeps focus, in view", await focused(rows.first().locator("summary")) && await rows.first().isVisible());
  check("an open group shows no preview", await group.locator(".preview").isHidden());
  await group.locator(":scope > summary").click();
  check("collapsed, it shows the call started last", (await preview()).endsWith("Bash second +1 more") && !(await rows.first().isVisible()), await preview());
  await reading.evaluate((n) => { n.scrollTop -= 60; });
  await until(() => view.getByRole("button", { name: "Jump to latest" }).isVisible());
  const place = await reading.evaluate((n) => n.scrollTop);
  seed("append", g, [call("c", "Read", { file_path: "third" }), result("c", "ok")]);
  check("a call that ended does not replace one running", await until(async () => (await preview()).endsWith("Bash second +2 more")) && (await head()) === "Running 3 tools ✓ 1", await head());
  seed("append", g, [result("b", "boom", true)]);
  check("the one still running takes over", await until(async () => (await preview()).endsWith("Bash first +2 more")) && (await head()) === "Running 3 tools ✓ 1 ✗ 1", await head());
  seed("append", g, [result("a", "done")]);
  check("with none running, the last call", await until(async () => (await preview()).endsWith("Read third +2 more")) && (await head()) === "Ran 3 tools ✓ 2 ✗ 1", await head());
  check("none of it opens the group or moves the reader", (await opened()) === 0 && Math.abs((await reading.evaluate((n) => n.scrollTop)) - place) < 1);

  const script = "cat <<'EOF'\nline two\nEOF";
  seed("append", g, [say("between", "On its own"), call("d", "Bash", { command: script, description: "Print" }), result("d", "shown output")]);
  await until(async () => (await rows.count()) === 4);
  const lone = rows.last();
  await lone.locator("summary").click();
  check("a multi-line command is shown whole, with its output", (await lone.locator(".input").textContent()).includes(script) && (await lone.locator(".out").last().textContent()) === "shown output" && (await lone.locator("h4").count()) === 0);
  seed("append", g, [
    call("e", "Edit", { file_path: "a.js", old_string: "keep\none\ntwo\nend", new_string: "keep\n1\nend" }), result("e", "The file was updated"),
    call("f", "Edit", { file_path: "b.js", old_string: "x", new_string: "y" }), result("f", "No match", true),
    call("h", "Bash", { command: "single" }), result("h", "only output"),
  ]);
  check("an open lone call stays open in its group", await until(async () => (await group.count()) === 2 && (await rows.count()) === 7) && await rows.nth(3).evaluate((n) => n.open && n.checkVisibility() && n.closest(".cluster").open));
  const [good, bad, plain] = [rows.nth(4), rows.nth(5), rows.nth(6)];
  for (const each of [good, bad, plain]) await each.locator("summary").click();
  check("an edit shows its diff and counts", (await good.locator(".change-bar").textContent()) === "a.js +1 −2" && (await good.locator(".diff span").allTextContents()).join("") === " keep\n-one\n-two\n+1\n end\n");
  check("but no output, unless it failed", !(await good.textContent()).includes("was updated") && (await bad.locator(".failed").textContent()) === "No match");
  check("a command the row shows whole is not repeated", (await plain.locator(".input").count()) === 0 && (await plain.locator(".out").textContent()) === "only output");
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "tools.png") });

  step("A long repetitive edit");
  const repetitive = (end) => `${end}\n${"    pass\n".repeat(10000)}${end}\n`;
  await page.evaluate(() => {
    window.longest = 0;
    new PerformanceObserver((seen) => { for (const { duration } of seen.getEntries()) window.longest = Math.max(window.longest, duration); }).observe({ type: "longtask" });
  });
  seed("append", g, [call("long", "Edit", { file_path: "long.py", old_string: repetitive("a"), new_string: repetitive("b") }), result("long", "ok")]);
  check("it arrives without its diff", await until(async () => (await rows.count()) === 8) && (await rows.last().locator(".tool-body > *").count()) === 0);
  await page.waitForTimeout(200);
  const longest = await page.evaluate(() => window.longest);
  check("and does not hold up the page", longest < 1000, `${longest} ms`);
  await rows.last().locator("summary").click();
  check("opened, it counts only what changed", (await rows.last().locator(".change-bar").textContent()) === "long.py +2 −2");
  await rows.last().locator("summary").click();
  const lines = (name, n) => Array.from({ length: n }, (_, i) => `${name} ${i}\n`).join("");
  seed("append", g, [call("moved", "Edit", { file_path: "moved.py", old_string: lines("moved", 1001) + lines("kept", 2000), new_string: lines("kept", 2000) + lines("moved", 1001) }), result("moved", "ok")]);
  await until(async () => (await rows.count()) === 9);
  await rows.last().locator("summary").click();
  check("one that moves many lines keeps the rest as context", (await rows.last().locator(".change-bar").textContent()) === "moved.py +1001 −1001");
  await rows.last().locator("summary").click();

  step("A call merged out of its group");
  seed("append", g, [say("apart", "Two more"), call("m1", "Bash", { command: "twin" }), call("m2", "Bash", { command: "twin" })]);
  await until(async () => (await group.count()) === 3);
  await group.last().locator(":scope > summary").focus();
  seed("append", g, [["tool_call", { id: "m2", replaces: "m1" }]]);
  check("a group of one becomes a row, which takes the focus", await until(async () => (await group.count()) === 2) && await focused(rows.last().locator("summary")) && await rows.last().evaluate((n) => !n.open));

  step("Scripts given as text");
  const line = `text(await tools.exec_command({cmd:"${"echo a long command; ".repeat(20)}"}))`;
  const source = `// @exec: {"yield_time_ms": 1000}\n${line}\ntext("done");\n`;
  const cut = (subject) => subject.evaluate((n) => n.scrollWidth > n.clientWidth && getComputedStyle(n).textOverflow === "ellipsis" && n.getClientRects().length === 1 && n.clientHeight < 24);
  const sideways = () => page.evaluate(() => [document.scrollingElement, document.querySelector(".reading")].some((n) => n.scrollWidth > n.clientWidth));
  seed("append", g, [say("scripts", "Now scripts"), call("x1", "exec", source), result("x1", "ran")]);
  const exec = rows.filter({ hasText: "exec_command" });
  await exec.first().waitFor();
  check("a collapsed exec row shows the first line of its script", (await exec.locator(".tool-name").textContent()) === "exec" && (await exec.locator("summary .subject").textContent()) === line);
  check("cut to one line", await cut(exec.locator("summary .subject")) && !(await sideways()));
  await exec.locator("summary").click();
  check("opened, it shows the script whole", (await exec.locator(".input").textContent()).includes(source.trim()));
  await exec.locator("summary").click();
  seed("append", g, [call("x2", "exec", `${line}\n`), result("x2", "ran too")]);
  await until(async () => (await exec.count()) === 2);
  if (await group.last().evaluate((n) => n.open)) await group.last().locator(":scope > summary").click();
  const shown = group.last().locator(".preview .subject");
  check("so does a collapsed group", await shown.isVisible() && (await shown.textContent()) === line && await cut(shown) && !(await sideways()));
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "exec.png") });
  await group.last().locator(":scope > summary").click();
  await exec.last().locator("summary").click();
  check("a one-line script is not repeated", (await exec.last().locator(".input").count()) === 0 && (await exec.last().locator(".out").textContent()) === "ran too");

  step("A narrow window, reduced motion and a YOLO run");
  await page.setViewportSize({ width: 640, height: 720 });
  const inHeader = await view.locator("header > *:visible").evaluateAll((n) => n.map((m) => m.getBoundingClientRect()).map(({ left, right }) => [left, right]));
  check("the header does not overlap", inHeader.every(([left, right], i) => right <= 640 && (!i || left >= inHeader[i - 1][1])), JSON.stringify(inHeader));
  check("state and End session stay, and the title is cut", await view.locator(".run-state").isVisible() && await view.getByRole("button", { name: "End session" }).isVisible() && await view.locator("h1").evaluate((n) => n.scrollWidth > n.clientWidth));
  check("nothing scrolls sideways", await page.evaluate(() => [document.scrollingElement, ...document.querySelectorAll(".reading, .composer")].every((n) => n.scrollWidth <= n.clientWidth)));
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "conversation-narrow.png") });
  await page.setViewportSize({ width: 1280, height: 720 });
  check("something pulses", (await view.evaluate(pulsing)) > 0);
  await page.emulateMedia({ reducedMotion: "reduce" });
  check("but not under reduced motion", (await view.evaluate(pulsing)) === 0);
  await page.emulateMedia({ reducedMotion: null });
  // The setting stays Auto; what counts is the mode the run was started with.
  await page.route("**/api/runs", async (route) => {
    const response = await route.fetch();
    const json = await response.json();
    for (const run of json.runs) if (run.id === g) run.mode = "yolo";
    await route.fulfill({ response, json });
  });
  await page.reload();
  const warning = view.getByRole("img", { name: /^Permission mode: YOLO\./ });
  check("a YOLO run says so", await warning.waitFor({ timeout: 6000 }).then(() => true, () => false) && (await warning.getAttribute("title")) === (await warning.getAttribute("aria-label")) && !(await warning.getAttribute("title")).includes("Settings"));
  await page.unroute("**/api/runs");

  step("The row being read is merged away");
  const sixth = (await api("/api/cards", { project, prompt: "Sixth card" })).id;
  const f = seed("start", sixth);
  started.push(f);
  const long = Array.from({ length: 10 }, (_, i) => `Paragraph ${i + 1}.`).join("\n\n");
  seed("append", f, [
    say("temp", long),
    ...filler.slice(0, 35),
    say("canonical", long),
    ["notice", { text: "Just below" }],
    ...filler.slice(0, 45),
  ]);
  await rail.filter({ hasText: "Sixth card" }).click();
  await shows("Just below");
  const twin = view.locator("article").filter({ hasText: "Paragraph 10." }).last();
  await twin.evaluate((n) => {
    const scroller = n.closest(".reading");
    scroller.scrollTop += n.getBoundingClientRect().top - scroller.getBoundingClientRect().top + 20;
  });
  const below = view.getByText("Just below", { exact: true });
  const offset = () => below.evaluate((n) => n.getBoundingClientRect().top);
  const before = await offset();
  // The button follows the scroll event, which comes with the next frame.
  check("reading the later copy", await until(() => view.getByRole("button", { name: "Jump to latest" }).isVisible()));
  seed("append", f, [["message", { id: "canonical", replaces: "temp" }]]);
  check("the copy is merged away", await until(async () => (await view.getByText("Paragraph 10.").count()) === 1));
  const moved = (await offset()) - before;
  check("the row below it stays put", Math.abs(moved) < 2, `moved ${moved}px`);

  step("The space above the composer");
  const seventh = (await api("/api/cards", { project, prompt: "Seventh card" })).id;
  const h = seed("start", seventh);
  started.push(h);
  seed("append", h, Array.from({ length: 30 }, (_, i) => say(`h${i}`, `Spaced ${i}`)));
  // A seeded run's first message is never sent, and would sit above the box.
  await page.route("**/interaction", async (route) => {
    const response = await route.fetch();
    const json = await response.json();
    if (json.kickoff) json.kickoff.state = "delivered";
    await route.fulfill({ response, json });
  });
  await rail.filter({ hasText: "Seventh card" }).click();
  await shows("Spaced 29");
  await until(async () => (await view.locator(".input-slot:visible").count()) === 0);
  const statusLine = view.locator(".working");
  const bottom = (locator) => locator.evaluate((n) => n.getBoundingClientRect().bottom);
  const toBox = async (locator) => (await view.locator(".composer-row").evaluate((n) => n.getBoundingClientRect().top)) - (await bottom(locator));
  const within = (n, low, high) => n >= low && n <= high;
  const shot = async (name) => { if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `${name}.png`) }); };
  // Runs a measurement at both widths, at the end of the transcript.
  const atWidths = async (name, measure) => {
    const found = [];
    for (const width of [640, 1280]) {
      await page.setViewportSize({ width, height: 720 });
      await until(async () => (await gap()) < 2);
      found.push(await measure());
      await shot(`spacing-${name}-${width}`);
    }
    return found;
  };
  const lastMessage = view.locator(".turns > article").last();
  const idle = await atWidths("idle", () => toBox(lastMessage));
  check("idle, the last message is just above the composer", idle.every((n) => within(n, 20, 36)), idle.join());

  // The furthest from the end any painted frame leaves the reader.
  await reading.evaluate((n) => {
    window.furthest = 0;
    const look = () => { window.furthest = Math.max(window.furthest, n.scrollHeight - n.scrollTop - n.clientHeight); requestAnimationFrame(look); };
    requestAnimationFrame(look);
  });
  seed("append", h, [["status", { state: "working" }]]);
  check("a turn that starts shows its line", await until(() => statusLine.isVisible()));
  await page.waitForTimeout(100);
  check("and a reader at the end stays there", (await gap()) < 2 && (await page.evaluate(() => window.furthest)) < 2, `${await page.evaluate(() => window.furthest)}px away`);
  const busy = await atWidths("working", () => toBox(statusLine));
  check("the line is close to the composer", busy.every((n) => within(n, 8, 20)), busy.join());
  await page.evaluate(() => { window.furthest = 0; });
  seed("append", h, [["status", { state: "idle" }]]);
  check("a turn that stops takes its line away", await until(() => statusLine.isHidden()));
  await page.waitForTimeout(100);
  check("and the reader is still at the end", (await gap()) < 2 && (await page.evaluate(() => window.furthest)) < 2, `${await page.evaluate(() => window.furthest)}px away`);

  await reading.evaluate((n) => { n.scrollTop -= 200; });
  await until(() => view.getByRole("button", { name: "Jump to latest" }).isVisible());
  const read = view.getByText("Spaced 20", { exact: true });
  const readAt = await bottom(read);
  seed("append", h, [["status", { state: "working" }]]);
  await until(() => statusLine.evaluate((n) => n.checkVisibility()));
  const startedAt = await bottom(read);
  seed("append", h, [["status", { state: "idle" }]]);
  await until(() => statusLine.evaluate((n) => !n.checkVisibility()));
  check("neither moves a reader further up", startedAt === readAt && (await bottom(read)) === readAt, `${readAt}, ${startedAt}, ${await bottom(read)}`);

  await view.getByRole("button", { name: "Jump to latest" }).click();
  seed("append", h, [["request", { id: "hq", type: "question", questions: [{ question: "Which way?", options: [{ label: "Left" }, { label: "Right" }] }] }]]);
  const decision = view.locator(".decision");
  await decision.getByText("Which way?").waitFor();
  const pending = await atWidths("pending", async () => [await toBox(decision), await decision.evaluate((n) => n.getBoundingClientRect().top - n.closest(".reading").getBoundingClientRect().top)]);
  check("a pending request is in full view, clear of the composer", pending.every(([space, top]) => space >= 8 && top >= 0), pending.join(" "));

  // Wide content, for the side margins: none of it may sit in a capped column.
  const prose = "A long line of prose that has to wrap. ".repeat(30);
  seed("append", h, [
    say("wide", prose), say("asked", prose, "user"),
    call("w1", "Edit", { file_path: "wide.js", old_string: "one", new_string: "two" }), result("w1", "ok"),
  ]);
  const edit = view.locator(".tool").filter({ hasText: "wide.js" });
  await edit.locator("summary").click();
  await edit.locator(".diff").waitFor();
  // The margins are a third of what a centred 732px column would leave, at least 16px.
  for (const [width, side] of [[640, 16], [1280, 58], [1920, 165]]) {
    await page.setViewportSize({ width, height: 720 });
    await until(async () => (await gap()) < 2);
    const sides = await view.evaluate((pane) => {
      // Left and right distance to an ancestor's edges, without its scrollbar.
      const inset = (n, outer) => {
        const [a, b] = [n, outer].map((m) => m.getBoundingClientRect());
        return [a.left - b.left, b.left + outer.clientWidth - a.right].map(Math.round);
      };
      const [scroller, box, turns] = [".reading", ".composer", ".turns"].map((s) => pane.querySelector(s));
      const last = (s) => [...turns.querySelectorAll(s)].at(-1);
      return {
        pane: [scroller, box].map((n) => [n.getBoundingClientRect().left - pane.getBoundingClientRect().left, pane.getBoundingClientRect().right - n.getBoundingClientRect().right]).flat(),
        turns: inset(turns, scroller),
        composer: inset(box.querySelector(".composer-row"), box),
        prose: inset(last(".message.assistant p:not(.who)"), turns),
        tool: inset(last(".tool"), turns),
        diff: inset(last(".change"), turns)[1],
        request: inset(pane.querySelector(".decision"), scroller),
        user: inset(last(".message.user"), turns)[1],
        share: last(".message.user").getBoundingClientRect().width / turns.getBoundingClientRect().width,
        sideways: [document.scrollingElement, scroller, box].some((n) => n.scrollWidth > n.clientWidth),
      };
    });
    const all = (list, n) => list.every((m) => Math.abs(m - n) <= 1);
    check(`at ${width}px, the transcript and the composer are ${side}px from the sides`, all(sides.pane, 0) && all([...sides.turns, ...sides.composer], side) && !sides.sideways, JSON.stringify(sides));
    check("and what they hold fills the width, but for the user's bubble", all([...sides.prose, ...sides.tool, sides.diff, sides.user], 0) && all(sides.request, side) && within(sides.share, 0.8, 0.825), JSON.stringify(sides));
    await shot(`sides-${width}`);
  }

  seed("end", h);
  await shows("Transcript is read-only");
  const over = await atWidths("ended", async () => (await bottom(reading)) - (await bottom(statusLine)));
  check("an ended run keeps some space below its last line", over.every((n) => within(n, 16, 24)), over.join());
  await page.unroute("**/interaction");

  step("Earlier messages load while scrolling up");
  const numbers = () => view.locator(".turns > .message").evaluateAll((n) => n.map((m) => /Numbered (\d+)$/.exec(m.textContent)?.[1]).filter(Boolean).map(Number));
  const inOrder = (list, from, to) => list.length === to - from + 1 && list.every((n, i) => n === from + i);
  const numbered = (from, to) => Array.from({ length: to - from + 1 }, (_, i) => say(`n${from + i}`, `Numbered ${from + i}`));
  // The first message in view, and where it is.
  const firstSeen = () => reading.evaluate((n) => {
    const { top } = n.getBoundingClientRect();
    const seen = [...n.querySelectorAll(".turns > .message")].find((m) => m.getBoundingClientRect().bottom > top);
    return { text: seen.textContent, y: seen.getBoundingClientRect().top };
  });
  const whereIs = (text) => view.locator(".turns > .message").evaluateAll((n, text) => n.find((m) => m.textContent === text).getBoundingClientRect().top, text);
  const stays = async (seen) => { const y = await whereIs(seen.text); return [Math.abs(y - seen.y) < 2, `${seen.text}: ${seen.y} to ${y}`]; };
  const eighth = (await api("/api/cards", { project, prompt: "Eighth card" })).id;
  const k = seed("start", eighth);
  started.push(k);
  // Pages start at events 452, 252 and 52; the call is the first of the latest.
  seed("append", k, [...numbered(1, 451), call("k", "Bash", { command: "kept" }), ...numbered(452, 650)]);
  const pages = await holdPages(k);
  await rail.filter({ hasText: "Eighth card" }).click();
  await shows("Numbered 650");
  await until(async () => (await gap()) < 2);
  await page.waitForTimeout(500);
  check("none load for a reader at the end", pages.count === 0, String(pages.count));
  const kept = rows.first();
  await kept.locator("summary").evaluate((n) => { n.click(); n.focus({ preventScroll: true }); });
  // Three quarters of a viewport away from the top.
  await reading.evaluate((n) => { n.scrollTop = n.clientHeight * 0.75; });
  await pages.asked(1);
  check("a page is asked for before the top is reached", !(await atTop()));
  for (const top of [200, 400, 100, 0, 150, 60]) {
    await reading.evaluate((n, top) => { n.scrollTop = top; }, top);
    await page.waitForTimeout(40);
  }
  seed("append", k, numbered(651, 655));
  check("live output arrives meanwhile", await shows("Numbered 655"));
  let seen = await firstSeen();
  await pages.release();
  await until(async () => (await numbers())[0] === 252);
  check("the first message in view stays in place", ...await stays(seen));
  check("the open call stays open, with the focus", await kept.evaluate((n) => n.open && n.contains(document.activeElement)));
  check("nothing is dropped or repeated", inOrder(await numbers(), 252, 655));
  await page.waitForTimeout(500);
  check("one page came, by one request", pages.count === 1 && pages.most === 1, `${pages.count} requests, ${pages.most} at once`);
  check("and the reader does not follow the end", (await gap()) > 1000);

  pages.failing = true;
  await reading.evaluate((n) => { n.scrollTop = 0; });
  check("a failed load says so", await until(async () => (await pager.textContent()) === "Couldn’t load earlier messages. Retrying…" && await pager.isVisible()));
  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "earlier-failed.png") });
  for (const top of [80, 0, 40, 0]) {
    await reading.evaluate((n, top) => { n.scrollTop = top; }, top);
    await page.waitForTimeout(100);
  }
  await page.waitForTimeout(1500);
  check("it is not tried again at once, however much the reader scrolls", pages.count === 2, String(pages.count));
  check("what was shown stays", inOrder(await numbers(), 252, 655));
  pages.failing = false;
  seen = await firstSeen();
  await pages.asked(3);
  check("after a pause it is, without any action", await until(async () => (await pager.textContent()) === "Loading earlier messages…"));
  await pages.release();
  check("and the page arrives", await until(async () => inOrder(await numbers(), 52, 655)));
  check("with the reader's place kept", ...await stays(seen));
  check("and the line gone", await pager.isHidden());
  await pages.stop();
  await page.waitForTimeout(500);

  const requested = [];
  page.on("request", (r) => { if (/[?&]before=/.test(r.url())) requested.push(r.url()); });
  await reading.focus();
  check("the keyboard goes on to the first message", await until(async () => { await page.keyboard.press("PageUp"); return (await numbers())[0] === 1 && await atTop(); }, 20000));
  check("with all of them there once", inOrder(await numbers(), 1, 655));
  check("the start is dated and no line is left", await view.locator(".opening").isVisible() && await pager.isHidden());
  await page.keyboard.press("End");
  await until(async () => (await gap()) < 2);
  await page.keyboard.press("Home");
  await until(() => atTop());
  await page.waitForTimeout(500);
  check("and nothing more is asked for", requested.length === 1, requested.join(" "));
  seed("end", k);
  await shows("Transcript is read-only");
  await page.reload();
  await shows("Numbered 655");
  await reading.focus();
  check("an ended run pages back the same way", await until(async () => { await page.keyboard.press("Home"); return (await numbers())[0] === 1; }) && inOrder(await numbers(), 1, 655) && (await view.getByRole("button", { name: /earlier/i }).count()) === 0);

  step("A latest page too short to scroll");
  const ninth = (await api("/api/cards", { project, prompt: "Ninth card" })).id;
  const q = seed("start", ninth);
  started.push(q);
  seed("append", q, [say("top", "Before the calls"), ...Array.from({ length: 500 }, (_, i) => call(`q${i}`, "Bash", { command: `call ${i}` }))]);
  await rail.filter({ hasText: "Ninth card" }).click();
  check("earlier pages load by themselves", await shows("Before the calls") && await until(async () => (await rows.count()) === 500) && (await group.count()) === 1);
  check("to the start", await view.locator(".opening").isVisible() && await pager.isHidden());
  seed("append", q, numbered(1, 40));
  check("and the reader still follows the end", await shows("Numbered 40") && await until(async () => (await gap()) < 2));

  step("An open group that an earlier page adds calls to");
  const tenth = (await api("/api/cards", { project, prompt: "Tenth card" })).id;
  const z = seed("start", tenth);
  started.push(z);
  seed("append", z, [...numbered(1, 300), ...Array.from({ length: 150 }, (_, i) => call(`z${i}`, "Bash", { command: `call ${i}` })), ...numbered(301, 400)]);
  const joined = await holdPages(z);
  await rail.filter({ hasText: "Tenth card" }).click();
  await shows("Numbered 400");
  await group.locator(":scope > summary").evaluate((n) => n.click());
  await reading.evaluate((n) => { n.scrollTop = 0; });
  await joined.asked(1);
  const firstCall = rows.filter({ hasText: /call 50(?!\d)/ });
  const callAt = (await firstCall.boundingBox()).y;
  await joined.release();
  await until(async () => (await rows.count()) === 150);
  const callNow = (await firstCall.boundingBox()).y;
  check("keeps the calls in view in place", Math.abs(callNow - callAt) < 2, `${callAt} to ${callNow}`);
  await page.waitForTimeout(500);
  check("and loads no further page", joined.count === 1, String(joined.count));
  await joined.stop();

  step("Lunar's runs cannot be read");
  seed("append", e, [["status", { state: "working" }]]);
  await page.getByRole("link", { name: "Overview" }).click();
  await rail.filter({ hasText: "Fifth card" }).click();
  const railState = rail.filter({ hasText: "Fifth card" }).locator(".agent-state");
  const states = async () => [await header.textContent(), await railState.textContent(), await boardState(fifth).textContent()].join();
  const all = (word) => until(async () => (await states()) === [word, word, word].join());
  check("all three start alike", await all("Working"));
  await page.route("**/api/runs", (route) => route.abort());
  check("all three say Disconnected", await all("Disconnected"), await states());
  check("no elapsed work meanwhile", (await view.locator(".working").textContent()) === "" && (await view.locator(".took").textContent()) === "");
  await page.unroute("**/api/runs");
  check("all three recover", await all("Working"), await states());

  if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "conversation.png") });

  step("Remote file links in a synchronized conversation");
  {
    const card = (await api("/api/cards", { project, prompt: "Remote files" })).id;
    const run = seed("start", card);
    const target = "./main.go:72:4";
    const path = "/srv/project/main.go";
    const text = "package main\n" + "// fixture\n".repeat(70) +
      'var html = "<img src=x onerror=window.filePwned=1>"\n// ' + "long".repeat(700) + "\n";
    seed("append", run, [
      say("files", "See [source](" + target + "), [slow](./slow.go) and [unavailable](./unavailable.go), [recording](/tmp/recording.wav) and [large text](./large.txt)."),
      ["plan", { id: "plan", text: "See [plan source](./main.go#L72C4).", status: "proposed" }],
      ...numbered(1, 50),
    ]);
    seed("end", run);
    const remote = await context.newPage();
    remote.on("pageerror", (error) => errors.push(String(error)));
    await remote.addInitScript(() => {
      window.copies = [];
      Object.defineProperty(navigator, "clipboard", { value: {
        async writeText(value) {
          if (window.failCopy) throw new Error("fixture clipboard refused");
          window.copies.push(value);
        },
      } });
    });
    await remote.route("**/api/ssh/machines", (route) => route.fulfill({ json: { machines: [
      { id: "machine-1", label: "Fixture Linux", connected: true, state: "reachable" },
    ] } }));
    await remote.route("**/api/cards/" + card + "/runs/" + run, async (route) => {
      const data = await (await route.fetch()).json();
      await route.fulfill({ json: { ...data, run: { ...data.run, remote: { machine: "machine-1", cwd: "/srv/project" } } } });
    });
    const localOpens = [];
    let openReply = { status: 204 };
    let pendingOpen;
    let release;
    let refusal;
    let downloadReply;
    let pendingDownload;
    const downloads = [];
    const reads = [];
    await remote.route("**/api/files/open", async (route) => {
      const request = route.request();
      localOpens.push({ body: request.postDataJSON(), session: request.headers()["x-lunar-session"] });
      if (!openReply) await new Promise((done) => { pendingOpen = done; });
      return route.fulfill(openReply);
    });
    await remote.route("**/api/files/read", async (route) => {
      const request = route.request();
      const body = request.postDataJSON();
      reads.push({ body, session: request.headers()["x-lunar-session"] });
      if (body.target === "./slow.go") {
        await new Promise((done) => { release = done; });
        return route.fulfill({ json: { path: "/srv/project/slow.go", text: "Late contents" } }).catch(() => {});
      }
      if (body.target === "./unavailable.go") return route.fulfill(refusal);
      if (body.target === "/tmp/recording.wav") return route.fulfill({ status: 403, json: { error: "file_not_allowed" } });
      if (body.target === "./large.txt") return route.fulfill({ status: 413, json: { error: "file_too_large" } });
      return route.fulfill({ json: { path, text } });
    });
    const recording = "/tmp/recording.wav";
    await remote.route("**/api/files/inspect", (route) => {
      const { target } = route.request().postDataJSON();
      if (target === "./unavailable.go") {
        if (refusal.json.error === "file_not_text" || refusal.json.error === "file_too_large") {
          return route.fulfill({ status: 501, json: { error: "file_download_unsupported" } });
        }
        return route.fulfill(refusal);
      }
      if (target === "./slow.go" || target === "./main.go#L72C4") return route.fulfill({ status: 501, json: { error: "file_download_unsupported" } });
      return route.fulfill({ headers: { ETag: '"fixture"' }, json: {
        path: target === recording ? recording : target === "./large.txt" ? "/srv/project/large.txt" : path,
        size: target === "./large.txt" ? 262144 : 2048, outside: target === recording,
      } });
    });
    await remote.route("**/api/files/download", async (route) => {
      downloads.push({ body: route.request().postDataJSON(), headers: route.request().headers() });
      if (!downloadReply) await new Promise((done) => { pendingDownload = done; });
      if (!downloadReply) return route.abort().catch(() => {});
      return route.fulfill({ contentType: "application/x-ndjson", body: downloadReply });
    });
    await remote.goto(server.url + "/#conversation=" + card + "&run=" + run);
    await remote.locator(".remote-machine").getByText("Fixture Linux").waitFor();
    const reader = remote.getByRole("dialog", { name: "Remote file" });
    const source = reader.getByRole("region", { name: "File contents" });
    const remoteReading = remote.locator(".reading");
    const fileLink = (name) => remote.getByRole("button", { name, exact: true });
    const startRead = async (name) => {
      await fileLink(name).scrollIntoViewIfNeeded();
      await fileLink(name).focus();
      const top = await remoteReading.evaluate((node) => node.scrollTop);
      await remote.keyboard.press("Enter");
      return top;
    };
    const top = await startRead("source");
    await reader.getByText(path, { exact: true }).waitFor();
    await source.waitFor();
    check("a remote link uses the guarded reader with the original target and run", reads[0].session &&
      JSON.stringify(reads[0].body) === JSON.stringify({ target, run }) && localOpens.length === 0);
    check("the modal identifies the machine and full path", await reader.getByText("Fixture Linux", { exact: true }).isVisible());
    check("the source stays inert and has lexical highlighting", await source.locator("code").textContent() === text &&
      await source.locator(".source-keyword").count() > 0 && await source.locator("img").count() === 0 &&
      await remote.evaluate(() => !window.filePwned));
    check("the referenced line is numbered, highlighted and in view", await source.locator("pre[data-line='72']").count() === 1 &&
      (await source.locator(".remote-file-lines").textContent()).split("\n")[71] === "72" &&
      await source.evaluate((node) => {
        const height = parseFloat(getComputedStyle(node.querySelector("code")).lineHeight);
        return node.scrollTop > 0 && height * 71 >= node.scrollTop && height * 72 <= node.scrollTop + node.clientHeight;
      }));
    await fileLink("Copy contents").click();
    await fileLink("Copy path").click();
    check("copy buttons use the full original contents and path", await remote.evaluate(([text, path]) =>
      window.copies.length === 2 && window.copies[0] === text && window.copies[1] === path, [text, path]));
    await remote.evaluate(() => { window.failCopy = true; });
    await fileLink("Copy path").click();
    check("a clipboard refusal is reported in the modal", await reader.getByText("Couldn’t copy the file path.").isVisible());
    await remote.keyboard.press("Escape");
    check("Escape restores focus and the transcript scroll position", await until(() => focused(fileLink("source"))) &&
      Math.abs(await remoteReading.evaluate((node) => node.scrollTop) - top) < 2);

    await remote.setViewportSize({ width: 400, height: 540 });
    await startRead("plan source");
    await source.waitFor();
    check("a plan link uses the same viewer and parses hash anchors", reads.at(-1).body.target === "./main.go#L72C4" &&
      await source.locator("pre[data-line='72']").count() === 1);
    await reader.getByText("Update this machine’s relay to download files.").waitFor();
    check("an older relay can preview text while download is disabled", await fileLink("Download").isDisabled());
    const bounds = await reader.boundingBox();
    check("a long line scrolls inside the narrow dialog", bounds.x >= 0 && bounds.x + bounds.width <= 400 &&
      await reader.evaluate((node) => node.scrollWidth <= node.clientWidth) &&
      await source.evaluate((node) => node.scrollWidth > node.clientWidth));
    await fileLink("Close").click();

    for (const [error, status, message] of [
      ["remote_unreachable", 503, "The target is offline."],
      ["file_not_found", 404, "That file doesn’t exist"],
      ["file_not_allowed", 403, "This path is unsafe"],
      ["file_too_large", 413, "That file is too large"],
      ["file_not_text", 422, "That file isn’t UTF-8 text."],
    ]) {
      refusal = { status, json: { error } };
      await startRead("unavailable");
      const shown = await reader.getByText(message, { exact: false }).waitFor({ timeout: 3000 }).then(() => true, () => false);
      check(error + " has a specific message and disables copy", shown &&
        await fileLink("Copy contents").isDisabled() && await fileLink("Copy path").isDisabled());
      await remote.keyboard.press("Escape");
      await reader.waitFor({ state: "detached" });
    }

    await startRead("recording");
    await reader.getByText(recording, { exact: true }).waitFor();
    await reader.getByText("No preview", { exact: true }).waitFor();
    check("the outside file's size and warning appear before any download", await reader.getByText("2 KiB").isVisible() &&
      await reader.getByText("Outside this machine's registered folders").isVisible() &&
      await fileLink("Download").isEnabled() && downloads.length === 0);
    const savedPath = "/Users/fixture/Downloads/recording 2.wav";
    const recordingReply = '{"received":0,"size":2048}\n{"received":2048,"size":2048}\n' +
      JSON.stringify({ path: savedPath }) + "\n";
    downloadReply = recordingReply;
    const downloadButton = await fileLink("Download").elementHandle();
    await fileLink("Download").focus();
    await remote.keyboard.press("Enter");
    const savedMessage = reader.getByText("Saved to " + savedPath, { exact: true });
    await savedMessage.waitFor();
    check("download uses the app session, inspected version, original link and run",
      downloads[0].headers["x-lunar-session"] && downloads[0].headers["if-match"] === '"fixture"' &&
      JSON.stringify(downloads[0].body) === JSON.stringify({ target: recording, run }));
    const openButton = fileLink("Open");
    check("Open replaces Download on the same focused button", await focused(openButton) &&
      await openButton.evaluate((node, original) => node === original, downloadButton));
    // Exercise the second click even when the download has already finished.
    await openButton.dispatchEvent("click", { detail: 2 });
    check("saving leaves the copy unopened even if the second click arrives after saving", localOpens.length === 0 && downloads.length === 1);

    openReply = null;
    await openButton.click();
    if (!await until(() => pendingOpen)) throw new Error("the open request did not arrive");
    check("Open is disabled while opening the exact saved copy", await openButton.isDisabled() &&
      localOpens.length === 1 && localOpens[0].session &&
      JSON.stringify(localOpens[0].body) === JSON.stringify({ target: savedPath, saved: true }) &&
      downloads.length === 1);
    openReply = { status: 204 };
    pendingOpen();
    check("Open is available again and the saved path stays visible",
      await until(() => openButton.isEnabled()) && await savedMessage.isVisible());

    openReply = { status: 500, json: { error: "internal" } };
    await openButton.click();
    await reader.getByText("Couldn’t open that file. Try again.").waitFor();
    check("an open failure leaves Open available", await openButton.isEnabled() &&
      localOpens.length === 2 && downloads.length === 1);

    openReply = { status: 404, json: { error: "file_not_found" } };
    await openButton.click();
    await reader.getByText("The saved copy is no longer in Downloads. You can download it again.").waitFor();
    check("a missing copy makes Download available again", await fileLink("Download").isEnabled() &&
      localOpens.length === 3 && downloads.length === 1);
    await fileLink("Download").dblclick();
    await savedMessage.waitFor();
    check("double-clicking Download saves the missing copy again without opening it",
      await openButton.isEnabled() && downloads.length === 2 && localOpens.length === 3);
    await fileLink("Close").click();
    await reader.waitFor({ state: "detached" });

    await startRead("recording");
    await reader.getByText("No preview", { exact: true }).waitFor();
    check("reopening the same remote file starts with Download", await until(() => fileLink("Download").isEnabled()) &&
      await openButton.count() === 0 && downloads.length === 2);
    await fileLink("Close").click();

    await startRead("large text");
    await reader.getByText("No preview", { exact: true }).waitFor();
    check("a text file too large to preview can be downloaded", await fileLink("Download").isEnabled());
    downloadReply = '{"received":0,"size":262144}\n{"error":"downloads_full"}\n';
    await fileLink("Download").click();
    await reader.getByText("There isn’t enough space in Downloads.").waitFor();
    downloadReply = null;
    await fileLink("Download").click();
    if (!await until(() => pendingDownload)) throw new Error("the download request did not arrive");
    check("a pending download shows progress and disables Download",
      await reader.getByRole("progressbar", { name: "Download progress" }).isVisible() &&
      await fileLink("Download").isDisabled());
    const failedDownload = remote.waitForEvent("requestfailed", {
      predicate: (request) => request.url().endsWith("/api/files/download"),
    });
    await remote.keyboard.press("Escape");
    check("closing the dialog aborts the download", (await failedDownload).failure()?.errorText.includes("ABORTED"));
    pendingDownload();
    await reader.waitFor({ state: "detached" });

    for (const retire of [false, true]) {
      release = null;
      await startRead("slow");
      if (!await until(() => release !== null)) throw new Error("the slow file request did not arrive");
      const failed = remote.waitForEvent("requestfailed", { predicate: (request) => request.url().endsWith("/api/files/read") });
      if (retire) await remote.evaluate(async () => (await import("/adapter.js")).retirePage());
      else await remote.keyboard.press("Escape");
      const aborted = (await failed).failure()?.errorText.includes("ABORTED");
      release();
      await reader.waitFor({ state: "detached" });
      check(retire ? "profile retirement aborts the file read" : "closing aborts the read and discards its late reply",
        aborted && await remote.getByText("Late contents", { exact: true }).count() === 0);
    }
    await remote.close();
  }

  step("A live agent of a removed project");
  await fetch(`${server.url}/api/projects/${project}`, { method: "DELETE" });
  await page.goto(server.url);
  await rail.filter({ hasText: "Fifth card" }).waitFor();
  check("its card is off the board", (await page.locator(`.card-open[data-id="${fifth}"]`).count()) === 0);
  await rail.filter({ hasText: "Fifth card" }).click();
  check("its conversation opens", await until(async () => (await view.locator("h1").textContent()) === "Fifth card"));
  await view.getByRole("button", { name: fifth, exact: true }).click();
  check("and its card details", await page.locator("dialog.card-detail").getByRole("heading", { name: "Fifth card" }).waitFor({ timeout: 3000 }).then(() => true, () => false));
  await dialog.getByRole("button", { name: "Jump to conversation" }).click();
  await dialog.waitFor({ state: "detached" });
  check("which jump back to it", await view.isVisible() && await until(() => focused(view.getByRole("button", { name: fifth, exact: true }))));
  check("no page errors", errors.length === 0, errors.join("; "));
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["Lunar stops", () => server?.stop()],
    ["its runs end", () => { for (const id of started) try { seed("end", id); } catch (error) { console.log(String(error)); } }],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  for (const dir of [work, outside]) rmSync(dir, { recursive: true, force: true });
}
finish();

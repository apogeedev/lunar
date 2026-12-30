// Recover exact local transcripts through bin/lunar-fixture after losing its
// private tmux server. The run list and all recovery responses come from Lunar.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { existsSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { binary, findChrome, reporter, settle, startLunar, stopTmux, until } from "./harness.mjs";

const root = fileURLToPath(new URL("../..", import.meta.url));
const work = realpathSync(mkdtempSync("/tmp/lunar-recovery-"));
const data = join(work, "data");
const home = join(work, "home");
const tools = join(work, "bin");
const env = { PATH: `${tools}:/usr/bin:/bin`, HOME: home };
const seedBin = join(work, "seed");
const fixture = join(dirname(binary), "lunar-fixture");
const { check, finish } = reporter();
const notice = "This conversation couldn’t be resumed natively, so Lunar resumed it from the transcript.";
const seed = (command, id, events) => execFileSync(seedBin, [data, command, id], {
  env,
  input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL",
}).trim();
const wait = async (label, observed) => assert.ok(await until(observed, 12000), label);
const ids = (runs) => runs.map(({ id }) => id).sort();
const exact = ({ card, id }) => `/api/cards/${card}/runs/${id}`;
const address = ({ card, id }) => `#conversation=${card}&run=${id}`;
const sendLog = (id) => {
  const file = join(data, "fixture-runs", id + ".jsonl");
  return existsSync(file) ? readFileSync(file, "utf8").trim().split("\n").filter(Boolean).map((line) => JSON.parse(line)) : [];
};

let browser, server, token;
let releaseRace;
try {
  mkdirSync(data);
  mkdirSync(home);
  mkdirSync(tools);
  // Supply tmux without exposing installed provider CLIs to runtime discovery.
  const tmux = execFileSync("/bin/sh", ["-c", "command -v tmux"], { encoding: "utf8", timeout: 5000 }).trim();
  symlinkSync(tmux, join(tools, "tmux"));
  execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root, timeout: 120000, killSignal: "SIGKILL" });

  const request = (path, body) => fetch(server.url + path, {
    method: body === undefined ? "GET" : "POST",
    headers: { "X-Lunar-Session": token ?? "" },
    body: body === undefined ? undefined : JSON.stringify(body),
    signal: AbortSignal.timeout(5000),
  });
  const api = async (path, body) => {
    const response = await request(path, body);
    if (!response.ok) assert.fail(`${path}: ${response.status} ${await response.text()}`);
    return response.json();
  };
  const boot = async (addr) => {
    server = await startLunar(data, env, addr, fixture);
    token = (await api("/api/session")).token;
    assert.ok(token, "the new server issued a session token");
  };
  await boot();
  const addr = new URL(server.url).host;
  const restart = async ({ loseTmux = false } = {}) => {
    await server.stop();
    if (loseTmux) await stopTmux(data);
    await boot(addr);
  };
  const { slug: project } = await api("/api/projects", { name: "Local recovery" });
  const start = async (title) => {
    const { id: card } = await api("/api/cards", { project, prompt: title });
    const id = seed("start", card);
    const ask = `Question from ${title}`;
    const reply = `Answer from ${title}`;
    seed("append", id, [
      ["message", { id: "ask", role: "user", text: ask }],
      ["message", { id: "reply", role: "assistant", text: reply }],
      ["status", { state: "working" }],
    ]);
    return { title, card, id, ask, reply, run: (await api(exact({ card, id }))).run };
  };
  const headerEnd = await start("Ended at header");
  const footerEnd = await start("Ended at footer");
  const recover = await start("Recovered report");
  const stopped = await start("Intentional stop");
  seed("end", stopped.id);
  const downtime = [headerEnd, footerEnd, recover];

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  context.setDefaultTimeout(6000);
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [
    { id: "claude", name: "Claude Code", ...ready, models: { state: "listed", items: [
      { value: "fixture-model", displayName: "Fixture model", supportedEffortLevels: ["high"] },
    ] } },
  ] } }));
  const errors = [];
  const mutations = [];
  context.on("request", (r) => {
    const path = new URL(r.url()).pathname;
    if ((r.method() === "POST" && /\/(resume|run|end)$/.test(path)) ||
        (r.method() === "PUT" && path.endsWith("/queue"))) mutations.push(path);
  });
  const newPage = async () => {
    const tab = await context.newPage();
    tab.on("pageerror", (error) => errors.push(String(error)));
    await tab.goto(server.url);
    return tab;
  };
  let page = await newPage();
  const rail = () => page.getByRole("region", { name: "Agents" });
  const row = (source) => page.locator(`.rail-item[data-run="${source.id}"]`);
  const rows = () => page.locator(".rail-item").evaluateAll((items) => items.map((n) => n.dataset.run).sort());
  const expectRows = (sources) => wait(`exact sidebar runs: ${sources.map((s) => s.title).join(", ")}`, async () =>
    JSON.stringify(await rows()) === JSON.stringify(ids(sources)));
  const expectLists = async (live, interrupted) => {
    const lists = await api("/api/runs");
    assert.deepEqual(ids(lists.runs), ids(live), "live API run IDs");
    assert.deepEqual(ids(lists.interrupted ?? []), ids(interrupted), "interrupted API run IDs");
    for (const run of lists.interrupted ?? []) {
      assert.equal(run.state, "ended");
      assert.equal(run.endReason, "exited");
    }
  };
  const view = (tab = page) => tab.locator(".conversation");
  const prompt = (tab = page) => view(tab).locator("textarea");
  const transcript = (tab = page) => view(tab).getByRole("region", { name: "Transcript" });
  const resume = (tab = page) => view(tab).getByRole("button", { name: "Resume", exact: true });
  const history = async ({ card }) => (await api(`/api/cards/${card}/runs`)).runs;
  const archive = (source) => api(exact(source) + "/events");
  const messages = async (source) => (await archive(source)).events.filter((event) => event.kind === "message");
  const showText = async (source, tab = page) => {
    await view(tab).getByRole("heading", { name: source.title, exact: true }).waitFor();
    await transcript(tab).getByText(source.ask, { exact: true }).waitFor();
    await transcript(tab).getByText(source.reply, { exact: true }).waitFor();
  };
  const readOnly = async (source, tab = page) => {
    await showText(source, tab);
    await resume(tab).waitFor();
    assert.equal(new URL(tab.url()).hash, address(source), "the source run is pinned");
    assert.equal(await view(tab).locator("textarea:visible, input:visible, .composer .send:visible").count(), 0);
    assert.equal(await view(tab).getByRole("button", { name: "End Session", exact: true }).isVisible(), true);
    assert.equal(await view(tab).getByRole("button", { name: "End", exact: true }).isVisible(), true);
    assert.equal(await tab.getByRole("button", { name: /Dismiss|Change agent/ }).count(), 0);
  };
  const overview = async () => {
    await wait("End returns to Overview", async () => (await view().count()) === 0 && !new URL(page.url()).hash);
    await page.locator(`.card-open[data-id="${recover.card}"]`).waitFor();
  };
  const readHistory = async (source) => {
    await page.locator(`.card-open[data-id="${source.card}"]`).click();
    await page.locator(`dialog.card-detail li[data-run="${source.id}"]`)
      .getByRole("link", { name: /Read transcript/ }).click();
    await showText(source);
    assert.equal(new URL(page.url()).hash, address(source));
    assert.equal(await resume().count(), 0, "ordinary history has no interrupted Resume");
    assert.equal(await view().getByRole("button", { name: /^End( Session)?$/i }).count(), 0);
  };

  await expectRows(downtime);
  const sourceMessages = new Map(await Promise.all(downtime.map(async (source) => [source.id, await messages(source)])));
  await restart();
  await page.reload();
  await expectRows(downtime);
  await expectLists(downtime, []);
  await wait("the three live agents are counted", async () => (await rail().locator(".count").textContent()) === "3"
    && (await page.locator(".lane .tally[data-state=working]").allTextContents()).join() === "3 working");
  assert.equal((await api(exact(stopped))).run.endReason, "stopped");
  check("restart adopts all live runs once and leaves the intentional stop absent", true);

  const poll = (r) => new URL(r.url()).pathname === "/api/runs";
  await Promise.all([
    page.waitForEvent("requestfailed", { predicate: poll }),
    page.route("**/api/runs", (route) => route.abort("failed"), { times: 1 }),
  ]);
  await expectRows(downtime);
  assert.equal(await page.getByRole("button", { name: /, Interrupted$/ }).count(), 0);
  await page.waitForResponse((r) => poll(r) && r.ok());
  await expectLists(downtime, []);
  check("a failed browser poll leaves live runs alone", true);

  await restart({ loseTmux: true });
  await page.reload();
  await expectRows(downtime);
  await expectLists([], downtime);
  await rail().getByRole("heading", { name: "Agents" }).waitFor();
  assert.equal(await rail().locator(".count").textContent(), "0");
  assert.equal(await page.locator(".lane .tally, .card .state").count(), 0);
  for (const source of downtime) {
    const button = rail().getByRole("button", { name: `${source.title}, Interrupted`, exact: true });
    await button.getByText("Interrupted", { exact: true }).waitFor();
    assert.equal(await button.getAttribute("data-run"), source.id);
    const color = await button.evaluate((n) => getComputedStyle(n).backgroundColor);
    const rgb = color.match(/\d+/g)?.map(Number) ?? [];
    assert.ok(rgb.length === 3 && Math.min(...rgb) >= 200 && Math.max(...rgb) - Math.min(...rgb) <= 15,
      `interrupted row has a light muted background, got ${color}`);
  }
  await page.reload();
  await expectRows(downtime);
  check("real tmux loss during downtime leaves selectable grey rows and zero live activity", true);

  const online = await start("Lost while open");
  const onlineMessages = await messages(online);
  await row(online).click();
  await showText(online);
  await prompt().waitFor();
  await view().evaluate((n) => { n.dataset.openBeforeLoss = "yes"; });
  await stopTmux(data);
  await readOnly(online);
  assert.equal(await view().getAttribute("data-open-before-loss"), "yes", "the open view transitions in place");
  await expectRows([...downtime, online]);
  await expectLists([], [...downtime, online]);
  assert.deepEqual(await messages(online), onlineMessages);
  check("real tmux loss while viewing keeps the same view and pins its transcript", true);

  const keyboardRow = rail().getByRole("button", { name: `${headerEnd.title}, Interrupted`, exact: true });
  await keyboardRow.press("Enter");
  await readOnly(headerEnd);
  await page.reload();
  await readOnly(headerEnd);
  assert.deepEqual(mutations, [], "reading and reloading did not request a launch, send, or End");
  assert.deepEqual((await history(headerEnd)).map(({ id }) => id), [headerEnd.id]);
  assert.deepEqual(await messages(headerEnd), sourceMessages.get(headerEnd.id));
  assert.equal(existsSync(join(data, "fixture-runs")), false);
  check("keyboard selection and reload show only the exact read-only source without launching or sending", true);

  await view().getByRole("button", { name: "End Session", exact: true }).click();
  await overview();
  await expectRows([footerEnd, recover, online]);
  await row(footerEnd).click();
  await readOnly(footerEnd);
  await view().getByRole("button", { name: "End", exact: true }).click();
  await overview();
  await expectRows([recover, online]);
  await restart();
  await page.reload();
  await expectRows([recover, online]);
  await expectLists([], [recover, online]);
  for (const source of [headerEnd, footerEnd]) {
    await readHistory(source);
    assert.deepEqual(await messages(source), sourceMessages.get(source.id));
    await page.getByRole("link", { name: "Overview" }).click();
    await overview();
  }
  check("each End returns to Overview, removes only its own row across restart and preserves history", true);

  await row(recover).click();
  await readOnly(recover);
  const before = await archive(recover);
  assert.deepEqual(await messages(recover), sourceMessages.get(recover.id));
  const scenario = join(data, `fixture.${recover.run.runtime}`);
  writeFileSync(scenario, "fail");
  const recoveryPost = (r) => new URL(r.url()).pathname === exact(recover) + "/resume" && r.request().method() === "POST";
  const [refusal] = await Promise.all([page.waitForResponse(recoveryPost, { timeout: 20000 }), resume().click()]);
  assert.equal(refusal.status(), 502, await refusal.text());
  const failure = await refusal.json();
  assert.equal(failure.error, "launch_failed");
  assert.equal(failure.run.endReason, "spawn_failed");
  await view().getByRole("status").filter({ hasText: "The agent couldn’t start. The earlier conversation is unchanged." }).waitFor();
  assert.equal(await resume().isEnabled(), true, "failure leaves an actionable retry");
  assert.equal((await api(`/api/cards/${recover.card}/run`)).id, failure.run.id, "Latest is the newer failed attempt");
  await page.reload();
  await readOnly(recover);
  await expectLists([], [recover, online]);
  assert.deepEqual(await archive(recover), before);
  rmSync(scenario);
  check("failed recovery leaves the exact source and retry available after reload, even with a newer failed run", true);

  const other = await newPage();
  await other.locator(`.rail-item[data-run="${recover.id}"]`).click();
  await readOnly(recover, other);
  // Both tabs issue real POSTs from the source. Hold them before the server sees
  // either so neither tab can learn about a replacement before it acts.
  let arrivals = 0;
  const gate = new Promise((resolve) => { releaseRace = resolve; });
  await context.route("**" + exact(recover) + "/resume", async (route) => {
    if (route.request().method() === "POST" && ++arrivals <= 2) {
      if (arrivals === 2) releaseRace();
      await gate;
    }
    await route.continue();
  });
  const attempts = await Promise.all([page, other].map(async (tab) => {
    const [response] = await Promise.all([tab.waitForResponse(recoveryPost, { timeout: 20000 }), resume(tab).click()]);
    return { tab, response };
  }));
  const successes = attempts.filter(({ response }) => response.ok());
  assert.equal(successes.length, 1, `recovery statuses: ${attempts.map(({ response }) => response.status()).join(", ")}`);
  const rejected = attempts.find(({ response }) => !response.ok());
  assert.equal(rejected.response.status(), 409, await rejected.response.text());
  const conflict = await rejected.response.json();
  assert.ok(["card_busy", "not_interrupted"].includes(conflict.error), JSON.stringify(conflict));
  const { tab: winner, response } = successes[0];
  const child = await response.json();
  assert.equal(response.request().postDataJSON().mode, "recovery");
  assert.equal(child.lineage.parentId, recover.id);
  assert.equal(child.lineage.automaticFallback, true);
  for (const setting of ["runtime", "model", "effort", "cwd"]) assert.equal(child[setting], recover.run[setting], setting);

  await showText(recover, winner);
  await prompt(winner).waitFor();
  await wait("replacement has a focused empty composer", async () => (await prompt(winner).inputValue()) === ""
    && await prompt(winner).isEnabled() && await prompt(winner).evaluate((n) => n === document.activeElement));
  assert.equal(await winner.locator("dialog[open]").count(), 0);
  assert.deepEqual((await history(recover)).map(({ id }) => id).sort(), ids([recover, failure.run, child]));
  await wait("replacement becomes ready and retires the source", async () => {
    const lists = await api("/api/runs");
    return lists.runs.some(({ id, state }) => id === child.id && state === "ready")
      && !lists.interrupted?.some(({ id }) => id === recover.id);
  });
  await expectLists([child], [online]);
  page = winner;
  await expectRows([child, online]);

  const stale = rejected.tab;
  await stale.goto(server.url + "/" + address(recover));
  await showText(recover, stale);
  await stale.locator(`.rail-item[data-run="${child.id}"]`).waitFor();
  await wait("stale transcript loses its recovery controls", async () => (await resume(stale).count()) === 0
    && (await view(stale).getByRole("button", { name: /^End( Session)?$/i }).count()) === 0);
  await api(`/api/runs/${recover.id}/end`, {});
  await expectLists([child], [online]);
  assert.deepEqual(await archive(recover), before);
  assert.deepEqual(sendLog(child.id), []);
  check("competing one-click recoveries produce one ready replacement with the saved settings and no automatic turn", true);

  const showNotice = async () => {
    const line = transcript().getByText(notice, { exact: true });
    await line.waitFor();
    assert.equal(await line.count(), 1);
    assert.deepEqual(await line.evaluate((n) => [n.previousElementSibling.textContent, n.parentElement.className]),
      ["Continued with Claude Code · from Claude Code", "reading"]);
    assert.equal(await transcript().locator(".inherited").getByText(recover.reply, { exact: true }).count(), 1);
  };
  await showNotice();
  await page.reload();
  await prompt().waitFor();
  await showNotice();
  assert.deepEqual(sendLog(child.id), []);

  const first = "First explicit turn after recovering the report";
  await prompt().fill(first);
  await view().getByRole("button", { name: "Send", exact: true }).click();
  await wait("the fixture received the explicit turn", () => sendLog(child.id).length > 0);
  await transcript().locator(".turns").getByText(first, { exact: true }).waitFor();
  await view().getByRole("button", { name: "End session", exact: true }).click();
  await overview();
  await expectRows([online]);
  await expectLists([], [online]);
  assert.deepEqual(sendLog(child.id), [first]);
  assert.deepEqual((await messages({ card: recover.card, id: child.id })).map(({ payload }) => payload.text), [first]);
  await readHistory({ ...recover, id: child.id });
  await showNotice();
  await transcript().getByText(first, { exact: true }).waitFor();
  assert.deepEqual(await archive(recover), before);
  assert.deepEqual(errors, []);
  check("the notice occurs once at the inherited boundary on reload and in history, with one delivered turn", true);
} finally {
  releaseRace?.();
  await settle(check, [
    ["close browser", () => browser?.close()],
    ["stop Lunar", () => server?.stop()],
    ["stop private tmux", () => stopTmux(data), null],
    ["remove disposable workspace", () => rmSync(work, { recursive: true, force: true })],
  ]);
}
finish();

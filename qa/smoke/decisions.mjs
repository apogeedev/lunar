// Question, permission, selection and plan controls on the real conversation
// route: bin/lunar, real tmux, a real browser. OpenCode runs are launched through
// Lunar against a fake server, and Claude Code and Codex runs against fake TUIs
// that their native adapters read and press keys on. Edge cases of the controls
// alone are seeded events.
import assert from "node:assert/strict";
import { execFileSync } from "node:child_process";
import { chmodSync, mkdirSync, mkdtempSync, readFileSync, realpathSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, quickMode, reporter, startLunar, until, settle, stopTmux, tmuxSocket } from "./harness.mjs";

const here = dirname(fileURLToPath(import.meta.url));
const root = resolve(here, "../..");
const quick = quickMode();
const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);

const data = realpathSync(mkdtempSync(join(tmpdir(), "lunar-decisions-")));
const seedBin = join(data, "seed");
execFileSync("go", ["build", "-o", seedBin, "./qa/smoke/seed"], { cwd: root });
const seed = (command, id, events, ...more) => execFileSync(seedBin, [data, command, id, ...more], { input: events && JSON.stringify(events), encoding: "utf8", timeout: 30000, killSignal: "SIGKILL" }).trim(); // bounded, as teardown calls it too
const bin = join(data, "bin");
mkdirSync(bin);
writeFileSync(join(bin, "opencode"), `#!/bin/sh\nexec '${process.execPath}' '${join(here, "fake-opencode.mjs")}' "$@"\n`);
chmodSync(join(bin, "opencode"), 0o755);
const tui = join(data, "tui");
mkdirSync(tui);
for (const name of ["claude", "codex"]) {
  writeFileSync(join(bin, name), `#!/bin/sh\nexec '${process.execPath}' '${join(here, "fake-tui.mjs")}' ${name} '${tui}' "$@"\n`);
  chmodSync(join(bin, name), 0o755);
}

const env = {
  PATH: `${bin}:${process.env.PATH}`, HOME: data, CLAUDE_CONFIG_DIR: join(tui, ".claude"), CODEX_HOME: join(tui, ".codex"),
};
let server, browser;
const started = [];
journey: try {
  server = await startLunar(data, env);
  const post = async (path, body) => (await fetch(server.url + path, { method: "POST", body: JSON.stringify(body) })).json();
  const project = (await post("/api/projects", { name: "Atlas" })).slug;
  const card = async (prompt) => (await post("/api/cards", { project, prompt })).id;
  const folder = Number(seed("folder", data));
  let { token } = await (await fetch(`${server.url}/api/session`)).json();
  const api = async (path, body) => (await fetch(server.url + path, {
    method: body ? "POST" : "GET", headers: { "X-Lunar-Session": token }, body: body && JSON.stringify(body),
  })).json();

  async function launch(prompt) {
    const id = await card(prompt);
    const run = await api(`/api/cards/${id}/run`, { key: prompt, folderId: folder, runtime: "opencode", model: "", effort: "", prompt });
    started.push(run.id);
    const view = () => api(`/api/runs/${run.id}/interaction`);
    if (!(await until(async () => (await view()).kickoff.state === "delivered", 15000))) throw new Error("kickoff not delivered");
    const { port } = JSON.parse(readFileSync(join(data, "runs", "opencode", run.id, "state.json"), "utf8"));
    const fake = async (path, body) => (await fetch(`http://127.0.0.1:${port}${path}`, body && { method: "POST", body: JSON.stringify(body) })).json();
    return { id: run.id, card: id, view, ask: (pending) => fake("/_control", pending), log: () => fake("/_log") };
  }

  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 720 } });
  const ready = { install: { state: "installed" }, version: { state: "supported", floor: "0" }, auth: { state: "signed_in" }, models: { state: "not_probed" } };
  await context.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{ id: "claude", name: "Claude Code", ...ready }] } }));
  const page = await context.newPage();
  const errors = [];
  page.on("pageerror", (e) => errors.push(String(e)));
  await page.goto(server.url);

  const view = page.locator(".conversation");
  const panel = view.locator(".decision");
  const form = panel.locator(".request");
  const failure = panel.locator(".decision-failure");
  const submit = panel.locator(".submit");
  const reading = view.locator(".reading");
  const shows = (locator, ms = 8000) => locator.first().waitFor({ timeout: ms }).then(() => true, () => false);
  const gone = (locator) => until(async () => !(await locator.isVisible()), 8000);
  const focused = (locator) => locator.evaluate((n) => n === document.activeElement);
  const open = async (id) => {
    await page.evaluate((card) => { location.hash = `conversation=${card}`; }, id);
    await until(async () => (await view.locator(".card-link").textContent()) === id && (await view.locator(".fact").count()) > 0);
  };

  const option = (label, description) => ({ label, description });
  const questions = (id) => ({ question: [{ id, sessionID: "ses_1", questions: [
    { header: "Store", question: "Which store?", options: [option("Alpha", "the first"), option("Beta", "the second"), option("Gamma", "")] },
    { header: "Parts", question: "Which parts?", multiple: true, options: [option("One", ""), option("Two, too", ""), option("Three", "")] },
    { header: "Name", question: "What name?", options: [option("Short", "")] },
  ] }] });

  const noPageErrors = () => check("no page errors", errors.length === 0, errors.join("; "));

  step("Question form on a launched run");
  const one = await launch("First card");
  const two = await launch("Second card");
  await one.ask(questions("que_1"));
  await two.ask(questions("que_1"));
  await open(one.card);
  check("the form shows", await shows(form.getByText("Which store?")));
  check("with descriptions and progress", await shows(form.getByText("the second")) && (await form.locator(".progress").textContent()) === "0 of 3 answered");
  check("no failure controls without a failure", await failure.isHidden());
  check("submit waits for every answer", await submit.isDisabled());
  check("the request is not shown twice", (await view.getByText("Which store?").filter({ visible: true }).count()) === 1);

  await form.getByRole("radio", { name: "Beta" }).focus();
  await page.keyboard.press("Space");
  const store = form.locator(".question").nth(0).locator(".custom-text");
  await store.fill("   ");
  check("blank custom text leaves the choice", await form.getByRole("radio", { name: "Beta" }).isChecked());
  await form.getByRole("checkbox", { name: "One" }).check();
  const three = form.getByRole("checkbox", { name: "Three" });
  await three.check();
  await three.uncheck();
  await three.check();
  const parts = form.locator(".question").nth(1).locator(".custom-text");
  await parts.fill("Two, too and One, more");
  const name = form.locator(".question").nth(2);
  await name.getByRole("radio", { name: "Short" }).check();
  const long = "A long name — with spaces, “punctuation” & ünïcode ✓";
  await name.locator(".custom-text").fill(long);
  check("custom text replaces a single choice", !(await name.getByRole("radio", { name: "Short" }).isChecked()) && await name.getByRole("radio", { name: "Other" }).isChecked());
  check("progress follows", (await form.locator(".progress").textContent()) === "3 of 3 answered");
  await name.locator(".custom-text").focus();
  await page.waitForTimeout(1500);
  check("polling keeps edits and focus", (await name.locator(".custom-text").inputValue()) === long && await focused(name.locator(".custom-text")));
  await page.keyboard.press("Escape");
  check("Escape steps out and sends nothing", await focused(reading) && (await one.log()).length === 0);

  step("Edits survive navigation and reload");
  await open(two.card);
  check("an identical question of another run is empty", await shows(form.getByText("Which store?")) && (await form.locator(".progress").textContent()) === "0 of 3 answered");
  await open(one.card);
  await page.reload();
  check("the draft is back", await until(async () => (await name.locator(".custom-text").inputValue()) === long) && await three.isChecked());

  step("Submit");
  await submit.dblclick();
  check("the recap shows the confirmed answers", await shows(view.getByText("Answered question")) && await gone(form));
  const sent = await one.log();
  check("delivered once, in order, to this run's request", sent.length === 1 && sent[0].path === "/question/que_1/reply" &&
    JSON.stringify(sent[0].body.answers) === JSON.stringify([["Beta"], ["One", "Three", "Two, too and One, more"], [long]]), JSON.stringify(sent));
  check("the other run was told nothing", (await two.log()).length === 0);
  await page.reload();
  check("the recap survives reload", await shows(view.getByText("✓ Beta")) && await shows(view.getByText(`Answer: ${long}`)) && await shows(view.getByText("Answer: Two, too and One, more")));
  check("with no choices invented from text", (await view.getByText("✓ Two, too").count()) === 0);

  step("Permission");
  const permission = (id, command, always) => ({ permission: [{ id, sessionID: "ses_1", permission: "bash", patterns: [command], metadata: { command }, always }] });
  await one.ask(permission("per_1", "rm -rf build", ["rm *"]));
  check("tool permission shows its command", await shows(form.getByRole("heading", { name: "Tool permission" })) && await shows(form.getByText("rm -rf build")));
  check("pinned above the prompt box", (await panel.evaluate((n) => getComputedStyle(n).position)) === "sticky");
  check("with exactly the offered choices", (await form.locator("button").allTextContents()).join() === "Allow once,Always allow,Reject");
  await form.getByRole("button", { name: "Allow once" }).focus();
  await page.keyboard.press("Enter");
  check("the keyboard answers it", await shows(view.getByText("Tool permission · allowed once")) && (await one.log()).at(-1).body.reply === "once");
  await one.ask(permission("per_2", "git push", []));
  check("no broader grant unless offered", await shows(form.getByText("git push")) && (await form.locator("button").allTextContents()).join() === "Allow once,Reject");

  // --quick ends here; the teardown below still runs.
  if (quick) {
    noPageErrors();
    break journey;
  }

  step("A late click on a replaced request");
  await page.route("**/interaction", async () => {}); // the tab stops hearing of changes
  await page.waitForTimeout(1500);
  await one.ask(permission("per_3", "curl example.com", []));
  await until(async () => (await one.view()).request?.id === "per_3");
  const told = (await one.log()).length;
  await form.getByRole("button", { name: "Allow once" }).click();
  check("the conflict is explained", await shows(failure.getByText("has changed or is gone")));
  check("and authorizes nothing", (await one.log()).length === told);
  await page.unroute("**/interaction");
  await page.reload();
  check("the new request is what shows", await shows(form.getByText("curl example.com")));
  const foreign = await api(`/api/runs/${two.id}/requests/per_3`, { outcome: "once" });
  check("another run cannot approve it", foreign.error === "stale" && (await two.log()).length === 0 && (await one.log()).length === told);
  await form.getByRole("button", { name: "Reject" }).click();
  check("deny reaches it", await shows(view.getByText("Tool permission · rejected")));

  step("Results that confirm nothing");
  const asked = (id) => ({ question: [{ id, sessionID: "ses_1", tool: { callID: id }, questions: [{ question: `Store ${id}?`, options: [option("Alpha", "")] }] }] });
  const completed = (id, answers) => ({ parts: [{ id: `prt_${id}`, type: "tool", callID: id, tool: "question", state: { status: "completed", metadata: { answers } } }] });
  const last = view.locator("article.request").last();
  for (const [id, answers] of [["que_empty", []], ["que_other", [["Elsewhere", "and more"]]]]) {
    await one.ask(asked(id));
    await shows(form.getByText(`Store ${id}?`));
    await one.ask(completed(id, answers));
    check(`${id}: OpenCode's result is not called an answer`, await shows(last.getByText(`Store ${id}?`)) && await shows(last.getByText("Question · not confirmed")));
    await page.reload();
    check(`${id}: nor after reload`, await shows(last.getByText("Question · not confirmed")) && (await last.locator(".chosen").count()) === 0);
  }

  step("A result that arrives after the acknowledgment");
  const answerAlpha = async (id, multiple) => {
    await one.ask({ question: [{ id, sessionID: "ses_1", tool: { callID: id }, questions: [{ question: `Store ${id}?`, multiple, options: [option("Alpha", ""), option("Beta", "")] }] }] });
    await shows(form.getByText(`Store ${id}?`));
    await form.getByRole(multiple ? "checkbox" : "radio", { name: "Alpha" }).check();
    if (multiple) await form.locator(".custom-text").fill("Alpha");
    await submit.click();
    return await shows(last.getByText(`Store ${id}?`)) && await shows(last.getByText("Answered question"));
  };
  check("the acknowledged answer is recapped", await answerAlpha("que_late", false) && await shows(last.getByText("✓ Alpha")));
  await one.ask(completed("que_late", [["Beta"]]));
  check("a differing result withdraws it", await shows(last.getByText("Question · not confirmed")));
  await page.reload();
  check("and stays withdrawn after reload", await shows(last.getByText("differ from those sent")) && (await last.locator(".chosen").count()) === 0);
  check("custom text naming a choice is acknowledged", await answerAlpha("que_same", true));
  await one.ask(completed("que_same", [["Alpha", "Alpha"]]));
  await page.waitForTimeout(2000);
  await page.reload();
  check("and its matching result keeps both", await shows(last.getByText("Answered question")) && await shows(last.getByText("✓ Alpha")) && await shows(last.getByText("Answer: Alpha")));

  step("A question tool that fails with no answer acknowledged");
  await one.ask(asked("que_fail"));
  await shows(form.getByText("Store que_fail?"));
  await one.ask({ parts: [{ id: "prt_fail", type: "tool", callID: "que_fail", tool: "question", state: { status: "error", error: "boom" } }] });
  const failedTool = async () => await shows(last.getByText("Question · not confirmed")) && await shows(last.getByText("OpenCode reported an error for this question."));
  check("is recorded as unconfirmed", await shows(last.getByText("Store que_fail?")) && await failedTool());
  await page.reload();
  check("and still is after reload", await failedTool());

  step("A reply whose acknowledgment is lost");
  await one.ask({ ...asked("que_lost"), lose: true });
  await shows(form.getByText("Store que_lost?"));
  await form.getByRole("radio", { name: "Alpha" }).check();
  await submit.click();
  const lost = async () => await shows(last.getByText("Store que_lost?")) && await shows(last.getByText("Question · not confirmed")) && await shows(last.getByText("has not confirmed it"));
  check("is recorded as unconfirmed", await lost());
  await page.waitForTimeout(32000); // past the acknowledgment timeout
  await page.reload();
  check("and still is after reload", await lost() && (await last.locator(".chosen").count()) === 0 && await gone(form));
  const repeat = await api(`/api/runs/${one.id}/requests/que_lost`, { answers: [{ selected: ["Alpha"] }] });
  check("with nothing delivered twice", repeat.error === "stale" && (await one.log()).filter((entry) => entry.path === "/question/que_lost/reply").length === 1, JSON.stringify(repeat));
  await one.ask(completed("que_lost", [["Alpha"]]));
  check("a later result confirms it", await shows(last.getByText("Answered question")) && await shows(last.getByText("✓ Alpha")));

  step("Two tabs, and an older response still on its way");
  const store1 = (id) => ({ question: [{ id, sessionID: "ses_1", questions: [{ question: `Store ${id}?`, options: [option("Alpha", "")] }] }] });
  const deliveries = async (id) => (await one.log()).filter((entry) => entry.path === `/question/${id}/reply`).length;
  // Lunar takes the first tab's older answer at once and only its response is
  // kept back; the newer answer is kept from reaching Lunar until released.
  const held = new Map();
  await page.route("**/requests/*", async (route) => {
    const id = route.request().url().split("/").at(-1);
    if (id === "que_new") return void held.set(id, () => route.continue());
    const response = await route.fetch();
    held.set(id, () => route.fulfill({ response }));
  });
  const other = await context.newPage();
  other.on("pageerror", (e) => errors.push(String(e)));
  const otherForm = other.locator(".conversation .decision .request");
  await one.ask(store1("que_old"));
  await shows(form.getByText("Store que_old?"));
  await other.goto(`${server.url}/#conversation=${one.card}`);
  await shows(otherForm.getByText("Store que_old?"));
  await other.route("**/interaction", async () => {}); // this tab stops hearing of changes
  await other.waitForTimeout(1500);
  await form.getByRole("radio", { name: "Alpha" }).check();
  await submit.click();
  await until(() => held.has("que_old"));
  await one.ask(store1("que_new"));
  await shows(form.getByText("Store que_new?"));
  await otherForm.getByRole("radio", { name: "Alpha" }).check();
  await otherForm.locator(".submit").click();
  check("the other tab's stale answer is refused", await shows(other.getByText("has changed or is gone")) && await deliveries("que_old") === 1 && await deliveries("que_new") === 0);
  await other.unroute("**/interaction");
  await other.reload();
  await shows(otherForm.getByText("Store que_new?"));
  await other.route("**/interaction", async () => {});
  await other.waitForTimeout(1500);
  await form.getByRole("radio", { name: "Alpha" }).check();
  await submit.click();
  await until(() => held.has("que_new"));
  const oldDone = page.waitForResponse("**/requests/que_old");
  await held.get("que_old")();
  await oldDone;
  await page.waitForTimeout(300);
  check("the older response leaves the newer form locked", (await form.getAttribute("data-request")) === "que_new" && await submit.isDisabled() && await shows(form.getByText("Sending your answer")));
  await otherForm.getByRole("radio", { name: "Alpha" }).check();
  await otherForm.locator(".submit").click();
  check("the other tab answers the newer request first", await until(async () => await deliveries("que_new") === 1));
  const newDone = page.waitForResponse("**/requests/que_new");
  await held.get("que_new")();
  check("and the first tab's concurrent answer is not delivered", (await newDone).status() === 409 && await deliveries("que_new") === 1);
  await page.unroute("**/requests/*");
  await other.close();

  step("A run that ends while asked");
  await open(two.card);
  await shows(form.getByText("Which store?"));
  await api(`/api/runs/${two.id}/end`, {});
  check("controls leave", await shows(view.getByText("Transcript is read-only")) && await until(async () => (await panel.count()) === 0));
  check("the record says no decision was confirmed", await shows(view.getByText("No decision was confirmed")) && (await view.locator("button.submit, input, textarea").count()) === 0);

  // A run of a native adapter, asking what `scen` names.
  const native = async (runtime, scen) => {
    const prompt = `Ask scen:${scen}`;
    const id = await card(prompt);
    const run = await api(`/api/cards/${id}/run`, { key: scen, folderId: folder, runtime, model: "", effort: "", prompt });
    started.push(run.id);
    await open(id);
    const log = () => {
      try {
        return readFileSync(join(tui, `${scen}.log`), "utf8").trim().split("\n").map(JSON.parse);
      } catch {
        return [];
      }
    };
    return {
      id: run.id, card: id, log, view: () => api(`/api/runs/${run.id}/interaction`),
      results: () => log().filter((entry) => "result" in entry),
      keys: () => log().filter((entry) => entry.key || entry.paste).length,
    };
  };
  // Clicks `control` and returns the one POST it makes and its response.
  const decide = async (control) => {
    const response = page.waitForResponse((r) => r.request().method() === "POST" && r.url().includes("/requests/"), { timeout: 30000 });
    await control.click();
    const got = await response;
    return { path: new URL(got.url()).pathname, status: got.status(), body: got.request().postDataJSON() };
  };
  const addressed = (sentPost, run, id) => sentPost.status === 200 && sentPost.path === `/api/runs/${run.id}/requests/${id}`;
  const pending = async (run) => (await run.view()).request?.id;

  {
    const asyncBoxes = view.locator(".async-questions .decision");
    const boxFor = (title) => asyncBoxes.filter({ has: page.getByText(title, { exact: true }) });
    const recap = (text) => view.locator(".reading").getByText(text, { exact: true });
    const answerButton = (box) => box.getByRole("button", { name: /^Submit answer/ });
    const sentNotice = "Sent. Codex will read it at its next step.";
    const movedOn = "Codex moved on without this answer";
    const signal = (scenario, action) => writeFileSync(join(tui, `${scenario}.${action}`), "");
    const replyBody = (...labels) => ({ answers: labels.map((label) => ({ selected: [label], text: "" })) });
    const output = (run) => {
      const marker = run.log().findIndex(({ rollout }) => rollout);
      assert.ok(marker >= 0, "async rollout marker missing");
      return run.log().slice(marker + 1);
    };
    const inputs = (run) => output(run).flatMap(({ key, paste, raw }) =>
      key ? [key] : paste !== undefined ? [{ paste }] : raw !== undefined ? [{ raw }] : []);
    const records = (run) => readFileSync(run.log().find(({ rollout }) => rollout).rollout, "utf8")
      .trimEnd().split("\n").map(JSON.parse);
    const replies = (run) => records(run)
      .filter(({ type, payload }) => type === "response_item" && payload.role === "user")
      .flatMap(({ payload }) => payload.content.map(({ text }) => text))
      .filter((text) => text.startsWith("<send_user_message_question_reply>"))
      .map((text) => JSON.parse(text.split("\n")[1]).map(({ questionItemId, answer }) => [JSON.parse(questionItemId), answer]));
    const envelope = (call, index, answer) => [[["request_user_input_async", `async-${call}`, index], answer]];
    const asyncRun = async (scenario, title) => {
      const run = await native("codex", scenario);
      await boxFor(title).waitFor({ timeout: 20000 });
      return run;
    };
    const checkLate = async (run, id, body, expectedInputs) => {
      const response = await fetch(`${server.url}/api/runs/${run.id}/requests/${id}`, {
        method: "POST", headers: { "X-Lunar-Session": token }, body: JSON.stringify(body),
      });
      assert.deepEqual([response.status, (await response.json()).error], [409, "stale"]);
      assert.deepEqual(inputs(run), expectedInputs, "a stale submit wrote terminal input");
    };

    step("One async box for two questions while Codex keeps working");
    const batch = await asyncRun("asyncbatch", "Format?");
    const formatBox = boxFor("Format?");
    const submitBatch = answerButton(formatBox);
    await view.getByText("Still preparing the report.", { exact: true }).waitFor();
    assert.equal(await asyncBoxes.count(), 1);
    assert.deepEqual(await formatBox.locator("legend").allTextContents(), ["Format?", "Detail?"]);
    assert.equal(await formatBox.locator("input:checked").count(), 0);
    assert.ok(await submitBatch.isDisabled());
    const boardPage = await context.newPage();
    try {
      await boardPage.goto(server.url);
      const boardCard = boardPage.locator(".card").filter({ has: boardPage.locator(`.card-open[data-id="${batch.card}"]`) });
      await boardCard.getByRole("img", { name: "Open Codex question" }).waitFor();
      assert.equal(await boardCard.locator(".state").textContent(), "Working");
      await formatBox.getByRole("radio", { name: "HTML" }).check();
      assert.ok(await submitBatch.isDisabled(), "both questions must be answered");
      await formatBox.getByRole("radio", { name: "Brief" }).check();
      const { activity, questions } = await batch.view();
      assert.equal(activity, "working");
      assert.equal(questions.length, 1);
      const id = questions[0].id;
      const path = `/api/runs/${batch.id}/requests/${id}`;
      const posts = [];
      page.on("request", (request) => {
        if (request.method() === "POST" && new URL(request.url()).pathname === path) posts.push(request.postDataJSON());
      });
      // Withhold the model's acknowledgement across both reloads.
      await submitBatch.dblclick({ force: true });
      await formatBox.getByText(sentNotice).waitFor();
      const expected = ["S-Left", "Down", "Enter", "Enter"];
      assert.deepEqual(inputs(batch), expected);
      assert.deepEqual(replies(batch), []);
      await page.reload();
      await formatBox.getByText(sentNotice).waitFor();
      assert.ok(await submitBatch.isDisabled());
      assert.deepEqual(inputs(batch), expected);
      const addr = new URL(server.url).host;
      await server.stop();
      server = await startLunar(data, env, addr);
      ({ token } = await (await fetch(server.url + "/api/session")).json());
      await page.reload();
      await formatBox.getByText(sentNotice).waitFor();
      assert.ok(await submitBatch.isDisabled());
      assert.deepEqual(inputs(batch), expected);
      assert.deepEqual(posts, [replyBody("HTML", "Brief")]);
      const retried = await fetch(server.url + path, {
        method: "POST", headers: { "X-Lunar-Session": token }, body: JSON.stringify(posts[0]),
      });
      assert.equal(retried.status, 409, "the restarted server refuses a replay");
      assert.deepEqual(inputs(batch), expected);
      signal("asyncbatch", "confirm");
      await recap("Answered question").waitFor();
      assert.deepEqual(replies(batch), [envelope(1, 0, "HTML"), envelope(1, 1, "Brief")]);
      const ordinaryMessages = records(batch).flatMap(({ payload }) => payload.item?.type === "UserMessage"
        ? payload.item.content.map(({ text }) => text).filter((text) => !text.startsWith("<send_user_message_question_reply>")) : []);
      assert.equal(ordinaryMessages.length, 1, "the replies add no ordinary user message");
      assert.ok(ordinaryMessages[0].endsWith("Ask scen:asyncbatch"));
      assert.deepEqual(inputs(batch), expected);
      await boardCard.getByRole("img", { name: "Open Codex question" }).waitFor({ state: "hidden" });
      signal("asyncbatch", "finish");
    } finally {
      await boardPage.close();
    }

    step("Async multiline Other and an answer with no choices");
    const textRun = await asyncRun("asynctext", "Format?");
    const textBox = boxFor("Format?");
    const otherText = "/landscape\n\nUse a wide margin.";
    const footer = "!Draft\nSecond line.";
    await textBox.getByRole("textbox", { name: "Other answer for: Format?" }).fill(otherText);
    await textBox.getByRole("textbox", { name: "Answer for: What footer?" }).fill(footer);
    await answerButton(textBox).click();
    await recap("Answered question").waitFor();
    assert.deepEqual(inputs(textRun), ["S-Left", "Down", "Down", { paste: otherText }, "Enter", { paste: footer }, "Enter"]);
    assert.deepEqual(replies(textRun), [envelope(1, 0, otherText), envelope(1, 1, footer)]);
    signal("asynctext", "finish");

    step("Answer the second call and send a follow-up");
    const twoAsync = await asyncRun("asynctwo", "Detail?");
    await boxFor("Format?").waitFor();
    assert.equal(await asyncBoxes.count(), 2);
    const [first, second] = (await twoAsync.view()).questions;
    await boxFor("Detail?").getByRole("radio", { name: "Full" }).check();
    assert.ok(addressed(await decide(answerButton(boxFor("Detail?"))), twoAsync, second.id));
    await recap("Answered question").waitFor();
    assert.deepEqual((await twoAsync.view()).questions.map(({ id }) => id), [first.id]);
    assert.deepEqual(replies(twoAsync), [envelope(2, 0, "Full")]);
    const secondKeys = ["S-Left", "S-Left", "Down", "Enter", "S-Right"];
    assert.deepEqual(inputs(twoAsync), secondKeys);
    const followup = "Keep the title short.";
    await view.locator(".composer textarea").fill(followup);
    await view.locator(".composer .send").click();
    assert.ok(await until(async () => (await twoAsync.view()).queue?.text === followup));
    assert.deepEqual(inputs(twoAsync), secondKeys, "the follow-up stays queued while Codex is working");
    signal("asynctwo", "finish");
    await view.getByText(followup, { exact: true }).first().waitFor();
    assert.ok(await until(() => records(twoAsync).some(({ payload }) =>
      payload.item?.type === "UserMessage" && payload.item.content[0].text === followup)));
    assert.deepEqual(inputs(twoAsync), [...secondKeys, { paste: followup }, "Enter"]);
    assert.deepEqual(replies(twoAsync), [envelope(2, 0, "Full")]);

    step("Turn end withdraws a question and refuses a stale submit");
    const withdrawal = await asyncRun("asyncwithdraw", "Accent?");
    const withdrawnBox = boxFor("Accent?");
    const withdrawnId = (await withdrawal.view()).questions[0].id;
    const draftAnswer = withdrawnBox.getByRole("textbox", { name: "Other answer for: Accent?" });
    await draftAnswer.fill("Slate");
    signal("asyncwithdraw", "finish");
    await withdrawnBox.locator(".withdrawn").waitFor();
    await withdrawnBox.getByText(movedOn).waitFor();
    assert.equal(await draftAnswer.inputValue(), "Slate");
    assert.ok(await answerButton(withdrawnBox).isDisabled());
    await checkLate(withdrawal, withdrawnId, replyBody("Amber"), []);
    assert.deepEqual(replies(withdrawal), []);

    step("Terminal Skip withdraws a question without ending the turn");
    const skipped = await asyncRun("asyncskip", "Accent?");
    const pane = skipped.log().find(({ rollout }) => rollout).pane;
    const tmux = (args, input) => execFileSync("tmux", ["-S", tmuxSocket(data), ...args], { encoding: "utf8", input });
    const capture = () => tmux(["capture-pane", "-p", "-t", pane]);
    tmux(["send-keys", "-t", pane, "S-Left"]);
    assert.ok(await until(() => {
      const frame = capture();
      if (!frame.includes("› 1. Amber")) return false;
      assert.doesNotMatch(frame, /^\s*1 of 1\s*$/m);
      return true;
    }), "the single-question options frame opens");
    tmux(["load-buffer", "-b", "async-skip", "-"], "Slate");
    tmux(["paste-buffer", "-p", "-d", "-b", "async-skip", "-t", pane]);
    assert.ok(await until(() => capture().includes("› 3. Slate")), "paste selects and fills Other");
    tmux(["send-keys", "-t", pane, "C-]"]);
    await boxFor("Accent?").locator(".withdrawn").waitFor({ timeout: 20000 });
    await boxFor("Accent?").getByText(movedOn).waitFor();
    assert.equal((await skipped.view()).activity, "working");
    assert.deepEqual(inputs(skipped), ["S-Left", { paste: "Slate" }, "C-]"]);
    assert.deepEqual(replies(skipped), []);
    signal("asyncskip", "finish");

    step("Approval appears between answer keys");
    const approvalRace = await asyncRun("asyncapproval", "Accent?");
    await boxFor("Accent?").getByRole("radio", { name: "Teal" }).check();
    const raced = await decide(answerButton(boxFor("Accent?")));
    await form.getByRole("heading", { name: "Codex wants to run a command" }).waitFor();
    assert.equal(raced.status, 409);
    assert.deepEqual(inputs(approvalRace), ["S-Left", "Down"]);
    assert.deepEqual(output(approvalRace).filter(({ approvalInput }) => approvalInput), []);
    assert.deepEqual(replies(approvalRace), []);
  }

  step("Claude Code question through its adapter");
  const asks = await native("claude", "question");
  check("the form shows", await shows(form.getByText("Which store?"), 20000));
  const askId = await pending(asks);
  await form.getByRole("radio", { name: "Beta" }).check();
  let sentPost = await decide(submit);
  check("the adapter takes the answer for this run and request", addressed(sentPost, asks, askId), JSON.stringify(sentPost));
  check("the TUI records Beta once", asks.results().length === 1 && asks.results()[0].result.answers["Which store?"] === "Beta", JSON.stringify(asks.results()));
  check("which is acknowledged", await shows(view.getByText("Answered question")));
  await page.reload();
  check("and recapped after reload", await shows(view.getByText("Answered question")) && await shows(view.getByText("✓ Beta")) && (await submit.count()) === 0);
  seed("end", asks.id);

  for (const [button, heading, rejected] of [["Approve plan", "Plan approved", false], ["Decline plan", "Plan declined", true]]) {
    step(`Claude Code: ${button.toLowerCase()} through its adapter`);
    rmSync(join(tui, "plan.log"), { force: true });
    const planning = await native("claude", "plan");
    check("the plan shows", await shows(form.getByRole("heading", { name: "Steps" }), 20000));
    const planId = await pending(planning);
    sentPost = await decide(form.getByRole("button", { name: button }));
    check("the adapter takes the decision for this run and request", addressed(sentPost, planning, planId), JSON.stringify(sentPost));
    const [result] = planning.results();
    check("the TUI records it", planning.results().length === 1 && result.failed === rejected &&
      (rejected || result.result.approved === "Yes, and manually approve edits"), JSON.stringify(planning.results()));
    check("it is acknowledged", await shows(view.getByText(heading)));
    await page.reload();
    check("and recapped after reload", await shows(view.getByText(heading)) && await gone(panel));
    seed("end", planning.id);
  }

  step("Claude Code: a plan dialog with no approval Lunar can use");
  const narrow = await native("claude", "narrow");
  check("only declining is offered", await shows(form.getByText("Lunar can’t approve from this dialog"), 20000) &&
    await shows(form.getByRole("button", { name: "Decline plan" })) && (await form.getByRole("button", { name: "Approve plan" }).count()) === 0);
  const narrowId = await pending(narrow);
  const untouched = narrow.keys();
  const forced = await api(`/api/runs/${narrow.id}/requests/${narrowId}`, { outcome: "approved" });
  check("a forced approval types nothing", Boolean(forced.error) && narrow.keys() === untouched && narrow.results().length === 0, JSON.stringify(forced));
  // That attempt locks nothing: nothing was sent.
  await page.reload();
  sentPost = await decide(form.getByRole("button", { name: "Decline plan" }));
  check("it can still be declined", addressed(sentPost, narrow, narrowId) && await shows(view.getByText("Plan declined")), JSON.stringify(sentPost));
  seed("end", narrow.id);

  step("Claude Code records a refusal for an approval");
  const refused = await native("claude", "refused");
  check("the plan shows", await shows(form.getByRole("button", { name: "Approve plan" }), 20000));
  sentPost = await decide(form.getByRole("button", { name: "Approve plan" }));
  check("the approval is not accepted", sentPost.status !== 200 && refused.results().length === 1, JSON.stringify(sentPost));
  const both = async () => await shows(view.getByText("Plan declined", { exact: true })) &&
    await shows(view.getByText("Your approval was not confirmed")) && (await view.getByText("Plan approved").count()) === 0;
  check("the decline and the unconfirmed approval show", await both());
  await page.reload();
  check("and both survive reload", await both());
  seed("end", refused.id);

  step("Codex questions that take notes alone on the first page");
  const noted = await native("codex", "other");
  check("the form shows", await shows(form.getByText("Which color?"), 20000));
  const notedId = await pending(noted);
  const note = (i) => form.locator(".question").nth(i).locator(".custom-text");
  await note(0).fill("keep this note");
  await note(1).fill("a later note");
  check("a note alone answers only the page seen to take one", (await form.locator(".progress").textContent()) === "1 of 2 answered" &&
    await submit.isDisabled() && await shows(form.getByText("Lunar can’t send them alone")) && (await note(1).inputValue()) === "a later note");
  await form.getByRole("radio", { name: "Large" }).check();
  sentPost = await decide(submit);
  check("the adapter takes the answers for this run and request", addressed(sentPost, noted, notedId), JSON.stringify(sentPost));
  check("the TUI records both notes", await until(() => JSON.stringify(noted.results().map((r) => r.result)) === JSON.stringify([{
    q1: { answers: ["None of the above", "user_note: keep this note"] }, q2: { answers: ["Large", "user_note: a later note"] },
  }])), JSON.stringify(noted.results()));
  check("which is acknowledged", await shows(view.getByText("Answered question")));
  await page.reload();
  check("and recapped after reload", await shows(view.getByText("Answer: keep this note")) && await shows(view.getByText("✓ Large")) && await shows(view.getByText("Answered question")));
  seed("end", noted.id);

  step("Codex questions without that row");
  const plain = await native("codex", "plain");
  check("the form shows", await shows(form.getByText("Which color?"), 20000));
  const plainId = await pending(plain);
  const before = plain.keys();
  await note(0).fill("keep this note");
  await note(1).fill("a later note");
  check("notes alone answer neither page", (await form.locator(".progress").textContent()) === "0 of 2 answered" && await submit.isDisabled());
  await page.reload();
  check("the notes are kept, and nothing was pressed", await until(async () => (await note(0).inputValue()) === "keep this note") &&
    (await note(1).inputValue()) === "a later note" && plain.keys() === before);
  await form.getByRole("radio", { name: "Blue" }).check();
  await form.getByRole("radio", { name: "Small" }).check();
  sentPost = await decide(submit);
  check("with choices the adapter takes them", addressed(sentPost, plain, plainId), JSON.stringify(sentPost));
  check("which are acknowledged with their notes", await shows(view.getByText("Answered question")) && await shows(view.getByText("✓ Blue")) && await shows(view.getByText("Answer: a later note")));
  seed("end", plain.id);

  const chooseBoth = async (scen) => {
    const run = await native("codex", scen);
    check("the form shows", await shows(form.getByText("Which color?"), 20000));
    const id = await pending(run);
    await form.getByRole("radio", { name: "Blue" }).check();
    await form.getByRole("radio", { name: "Small" }).check();
    const post = await decide(submit);
    check("the adapter takes the choices", addressed(post, run, id) && run.results().length === 1 &&
      run.results()[0].result.q1.answers[0] === "Blue", JSON.stringify([post, run.results()]));
    return { ...run, request: id };
  };

  step("Codex records another choice than the one sent");
  const conflicting = await chooseBoth("conflict");
  check("which is not confirmed", await shows(view.getByText("Question · not confirmed")));
  await page.reload();
  check("nor after reload, with nothing checked", await shows(view.getByText("differ from those sent")) &&
    (await view.getByText("Answered question").count()) === 0 && (await view.locator(".chosen").count()) === 0);
  seed("end", conflicting.id);

  step("Codex records an answer to a question never asked");
  const unasked = await chooseBoth("extra");
  check("which is not confirmed", await shows(view.getByText("Question · not confirmed")));
  await page.reload();
  check("nor after reload, with nothing checked", await shows(view.getByText("not for the questions asked")) &&
    (await view.getByText("Answered question").count()) === 0 && (await view.locator(".chosen").count()) === 0);
  seed("end", unasked.id);

  step("Codex records no result at all");
  const silent = await chooseBoth("silent");
  const pressed = silent.keys();
  check("delivery stays in view once the form has gone", await shows(form.getByText("Waiting for the runtime to confirm")) && await submit.isDisabled());
  check("and is given up on after a while", await shows(form.getByText("Delivery is unconfirmed"), 45000));
  await page.reload();
  check("the message and lock survive reload", await shows(form.getByText("Delivery is unconfirmed")) && await submit.isDisabled() &&
    await form.getByRole("radio", { name: "Blue" }).isDisabled());
  const again = await api(`/api/runs/${silent.id}/requests/${silent.request}`, { answers: [{ selected: ["Red"] }, { selected: ["Large"] }] });
  check("and nothing more reaches the terminal", again.error === "stale" && silent.keys() === pressed, JSON.stringify(again));
  seed("end", silent.id);

  step("Codex selection through its adapter");
  const picking = await native("codex", "selection");
  check("input is required", await shows(form.getByRole("heading", { name: "Input required" }), 20000));
  const pickId = await pending(picking);
  sentPost = await decide(form.getByRole("button", { name: "Careful" }));
  check("the adapter takes it for this run and request", addressed(sentPost, picking, pickId), JSON.stringify(sentPost));
  check("the TUI records Careful once", await until(() => JSON.stringify(picking.results()) === JSON.stringify([{ result: "Careful" }])), JSON.stringify(picking.results()));
  check("the dialog leaving is recorded", await shows(view.getByText("Input required · closed")) && await gone(form));
  await page.reload();
  check("and still reads so after reload", await shows(view.getByText("Input required · closed")) && await gone(panel));
  seed("end", picking.id);

  const allow = form.getByRole("button", { name: "Yes", exact: true });
  const deny = form.getByRole("button", { name: "No", exact: true });
  const labels = { yes: "Yes, proceed", always: "Yes, and don't ask again for commands that start with `touch /x`", no: "No, and tell Codex what to do differently" };
  const described = (control) => control.evaluate((n) => n.title);
  for (const [scen, key, control] of [["approval", "yes", allow], ["denial", "no", deny], ["approval", "always", form.getByRole("button", { name: labels.always })]]) {
    step(`Codex command approval through its adapter: ${key}`);
    rmSync(join(tui, `${scen}.log`), { force: true });
    const approving = await native("codex", scen);
    check("the banner says what is asked", await shows(form.getByRole("heading", { name: "Codex wants to run a command" }), 20000) &&
      await form.getByText("It marks the spot", { exact: true }).isVisible() && (await form.locator("pre").textContent()) === "touch /x" &&
      (await form.getByText("Would you like").count()) === 0);
    check("Yes and No come first, then any broader grant", JSON.stringify(await form.locator("button").allTextContents()) ===
      JSON.stringify(["Yes", "No", ...(scen === "approval" ? [labels.always] : [])]));
    const [yesBox, noBox] = [await allow.boundingBox(), await deny.boundingBox()];
    check("Yes and No are side by side", yesBox.y === noBox.y && noBox.x > yesBox.x + yesBox.width);
    check("described by Codex's own labels", await described(allow) === labels.yes && await described(deny) === labels.no);
    const approvalId = await pending(approving);
    sentPost = await decide(control);
    check("the adapter takes the original label for this run and request", addressed(sentPost, approving, approvalId) &&
      JSON.stringify(sentPost.body) === JSON.stringify({ answers: [{ selected: [labels[key]] }] }), JSON.stringify(sentPost));
    check("the TUI records it once", await until(() => JSON.stringify(approving.results()) === JSON.stringify([{ result: labels[key] }])), JSON.stringify(approving.results()));
    const recap = view.locator(".request:not(.pending)").filter({ hasText: `Tool permission · ${key === "no" ? "rejected" : "accepted"}` });
    const recorded = async () => await shows(recap) && await gone(form) && (await recap.locator("li").count()) === 0 &&
      JSON.stringify(await recap.locator("button").evaluateAll((all) => all.map((n) => [n.textContent, n.type, n.disabled]))) === JSON.stringify([[labels[key], "button", true]]);
    check("the recap says how it went, with only the choice made", await recorded(), await view.locator(".request").allInnerTexts().then(String));
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `approval-recap-${key}.png`) });
    await page.reload();
    check("and still does after reload", await recorded());
    seed("end", approving.id);
  }

  step("Selection and plan");
  const seeded = async (prompt, events) => {
    const id = await card(prompt);
    const run = seed("start", id);
    started.push(run);
    seed("append", run, events);
    await open(id);
    return run;
  };
  const filler = Array.from({ length: 220 }, (_, i) => ["notice", { text: `Notice ${i}` }]);
  const sel = await seeded("Selection card", [["request", { id: "sel", type: "selection", title: "Pick a model", options: [{ label: "Fast" }, { label: "Careful" }] }], ...filler]);
  await page.reload();
  check("a request older than the first page is answerable", await shows(form.getByRole("heading", { name: "Input required" })) && await shows(form.getByRole("button", { name: "Careful" })));
  // A seeded run has no adapter to take it.
  await form.getByRole("button", { name: "Fast" }).click();
  check("a refusal stays visible", await shows(failure));
  seed("end", sel);

  // From here the runtime's acceptance is scripted.
  const posts = [];
  let reply = { status: 409, json: { error: "invalid" } };
  let hold = Promise.resolve();
  await page.route("**/requests/*", async (route) => {
    posts.push(route.request().postDataJSON());
    await hold;
    await route.fulfill(reply);
  });

  step("A Codex approval pinned above the prompt box");
  const codexCard = await card("Pinned card");
  const pin = seed("start", codexCard, undefined, "codex");
  started.push(pin);
  await open(codexCard);
  const jump = view.locator(".jump");
  const ask = (id, command) => ["request", { id, type: "permission", title: "Would you like to run the following command?\nIt marks the spot", command,
    options: [labels.yes, labels.always, labels.no].map((label) => ({ label })) }];
  // Where the banner is: between it and the prompt box, and whether all its controls show.
  const placed = () => panel.evaluate((n) => {
    const scroller = n.closest(".reading");
    const [box, outer] = [n, scroller].map((m) => m.getBoundingClientRect());
    const prompt = n.closest(".conversation").querySelector(".composer-row").getBoundingClientRect();
    const reachable = [...n.querySelectorAll("button")].filter((control) => control.checkVisibility()).every((control) => {
      const at = control.getBoundingClientRect();
      return [[at.left + 3, at.top + 3], [at.right - 3, at.bottom - 3]].every(([x, y]) => control.contains(document.elementFromPoint(x, y)));
    });
    const pre = n.querySelector("pre");
    return { gap: prompt.top - box.bottom, top: box.top - outer.top, share: box.height / outer.height, reachable,
      scrolls: pre.scrollHeight > pre.clientHeight, sideways: scroller.scrollWidth > scroller.clientWidth };
  });
  const pinned = ({ gap, top, reachable, sideways }) => gap >= 0 && gap <= 32 && top >= 0 && reachable && !sideways;
  const ended = () => reading.evaluate((n) => n.scrollHeight - n.scrollTop - n.clientHeight < 2);

  // First in a transcript that does not fill the view.
  const unfilled = () => reading.evaluate((n) => n.scrollHeight <= n.clientHeight);
  const first = view.getByText("First row", { exact: true });
  const firstTop = async () => (await first.boundingBox()).y;
  seed("append", pin, [["notice", { text: "First row" }]]);
  await shows(first);
  const rowTop = await firstTop();
  seed("append", pin, [ask("short", "touch /x")]);
  await shows(allow);
  for (const size of [{ width: 390, height: 720 }, { width: 1280, height: 720 }]) {
    await page.setViewportSize(size);
    await page.waitForTimeout(200);
    const at = await placed();
    check(`at ${size.width}x${size.height} in a short transcript, it is just above the prompt box`, pinned(at) && await unfilled(), JSON.stringify(at));
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `approval-short-${size.width}x${size.height}.png`) });
  }
  check("its coming moves no row", Math.abs(await firstTop() - rowTop) < 1, `${rowTop} ${await firstTop()}`);
  seed("append", pin, [["resolved", { id: "short", outcome: "closed" }]]);
  check("nor does its leaving", await gone(panel) && Math.abs(await firstTop() - rowTop) < 1, `${rowTop} ${await firstTop()}`);

  seed("append", pin, filler);
  await shows(view.getByText("Notice 219", { exact: true }));
  seed("append", pin, [ask("end", "touch /x")]);
  await shows(allow);
  check("a reader at the end stays there as it comes", await until(ended) && pinned(await placed()), JSON.stringify(await placed()));
  seed("append", pin, [["resolved", { id: "end", outcome: "closed" }]]);
  check("and as it leaves", await gone(panel) && await until(ended));

  // A row in the middle of the view, to see whether anything moves.
  await reading.evaluate((n) => { n.scrollTop = n.scrollHeight / 2; });
  await jump.waitFor();
  const marker = await view.evaluateHandle((n) => {
    const top = n.querySelector(".reading").getBoundingClientRect().top;
    return [...n.querySelectorAll(".turns > *")].find((row) => row.getBoundingClientRect().top > top + 20);
  });
  const markerTop = () => marker.evaluate((n) => n.getBoundingClientRect().top);
  const still = await markerTop();
  const unmoved = async () => Math.abs(await markerTop() - still) < 1;
  const hundred = Array.from({ length: 100 }, (_, i) => `echo line ${i}`).join("\n");
  seed("append", pin, [ask("up", hundred)]);
  await shows(allow);
  check("a reader further up is not moved as it comes", await unmoved(), `${still} ${await markerTop()}`);
  for (const size of [{ width: 1280, height: 720 }, { width: 390, height: 720 }]) {
    await page.setViewportSize(size);
    await page.waitForTimeout(200);
    const at = await placed();
    check(`at ${size.width}x${size.height}, a long command scrolls in view of every button`, pinned(at) && at.scrolls, JSON.stringify(at));
    const overlap = await jump.evaluate((n) => n.getBoundingClientRect().bottom - n.closest(".transcript").querySelector(".decision").getBoundingClientRect().top);
    check("with Jump to latest clear of it", await jump.isVisible() && overlap <= 0, String(overlap));
    if (process.env.SMOKE_SHOTS) await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), `approval-${size.width}x${size.height}.png`) });
  }
  await page.setViewportSize({ width: 1280, height: 720 });
  await page.waitForTimeout(200);

  const placeNow = await markerTop();
  await form.locator("pre").focus();
  await page.keyboard.press("Tab");
  check("the keyboard goes from the command to Yes", await focused(allow));
  await page.keyboard.press("Tab");
  check("then to No, moving nothing", await focused(deny) && Math.abs(await markerTop() - placeNow) < 1);
  const closed = view.getByText("Tool permission · closed");
  const recaps = await closed.count();
  posts.length = 0;
  await page.keyboard.press("Escape");
  check("Escape steps out and answers nothing", await focused(reading) && posts.length === 0 && await allow.isVisible());

  let letGo;
  hold = new Promise((done) => { letGo = done; });
  reply = { status: 502, json: { error: "not_sent" } };
  await allow.focus();
  await page.keyboard.press("Enter");
  check("every button locks while it is sent", await shows(form.getByText("Sending your answer…")) &&
    (await form.locator("button").evaluateAll((all) => all.length === 3 && all.every((n) => n.disabled))));
  letGo();
  check("a failed send says so, still pinned", await shows(failure.getByText("Nothing was sent. You can try again.")) && pinned(await placed()), JSON.stringify(await placed()));
  reply = { json: { run: { state: "ready" }, request: { id: "up", answer: "sending", payload: { id: "up", ...ask("up", hundred)[1] } } } };
  hold = Promise.resolve();
  await page.route("**/interaction", (route) => route.fulfill(reply));
  await allow.click();
  check("and can be tried again", await until(() => posts.length === 2) && posts.every((post) => JSON.stringify(post) === JSON.stringify({ answers: [{ selected: [labels.yes] }] })), JSON.stringify(posts));
  check("sent is not yet confirmed", await shows(form.getByText("Waiting for the runtime to confirm")) && await allow.isDisabled() && (await closed.count()) === recaps);
  await page.unroute("**/interaction");
  const sentAt = await markerTop();
  seed("append", pin, [["resolved", { id: "up", outcome: "closed" }]]);
  check("the resolution confirms it", await until(async () => (await closed.count()) === recaps + 1) && await gone(panel));
  check("and its leaving moves nothing", Math.abs(await markerTop() - sentAt) < 1);
  seed("append", pin, [["request", { id: "pick", type: "selection", title: "Pick a model", options: [{ label: "Fast" }] }]]);
  check("a selection is not pinned", await until(async () => (await panel.evaluate((n) => getComputedStyle(n).position)) === "static" && (await panel.isVisible())));
  seed("end", pin);

  step("Controls of seeded requests");
  reply = { status: 409, json: { error: "invalid" } };
  posts.length = 0;
  const claude = await seeded("Claude card", [["request", { id: "cq", type: "question", questions: [
    { question: "Layout?", options: [{ label: "Grid", preview: "[][]" }, { label: "List", preview: "--" }] },
    { question: "Extras?", multiSelect: true, options: [{ label: "Search" }] },
  ] }]]);
  check("previews show", await shows(form.getByText("[][]")));
  check("no custom row where the runtime has none", (await form.locator(".question").nth(0).locator(".custom-text").count()) === 0 && await shows(form.getByText("takes no custom answer")));
  await form.getByRole("radio", { name: "List" }).check();
  const extra = form.locator(".question").nth(1).locator(".custom-text");
  await extra.fill("only custom");
  await extra.press("Enter");
  check("Enter in a field submits nothing", posts.length === 0);
  await submit.click();
  check("an unsupported answer is told apart", await shows(failure.getByText("can’t take that answer")) && (await extra.inputValue()) === "only custom" && !(await submit.isDisabled()));
  check("custom only has an empty list", JSON.stringify(posts[0]) === JSON.stringify({ answers: [{ selected: ["List"], text: "" }, { selected: [], text: "only custom" }] }));
  seed("append", claude, [["resolved", { id: "cq", error: "the recorded answers differ from what was sent" }]]);
  check("a reported error is not a success", await shows(view.getByText("Question · not confirmed")) && (await view.getByText("Answered question").count()) === 0);

  const hollow = await seeded("Hollow card", [["request", { id: "h", type: "question", questions: [{ question: "Empty?", options: [{ label: "Yes" }] }] }],
    ["resolved", { id: "h", outcome: "answered", answers: [] }]]);
  await page.reload();
  check("an empty seeded result is unconfirmed after reload", await shows(view.getByText("Question · not confirmed")) && (await view.getByText("Answered question").count()) === 0);
  seed("end", hollow);

  step("A temporary id replaced while away");
  const typed = [{ question: "Name it?", options: [{ label: "Short" }] }];
  const aliased = await seeded("Alias card", [["request", { id: "temp", type: "question", questions: typed }]]);
  const draft = form.locator(".custom-text");
  await draft.fill("typed before leaving");
  await open(one.card);
  await page.reload();
  seed("append", aliased, [["request", { id: "canonical", replaces: "temp", type: "question", questions: typed }]]);
  await open((await api(`/api/runs/${aliased}/interaction`)).run.cardId);
  check("the draft follows", await shows(panel.locator('[data-request="canonical"]')) && (await draft.inputValue()) === "typed before leaving" && await form.getByRole("radio", { name: "Other" }).isChecked());
  seed("end", aliased);

  step("A late response to a replaced request");
  const late = await seeded("Late card", [["request", { id: "old", type: "plan", actions: ["approved", "declined"], plan: "Old plan" }]]);
  await shows(form.getByText("Old plan"));
  let finishOld;
  hold = new Promise((done) => { finishOld = done; });
  reply = { json: { run: { state: "ready" }, request: { id: "old", answer: "sending", payload: { id: "old", type: "plan", actions: ["approved", "declined"], plan: "Old plan" } } } };
  posts.length = 0;
  await form.getByRole("button", { name: "Approve plan" }).click();
  await until(() => posts.length === 1);
  seed("append", late, [["resolved", { id: "old", outcome: "approved" }], ["request", { id: "new", type: "question", questions: typed }]]);
  await shows(form.getByText("Name it?"));
  await draft.fill("new input");
  const answered = page.waitForResponse("**/requests/old");
  finishOld();
  await answered;
  await page.waitForTimeout(300);
  check("the newer form stays, with its input, focus and lock", (await form.getAttribute("data-request")) === "new" && (await draft.inputValue()) === "new input" && await focused(draft) && !(await submit.isDisabled()));
  seed("end", late);
  hold = Promise.resolve();

  const planned = await seeded("Plan card", [["request", { id: "pl", type: "plan", actions: ["approved", "declined"], plan: "## Steps\n\n1. Build" }]]);
  check("the plan text shows", await shows(form.getByRole("heading", { name: "Steps" })));
  let release;
  hold = new Promise((done) => { release = done; });
  reply = { json: { run: { state: "ready" }, request: { id: "pl", answer: "sending", payload: { id: "pl", type: "plan", actions: ["approved", "declined"], plan: "## Steps" } } } };
  posts.length = 0;
  const approve = form.getByRole("button", { name: "Approve plan" });
  await approve.dblclick({ force: true });
  await until(() => posts.length > 0);
  await page.waitForTimeout(300);
  check("a repeated click sends once", posts.length === 1 && posts[0].outcome === "approved" && await approve.isDisabled());
  await page.route("**/interaction", (route) => route.fulfill(reply));
  release();
  check("sent is not yet success", await shows(form.getByText("Waiting for the runtime to confirm")) && (await view.getByText("Plan approved").count()) === 0);
  await page.unroute("**/interaction");
  seed("append", planned, [["resolved", { id: "pl", outcome: "approved" }]]);
  check("acceptance shows the plan approved", await shows(view.getByText("Plan approved")));
  seed("append", planned, [["request", { id: "pl2", type: "plan", actions: ["approved", "declined"] }]]);
  check("missing plan text is said", await shows(form.getByText("The plan text is unavailable.")));
  seed("append", planned, [["resolved", { id: "pl2", outcome: "declined" }]]);
  check("a declined plan is recorded", await shows(view.getByText("Plan declined")));

  if (process.env.SMOKE_SHOTS) {
    seed("append", planned, [["request", { id: "shot", type: "question", questions: [{ header: "Store", question: "Which store?", options: [{ label: "Alpha", description: "the first" }] }] }]]);
    await shows(form.getByText("Which store?"));
    await page.screenshot({ path: join(resolve(process.env.SMOKE_SHOTS), "decisions.png") });
  }
  noPageErrors();
} finally {
  await settle(check, [
    ["the browser closes", () => browser?.close()],
    ["its runs end", () => {
      // Every run is asked to end, even after one fails; then any failure fails
      // this step. Ending a run that already ended succeeds.
      const failed = [];
      for (const id of started) try { seed("end", id); } catch (error) { failed.push(`${id}: ${String(error.stderr || error.message).trim()}`); }
      if (failed.length) throw new Error(`could not end ${failed.join("; ")}`);
    }],
    ["Lunar stops", () => server?.stop()],
    ["the data root's tmux server stops", () => stopTmux(data), null],
  ]);
  rmSync(data, { recursive: true, force: true });
}
finish();

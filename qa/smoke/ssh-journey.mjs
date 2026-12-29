// Browser SSH journeys. --real-ssh uses the disposable OpenSSH lab for Codex.
import assert from "node:assert/strict";
import { mkdtempSync, readFileSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import { setTimeout as delay } from "node:timers/promises";
import { chromium } from "playwright-core";
import { Lab, Lunar, run } from "../remote/harness.mjs";
import { chooseOption, findChrome, startLunar, until } from "./harness.mjs";

const root = mkdtempSync(join(tmpdir(), "lunar-ssh-browser-"));

async function checkRuntimeMenu(dialog, expected, wrappedNotes = []) {
  const menu = dialog.locator("#launch-runtime-menu");
  await menu.waitFor();
  const rows = await menu.getByRole("option").evaluateAll((options) => {
    const bounds = (node) => node.getBoundingClientRect().toJSON();
    const text = (node) => {
      const range = document.createRange();
      range.selectNodeContents(node);
      return { content: node.textContent, box: bounds(node), lines: [...range.getClientRects()].map((rect) => rect.toJSON()) };
    };
    return options.map((row) => {
      const note = row.querySelector(".menu-note > span");
      return {
        label: text(row.querySelector(".menu-label")), note: note ? text(note) : null,
        box: bounds(row), menu: bounds(row.closest(".menu")),
      };
    });
  });
  assert.deepEqual(rows.map(({ label, note }) => [label.content, note?.content ?? ""]), expected);
  const inside = (rect, box) => rect.left >= box.left && rect.right <= box.right
    && rect.top >= box.top && rect.bottom <= box.bottom;
  for (const { label, note, box, menu: menuBox } of rows) {
    for (const text of [label, note].filter(Boolean)) {
      assert.ok(text.lines.length > 0, `Missing text bounds for ${text.content}`);
      for (const line of text.lines) {
        assert.ok(inside(line, box) && inside(line, menuBox), `${text.content} overflows the ${label.content} row or menu`);
      }
    }
    assert.equal(label.lines.length, 1, `${label.content} stays on one line`);
    assert.ok(inside(label.lines[0], label.box), `${label.content} is clipped`);
    for (const line of note?.lines ?? []) {
      assert.ok(label.lines[0].right < line.left, `${label.content} overlaps ${note.content}`);
    }
    if (wrappedNotes.includes(note?.content)) {
      assert.ok(note.lines.length > 1 && box.height > 30, `${label.content} row grows for its long status`);
    } else {
      if (note) assert.equal(note.lines.length, 1, `${note.content} stays on one line`);
      assert.equal(box.height, 30, `${label.content} keeps the single-line row height`);
    }
  }
}

async function realSSH() {
  const lab = new Lab(join(root, "lab"));
  const app = new Lunar({
    name: "async-ssh", binary: fileURLToPath(new URL("../../bin/lunar", import.meta.url)),
    dir: join(root, "profile"), sshConfig: lab.config, production: true,
  });
  let browser;
  const fixture = "/home/lunar/async-fixture";
  const work = "/home/lunar/work/alpha";
  try {
    await lab.up();
    const arch = { x86_64: "amd64", aarch64: "arm64" }[(await lab.ssh("uname -m")).trim()];
    assert.ok(arch);
    await lab.ssh(`mkdir -p '${fixture}' ~/.local/bin; cat > '${fixture}/fake-tui.mjs'`,
      readFileSync(new URL("./fake-tui.mjs", import.meta.url)));
    // Use the same isolated Node image as the SSH provider journey.
    await run("bash", ["-o", "pipefail", "-c",
      'docker run --rm --network none --platform "$1" node:24-bookworm-slim cat /usr/local/bin/node | docker exec -i -u lunar "$2" sh -c "cat > $3/node"',
      "copy-node", `linux/${arch}`, lab.container, fixture], { seconds: 240 });
    await lab.ssh(`chmod 700 '${fixture}/node'; cat > ~/.local/bin/codex; chmod 700 ~/.local/bin/codex`,
      `#!/bin/sh
export LUNAR_TEST_CODEX_RELAY=1 CODEX_HOME="$HOME/.codex"
exec '${fixture}/node' '${fixture}/fake-tui.mjs' codex '${fixture}' "$@"
`);
    await app.start();
    const { target } = await app.addDirectory(lab.alias, work);
    await app.ok("POST", `/api/ssh/machines/${target.machine}/runtimes/check`);
    const card = await app.card("SSH async Codex questions");
    const remote = await app.ok("POST", `/api/cards/${card}/run`, {
      key: "async-ssh", targetId: target.id, runtime: "codex", model: "fixture-model", effort: "high", prompt: "scen:asyncremote",
    });
    assert.equal(remote.remote.cwd, work);
    const interaction = () => app.ok("GET", `/api/runs/${remote.id}/interaction`);
    assert.ok(await until(async () => (await interaction()).trust, 20000), "remote folder trust");
    const { trust } = await interaction();
    await app.ok("POST", `/api/runs/${remote.id}/trust`, { request: trust.id, decision: "trust" });

    browser = await chromium.launch({ executablePath: findChrome() });
    const page = await browser.newPage();
    const errors = [];
    page.on("pageerror", (error) => errors.push(String(error)));
    await page.goto(`${app.address}/#conversation=${card}`);
    const boxes = page.locator(".async-questions .decision");
    const box = (title) => boxes.filter({ has: page.getByText(title, { exact: true }) });
    await box("Detail?").waitFor({ timeout: 20000 });
    const open = await interaction();
    assert.equal(open.activity, "working");
    assert.equal(open.questions.length, 2);
    await box("Format?").getByRole("radio", { name: "HTML" }).check();
    await box("Format?").getByRole("button", { name: "Submit answer" }).click();
    await box("Format?").getByText("Sent. Codex will read it at its next step.").waitFor();
    await lab.look(`touch '${fixture}/asyncremote.confirm'`);
    await page.getByText("Answered question", { exact: true }).waitFor();
    const withdrawn = box("Detail?");
    await withdrawn.getByRole("radio", { name: "Full" }).check();
    await lab.look(`touch '${fixture}/asyncremote.finish'`);
    await withdrawn.locator(".withdrawn").waitFor();
    await withdrawn.getByText("Codex moved on without this answer").waitFor();
    assert.ok(await withdrawn.getByRole("button", { name: "Submit answer" }).isDisabled());
    const stale = await app.call("POST", `/api/runs/${remote.id}/requests/${open.questions[1].id}`, {
      answers: [{ selected: ["Full"] }],
    });
    assert.deepEqual([stale.status, stale.body.error], [409, "stale"]);

    const lines = (raw) => raw.trim().split("\n").map(JSON.parse);
    const log = lines(await lab.look(`cat '${fixture}/asyncremote.log'`));
    const marker = log.findIndex(({ rollout }) => rollout);
    assert.ok(marker >= 0);
    assert.deepEqual(log.slice(marker + 1), [
      { key: "S-Left" }, { key: "Down", async: true }, { key: "Enter", async: true }, { key: "S-Right", async: true },
    ]);
    const rollout = lines(await lab.look('cat "$HOME"/.codex/sessions/*/*/*/rollout-*.jsonl'));
    const replies = rollout.filter(({ type, payload }) => type === "response_item" && payload.role === "user")
      .flatMap(({ payload }) => payload.content)
      .filter(({ text }) => text.startsWith("<send_user_message_question_reply>"))
      .map(({ text }) => JSON.parse(text.split("\n")[1]));
    assert.deepEqual(replies, [[{ answer: "HTML", question: "Format?", questionItemId: '["request_user_input_async","async-1",0]' }]]);
    assert.deepEqual(errors, []);
    await app.end(remote.id);
    console.log("Real SSH Codex journey passed: one async answer and one withdrawal");
  } finally {
    try {
      await browser?.close();
    } finally {
      try { await app.stop(); } finally { await lab.down(); }
    }
  }
}

let app, browser;
journey: try {
  if (process.argv.includes("--real-ssh")) {
    await realSSH();
    break journey;
  }
  app = await startLunar(join(root, "data"), { HOME: root, PATH: "/usr/bin:/bin" });
  const token = (await (await fetch(app.url + "/api/session")).json()).token;
  const board = async (path, body) => {
    const reply = await fetch(app.url + path, body === undefined ? {} : {
      method: "POST", headers: { "X-Lunar-Session": token, "Content-Type": "application/json" },
      body: JSON.stringify(body),
    });
    assert.ok(reply.ok, `${path}: ${reply.status}`);
    return reply.json();
  };
  const cards = await Promise.all(["Fresh SSH work", "Saved SSH work"].map((prompt) => board("/api/cards", { project: "", prompt })));
  const localCards = () => board("/api/cards/search?q=SSH");
  const initialBoard = (await localCards()).results.map(({ id }) => id).sort();
  assert.deepEqual(initialBoard, cards.map(({ id }) => id).sort());

  browser = await chromium.launch({ executablePath: findChrome() });
  const page = await browser.newPage({ serviceWorkers: "block" });
  page.setDefaultTimeout(10000);
  const errors = [];
  const unexpected = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  const date = "2026-01-02T03:04:05Z";
  const cwd = "/home/fixture/project";
  const target = { id: "project", machine: "linux", path: cwd };
  const machine = {
    id: "linux", destination: "lab", canonical: { user: "fixture", host: "lab.example.invalid", port: 22 },
    targets: [target], launch: { allowed: true }, consent: { relay: { granted: true }, board: { granted: true } },
  };
  const readiness = { machine: machine.id, destination: machine.destination, canonical: machine.canonical, current: true,
    found: {
      tools: [{ id: "tmux", state: "ready", version: "3.4" }],
      runtimes: [
        { id: "claude", state: "ready", models: { state: "ready", items: [{ id: "fixture-model", name: "Fixture model", efforts: [] }] } },
        { id: "codex", state: "signed_out" },
        { id: "opencode", state: "missing" },
      ],
    },
  };
  const runs = new Map();
  const answers = [], writes = [], launches = [];
  let updating = false;
  let offline = false;
  let reconnectOnStart = false;
  let registered = false;
  let filesRead = 0, cleaned = 0;
  const question = { id: "permission", type: "permission", title: "Read fixture source?",
    command: "cat README.md", options: [{ id: "once", label: "Allow once" }] };
  const snapshot = (state) => ({ ...state.run, disconnected: offline && state.run.state !== "ended",
    remote: { machine: machine.id, cwd, stop: state.stop } });
  const activity = (state) => offline ? "disconnected" : state.request ? "attention" : "idle";
  const interaction = (state) => ({ run: snapshot(state), activity: activity(state), lastSeq: state.events.length,
    queue: state.queue, request: offline ? null : state.request, awaiting: offline ? state.request : null });
  const append = (state, kind, payload) =>
    state.events.push({ seq: state.events.length + 1, kind, payload, createdAt: date });
  const message = (state, role, text) => append(state, "message", { role, text });
  const end = (state, endReason) => Object.assign(state.run, { state: "ended", endReason, endedAt: date });

  // Refuse unexpected remote operations (including mkdir, shell and local file
  // opening). All unmocked board and asset requests stay on the loopback CLI.
  await page.route("**/*", async (route) => {
    const request = route.request();
    const url = new URL(request.url());
    const path = url.pathname;
    const method = request.method();
    const send = (json, status = 200) => route.fulfill({ json, status });
    const reject = () => {
      unexpected.push(`${method} ${path}`);
      return send({ error: "unexpected_fixture_request" }, 400);
    };
    if (url.origin !== app.url || path === "/api/files/open") return reject();
    if (path.startsWith("/api/ssh/")) {
      if (method !== "GET") writes.push(path);
      const listing = { ...machine, connected: !offline, state: offline ? "disconnected" : "reachable",
        upgradeState: updating ? "updating" : "ready",
        ...(updating ? { launch: { allowed: false, reason: "relay_updating" } } : {}),
      };
      const setup = { id: "setup", machine: machine.id, canonical: machine.canonical,
        destination: "lab", directory: "~/project" };
      switch (path) {
        case "/api/ssh/aliases": return send({ aliases: ["lab"] });
        case "/api/ssh/machines": return send({ machines: registered ? [listing] : [] });
        case "/api/ssh/setups":
          assert.deepEqual(request.postDataJSON(), { destination: "lab", directory: "~/project" });
          return send({ ...setup, state: "testing" }, 201);
        case "/api/ssh/setups/setup":
          return send({ ...setup, state: "confirm", confirm: { token: "fixture", relay: { arch: "arm64" }, board: true } });
        case "/api/ssh/setups/setup/confirm":
          assert.deepEqual(request.postDataJSON(), { token: "fixture", relay: true, board: true });
          registered = true;
          return send({ ...setup, state: "done", target });
        case "/api/ssh/machines/linux/runtimes":
          return send(readiness);
        case "/api/ssh/machines/linux/runtimes/check":
          return reconnectOnStart && offline ? send({ error: "remote_unreachable" }, 503) : send(readiness);
        case "/api/ssh/machines/linux/folders/project/check": return send(undefined, 204);
        case "/api/ssh/machines/linux/refresh":
          if (reconnectOnStart) {
            offline = false;
            return send({ ...listing, connected: true, state: "reachable" });
          }
          for (const state of runs.values()) {
            if (state.run.endReason === "orphaned" && state.stop) {
              state.stop = undefined;
              cleaned++;
            }
          }
          return send(listing);
        default: return reject();
      }
    }
    if (path === "/api/runs") {
      return send({ runs: [...runs.values()].filter(({ run }) => run.state !== "ended")
        .map((state) => ({ ...snapshot(state), activity: activity(state) })) });
    }
    const [,, resource, id, action, arg, extra] = path.split("/");
    if (resource === "cards" && action === "run" && method === "POST") {
      const { key, ...launch } = request.postDataJSON();
      assert.ok(key);
      assert.equal(offline, false, "the disconnected target refreshed before launch");
      if (reconnectOnStart) await delay(10500);
      launches.push(launch);
      const run = { id: `remote-${id}`, cardId: id, runtime: launch.runtime, model: launch.model,
        state: "ready", createdAt: date, cwd: "" };
      assert.ok(!runs.has(run.id), "duplicate launch for the same card");
      const state = { run, events: [], request: runs.size === 0 ? { id: question.id, payload: question } : null };
      message(state, "user", launch.prompt);
      message(state, "assistant", "Synced [source](./README.md#L2).");
      if (state.request) append(state, "request", question);
      runs.set(run.id, state);
      return send(snapshot(state));
    }
    if (resource === "cards" && ["run", "runs"].includes(action)) {
      const state = runs.get(`remote-${id}`);
      if (action === "run" && state) return send(snapshot(state));
      if (action === "runs" && !arg) return send({ runs: state ? [snapshot(state)] : [] });
      if (action === "runs" && arg === state?.run.id && !extra) return send({ run: snapshot(state), ancestry: [] });
      if (action === "runs" && arg === state?.run.id && extra === "resume" && method === "GET") {
        if (!path.endsWith("/catalog")) return send({ run: snapshot(state), native: false, nativeReason: "no_fork" });
        return send({ permission: "auto", runtimes: [
          { ...readiness.found.runtimes[0], id: "codex", served: true },
          { id: "opencode", state: "unsupported" },
        ] });
      }
      if (action === "runs" && arg === state?.run.id && extra === "briefing") {
        return send({ segments: [{ runtime: state.run.runtime, items: state.events.length }] });
      }
    }
    if (path === "/api/files/inspect") {
      const body = request.postDataJSON();
      assert.deepEqual(body, { run: `remote-${cards[0].id}`, target: "./README.md#L2" });
      assert.equal(request.headers()["x-lunar-session"], token);
      return offline ? send({ error: "remote_unreachable" }, 503)
        : send({ path: cwd + "/README.md", size: 27, outside: false });
    }
    if (path === "/api/files/read") {
      const body = request.postDataJSON();
      assert.equal(body.run, `remote-${cards[0].id}`);
      assert.equal(body.target, "./README.md#L2");
      assert.equal(request.headers()["x-lunar-session"], token);
      filesRead++;
      return offline ? send({ error: "remote_unreachable", detail: "RAW SSH OUTPUT" }, 503)
        : send({ path: cwd + "/README.md", text: "# Fixture\nRead-only source\n" });
    }
    if (resource !== "runs") return route.continue();
    const state = runs.get(id);
    if (!state) return reject();
    switch (action) {
      case "interaction": return send(interaction(state));
      case "events": {
        const after = Number(url.searchParams.get("after") ?? 0);
        const before = Number(url.searchParams.get("before") ?? Infinity);
        return send({ events: state.events.filter(({ seq }) => seq > after && seq < before) });
      }
      case "requests":
        assert.equal(arg, state.request?.id);
        assert.equal(offline, false, "a disconnected decision must never be posted");
        answers.push(request.postDataJSON());
        append(state, "resolved", { id: arg, ...answers.at(-1) });
        state.request = null;
        return send(interaction(state));
      case "queue": {
        assert.equal(method, "PUT");
        assert.equal(offline, true);
        const { id, text, replaces } = request.postDataJSON();
        assert.ok(id);
        assert.equal(replaces || undefined, state.queue?.id);
        state.queue = { id, text, state: "queued" };
        return send(interaction(state));
      }
      case "end":
        if (arg === "orphan") {
          const { decision } = request.postDataJSON();
          state.orphanDecisions.push(decision);
          if (decision === "yes") end(state, "orphaned");
          return send(snapshot(state));
        }
        if (offline) {
          state.stop = { orphanOffered: true };
          state.orphanDecisions ??= [];
          return send({ error: "remote_orphan_offer", offer: { runId: id }, run: snapshot(state) }, 409);
        }
        state.stop = { acknowledged: true };
        return send(snapshot(state));
      default: return reject();
    }
  });

  const cardStart = async ({ id }, prompt, fresh = false) => {
    const beforeOpen = writes.length;
    await page.locator(`.card-open[data-id="${id}"]`).click();
    await page.getByRole("button", { name: "Refine", exact: true }).click();
    const launcher = page.locator("dialog.launcher[open]");
    await launcher.locator("#launch-prompt").fill(prompt);
    if (fresh) {
      await chooseOption(launcher, "#launch-folder", "add-remote");
      const setup = page.locator("dialog.remote-add[open]");
      const alias = setup.getByRole("textbox", { name: "SSH target" });
      await alias.fill("la");
      await setup.getByText("lab", { exact: true }).waitFor();
      await alias.press("Tab");
      assert.equal(await alias.inputValue(), "lab");
      await alias.press("Tab");
      const directory = setup.getByRole("textbox", { name: "Working directory" });
      assert.equal(await directory.evaluate((node) => node === document.activeElement), true);
      await directory.fill("~/project");
      assert.deepEqual(writes, [], "typing and accepting a fresh alias does not connect");
      await setup.getByRole("button", { name: "Add", exact: true }).click();
      await setup.getByRole("button", { name: "Allow and add" }).click();
      await setup.getByRole("button", { name: "Done", exact: true }).click();
      await setup.waitFor({ state: "hidden" });
      assert.equal(await launcher.locator("#launch-folder").getAttribute("data-value"), "remote:project");
    }
    assert.equal(await launcher.locator("#launch-folder").getAttribute("data-value"), "remote:project");
    const status = launcher.locator(".launch-hint");
    await status.filter({ hasText: fresh ? "Online" : /Disconnected.*machine can’t be reached/ }).waitFor();
    if (!fresh) {
      assert.ok(writes.slice(beforeOpen).includes("/api/ssh/machines/linux/runtimes/check"),
        "restoring an SSH choice checks the machine in the background");
    }
    await launcher.locator("#launch-runtime").click();
    if (fresh) {
      const viewport = page.viewportSize();
      const signedOut = "Codex isn’t signed in on this machine. Open Settings → Targets to sign in.";
      const missing = "OpenCode isn’t installed on this machine. Install in Settings → Targets.";
      for (const width of [viewport.width, 260]) {
        await page.setViewportSize({ ...viewport, width });
        await checkRuntimeMenu(launcher, [["Claude Code", ""], ["Codex", signedOut], ["OpenCode", missing]],
          [signedOut, missing]);
      }
      await page.setViewportSize(viewport);
    }
    const options = launcher.locator("#launch-runtime-menu [role=option]");
    assert.equal(await options.count(), 3);
    for (const name of ["Codex", "OpenCode"]) {
      assert.equal(await options.filter({ hasText: name }).getAttribute("aria-disabled"), "true");
    }
    await options.filter({ hasText: "Claude Code" }).click();
    await chooseOption(launcher, "#launch-model", "fixture-model");
    const start = launcher.getByRole("button", { name: "Start conversation" });
    await start.click();
    if (!fresh) {
      await launcher.getByText("Lunar is connecting…", { exact: true }).waitFor();
    }
    await launcher.waitFor({ state: "hidden", timeout: 20000 });
    await page.locator(".remote-machine").getByText("lab", { exact: true }).waitFor();
    await page.getByText(cwd, { exact: true }).waitFor();
    await page.getByRole("button", { name: "source", exact: true }).waitFor();
    assert.equal(launches.at(-1).targetId, target.id);
    assert.equal(launches.at(-1).runtime, "claude");
    assert.equal(launches.at(-1).model, "fixture-model");
    assert.equal(launches.at(-1).prompt, prompt);
    assert.equal("folderId" in launches.at(-1), false);
    return runs.get(`remote-${id}`);
  };

  await page.goto(app.url + "/?runtimes=allReady");
  await page.locator(".card-open").first().waitFor();
  assert.deepEqual(writes, [], "fresh startup issues no SSH writes");
  const run = await cardStart(cards[0], "Inspect the fixture", true);
  const source = page.getByRole("button", { name: "source", exact: true });
  await source.press("Enter");
  const viewer = page.getByRole("dialog", { name: "Remote file" });
  await viewer.getByText(cwd + "/README.md", { exact: true }).waitFor();
  assert.equal(await viewer.locator("code").textContent(), "# Fixture\nRead-only source\n");
  assert.equal(await viewer.locator("textarea, [contenteditable=true]").count(), 0);
  await page.keyboard.press("Escape");
  await viewer.waitFor({ state: "hidden" });
  assert.equal(await source.evaluate((node) => node === document.activeElement), true);

  const allow = page.locator(".decision-choices").getByRole("button", { name: "Allow once" });
  assert.ok(await until(() => allow.isEnabled()));
  const input = page.locator(".composer textarea");
  await input.fill("Draft during relay upgrade");
  updating = true;
  await page.locator(".remote-connection").getByText("Updating relay…", { exact: true }).waitFor();
  assert.ok(await until(() => allow.isDisabled()));
  assert.ok(await page.locator(".composer .send").isDisabled());
  assert.ok(await page.getByRole("button", { name: "End session", exact: true }).isDisabled());
  assert.equal(await input.inputValue(), "Draft during relay upgrade");
  assert.deepEqual(answers, []);
  updating = false;
  await page.locator(".remote-connection").getByText("Connected", { exact: true }).waitFor();
  assert.ok(await until(() => allow.isEnabled()));
  assert.equal(await input.inputValue(), "Draft during relay upgrade");
  offline = true;
  await page.locator(".remote-connection").getByText("Target offline", { exact: true }).waitFor();
  assert.ok(await until(() => allow.isDisabled()));
  assert.deepEqual(answers, []);
  assert.equal(await source.isVisible(), true, "synced history remains readable offline");
  assert.deepEqual((await localCards()).results.map(({ id }) => id).sort(), initialBoard);
  await source.click();
  await viewer.getByText("The target is offline. Try again when it’s connected.", { exact: true }).waitFor();
  assert.doesNotMatch(await viewer.innerText(), /RAW SSH OUTPUT/);
  await viewer.press("Escape");
  await viewer.waitFor({ state: "hidden" });

  const queue = page.locator('.input-slot[data-slot="queue"]');
  await input.fill("Original queued text");
  await page.getByRole("button", { name: "Queue", exact: true }).click();
  await queue.getByText("Original queued text", { exact: true }).waitFor();
  await input.fill("Edited queued text");
  await page.getByRole("button", { name: "Replace queued" }).click();
  await queue.getByText("Edited queued text", { exact: true }).waitFor();
  assert.match(await queue.innerText(), /when the target is back/);

  offline = false;
  await allow.click();
  await allow.waitFor({ state: "hidden" });
  assert.deepEqual(answers, [{ outcome: "once" }]);
  // The relay acknowledges the queued text once after the decision clears.
  message(run, "user", run.queue.text);
  Object.assign(run.queue, { state: "delivered", ackSeq: run.events.length });
  await page.locator(".turns").getByText("Edited queued text", { exact: true }).waitFor();
  await queue.waitFor({ state: "hidden" });
  assert.equal(await page.getByText("Edited queued text", { exact: true }).count(), 1);
  assert.equal(await page.getByText("Original queued text", { exact: true }).count(), 0);

  await page.getByRole("button", { name: "End session", exact: true }).click();
  assert.ok(await until(() => page.getByRole("button", { name: "Stop pending", exact: true }).isDisabled()));
  end(run, "stopped");
  await page.waitForURL((url) => url.hash === "");
  await page.goBack();
  await page.locator(".conversation.ended").waitFor();
  await source.waitFor();

  offline = reconnectOnStart = true;
  const beforeReload = writes.length;
  await page.goto(app.url + "/?runtimes=noneInstalled");
  await page.locator(".card-open").first().waitFor();
  assert.equal(writes.length, beforeReload, "startup leaves the idle saved target alone");
  const orphan = await cardStart(cards[1], "Keep a local record");
  assert.equal(writes.slice(beforeReload).filter((path) => path.endsWith("/refresh")).length, 1);
  reconnectOnStart = false;
  offline = true;
  await page.locator(".remote-connection").getByText("Target offline", { exact: true }).waitFor();
  await page.getByRole("button", { name: "End session", exact: true }).click();
  const offer = page.locator("dialog.orphan-session[open]");
  await offer.getByText(/Lunar will retry cleanup/).waitFor();
  await offer.getByRole("button", { name: "No", exact: true }).press("Enter");
  await offer.waitFor({ state: "hidden" });
  assert.equal(orphan.run.state, "ready");
  await page.locator(".end-session").click();
  await offer.getByRole("button", { name: "Yes", exact: true }).click();
  await page.waitForURL((url) => url.hash === "");
  await page.locator(".content").waitFor();
  assert.deepEqual(orphan.orphanDecisions, ["no", "yes"]);
  assert.equal(cleaned, 0);

  await page.goto(app.url + "/?runtimes=noneInstalled");
  await page.locator(".card-open").first().waitFor();
  assert.equal(cleaned, 0);
  const beforeSettings = writes.length;
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  const settings = page.locator("dialog.settings[open]");
  await settings.getByRole("link", { name: "Targets" }).click();
  const refresh = settings.getByRole("button", { name: "Refresh connection for lab" });
  await refresh.waitFor();
  const status = settings.locator(".remote-machine-status");
  await status.getByText("Offline", { exact: true }).waitFor();
  assert.equal(writes.length, beforeSettings, "opening Settings issues no remote writes");
  offline = false;
  await refresh.press("Enter");
  await status.getByText("Online", { exact: true }).waitFor();
  assert.equal(cleaned, 1);
  assert.equal(filesRead, 2);
  assert.equal(launches.length, 2);
  assert.deepEqual((await localCards()).results.map(({ id }) => id).sort(), initialBoard);
  await page.goto(app.url + "/?runtimes=allReady");
  await page.locator(`.card-open[data-id="${cards[0].id}"]`).click();
  await page.getByRole("button", { name: /^Change agent for Claude Code/ }).click();
  const picker = page.locator("dialog.launcher[open]");
  const runtime = picker.locator("#launch-runtime");
  await runtime.click();
  const viewport = page.viewportSize();
  const unsupported = "Unsupported on this relay";
  for (const width of [viewport.width, 260]) {
    await page.setViewportSize({ ...viewport, width });
    await checkRuntimeMenu(picker, [["Codex", ""], ["OpenCode", unsupported]], width === 260 ? [unsupported] : []);
  }
  const runtimeMenu = picker.locator("#launch-runtime-menu");
  const selected = runtimeMenu.getByRole("option", { selected: true });
  assert.equal(await selected.locator(".menu-mark svg").count(), 1);
  assert.equal(await runtimeMenu.getByRole("option", { name: /OpenCode/ }).getAttribute("aria-disabled"), "true");
  await runtimeMenu.press("ArrowDown");
  assert.equal(await runtimeMenu.getAttribute("aria-activedescendant"), await selected.getAttribute("id"));
  await page.setViewportSize(viewport);

  assert.deepEqual(unexpected, []);
  assert.deepEqual(errors, []);
  console.log("SSH conversation browser journey passed: launch, file, decision, offline queue, stop and orphan cleanup");
} finally {
  try {
    await browser?.close();
  } finally {
    try {
      await app?.stop();
    } finally {
      rmSync(root, { recursive: true, force: true });
    }
  }
}

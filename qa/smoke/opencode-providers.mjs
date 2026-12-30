// Run with offline.sh and the private OpenCode 2 binary first on PATH.
import assert from "node:assert/strict";
import { execFileSync, spawn } from "node:child_process";
import { once } from "node:events";
import { copyFileSync, mkdirSync, mkdtempSync, realpathSync, rmSync, symlinkSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";
import { chooseOption, findChrome, processesNaming, reporter, settle, startLunar, stopTmux, tmuxSocket, until } from "./harness.mjs";
import { startStandIn } from "./runtime-stand-in.mjs";

const { check, finish } = reporter();
const expectedVersion = process.env.LUNAR_QA_OPENCODE_VERSION || "2.5.1";
const packageName = "aisdk:@ai-sdk/openai-compatible";
const key = "synthetic-example-key";
const providerCases = {
  plugin: { id: "example-provider", name: "Example Provider", model: "example-model", label: "Example Model", source: "stored" },
  keyed: { id: "keyed-config", name: "Configured Display Name", model: "catalog-12", label: "Searchable Sapphire", source: "config" },
  keyless: { id: "keyless-config", name: "Keyless Config", model: "keyless-model", label: "Keyless Model", source: "config" },
  free: { state: "Signed out" },
  failure: { state: "Sign-in check failed" },
};
const args = process.argv.slice(2);
const cases = args.length ? args : Object.keys(providerCases);
for (const name of cases) {
  assert(Object.hasOwn(providerCases, name) || name === "latest-tools", `unknown provider case: ${name}`);
}
const resolveBin = (name) => realpathSync(execFileSync("/bin/sh", ["-c", 'command -v "$1"', "sh", name], { encoding: "utf8" }).trim());
const opencode = resolveBin("opencode");
const tools = Object.fromEntries(["git", "bdd", "tmux"].map((name) => [name, resolveBin(name)]));

async function storePluginKey(env, cwd) {
  const password = "synthetic-server-password";
  const child = spawn(opencode, ["serve", "--hostname", "127.0.0.1", "--port", "0"], {
    cwd, env: { ...env, OPENCODE_PASSWORD: password }, stdio: ["ignore", "pipe", "pipe"],
  });
  const closed = once(child, "close");
  let stdout = "", stderr = "";
  child.stdout.on("data", (chunk) => { stdout += chunk; });
  child.stderr.on("data", (chunk) => { stderr += chunk; });
  try {
    const listening = () => stdout.match(/^server listening on (http:\/\/127\.0\.0\.1:\d+)$/m)?.[1];
    assert(await until(() => listening() || child.exitCode !== null), "credential server did not listen");
    const base = listening();
    assert(base, stderr);
    const headers = { Authorization: "Basic " + Buffer.from(`opencode:${password}`).toString("base64") };
    const request = (path, init) => fetch(base + "/api" + path, { headers, signal: AbortSignal.timeout(3000), ...init });
    assert(await until(async () => {
      const response = await request("/integration");
      assert(response.ok);
      return (await response.json()).data.some(({ id }) => id === "example-provider");
    }), "credential integration did not load");
    const saved = await request("/integration/example-provider/connect/key", {
      method: "POST", headers: { ...headers, "Content-Type": "application/json" }, body: JSON.stringify({ key }),
    });
    assert(saved.ok, `saving fixture credential returned ${saved.status}`);
  } finally {
    child.kill();
    const force = setTimeout(() => child.kill("SIGKILL"), 3000);
    try { await closed; } finally { clearTimeout(force); }
  }
}

async function journey(browser, name) {
  const latestTools = name === "latest-tools";
  const fixture = latestTools ? providerCases.keyed : providerCases[name];
  const keyed = fixture === providerCases.keyed;
  const work = realpathSync(mkdtempSync(join(tmpdir(), "lunar-oc-providers-")));
  const [bin, home, data, repo, tmp] = ["bin", "home", "data", "repo", "tmp"].map((dir) => join(work, dir));
  let standIn, lunar, context;
  try {
    for (const dir of [bin, home, data, repo, tmp]) mkdirSync(dir);
    for (const [name, path] of Object.entries(tools)) symlinkSync(path, join(bin, name));
    // Leave the version probe real and make only server startup fail.
    if (name === "failure") {
      symlinkSync(opencode, join(bin, "real-opencode"));
      writeFileSync(join(bin, "opencode"), '#!/bin/sh\n[ "$1" != serve ] || exit 23\nexec real-opencode "$@"\n', { mode: 0o700 });
    } else {
      symlinkSync(opencode, join(bin, "opencode"));
    }
    writeFileSync(join(bin, "osascript"), '#!/bin/sh\nprintf "%s/\\n" "$LUNAR_QA_FOLDER"\n', { mode: 0o700 });

    standIn = await startStandIn();
    const env = {
      HOME: home, PATH: `${bin}:/usr/bin:/bin`, TMPDIR: tmp, SHELL: "/bin/sh", TERM: "xterm-256color",
      XDG_CONFIG_HOME: join(home, "config"), XDG_DATA_HOME: join(home, "data"),
      XDG_STATE_HOME: join(home, "state"), XDG_CACHE_HOME: join(home, "cache"),
      OPENCODE_DISABLE_AUTOUPDATE: "1", OPENCODE_DISABLE_MODELS_FETCH: "1",
      LUNAR_QA_FOLDER: repo, LUNAR_QA_MODEL_URL: standIn.modelURL + "/openai/v1",
    };
    const version = execFileSync(opencode, ["--version"], { cwd: repo, env, encoding: "utf8" }).trim();
    assert.equal(version, `opencode v${expectedVersion}`);
    const configDir = join(env.XDG_CONFIG_HOME, "opencode");
    mkdirSync(configDir, { recursive: true });
    const model = (label) => ({ name: label, capabilities: { tools: true }, limit: { context: 32000, output: 2048 } });
    if (name === "plugin") {
      const pluginDir = join(home, "plugin");
      mkdirSync(pluginDir);
      copyFileSync(new URL("./fixtures/opencode-provider.mjs", import.meta.url), join(pluginDir, "index.mjs"));
      writeFileSync(join(pluginDir, "model-url"), env.LUNAR_QA_MODEL_URL);
      writeFileSync(join(configDir, "opencode.json"), JSON.stringify({ plugins: [pluginDir] }));
      await storePluginKey(env, repo);
    } else if (fixture.id) {
      const models = { [fixture.model]: model(fixture.label) };
      if (keyed) {
        for (let i = 1; i <= 11; i++) models[`catalog-${i}`] = model(`Catalog model ${i}`);
      }
      const settings = { baseURL: env.LUNAR_QA_MODEL_URL, ...(keyed && { apiKey: key }) };
      writeFileSync(join(configDir, "opencode.json"), JSON.stringify({
        providers: { [fixture.id]: { name: fixture.name, package: packageName, settings, models } },
        ...(latestTools && { permissions: [
          { action: "opencode_api", resource: "*", effect: "ask" },
          { action: "subagent", resource: "*", effect: "allow" },
        ] }),
      }));
    }

    execFileSync("git", ["init", "-q", repo], { env });
    lunar = await startLunar(data, env);
    const api = async (path, body) => {
      const { token } = await (await fetch(lunar.url + "/api/session")).json();
      const response = await fetch(lunar.url + path, {
        method: body ? "POST" : "GET", headers: { "X-Lunar-Session": token, "Content-Type": "application/json" },
        body: body && JSON.stringify(body), signal: AbortSignal.timeout(20000),
      });
      assert(response.ok, `${path} returned ${response.status}`);
      return response.json();
    };
    context = await browser.newContext();
    const page = await context.newPage();
    const errors = [];
    page.on("pageerror", (error) => errors.push(String(error)));
    await page.goto(lunar.url);
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    const settings = page.locator("dialog.settings[open]");
    const row = settings.locator('.runtime-row[data-id="opencode"]');
    const state = fixture.state ?? "Ready";
    try {
      await row.getByText(state, { exact: true }).waitFor({ timeout: 20000 });
    } catch {
      assert.fail(`expected Settings to show ${state}, got ${await row.innerText()}`);
    }
    check(`${name}: Settings shows ${state}`, true);
    if (!fixture.id) {
      if (name === "free") {
        const catalog = await api("/api/runtimes/opencode/signin");
        assert.equal(catalog.free, true);
        assert.equal(catalog.signedIn, false);
        assert.equal(catalog.providers.length, 0);
      }
      assert.equal(standIn.received.length, 0);
      assert.deepEqual(errors, []);
      return;
    }

    const catalog = await api("/api/runtimes/opencode/signin");
    assert.deepEqual(catalog.providers, [{ id: fixture.id, name: fixture.name, source: fixture.source }]);
    const { slug: project } = await api("/api/projects", { name: "Provider QA" });
    const { id: card } = await api("/api/cards", { project, prompt: "Custom provider journey" });
    await settings.getByRole("button", { name: "Add folder…" }).click();
    await settings.getByText(repo, { exact: true }).waitFor();
    await page.keyboard.press("Escape");
    const openCard = () => page.locator(`.card-open[data-id="${card}"]`).click();
    await openCard();
    const detail = page.locator("dialog.card-detail");
    await detail.getByRole("button", { name: "Refine", exact: true }).click();
    const launcher = page.locator("dialog.launcher");
    await chooseOption(launcher, "#launch-runtime", "opencode");
    const modelKey = `${fixture.id}/${fixture.model}`;
    await launcher.locator("#launch-model").click();
    const menu = launcher.locator("#launch-model-menu");
    const choices = menu.getByRole("option");
    if (keyed) {
      assert((await choices.count()) > 10);
      await launcher.getByRole("combobox", { name: "Search models" }).fill("sapph");
      assert.equal(await choices.count(), 1);
    }
    const option = choices.filter({ hasText: fixture.label });
    assert.equal(await option.getAttribute("data-value"), modelKey);
    await option.click();
    await launcher.locator("#launch-folder").click();
    await launcher.locator("#launch-folder-menu [role=option]").filter({ hasText: repo }).click();
    const first = `First turn for ${name}`;
    await launcher.locator("#launch-prompt").fill(first);
    await launcher.getByRole("button", { name: "Start conversation", exact: true }).click();
    const conversation = page.locator(".conversation");
    await conversation.waitFor();
    const run = await api(`/api/cards/${card}/run`);
    const pane = () => {
      try {
        return execFileSync(tools.tmux, ["-S", tmuxSocket(data), "capture-pane", "-p", "-S", "-100", "-t", `=lunar-${run.id}:`], {
          env, encoding: "utf8", stdio: ["ignore", "pipe", "ignore"],
        }).trimEnd();
      } catch { return "(no pane)"; }
    };
    const idle = () => conversation.locator('.state[data-state="idle"]').first().waitFor({ timeout: 45000 });
    const turns = (text) => standIn.received.filter((turn) => turn.text.includes(text) && !turn.afterTool);
    const replied = async (text, release = false) => {
      if (!await until(() => turns(text).length > 0, 30000)) {
        assert.fail(`stub did not receive "${text}"\n${await conversation.innerText()}\n${pane()}`);
      }
      const [turn] = turns(text);
      assert.equal(turn.model, fixture.model);
      if (name !== "keyless") assert.equal(turn.authorization, `Bearer ${key}`);
      if (release) {
        await conversation.locator(".reading").getByText("Streaming so far", { exact: true }).waitFor({ timeout: 20000 });
        assert.equal(await conversation.locator(".reading").getByText("Unseen reply from opencode.").count(), 0);
        assert(standIn.release, "the model stream ended before the UI showed the partial text");
        standIn.release();
      }
      const reply = release ? "Unseen reply from opencode." : turn.reply;
      assert(reply, "stub did not send a reply");
      await conversation.locator(".reading").getByText(reply, { exact: !release }).waitFor({ timeout: 45000 });
      await idle();
      assert.equal(turns(text).length, 1);
      return turn;
    };
    const say = async (message) => {
      const box = conversation.locator(".composer textarea");
      await box.fill(message);
      assert(await until(() => conversation.locator(".composer .send").isEnabled()));
      await box.press("Enter");
    };
    await replied(first);
    const follow = `Follow-up for ${name}${name === "plugin" ? " STREAM" : ""}`;
    await say(follow);
    await replied(follow, name === "plugin");
    check(`${name}: selected model answered kickoff and follow-up`, true);

    if (latestTools) {
      await say("Check latest permission EXECUTE");
      const decision = conversation.locator(".decision");
      await decision.getByText(/GET \/api\/model/).first().waitFor({ timeout: 30000 });
      await decision.getByRole("button", { name: "Allow once", exact: true }).click();
      assert(await until(() => standIn.received.some(({ afterTool, output }) =>
        afterTool && output.includes("200")), 30000), "execute did not return HTTP 200 after permission");
      await idle();
      assert((await conversation.innerText()).includes("execute"), "the transcript does not identify the execute tool");
      check("latest: execute and its OpenCode API permission appear and can be answered", true);

      await say("Check latest child SUBAGENT");
      assert(await until(() => turns("Reply from the fixture child").length === 1, 30000), "the child did not reach the model");
      assert(await until(() => standIn.received.some(({ text, afterTool }) =>
        afterTool && text.includes("Check latest child")), 30000), "the child result did not reach the parent");
      await idle();
      check("latest: the parent returns idle after the child finishes", true);
    }

    await conversation.getByRole("button", { name: "End session" }).click();
    await page.waitForURL((url) => url.hash === "");
    assert(await until(async () => (await api(`/api/runs/${run.id}/interaction`)).run.state === "ended", 15000));
    if (name === "plugin") {
      await openCard();
      await detail.getByRole("button", { name: /^Resume / }).click();
      await conversation.waitFor();
      await idle();
      const resumed = await api(`/api/cards/${card}/run`);
      assert.notEqual(resumed.id, run.id);
      const message = "Turn after resuming";
      await say(message);
      const turn = await replied(message);
      assert(turn.body.includes(first) && turn.body.includes(follow), "native resume did not preserve source context");
      await conversation.getByRole("button", { name: "End session" }).click();
      assert(await until(async () => (await api(`/api/runs/${resumed.id}/interaction`)).run.state === "ended", 15000));
      check("plugin: native resume continues the conversation on the same model", true);
    }
    assert.deepEqual(errors, []);
  } finally {
    await settle(check, [
      [`${name}: browser context closes`, () => context?.close()],
      [`${name}: Lunar stops`, () => lunar?.stop()],
      [`${name}: isolated tmux stops`, () => stopTmux(data), null],
      [`${name}: stand-in closes`, () => {
        standIn?.model.closeAllConnections();
        if (standIn) return new Promise((resolve) => standIn.model.close(resolve));
      }],
      [`${name}: profile processes exit`, async () => {
        const clean = await until(() => !processesNaming(work).length, 5000);
        for (const pid of processesNaming(work)) {
          try { process.kill(pid, "SIGKILL"); } catch { /* already gone */ }
        }
        assert(clean, "fixture processes required forced cleanup");
      }],
      [`${name}: profile is removed`, () => rmSync(work, { recursive: true, force: true, maxRetries: 5 })],
    ]);
  }
}

const browser = await chromium.launch({ executablePath: findChrome() });
try {
  for (const name of cases) {
    try { await journey(browser, name); } catch (error) { check(name, false, error.stack); }
  }
} finally {
  await browser.close();
}
finish();

// Isolated browser journey. All SSH routes are fulfilled locally.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";
import { chooseOption, findChrome, startLunar, until } from "./harness.mjs";

const work = mkdtempSync(join(tmpdir(), "lunar-remote-add-"));
let app, browser;
try {
  app = await startLunar(join(work, "data"), { HOME: work, PATH: "/usr/bin:/bin" });
  browser = await chromium.launch({ executablePath: findChrome() });
  const page = await browser.newPage();
  const errors = [];
  await page.addInitScript(() => {
    window.openedProviders = [];
    window.open = (url) => { window.openedProviders.push(url); return null; };
    // Deliver the timed and stale controls even after the app aborts their
    // signals, so the assertions exercise response suppression as well.
    const fetch = window.fetch;
    window.fetch = (url, options) => {
      if (String(url).endsWith("/directories/suggest") && /code\/(late|obsolete)/.test(options.body)) {
        return fetch(url, { ...options, signal: undefined });
      }
      return fetch(url, options);
    };
  });
  page.on("pageerror", (error) => errors.push(String(error)));
  page.setDefaultTimeout(5000);
  const stepIDs = ["resolve", "connect", "relay", "directory", "install", "save"];
  const canonical = { user: "dev", host: "lab.example.invalid", port: 2222 };
  const problem = (code, remedy) => ({ code, remedy, detail: "RAW SSH OUTPUT" });
  let ready = false;
  let folders = [];
  let uninstalls = 0;
  let refreshes = 0;
  let showRelayBuilds = false;
  let offline = false;
  let cachedChecking = false;
  let cachedCurrent = true;
  const sshWrites = [];
  let abandons = 0;
  let uninstalled = false;
  let outcome = "missing";
  let starts = 0, cancels = 0, confirms = 0, suggests = 0;
  let setup;
  const heldSuggestions = new Map();
  const target = { id: "t1", machine: "m1", path: "/home/dev/code/app", original: "~/code/app" };
  const longFolder = "third-" + "workspace".repeat(12);
  const third = { id: "t3", machine: "m1", path: `/home/dev/code/${longFolder}`, original: `~/code/${longFolder}` };
  let toolConfirmed = 0, toolPlans = 0, checks = 0, checkAfterFailure = false;
  let change, signIn, signInCancels = 0, signInConfirms = 0;
  let updatePlan, updateFinished = false, releasePlan, updateCancels = 0;
  let claudeVersion = "2.9.0";
  let stale = false;
  let remoteTmux = false;
  let absent = false;
  let staleFolder = false;
  let holdFolder = false;
  let holdReadiness = false, releaseReadiness;
  let launcherRefreshes = 0, reconnectFromLauncher = false;
  let releaseFolder;
  let model = "claude-01";
  let confirmModels = true;
  let secondMachineTarget = false;
  let secondMachineClaudeReady = true;
  let secondMachineEfforts = ["low", "high"];
  const signedIn = new Set();
  const identity = { machine: "m1", destination: "lab", canonical };
  const otherIdentity = { ...identity, machine: "m2", destination: "other" };
  const readiness = (machine = identity, efforts = ["low", "high"], authorized = signedIn) => ({ ...machine, current: true, found: {
    tools: [!remoteTmux && refreshes < 2 ? { id: "tmux", state: "missing" } : { id: "tmux", state: "ready", version: "3.4" }],
    runtimes: ["claude", "codex", "opencode"].map((id) => ({
      id, state: authorized.has(id) ? "ready" : "signed_out",
      version: { claude: claudeVersion, codex: "0.174.0", opencode: "2.9.0" }[id],
      models: confirmModels
        ? { state: "ready", items: [{ id: model, name: "Remote model", efforts, defaultEffort: efforts.at(-1) }] }
        : { state: "not_checked" },
    })),
  } });
  const provider = {
    claude: { kind: "input", question: "claude-code", masked: true, label: "Authorization code", url: "https://claude.ai/oauth/authorize" },
    codex: { kind: "browser", code: "TEST-12345", url: "https://auth.openai.com/codex/device" },
    opencode: { kind: "choice", question: "provider", choices: [{ label: "Fixture provider", action: "fixture" }] },
  };
  const savedMachine = () => ({ id: "m1", destination: "lab", canonical,
    state: offline ? "disconnected" : "reachable", connected: !offline, arch: "amd64", relayVersion: "1.2.3",
    ...(showRelayBuilds ? {
      relayBuild: (refreshes < 2 ? "a" : "b").repeat(64),
      expectedRelayVersion: "1.2.3", expectedRelayBuild: "b".repeat(64),
      ...(refreshes < 2 ? { upgradePending: true, upgradeReason: "handover_busy" } : {}),
    } : {}),
    lastCheck: "2026-01-02T03:04:05Z", ...(offline ? { problem: problem("authentication", "open_terminal") } : {}),
    targets: folders, launch: { allowed: true }, consent: { relay: { granted: !uninstalled } }, uninstallToken: "fixture-uninstall",
    ...(uninstalled ? { uninstall: "done" } : {}),
  });
  await page.route("**/api/ssh/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    if (route.request().method() !== "GET") sshWrites.push(path);
    const send = (json, status = 200) => route.fulfill({ json, status });
    const body = () => route.request().postDataJSON();
    const method = path.match(/^\/api\/ssh\/machines\/m1\/runtimes\/(claude|codex|opencode)\/signin$/);
    if (method) {
      const runtime = method[1];
      const action = `${runtime}.fixture`;
      const disclosure = "Your code or key will be sent to dev@lab.example.invalid.";
      if (route.request().method() === "GET") return send({ ...identity, runtime, disclosure,
        methods: [{ action, label: "Use fixture sign-in" }, { action: "terminal", label: "Use a terminal" }] });
      assert.ok([action, "terminal"].includes(body().action));
      signIn = { ...identity, id: `s-${runtime}`, runtime, disclosure, state: "confirm" };
      if (body().action === "terminal") Object.assign(signIn, { state: "manual",
        terminal: { connect: "ssh -L 1455:localhost:1455 lab", run: "codex login" } });
      return send({ ...signIn, nonce: "sign-in-fixture" }, 201);
    }
    if (path.startsWith("/api/ssh/signins/")) {
      const [, , , , id, suffix] = path.split("/");
      assert.equal(id, signIn.id);
      if (suffix === "confirm") {
        assert.deepEqual(body(), { nonce: "sign-in-fixture" });
        signInConfirms++;
        if (stale) return send({ error: "stale_profile" }, 409);
        signIn = { ...signIn, state: "running", event: provider[signIn.runtime] };
      } else if (suffix === "input") {
        assert.deepEqual(body(), { nonce: "sign-in-fixture", question: signIn.event.question,
          value: signIn.runtime === "claude" ? "fixture-authorization-code" : "fixture" });
        if (signIn.runtime === "claude") {
          signedIn.add(signIn.runtime);
          signIn = { ...signIn, state: "done", event: { kind: "success" } };
        } else signIn = { ...signIn, state: "failed", event: { kind: "failure", reason: "timeout", detail: "Sign-in timed out." } };
        return send(undefined, 204);
      } else if (suffix === "cancel") {
        signInCancels++;
        assert.deepEqual(body(), { nonce: "sign-in-fixture" });
        signIn = { ...signIn, state: "cancelled", event: null };
      }
      return send(signIn);
    }
    switch (path) {
      case "/api/ssh/aliases": return send({ aliases: ["lab", "lab-two"] });
      case "/api/ssh/machines":
        return send({ machines: ready ? [savedMachine(),
          { id: "m2", destination: "other", state: "reachable", connected: true,
            ...(secondMachineTarget ? { canonical, launch: { allowed: true },
              targets: [{ id: "t4", machine: "m2", path: "/home/dev/code/other" }] } : {}) }] : [] });
      case "/api/ssh/machines/m2/runtimes":
      case "/api/ssh/machines/m2/runtimes/check":
        return send(readiness(otherIdentity, secondMachineEfforts, new Set(secondMachineClaudeReady ? ["claude", "codex"] : ["codex"])));
      case "/api/ssh/machines/m2/folders/t4/check":
        return send(undefined, 204);
      case "/api/ssh/machines/m1/refresh":
        offline = reconnectFromLauncher ? ++launcherRefreshes === 1 : ++refreshes === 1;
        return send(savedMachine());
      case "/api/ssh/machines/m1":
        assert.equal(route.request().method(), "DELETE");
        return send({ error: "orphan_cleanup_pending" }, 409);
      case "/api/ssh/machines/m1/abandon-cleanup":
        abandons++;
        return send({});
      case "/api/ssh/machines/m1/folders/t1":
      case "/api/ssh/machines/m1/folders/t2":
      case "/api/ssh/machines/m1/folders/t3":
        assert.equal(route.request().method(), "DELETE");
        folders = folders.filter((folder) => !path.endsWith("/" + folder.id));
        return send({});
      case "/api/ssh/machines/m1/uninstall":
        assert.deepEqual(route.request().postDataJSON(), { confirmed: true, token: "fixture-uninstall" });
        if (++uninstalls === 1) return send({ error: "uninstall_busy" }, 409);
        if (uninstalls === 2) return send({ error: "unreachable" }, 502);
        uninstalled = true;
        return send({});
      case "/api/ssh/machines/m1/directories/suggest":
        suggests++;
        if (heldSuggestions.has(body().prefix)) {
          heldSuggestions.get(body().prefix)(() => send({ names: [body().prefix.split("/").at(-1) + "-reply"] }));
          return;
        }
        return send({ names: ["app", "app-two"] });
      case "/api/ssh/setups": {
        starts++;
        const { destination, directory } = route.request().postDataJSON();
        if (!destination) return send({ error: "invalid_destination", reason: "empty" }, 400);
        if (destination.startsWith("-")) return send({ error: "invalid_destination", reason: "option" }, 400);
        if (!directory) return send({ error: "invalid_directory", reason: "empty" }, 400);
        setup = { id: "s1", machine: "m1", destination, directory, canonical, state: "testing",
          steps: stepIDs.map((id, index) => ({ id, status: ["ok", "running"][index] ?? "pending" })) };
        return send(setup, 201);
      }
      case "/api/ssh/setups/s1":
        if (outcome === "gone") return send({ error: "setup_not_found" }, 404);
        if (outcome === "missing") return send({ ...setup, state: "failed", problem: problem("directory_absent", "edit_directory") });
        if (outcome === "mfa") return send({ ...setup, state: "failed", problem: problem("authentication", "open_terminal") });
        setup.steps = stepIDs.map((id, index) => ({ id, status: index < 4 ? "ok" : "pending" }));
        return send({ ...setup, state: "confirm", confirm: { token: "fixture", relay: { arch: "amd64" }, board: true } });
      case "/api/ssh/setups/s1/cancel":
        cancels++;
        return send({ ...setup, state: "cancelled" });
      case "/api/ssh/setups/s1/confirm":
        confirms++;
        if (setup.directory === third.original) {
          assert.equal(setup.destination, "lab");
          assert.deepEqual(body(), { token: "fixture", relay: true, board: false });
          folders.push(third);
        } else {
          assert.deepEqual(body(), { token: "fixture", relay: true, board: true });
          folders = [target, { id: "t2", machine: "m1", path: "/home/dev/code/second" }];
        }
        const steps = setup.steps.map((step) => ({ ...step, status: "ok" }));
        return send({ ...setup, steps, state: "done", target: setup.directory === third.original ? third : target });
      case "/api/ssh/machines/m1/folders/t1/check":
        if (staleFolder) return send({ error: "stale_profile" }, 409);
        return absent ? send({ error: "remote_directory_unavailable" }, 422) : send(undefined, 204);
      case "/api/ssh/machines/m1/folders/t2/check":
        if (holdFolder) {
          releaseFolder = () => send({ error: "remote_directory_unavailable" }, 422).catch(() => {});
          return;
        }
        return send(undefined, 204);
      case "/api/ssh/machines/m1/runtimes":
        return send({ ...readiness(), current: cachedCurrent, checking: cachedChecking });
      case "/api/ssh/machines/m1/runtimes/check":
        checks++;
        if (toolConfirmed) checkAfterFailure = true;
        if (offline && reconnectFromLauncher) return send({ error: "remote_unreachable" }, 503);
        if (holdReadiness) {
          releaseReadiness = () => send(readiness());
          return;
        }
        return send(readiness());
      case "/api/ssh/machines/m1/changes":
        if (body().tool === "claude") {
          const packageName = "@anthropic-ai/claude-code";
          change = { ...identity, id: "update-1", state: "confirm", confirm: { token: "update-fixture" }, plan: {
            tool: "claude", action: "update", package: packageName, method: "npm", scope: "user",
            source: "npm registry", prefix: "/home/dev/.local", version: claudeVersion, target: "2.9.1",
            ...(updatePlan === "current" ? {} : { packages: [
              { name: packageName, version: "2.9.1", arch: "all" },
              ...(updatePlan === "extra" ? [{ name: "another-package", version: "1.0", arch: "all" }] : []),
            ] }),
          } };
          if (updatePlan === "current") {
            change = { ...change, state: "current", confirm: null, plan: { ...change.plan, action: "none" } };
          }
          if (updatePlan === "held") {
            releasePlan = () => send(change, 201);
            return;
          }
          return send(change, 201);
        }
        assert.deepEqual(body(), { tool: "tmux" });
        toolPlans++;
        change = { ...identity, id: "change-1", state: "confirm", confirm: { token: "change-fixture" }, plan: {
          tool: "tmux", action: "install", package: "tmux", method: "apt", scope: "system",
          system: { name: "Ubuntu 24.04", host: "lab", user: "dev" },
          packages: [{ name: "tmux", version: "3.4-1", arch: "arm64" }], commands: ["apt-get install tmux=3.4-1"],
        } };
        if (toolPlans === 2) Object.assign(change, { state: "manual", confirm: null,
          guidance: "This needs administrator rights on the machine." });
        return send(change, 201);
      case "/api/ssh/changes/update-1/confirm":
        assert.deepEqual(body(), { token: "update-fixture" });
        toolConfirmed++;
        return send({ ...change, state: "running", confirm: null });
      case "/api/ssh/changes/update-1/cancel":
        updateCancels++;
        return send({ ...change, state: "cancelled", confirm: null });
      case "/api/ssh/changes/update-1":
        if (!updateFinished) return send({ ...change, state: "running", confirm: null });
        claudeVersion = change.plan.target;
        return send({ ...change, state: "done", confirm: null, result: { outcome: "changed", after: claudeVersion } });
      case "/api/ssh/changes/change-1/confirm":
        assert.deepEqual(body(), { token: "change-fixture" });
        toolConfirmed++;
        return send({ ...change, state: "running", confirm: null });
      case "/api/ssh/changes/change-1":
        return send({ ...change, state: "failed", confirm: null, problem: problem("change_failed", "fix_machine"),
          guidance: "Check write permissions on the machine." });
      default: throw new Error(`Unexpected fixture route ${path}`);
    }
  });

  const token = (await (await fetch(app.url + "/api/session")).json()).token;
  const post = async (path, body) => (await fetch(app.url + path, { method: "POST",
    headers: { "X-Lunar-Session": token, "Content-Type": "application/json" }, body: JSON.stringify(body) })).json();
  const project = await post("/api/projects", { name: "Fixture" });
  const card = await post("/api/cards", { project: project.slug, prompt: "Remote dialog fixture" });
  await page.goto(app.url + "/?runtimes=newerClaude&hold");
  const settings = page.locator("dialog.settings[open]");
  if (!await settings.isVisible()) await page.getByRole("button", { name: "Settings", exact: true }).click();
  await settings.getByRole("link", { name: "Targets" }).click();
  const entry = settings.getByRole("button", { name: "Add remote target…" });
  await entry.click();

  const dialog = page.locator("dialog.remote-add-target[open]");
  const ssh = dialog.getByRole("textbox", { name: "SSH target" });
  const dir = dialog.getByRole("textbox", { name: "Working directory" });
  const test = dialog.getByRole("button", { name: /^(Add|Try again)$/ });
  const focused = (locator) => locator.evaluate((node) => node === document.activeElement);
  const fill = (locator, value) => locator.fill(value);
  const text = (value) => dialog.getByText(value, { exact: false }).first().waitFor();
  const targetAddress = async (scope) => {
    const machine = scope.locator(".remote-target-box .remote-machine");
    await machine.waitFor();
    assert.equal(await machine.textContent(), "dev@lab.example.invalid:2222");
  };
  const readyHeading = dialog.getByRole("heading", { name: "Remote target added", exact: true });
  const readyCopy = dialog.locator(".remote-added p");
  const announcement = dialog.locator('.visually-hidden[role="status"]');
  assert.equal(await dialog.locator("input").count(), 2);
  assert.equal(await focused(ssh), true);
  await test.focus();
  for (const input of [ssh, dir]) {
    const { id, width, color } = await input.evaluate((node) => {
      const style = getComputedStyle(node);
      return { id: node.id, width: style.borderTopWidth, color: style.borderTopColor };
    });
    assert.equal(await focused(input), false, `${id} should be unfocused`);
    assert.ok(parseFloat(width) > 0, `${id} should have a non-zero border`);
    assert.doesNotMatch(color, /^(transparent|rgba\(.*?, 0\))$/, `${id} should have a visible border`);
  }
  await fill(ssh, "la");
  await text("lab");
  assert.equal(await dialog.locator("[role=listbox], datalist, select").count(), 0);
  await ssh.dispatchEvent("compositionstart");
  await ssh.evaluate((node) => {
    node.dispatchEvent(new KeyboardEvent("keydown", { key: "Tab", isComposing: true, bubbles: true, cancelable: true }));
    node.dispatchEvent(new KeyboardEvent("keydown", { key: "Escape", isComposing: true, bubbles: true, cancelable: true }));
  });
  assert.equal(await ssh.inputValue(), "la");
  assert.equal(await dialog.isVisible(), true);
  await ssh.dispatchEvent("compositionend");
  await ssh.press("Tab");
  assert.equal(await ssh.inputValue(), "lab");
  assert.equal(await focused(ssh), true);
  await ssh.press("Tab");
  assert.equal(await focused(dir), true);
  await fill(dir, "~/code/a");
  assert.deepEqual([starts, suggests], [0, 0]);
  await fill(ssh, "lab-t");
  await ssh.press("Tab");
  assert.equal(await ssh.inputValue(), "lab-two");
  await fill(dir, "~/code/another");
  assert.deepEqual(sshWrites, [], "switching between fresh aliases does not contact either host");
  await fill(dir, "~/code/a");
  await dir.press("Escape");
  await dialog.waitFor({ state: "hidden" });
  assert.equal(await focused(entry), true);
  await entry.click();
  assert.equal(await dir.inputValue(), "~/code/a");

  await fill(ssh, "");
  await test.click();
  await text("Enter an SSH alias or user@hostname.");
  assert.equal(await ssh.getAttribute("aria-invalid"), "true");
  await fill(ssh, "-invalid");
  await test.click();
  await text("can’t start with a dash");
  await fill(ssh, "dev@lab.example.invalid");
  await fill(dir, "");
  await test.click();
  await text("Enter a directory on the machine.");
  assert.equal(await dir.getAttribute("aria-invalid"), "true");
  await fill(dir, "~/code/a");
  outcome = "gone";
  await test.click();
  await text("This setup has ended. Start it again.");
  assert.equal(await dialog.getByRole("button", { name: "Check setup status" }).count(), 0);
  outcome = "missing";
  await test.click();
  await text("Choose an existing directory before saving or launching.");
  assert.equal(await dir.getAttribute("aria-invalid"), "true");
  assert.equal(await dialog.getByRole("button", { name: /save|create directory|mkdir/i }).count(), 0);
  outcome = "mfa";
  await test.click();
  await text("complete any sign-in or MFA prompts");
  await text("ssh dev@lab.example.invalid");
  assert.equal((await dialog.innerText()).includes("RAW SSH OUTPUT"), false);
  outcome = "confirm";
  await test.click();
  await dialog.getByRole("button", { name: "Allow and add" }).waitFor();
  await targetAddress(dialog);
  await text("Agents can read, edit and delete any card in this profile.");
  await text("needs your OK");
  const cancelled = page.waitForResponse((r) => r.url().endsWith("/cancel"));
  await dialog.getByRole("button", { name: "Cancel", exact: true }).click();
  await cancelled;
  assert.deepEqual([cancels, confirms], [1, 0]);

  await settings.getByRole("button", { name: "Close", exact: true }).click();
  await page.locator(`.card-open[data-id="${card.id}"]`).click();
  await page.getByRole("button", { name: "Refine", exact: true }).click();
  const launcher = page.locator("dialog.launcher[open]");
  const prompt = launcher.locator("#launch-prompt");
  await prompt.fill("Keep this launch draft");
  ready = true;
  const listed = page.waitForResponse((r) => r.url().endsWith("/api/ssh/machines"));
  await chooseOption(launcher, "#launch-folder", "add-remote");
  await listed;
  assert.equal(await ssh.inputValue(), "dev@lab.example.invalid");
  await fill(ssh, "lab");
  const ghost = dialog.locator(".remote-ghost").last();
  await dir.evaluate((input) => {
    const ghost = input.parentElement.querySelector(".remote-ghost");
    let typed;
    window.directoryCompletions = [];
    input.addEventListener("input", (event) => { typed = event.timeStamp; }, { capture: true });
    new MutationObserver(() => {
      if (ghost.textContent && ghost.getClientRects().length && getComputedStyle(ghost).visibility === "visible") {
        window.directoryCompletions.push({ text: ghost.textContent, ms: performance.now() - typed });
      }
    }).observe(ghost, { childList: true, subtree: true });
  });
  await fill(dir, "~/code/a");
  await dialog.getByText("~/code/app", { exact: true }).waitFor();
  const [sample] = await page.evaluate(() => window.directoryCompletions);
  assert.equal(sample.text, "~/code/app");
  assert.ok(sample.ms < 200, `input to visible suggestion took ${sample.ms} ms`);
  console.log(`Directory input to visible suggestion: ${sample.ms.toFixed(1)} ms (<200 ms)`);
  const beforeAccept = suggests;
  const repeat = page.waitForRequest((r) => r.url().endsWith("/directories/suggest"), { timeout: 300 })
    .then(() => true, (error) => {
      if (error.name !== "TimeoutError") throw error;
      return false;
    });
  await dir.press("Tab");
  assert.equal(await dir.inputValue(), "~/code/app");
  assert.equal(await focused(dir), true);
  assert.equal(await repeat, false);
  assert.equal(await ghost.textContent(), "");
  await dir.press("Tab");
  assert.equal(await focused(dialog.getByRole("button", { name: "Cancel", exact: true })), true);
  assert.equal(await dir.inputValue(), "~/code/app");
  assert.equal(suggests, beforeAccept);
  const holdSuggestion = async (prefix) => {
    const held = new Promise((resolve) => heldSuggestions.set(prefix, resolve));
    const requested = page.waitForRequest((r) =>
      r.url().endsWith("/directories/suggest") && r.postDataJSON().prefix === prefix);
    await fill(dir, prefix);
    await requested;
    return held;
  };
  const releaseSuggestion = async (prefix, release) => {
    const arrived = page.waitForResponse((r) => r.url().endsWith("/directories/suggest") && r.request().postDataJSON().prefix === prefix);
    await release();
    heldSuggestions.delete(prefix);
    assert.equal(await (await arrived).finished(), null);
    await page.evaluate(() => new Promise((done) => requestAnimationFrame(() => requestAnimationFrame(done))));
  };
  const lateReply = await holdSuggestion("~/code/late");
  const late = await page.evaluate(() => performance.now());
  await page.waitForFunction((start) => performance.now() - start >= 210, late);
  await releaseSuggestion("~/code/late", lateReply);
  assert.equal(await ghost.textContent(), "");
  const obsolete = await holdSuggestion("~/code/obsolete");
  await fill(ssh, "manual@lab.example.invalid");
  await dir.focus();
  await releaseSuggestion("~/code/obsolete", obsolete);
  assert.equal(await ghost.textContent(), "");
  assert.deepEqual(await page.evaluate(() => window.directoryCompletions.map(({ text }) => text)), ["~/code/app"]);
  await fill(ssh, "lab");
  await fill(dir, "~/code/app");
  await test.evaluate((node) => { node.click(); node.click(); });
  const grant = dialog.getByRole("button", { name: "Allow and add" });
  await grant.waitFor();
  await targetAddress(dialog);
  await grant.evaluate((node) => { node.click(); node.click(); });
  await readyHeading.waitFor();
  await targetAddress(dialog);
  assert.equal(await readyCopy.count(), 0);
  assert.equal(await dialog.getByText("Agents can now work in", { exact: false }).count(), 0);
  assert.equal(await dialog.getByText("dev@lab.example.invalid:2222", { exact: true }).count(), 1);
  assert.equal(await dialog.getByText(target.path, { exact: true }).count(), 1);
  assert.equal(await dialog.locator(".remote-target-directory").textContent(), target.path);
  assert.equal(await announcement.textContent(), `Registered ${target.path}.`);
  const summary = dialog.getByRole("button", { name: "6 connection checks passed" });
  assert.equal(await summary.getAttribute("aria-expanded"), "false");
  await summary.press("Enter");
  assert.equal(await summary.getAttribute("aria-expanded"), "true");
  await text("x86_64");
  await summary.press("Enter");
  await text("Not installed");
  await text("Signed out");
  const actionDialog = page.locator("dialog.remote-setup[open]");
  const actionText = (value) => actionDialog.getByText(value, { exact: false }).first().waitFor();
  const actionButton = (name) => actionDialog.locator(":scope > .remote-actions")
    .getByRole("button", { name, exact: true });
  const signInButton = (name) => actionDialog.getByRole("button", { name, exact: true });
  const install = dialog.getByRole("button", { name: "Install tmux" });
  await install.press("Enter");
  await targetAddress(actionDialog);
  await actionText("tmux (arm64) · 3.4-1");
  await actionText("System-wide");
  assert.equal(toolConfirmed, 0);
  await actionButton("Confirm installation").evaluate((node) => { node.click(); node.click(); });
  await actionText("Check write permissions on the machine.");
  assert.equal(toolConfirmed, 1);
  await actionButton("Check readiness again").press("Enter");
  await install.waitFor();
  assert.equal(checkAfterFailure, true);
  await install.press("Enter");
  await actionText("This needs administrator rights");
  await actionText("apt-get install tmux=3.4-1");
  await actionButton("Close").press("Enter");
  assert.equal(await focused(install), true);

  async function prepareSignIn(panel, name, method = "Use fixture sign-in") {
    await panel.getByRole("button", { name: `Sign in ${name}`, exact: true }).click();
    await signInButton(method).click();
    await actionText("Your code or key will be sent to dev@lab.example.invalid.");
    await targetAddress(actionDialog);
  }

  await prepareSignIn(dialog, "Claude Code");
  await actionButton("Confirm sign-in").press("Enter");
  const code = actionDialog.getByLabel("Authorization code");
  await code.waitFor();
  assert.equal(await code.getAttribute("type"), "password");
  await code.fill("fixture-authorization-code");
  await code.press("Enter");
  await actionText("Signed in on the machine.");
  await actionButton("Close").click();
  assert.equal(await dialog.getByRole("button", { name: "Sign in Claude Code" }).count(), 0);

  const update = dialog.getByRole("button", { name: "Update Claude Code", exact: true });
  const checkUpdate = (scope) => scope.getByRole("button", { name: "Check and update Claude Code", exact: true });
  const setLocalRuntimes = (fixture) => page.evaluate((name) => {
    window.__runtimes.set(name);
    window.dispatchEvent(new Event("focus"));
  }, fixture);
  const claudeRow = dialog.locator('.remote-readiness li[data-id="claude"]');
  const upToDate = claudeRow.getByRole("button", { name: "Up to date" });
  const checkAgain = dialog.getByRole("button", { name: "Check again", exact: true });
  const viewSetup = dialog.getByRole("button", { name: "View Claude Code setup" });

  const wideViewport = page.viewportSize();
  const fitsWidth = (locator) => locator.evaluate((node) => node.scrollWidth <= node.clientWidth);
  await page.setViewportSize({ width: 360, height: 700 });
  await page.emulateMedia({ reducedMotion: "reduce" });
  await dialog.getByRole("heading", { name: "Tools on this machine" }).waitFor();
  assert.equal(await fitsWidth(dialog.locator(".remote-readiness")), true);
  assert.equal(await claudeRow.getByRole("button").count(), 0, "no update before the first local check finishes");
  await page.evaluate(() => window.__runtimes.release());
  await update.waitFor();
  assert.equal(await dialog.getByRole("button", { name: /update Codex$/i }).count(), 0, "equal local and remote versions");
  assert.equal(await dialog.getByRole("button", { name: /update OpenCode$/i }).count(), 0, "newer remote version");
  updatePlan = "held";
  await update.press("Enter");
  await actionText("Checking Claude Code…");
  assert.equal(await actionDialog.locator('.remote-check-mark[data-status="running"]').evaluate((node) =>
    getComputedStyle(node).animationName), "none");
  assert.equal(await claudeRow.getByRole("status", { includeHidden: true }).textContent(), "Checking…");
  assert.ok(await until(() => releasePlan), "the plan request is pending");
  await actionButton("Cancel").press("Enter");
  await actionDialog.waitFor({ state: "hidden" });
  await releasePlan();
  assert.ok(await until(() => updateCancels === 1), "closing during preparation cancels the plan");
  await update.waitFor();
  assert.equal(toolConfirmed, 1);

  updatePlan = "extra";
  await update.click();
  const confirmUpdate = actionButton("Confirm update");
  await confirmUpdate.waitFor();
  await targetAddress(actionDialog);
  await actionText("another-package (all) · 1.0");
  await actionText("/home/dev/.local");
  await actionText("npm registry");
  assert.equal(await fitsWidth(actionDialog.locator(".remote-setup-body")), true);
  assert.equal(toolConfirmed, 1);
  await actionButton("Cancel").click();
  assert.ok(await until(() => updateCancels === 2), "the plan with another package was cancelled");
  await update.waitFor();

  updatePlan = "direct";
  await update.click();
  await actionText("Updating Claude Code…");
  assert.equal(await confirmUpdate.count(), 0);
  assert.equal(await actionDialog.locator(".dialog-strip .close").isVisible(), false);
  assert.equal(toolConfirmed, 2);
  await actionButton("Close").click();
  await actionDialog.waitFor({ state: "hidden" });
  assert.ok(await until(() => focused(viewSetup)), "closing a running update focuses View setup");
  assert.equal(await claudeRow.getByRole("status", { includeHidden: true }).textContent(), "Updating…");
  await viewSetup.press("Enter");
  await actionText("Updating Claude Code…");
  updateFinished = true;
  await actionText("Claude Code is on 2.9.1");
  await actionText("Updated and checked on lab.");
  assert.equal(await fitsWidth(actionDialog), true);
  await actionDialog.locator(".dialog-strip").getByRole("button", { name: "Close" }).click();
  await upToDate.waitFor();
  assert.equal(await upToDate.isDisabled(), true);
  assert.ok(await until(() => focused(checkAgain)), "closing a finished update focuses Check again");
  assert.equal(toolConfirmed, 2);
  await checkAgain.press("Enter");
  await update.waitFor();
  assert.equal(await upToDate.count(), 0);

  updatePlan = "current";
  await update.click();
  await actionText("Claude Code is already up to date.");
  await actionButton("Close").click();
  await upToDate.waitFor();
  assert.equal(toolConfirmed, 2);
  await setLocalRuntimes("noneInstalled");
  await dialog.getByRole("button", { name: "Check and update Codex", exact: true }).waitFor();
  assert.equal(await upToDate.isVisible(), true, "a local version change keeps the completed state");
  assert.equal(await checkUpdate(dialog).count(), 0);
  await checkAgain.click();
  await checkUpdate(dialog).waitFor();
  assert.equal(await upToDate.count(), 0);
  await checkUpdate(dialog).press("Enter");
  await actionText("Claude Code is already up to date.");
  await actionButton("Close").press("Enter");
  await upToDate.waitFor();
  assert.equal(await upToDate.isDisabled(), true);
  assert.equal(toolConfirmed, 2);
  await checkAgain.press("Enter");
  await checkUpdate(dialog).waitFor();
  assert.equal(await upToDate.count(), 0);
  await checkUpdate(dialog).focus();
  await setLocalRuntimes("newerClaude");
  await update.waitFor();
  assert.ok(await focused(update), "changing an update label keeps focus");
  await page.setViewportSize(wideViewport);
  await page.emulateMedia({ reducedMotion: "no-preference" });

  assert.deepEqual([starts, confirms], [8, 1]);
  await dialog.getByRole("button", { name: "Done", exact: true }).click();
  await dialog.waitFor({ state: "hidden" });
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  assert.equal(await focused(launcher.locator("#launch-folder")), true);
  assert.equal(await launcher.locator("#launch-folder").getAttribute("data-value"), "remote:t1");
  assert.equal(await launcher.getByRole("button", { name: "Start conversation" }).isDisabled(), true);
  await launcher.press("Escape");
  await launcher.waitFor({ state: "hidden" });
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await settings.getByRole("link", { name: "Targets" }).click();
  const hostRow = settings.locator('.remote-folder-row[data-id="m1"]');
  const hostToggle = hostRow.getByRole("button", { name: "lab", exact: true });
  const details = hostRow.locator(".remote-machine-details");
  assert.equal(await details.isVisible(), false);
  await hostToggle.press("Enter");
  assert.equal(await details.locator('dt:text-is("SSH destination") + dd').textContent(),
    "dev@lab.example.invalid:2222");
  await details.getByText("/home/dev/code/second", { exact: true }).waitFor();
  const settingsUpdate = details.getByRole("button", { name: "Update Claude Code", exact: true });
  await settingsUpdate.waitFor();
  assert.equal(await details.getByRole("heading", { name: "Tools on this machine" }).count(), 0);
  assert.equal(await details.evaluate((node) => getComputedStyle(node).borderTopWidth), "1px");
  await settingsUpdate.focus();
  await setLocalRuntimes("noneInstalled");
  await checkUpdate(details).waitFor();
  assert.ok(await focused(checkUpdate(details)), "Settings keeps focus when the update label changes");
  await setLocalRuntimes("allReady");
  await checkUpdate(details).waitFor({ state: "detached" });
  assert.ok(await focused(hostToggle), "Settings focuses the machine when the action disappears");
  assert.equal(await settingsUpdate.count(), 0);
  await setLocalRuntimes("newerClaude");
  await settingsUpdate.waitFor();
  await setLocalRuntimes("unavailableFixture");
  await settings.getByText("Couldn’t check your runtimes. Check again to continue.", { exact: true }).waitFor();
  assert.equal(await settingsUpdate.isVisible(), true, "a failed local refresh keeps the last local versions");
  await setLocalRuntimes("newerClaude");
  await settings.getByText("Couldn’t check your runtimes. Check again to continue.", { exact: true }).waitFor({ state: "hidden" });
  assert.equal(await hostRow.getByRole("button", { name: "Check again", exact: true }).count(), 0);
  assert.equal(await hostRow.getByRole("button", { name: "Sign in Claude Code" }).count(), 0);
  assert.equal(await settings.locator('.remote-folder-row[data-id="m2"] .remote-readiness').count(), 0);

  await prepareSignIn(hostRow, "Codex", "Use a terminal");
  await actionText("ssh -L 1455:localhost:1455 lab");
  await actionText("codex login");
  await actionButton("Close").click();
  await prepareSignIn(hostRow, "Codex");
  await actionButton("Confirm sign-in").click();
  await actionText("TEST-12345");
  assert.equal(await actionDialog.getByRole("link", { name: "Open provider page" }).getAttribute("href"),
    "https://auth.openai.com/codex/device");
  await actionButton("Cancel").press("Escape");
  await actionDialog.waitFor({ state: "hidden" });
  await hostRow.getByRole("button", { name: "Sign in Codex" }).waitFor();
  assert.equal(signInCancels, 1);
  assert.equal(await page.getByText("TEST-12345").count(), 0);

  await prepareSignIn(hostRow, "OpenCode");
  await actionButton("Confirm sign-in").click();
  await signInButton("Fixture provider").press("Enter");
  await actionText("Sign-in timed out.");
  await actionButton("Close").click();
  assert.deepEqual(await page.evaluate(() => window.openedProviders),
    ["https://claude.ai/oauth/authorize", "https://auth.openai.com/codex/device"]);

  await prepareSignIn(hostRow, "Codex");
  stale = true;
  await actionButton("Confirm sign-in").click();
  await actionDialog.waitFor({ state: "hidden" });
  assert.equal(await page.getByText("TEST-12345").count(), 0);
  assert.deepEqual([toolPlans, toolConfirmed, signInConfirms], [2, 2, 4]);
  assert.ok(checks >= 2);

  const start = launcher.getByRole("button", { name: "Start conversation" });
  const openLauncher = async () => {
    await page.locator(`.card-open[data-id="${card.id}"]`).click();
    await page.getByRole("button", { name: "Refine", exact: true }).click();
    assert.ok(await until(() => prompt.isEditable()));
  };
  const launches = [];
  await page.route(`**/api/cards/${card.id}/run`, async (route) => {
    if (route.request().method() !== "POST") return route.fallback();
    launches.push(route.request().postDataJSON());
    await route.fulfill(absent
      ? { status: 422, json: { error: "remote_directory_unavailable" } }
      : { status: 409, json: { error: "mode_changed" } });
  });
  await page.route("**/api/settings", async (route) => {
    const response = await route.fetch();
    const data = await response.json();
    await route.fulfill({ json: { ...data, permissionMode: "yolo",
      folders: [
        { id: 42, name: "Local fixture", path: "/fixture/local", available: true },
        { id: 43, name: "Other local fixture", path: "/fixture/other", available: true },
      ] } });
  });

  remoteTmux = true;
  // A saved SSH folder can have no remembered runtime when its catalogs haven't been confirmed.
  await page.evaluate(() => {
    const key = Object.keys(localStorage).find((name) => name.startsWith("lunar.launch."));
    const { remote } = JSON.parse(localStorage.getItem(key));
    localStorage.setItem(key, JSON.stringify({ remote }));
  });
  confirmModels = false;
  await page.goto(app.url + "/?runtimes=noneInstalled");
  await openLauncher();
  const retryCheck = launcher.getByRole("button", { name: "Check again", exact: true });
  await retryCheck.waitFor();
  assert.match(await launcher.locator(".launch-hint").textContent(), /Online · No runtime is ready on this machine/);
  assert.equal(await launcher.locator("#launch-runtime").getAttribute("data-value"), "");
  assert.equal(await launcher.locator("#launch-model").isHidden(), true);
  assert.equal(await start.isDisabled(), true);
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  const beforeRetry = checks;
  confirmModels = true;
  await retryCheck.click();
  await launcher.getByText("Online", { exact: true }).waitFor();
  assert.equal(checks, beforeRetry + 1);
  assert.equal(await start.isEnabled(), true);
  assert.equal(await retryCheck.count(), 0);
  // Remember the confirmed model and effort before reloading with the next check held.
  await chooseOption(launcher, "#launch-effort", "high");

  holdReadiness = true;
  await page.goto(app.url + "/?runtimes=noneInstalled");
  await openLauncher();
  await launcher.getByText("Checking connection…", { exact: true }).waitFor();
  assert.ok(await until(() => Boolean(releaseReadiness) && start.isEnabled()));
  assert.equal(await launcher.getByRole("button", { name: "Check again" }).count(), 0);
  assert.equal(await launcher.locator("#launch-model").isEnabled(), true);
  await start.click();
  await launcher.getByText("The permission mode has changed.", { exact: false }).waitFor();
  assert.equal(launches.length, 1, "Start posted while the background runtime check was held");
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  holdReadiness = false;
  await releaseReadiness();
  await launcher.getByText("Online", { exact: true }).waitFor();
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  assert.match(await launcher.locator("#launch-folder").innerText(), /SSH.*lab:\/home\/dev\/code\/app/s);
  await launcher.locator("#launch-runtime").click();
  const runtimeOptions = launcher.locator("#launch-runtime-menu [role=option]");
  assert.equal(await runtimeOptions.count(), 3);
  assert.match(await runtimeOptions.filter({ hasText: "Codex" }).innerText(), /isn’t signed in.*Settings → Targets to sign in/s);
  await launcher.locator("#launch-runtime-menu").press("Escape");

  const selection = () => Promise.all(["runtime", "model", "effort"].map((field) =>
    launcher.locator("#launch-" + field).getAttribute("data-value")));
  const shown = ["claude", "claude-01", "high"];
  assert.deepEqual(await selection(), shown);
  await chooseOption(launcher, "#launch-folder", "42");
  await launcher.locator(".launch-hint").filter({ hasText: "Not installed" }).waitFor();
  assert.deepEqual(await selection(), ["claude", "", ""]);
  assert.equal(await start.isDisabled(), true);
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  assert.ok(await until(() => start.isEnabled()));
  assert.deepEqual(await selection(), shown);

  // Offer the same selection on both local folders and both SSH machines.
  secondMachineTarget = true;
  await page.route("**/api/runtimes", (route) => route.fulfill({ json: { runtimes: [{
    id: "claude", name: "Claude Code", install: { state: "installed" }, version: { state: "supported" },
    auth: { state: "signed_in" }, models: { state: "listed", items: [{
      value: "claude-01", displayName: "Claude", supportedEffortLevels: ["high"],
    }] },
  }] } }));
  await page.goto(app.url);
  await openLauncher();
  await launcher.getByText("Online", { exact: true }).waitFor();
  assert.ok(await until(() => start.isEnabled()));
  for (const folder of ["42", "43", "remote:t1", "remote:t4", "remote:t1"]) {
    await chooseOption(launcher, "#launch-folder", folder);
    assert.ok(await until(() => start.isEnabled()));
    assert.deepEqual(await selection(), shown);
  }
  secondMachineClaudeReady = false;
  await chooseOption(launcher, "#launch-folder", "remote:t4");
  await launcher.locator(".launch-hint").filter({ hasText: "isn’t signed in" }).waitFor();
  assert.deepEqual(await selection(), ["claude", "", ""]);
  assert.equal(await start.isDisabled(), true);
  await launcher.locator("#launch-runtime").click();
  assert.equal(await runtimeOptions.filter({ hasText: "Codex" }).getAttribute("aria-disabled"), null);
  await launcher.locator("#launch-runtime-menu").press("Escape");
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  assert.ok(await until(() => start.isEnabled()));
  assert.deepEqual(await selection(), shown);

  secondMachineClaudeReady = true;
  secondMachineEfforts = ["low"];
  await chooseOption(launcher, "#launch-folder", "remote:t4");
  await launcher.locator(".launch-hint").filter({ hasText: "Choose an available effort or another model." }).waitFor();
  assert.deepEqual(await selection(), ["claude", "claude-01", ""]);
  assert.equal(await start.isDisabled(), true);
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  assert.ok(await until(() => start.isEnabled()));
  assert.deepEqual(await selection(), shown);

  await chooseOption(launcher, "#launch-folder", "remote:t4");
  await launcher.locator(".launch-hint").filter({ hasText: "Choose an available effort or another model." }).waitFor();
  await chooseOption(launcher, "#launch-effort", "low");
  assert.ok(await until(() => start.isEnabled()));
  assert.equal(await launcher.locator("#launch-folder").getAttribute("data-value"), "remote:t4");
  await chooseOption(launcher, "#launch-folder", "42");
  await launcher.locator(".launch-hint").filter({ hasText: "Choose an available effort or another model." }).waitFor();
  await chooseOption(launcher, "#launch-runtime", "claude");
  assert.deepEqual(await selection(), ["claude", "claude-01", ""]);
  assert.equal(await start.isDisabled(), true);
  await chooseOption(launcher, "#launch-effort", "high");
  assert.ok(await until(() => start.isEnabled()));
  assert.equal(await launcher.locator("#launch-folder").getAttribute("data-value"), "42");
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  assert.ok(await until(() => start.isEnabled()));
  assert.deepEqual(await selection(), shown);

  // A late check for the second folder must not block the first.
  holdFolder = true;
  await chooseOption(launcher, "#launch-folder", "remote:t2");
  assert.ok(await until(() => Boolean(releaseFolder)));
  assert.equal(await start.isEnabled(), true);
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  await launcher.getByText("Online", { exact: true }).waitFor();
  await releaseFolder();
  assert.equal(await start.isEnabled(), true);
  assert.deepEqual(await selection(), shown);

  // A directory refusal keeps the draft and can be retried without Check again.
  absent = true;
  await start.click();
  await launcher.locator(".notice").filter({ hasText: "That directory can’t be used on the machine." }).waitFor();
  await launcher.locator(".launch-hint").filter({ hasText: "That directory can’t be used on the machine." }).waitFor();
  assert.equal(await start.isEnabled(), true);
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  absent = false;
  await start.click();
  await launcher.getByText("The permission mode has changed.", { exact: false }).waitFor();
  assert.deepEqual(launches.slice(1, 3).map((launch) => launch.key), [launches[0].key, launches[0].key]);
  const { key, ...launch } = launches[2];
  assert.ok(key);
  assert.deepEqual(launch, { targetId: "t1", runtime: "claude", model: "claude-01", effort: "high",
    prompt: "Keep this launch draft", mode: "yolo" });

  model = "replacement";
  await launcher.getByRole("button", { name: "Close", exact: true }).click();
  await openLauncher();
  await launcher.getByText("Choose an available model for this machine.", { exact: false }).waitFor();
  assert.equal(await start.isDisabled(), true);
  await chooseOption(launcher, "#launch-model", "replacement");
  assert.equal(await start.isEnabled(), true);
  // Save the replacement as the remembered choice before checking reconnect.
  await launcher.getByRole("button", { name: "Close", exact: true }).click();

  offline = reconnectFromLauncher = true;
  await page.goto(app.url + "/?runtimes=allReady");
  await openLauncher();
  await launcher.locator(".launch-hint").filter({ hasText: /Disconnected.*machine can’t be reached/ }).waitFor();
  assert.equal(await start.isEnabled(), true);
  assert.equal(await launcher.getByRole("button", { name: "Check again" }).isVisible(), true);
  await start.click();
  await launcher.locator(".notice").filter({ hasText: "The machine didn’t accept the sign-in." }).waitFor();
  assert.deepEqual([launcherRefreshes, launches.length], [1, 3]);
  await start.click();
  await launcher.getByText("The permission mode has changed.", { exact: false }).waitFor();
  assert.deepEqual([launcherRefreshes, launches.length], [2, 4]);
  assert.equal(launches[3].model, "replacement");
  assert.equal(launches[3].key, key);
  reconnectFromLauncher = false;
  await chooseOption(launcher, "#launch-folder", "42");
  await launcher.locator(".launch-hint").filter({ hasText: "Choose an available model." }).waitFor();
  await chooseOption(launcher, "#launch-runtime", "claude");
  assert.deepEqual(await selection(), ["claude", "", ""]);
  assert.equal(await start.isDisabled(), true);
  await chooseOption(launcher, "#launch-model", "claude-01");
  assert.ok(await until(() => start.isEnabled()));
  const beforeLocal = sshWrites.length;
  await start.click();
  await launcher.getByText("The permission mode has changed.", { exact: false }).waitFor();
  assert.equal(launches.length, 5);
  const { key: localKey, ...localLaunch } = launches.at(-1);
  assert.ok(localKey);
  assert.deepEqual(localLaunch, { folderId: 42, runtime: "claude", model: "claude-01", effort: "",
    prompt: "Keep this launch draft", mode: "yolo" });
  assert.equal(sshWrites.length, beforeLocal, "launching locally with an offline target makes no SSH request");

  // A retired profile's directory check cannot enable a launch.
  offline = false;
  staleFolder = true;
  const staleCheck = page.waitForResponse((response) => response.url().endsWith("/folders/t1/check") && response.status() === 409);
  await chooseOption(launcher, "#launch-folder", "remote:t1");
  await staleCheck;
  assert.equal(await start.isDisabled(), true);
  assert.equal(await prompt.inputValue(), "Keep this launch draft");

  remoteTmux = false;
  cachedCurrent = false;
  showRelayBuilds = true;
  const beforeOpen = sshWrites.length;
  await page.reload();
  await page.locator(".card-open").first().waitFor();
  assert.equal(sshWrites.length, beforeOpen, "starting the board with idle targets does not connect");
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await settings.getByRole("link", { name: "Targets" }).click();
  const toggle = hostRow.getByRole("button", { name: "lab", exact: true });
  const refresh = hostRow.getByRole("button", { name: "Refresh connection for lab" });
  const status = hostRow.locator(".remote-machine-status");
  await toggle.waitFor();
  assert.equal(await toggle.getAttribute("aria-expanded"), "false");
  assert.equal(await status.textContent(), "Online");
  assert.equal(await settings.locator(".remote-folder-row").count(), 2);
  assert.equal(await hostRow.getByRole("button", { name: /refresh connection/i }).count(), 1);
  assert.equal(await hostRow.getByRole("list", { name: "Directories on this machine" }).count(), 0);
  assert.equal(sshWrites.length, beforeOpen, "opening Settings only reads the catalog");

  cachedChecking = true;
  await toggle.press("Space");
  await hostRow.getByText("Checking the remote environment…").waitFor();
  assert.equal(sshWrites.length, beforeOpen, "expansion only reads cached readiness, even during a check");
  assert.equal(await focused(toggle), true);
  await toggle.press("Enter");
  cachedChecking = false;
  await toggle.press("Enter");
  await hostRow.locator('.remote-machine-refresh[aria-disabled="false"]').waitFor();
  await hostRow.getByText("Last known results. Refresh the machine for current readiness.", { exact: true }).waitFor();
  const tmuxRow = hostRow.locator('.remote-readiness li[data-id="tmux"]');
  await tmuxRow.getByText("Already installed? Make sure tmux is on the remote PATH, then check again.", { exact: true }).waitFor();
  await tmuxRow.getByText("ssh lab", { exact: true }).waitFor();
  assert.equal(await tmuxRow.getByRole("button", { name: "Install tmux" }).count(), 0);
  cachedCurrent = true;
  assert.equal(await hostRow.getByRole("list", { name: "Directories on this machine" }).getByRole("listitem").count(), 2);
  await hostRow.getByText("amd64", { exact: true }).waitFor();
  await hostRow.getByText("1.2.3 · aaaaaaaaaaaa", { exact: true }).waitFor();
  await hostRow.getByText("1.2.3 · bbbbbbbbbbbb", { exact: true }).waitFor();
  await hostRow.getByText("Relay upgrade pending. The relay was busy when asked to switch builds. New sessions on this connection use the running relay build.", { exact: true }).waitFor();
  assert.equal(await hostRow.locator("time").getAttribute("datetime"), "2026-01-02T03:04:05.000Z");

  await refresh.press("Enter");
  await hostRow.getByText("The machine didn’t accept the sign-in.", { exact: false }).waitFor();
  await hostRow.getByText("A relay upgrade was pending at the last successful connection.", { exact: false }).waitFor();
  assert.equal(await status.textContent(), "Offline");
  assert.equal(await focused(refresh), true);
  await refresh.press("Enter");
  await hostRow.locator('.remote-machine-refresh[aria-disabled="false"]').waitFor();
  assert.equal(await status.textContent(), "Online");
  assert.equal(await toggle.getAttribute("aria-expanded"), "true");
  assert.equal(await focused(refresh), true);
  await hostRow.getByText("3.4", { exact: true }).waitFor();
  assert.equal(await hostRow.getByText(/upgrade.*pending/i).count(), 0);
  assert.equal(await hostRow.getByText("1.2.3 · bbbbbbbbbbbb", { exact: true }).count(), 2);
  assert.deepEqual(sshWrites.slice(beforeOpen), Array(2).fill("/api/ssh/machines/m1/refresh")
    .concat("/api/ssh/machines/m1/runtimes/check"));

  const addFolder = hostRow.getByRole("button", { name: "Add folder…", exact: true });
  await addFolder.press("Enter");
  await dialog.getByRole("heading", { name: "Add folder on this machine" }).waitFor();
  assert.equal(await ssh.inputValue(), "lab");
  assert.equal(await ssh.evaluate((node) => node.readOnly), true);
  assert.equal(await focused(dir), true);
  outcome = "missing";
  await dir.fill("~/code/missing");
  await test.press("Enter");
  await text("Choose an existing directory before saving or launching.");
  await dialog.getByRole("button", { name: "Try again", exact: true }).waitFor();
  assert.equal(await ssh.inputValue(), "lab");
  assert.equal(await ssh.evaluate((node) => node.readOnly), true, "a failed setup keeps the SSH target locked");
  await dir.fill(third.original);
  const viewport = page.viewportSize();
  await page.setViewportSize({ width: 360, height: 480 });
  await page.emulateMedia({ reducedMotion: "reduce" });
  outcome = "confirm";
  await test.press("Enter");
  const board = dialog.getByRole("switch", { name: "Let agents use the board" });
  assert.equal(await board.getAttribute("aria-checked"), "true");
  const bodyArea = dialog.locator(".dialog-body");
  assert.equal(await bodyArea.evaluate((node) => node.scrollWidth <= node.clientWidth), true);
  assert.equal(await dialog.locator(".remote-target-box .remote-machine").evaluate((node) =>
    node.scrollWidth <= node.clientWidth), true);
  assert.equal(await dialog.getByRole("img", { name: "Checking…" }).evaluate((node) =>
    getComputedStyle(node).animationName), "none");
  assert.equal(await grant.evaluate((node) => node.getBoundingClientRect().bottom <= innerHeight), true);
  await board.press("Space");
  assert.equal(await board.getAttribute("aria-checked"), "false");
  await grant.evaluate((node) => { node.click(); node.click(); });
  await readyHeading.waitFor();
  await targetAddress(dialog);
  assert.equal(await readyCopy.textContent(), "Grant board access before launching agents here.");
  assert.equal(await dialog.locator(".remote-target-directory").textContent(), third.path);
  assert.equal(await announcement.textContent(), `Registered ${third.path}.`);
  assert.equal(await dialog.getByText("Agents can now work in", { exact: false }).count(), 0);
  assert.equal(confirms, 2);
  assert.equal(await bodyArea.evaluate((node) => node.scrollTop), 0);
  await dialog.getByRole("button", { name: "Done", exact: true }).click();
  await dialog.waitFor({ state: "hidden" });
  assert.equal(await focused(addFolder), true);
  await hostRow.getByText(third.path, { exact: true }).waitFor();
  assert.equal(await fitsWidth(details), true);
  assert.equal(await fitsWidth(settings.locator(".settings-content")), true);
  const forget = (path) => hostRow.getByRole("button", { name: `Forget… ${path}`, exact: true });
  const edge = (locator) => locator.evaluate((node) => node.getBoundingClientRect().right);
  assert.equal(await forget(third.path).textContent(), "Forget…");
  assert.equal(await edge(forget(third.path)), await edge(forget(target.path)));
  await page.setViewportSize(viewport);
  await page.emulateMedia({ reducedMotion: "no-preference" });
  assert.equal(await hostRow.getByRole("list", { name: "Directories on this machine" }).getByRole("listitem").count(), 3);
  assert.equal(await settings.locator(".remote-folder-row").count(), 2);

  const actions = hostRow.locator('summary[aria-label="Actions for lab"]');
  assert.equal(await hostRow.getByRole("button", {
    name: /reconnect|manage target|copy diagnostics|permission/i, includeHidden: true,
  }).count(), 0);
  const manage = async (label) => {
    const menu = actions.locator("..");
    if (await menu.getAttribute("open") === null) await actions.press("Enter");
    await menu.getByRole("button", { name: label, exact: true }).click();
  };
  await forget(target.path).press("Enter");
  assert.equal(await focused(actionButton("Cancel")), true);
  await actionButton("Forget folder").click();
  await settings.getByText("Folder forgotten.", { exact: true }).waitFor();
  await hostRow.getByText(target.path, { exact: true }).waitFor({ state: "hidden" });
  assert.equal(await focused(toggle), true);

  await forget("/home/dev/code/second").press("Enter");
  await actionButton("Forget folder").click();
  await hostRow.getByText("/home/dev/code/second", { exact: true }).waitFor({ state: "hidden" });
  await forget(third.path).press("Enter");
  await actionButton("Forget folder").click();
  await hostRow.getByText("No folders yet.", { exact: true }).waitFor();

  await manage("Forget machine…");
  await actionDialog.getByRole("button", { name: "Forget machine", exact: true }).click();
  await actionDialog.getByText("They may still be running", { exact: false }).waitFor();
  await actionButton("Cancel").click();
  await actionDialog.waitFor({ state: "hidden" });
  assert.equal(abandons, 0);
  assert.equal(await actions.isVisible(), true);

  await manage("Uninstall Lunar relay…");
  await actionButton("Cancel").click();
  await actionDialog.waitFor({ state: "hidden" });
  assert.equal(uninstalls, 0);
  await manage("Uninstall Lunar relay…");
  await actionDialog.getByRole("button", { name: "Uninstall Lunar relay", exact: true }).click();
  await settings.getByText("The relay has active work", { exact: false }).waitFor();
  await manage("Uninstall Lunar relay…");
  await actionDialog.getByRole("button", { name: "Uninstall Lunar relay", exact: true }).click();
  await hostRow.getByText("The machine can’t be reached.", { exact: false }).waitFor();
  await manage("Uninstall Lunar relay…");
  await actionDialog.getByRole("button", { name: "Uninstall Lunar relay", exact: true }).click();
  await settings.getByText("Relay uninstalled", { exact: true }).waitFor();
  assert.equal(uninstalls, 3);
  assert.equal(await actions.isVisible(), true);
  const beforeReopen = sshWrites.length;
  await settings.getByRole("button", { name: "Close", exact: true }).click();
  await page.getByRole("button", { name: "Settings", exact: true }).click();
  await settings.getByRole("link", { name: "Targets" }).click();
  assert.equal(await toggle.getAttribute("aria-expanded"), "false");
  assert.equal(sshWrites.length, beforeReopen);
  assert.deepEqual(errors, []);
  console.log("Remote add browser journey passed");
} finally {
  await browser?.close();
  await app?.stop();
  rmSync(work, { recursive: true, force: true });
}

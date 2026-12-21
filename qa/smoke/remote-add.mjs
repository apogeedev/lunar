// Isolated browser journey. All SSH routes are fulfilled locally.
import assert from "node:assert/strict";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { chromium } from "playwright-core";
import { chooseOption, findChrome, startLunar } from "./harness.mjs";

const work = mkdtempSync(join(tmpdir(), "lunar-remote-add-"));
let app, browser;
try {
  app = await startLunar(join(work, "data"), { HOME: work, PATH: "/usr/bin:/bin" });
  browser = await chromium.launch({ executablePath: findChrome() });
  const page = await browser.newPage();
  const errors = [];
  page.on("pageerror", (error) => errors.push(String(error)));
  page.setDefaultTimeout(5000);
  const canonical = { user: "dev", host: "lab.example.invalid", port: 2222 };
  const problem = (code, remedy) => ({ code, remedy, detail: "RAW SSH OUTPUT" });
  let ready = false;
  let outcome = "missing";
  let starts = 0, cancels = 0, confirms = 0, suggests = 0;
  let setup;
  let delayed;
  let delay = false;
  const target = { id: "t1", machine: "m1", path: "/home/dev/code/app", original: "~/code/app" };
  await page.route("**/api/ssh/**", (route) => {
    const path = new URL(route.request().url()).pathname;
    const send = (json, status = 200) => route.fulfill({ json, status });
    switch (path) {
      case "/api/ssh/aliases": return send({ aliases: ["lab", "lab-two"] });
      case "/api/ssh/machines":
        return send({ machines: ready ? [{ id: "m1", destination: "lab", state: "reachable", connected: true }] : [] });
      case "/api/ssh/machines/m1/directories/suggest":
        suggests++;
        if (delay) {
          delayed = () => send({ names: ["obsolete"] }).catch(() => {});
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
          steps: [{ id: "resolve", status: "ok" }, { id: "connect", status: "running" }] };
        return send(setup, 201);
      }
      case "/api/ssh/setups/s1":
        if (outcome === "gone") return send({ error: "setup_not_found" }, 404);
        if (outcome === "missing") return send({ ...setup, state: "failed", problem: problem("directory_absent", "edit_directory") });
        if (outcome === "mfa") return send({ ...setup, state: "failed", problem: problem("authentication", "open_terminal") });
        return send({ ...setup, state: "confirm", confirm: { token: "fixture", relay: { arch: "amd64" }, board: true } });
      case "/api/ssh/setups/s1/cancel":
        cancels++;
        return send({ ...setup, state: "cancelled" });
      case "/api/ssh/setups/s1/confirm":
        confirms++;
        assert.deepEqual(route.request().postDataJSON(), { token: "fixture", relay: true, board: true });
        return send({ ...setup, state: "done", target });
      case "/api/ssh/machines/m1/runtimes/check":
        return send({ current: true, found: { tools: [{ id: "tmux", state: "ready" }],
          runtimes: [{ id: "codex", state: "missing" }, { id: "claude", state: "signed_out" }] } });
      default: throw new Error(`Unexpected fixture route ${path}`);
    }
  });

  const token = (await (await fetch(app.url + "/api/session")).json()).token;
  const post = async (path, body) => (await fetch(app.url + path, { method: "POST",
    headers: { "X-Lunar-Session": token, "Content-Type": "application/json" }, body: JSON.stringify(body) })).json();
  const project = await post("/api/projects", { name: "Fixture" });
  const card = await post("/api/cards", { project: project.slug, prompt: "Remote dialog fixture" });
  await page.goto(app.url + "/?runtimes=allReady");
  const settings = page.locator("dialog.settings[open]");
  if (!await settings.isVisible()) await page.getByRole("button", { name: "Settings", exact: true }).click();
  await settings.getByRole("link", { name: "Folders" }).click();
  const entry = settings.getByRole("button", { name: "Add remote target…" });
  await entry.click();

  const dialog = page.locator("dialog.remote-add[open]");
  const ssh = dialog.getByRole("textbox", { name: "SSH target" });
  const dir = dialog.getByRole("textbox", { name: "Working directory" });
  const test = dialog.getByRole("button", { name: /^Test/ });
  const focused = (locator) => locator.evaluate((node) => node === document.activeElement);
  const fill = (locator, value) => locator.fill(value);
  const text = (value) => dialog.getByText(value, { exact: false }).first().waitFor();
  assert.equal(await dialog.locator("input").count(), 2);
  assert.equal(await focused(ssh), true);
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
  assert.equal(await dialog.getByRole("button", { name: /save|mkdir/i }).count(), 0);
  outcome = "mfa";
  await test.click();
  await text("dev@lab.example.invalid → dev@lab.example.invalid:2222");
  await text("complete any sign-in or MFA prompts");
  await text("ssh dev@lab.example.invalid");
  assert.equal((await dialog.innerText()).includes("RAW SSH OUTPUT"), false);
  outcome = "confirm";
  await test.click();
  await text("including deleting cards");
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
  await fill(dir, "~/code/a");
  const ghost = dialog.locator(".remote-ghost").last();
  await dialog.getByText("~/code/app", { exact: true }).waitFor();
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
  delay = true;
  const requested = page.waitForRequest((r) => r.url().endsWith("/directories/suggest") && r.postDataJSON().prefix === "~/code/o");
  await fill(dir, "~/code/o");
  await requested;
  await fill(ssh, "manual@lab.example.invalid");
  await delayed?.();
  assert.equal(await dialog.locator(".remote-ghost").last().textContent(), "");
  await fill(ssh, "lab");
  await fill(dir, "~/code/app");
  await test.evaluate((node) => { node.click(); node.click(); });
  const grant = dialog.getByRole("button", { name: "Grant full board access and save" });
  await grant.waitFor();
  await grant.evaluate((node) => { node.click(); node.click(); });
  await text("Registered /home/dev/code/app.");
  await text("Not installed");
  await text("Signed out");
  await text("You can finish runtime setup later.");
  assert.deepEqual([starts, confirms], [8, 1]);
  await dialog.getByRole("button", { name: "Done", exact: true }).click();
  await dialog.waitFor({ state: "hidden" });
  assert.equal(await prompt.inputValue(), "Keep this launch draft");
  assert.equal(await focused(launcher.locator("#launch-folder")), true);
  assert.equal(await launcher.getByRole("button", { name: "Start conversation" }).isDisabled(), true);
  assert.deepEqual(errors, []);
  console.log("Remote add browser journey passed");
} finally {
  await browser?.close();
  await app?.stop();
  rmSync(work, { recursive: true, force: true });
}

// End-to-end onboarding of the packaged binary: bin/lunar, its real API, child
// processes and private terminal, driven from a real browser. Only the three
// CLIs are fixtures (fixture-cli.mjs), found on a PATH that holds nothing else.
// HOME, the data root and the profile are disposable; no request leaves loopback.
import { chmodSync, existsSync, mkdirSync, mkdtempSync, readFileSync, rmSync, writeFileSync } from "node:fs";
import { tmpdir } from "node:os";
import { dirname, join } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";
import { findChrome, processesNaming, reporter, startLunar, until } from "./harness.mjs";

const { check, finish } = reporter();
const step = (name) => console.log(`\n${name}`);
const work = mkdtempSync(join(tmpdir(), "lunar-onboarding-"));
const [bin, state, home, data, tmp] = ["bin", "state", "home", "data", "tmp"].map((d) => {
  mkdirSync(join(work, d));
  return join(work, d);
});
const fixture = join(dirname(fileURLToPath(import.meta.url)), "fixture-cli.mjs");
const install = (id) => {
  writeFileSync(join(bin, id), `#!/bin/sh\nexec '${process.execPath}' '${fixture}' '${state}' ${id} "$@"\n`);
  chmodSync(join(bin, id), 0o755);
};
const env = { PATH: bin, HOME: home, TMPDIR: tmp, CODEX_HOME: join(home, "codex") };
const log = () => existsSync(join(state, "log")) ? readFileSync(join(state, "log"), "utf8") : "";
const logged = (text) => until(() => log().includes(text));

let lunar;
let browser;
const output = [];
try {
  lunar = await startLunar(data, env);
  const address = lunar.url.slice("http://".length);
  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  // Provider pages are never loaded.
  await context.route(/^https:\/\//, (route) => route.fulfill({ contentType: "text/html", body: "provider fixture" }));
  const errors = [];
  let page;
  const dialog = () => page.locator("dialog.settings[open]");
  const row = (id) => dialog().locator(`.runtime-row[data-id="${id}"]`);
  const banner = () => page.locator("#attention");
  const click = (name) => dialog().getByRole("button", { name, exact: true }).click();
  const shows = (locator, ms = 15000) => locator.first().waitFor({ timeout: ms }).then(() => true, () => false);
  const status = (id, text) => shows(row(id).getByText(text, { exact: true }));
  const land = async () => {
    await page?.close();
    page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await page.goto(`${lunar.url}/`);
    await page.locator("#board .matrix").waitFor();
  };
  const openSettings = () => page.getByRole("button", { name: "Settings", exact: true }).click();
  const returnFromProvider = async () => {
    await page.bringToFront();
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
  };

  step("None installed");
  await land();
  check("Settings opens by itself", await shows(dialog()));
  check("install guidance is shown", await shows(dialog().getByText("Install an agent runtime to get started.")));
  check("all three offer an install link", await dialog().getByRole("link", { name: /^Install / }).count() === 3);

  step("Update needed");
  install("claude");
  writeFileSync(join(state, "claude.version"), "2.0.0");
  await click("Check again");
  check("old Claude Code reads Update required", await status("claude", "Update required"));
  check("login is not offered before the update", await row("claude").getByRole("button", { name: "Sign in Claude Code" }).count() === 0);
  await click("Update Claude Code");
  check("after updating it is signed out", await status("claude", "Signed out"));
  check("the update ran the CLI's own updater", /claude \d+ update\n/.test(log()));

  step("Log in, models, ready");
  await click("Sign in Claude Code");
  await click("Open sign-in");
  const secret = dialog().locator("input.login-input");
  check("the authorization code is asked for, masked", await shows(secret) && await secret.getAttribute("type") === "password");
  await secret.fill("fixture-code");
  await click("Submit");
  check("Claude Code becomes Ready", await status("claude", "Ready"));
  check("nine model pills and the rest", await row("claude").locator("li.pill").count() === 9 && await row("claude").getByRole("button", { name: /^\+\d+ more$/ }).count() === 1);
  await row("claude").getByRole("button", { name: /^\+\d+ more$/ }).press("Enter");
  check("+N more reveals all twelve", await row("claude").locator("li.pill").count() === 12);

  step("Partial setup");
  install("codex");
  install("opencode");
  await land();
  check("one banner names both runtimes", await shows(banner().getByText("Codex and OpenCode need attention.")));
  check("Settings stays closed", await dialog().count() === 0);
  await banner().getByRole("link", { name: "Review runtimes" }).click();
  check("the link focuses the first affected row", await row("codex").evaluate((el) => el === document.activeElement));
  check("the free provider alone leaves OpenCode signed out", await status("opencode", "Signed out"));

  step("Cancel, retry and a stale provider return");
  const link = () => dialog().getByRole("link", { name: "Open provider page" });
  await click("Sign in Codex");
  await click("Open sign-in");
  check("the first attempt shows its link", await shows(link()) && (await link().getAttribute("href")).endsWith("login=L1"));
  await click("Cancel");
  check("Cancel reaches the pending login", await logged("login-cancel L1"));
  check("Codex is still signed out", await status("codex", "Signed out"));
  await click("Sign in Codex");
  await click("Open sign-in");
  check("the retry gets a new link", await until(async () => await link().count() === 1 && (await link().getAttribute("href")).endsWith("login=L2")));
  writeFileSync(join(state, "callback-L1"), "");
  check("the old return reaches the new attempt", await logged("callback L1 to L2"));
  await page.waitForTimeout(1500);
  check("the old return does not finish it", await link().count() === 1 && await dialog().getByRole("heading", { name: "Sign in to Codex" }).count() === 1);
  writeFileSync(join(state, "callback-L2"), "");
  await returnFromProvider();
  check("its own return makes Codex Ready", await status("codex", "Ready"));
  check("both pages of Codex models are shown", await shows(row("codex").getByText("GPT B", { exact: true })));

  step("Interrupted sign-in and restart");
  await click("Sign in OpenCode");
  await click("Open sign-in");
  check("OpenCode asks for a provider", await shows(dialog().getByRole("button", { name: "Acme", exact: true })));
  const helper = Number([...log().matchAll(/^opencode (\d+) serve /gm)].at(-1)?.[1]);
  const alive = (pid) => { try { process.kill(pid, 0); return true; } catch { return false; } };
  check("a private helper is running", helper > 0 && alive(helper));
  check("the process scan used below can see it", processesNaming(work).includes(helper));
  output.push(lunar.output());
  await lunar.stop();
  check("stopping Lunar reaps the helper", await until(() => !alive(helper)));
  lunar = await startLunar(data, env, address);
  await land();
  await openSettings();
  check("after a restart earlier sign-ins are Ready", await status("claude", "Ready") && await status("codex", "Ready"));
  check("the interrupted one is still signed out", await status("opencode", "Signed out"));

  step("OpenCode through the private server");
  await click("Sign in OpenCode");
  await click("Open sign-in");
  await click("Acme");
  const answer = dialog().locator("input.login-input");
  await dialog().getByLabel("Tenant").fill("example-tenant");
  await click("Submit");
  check("the key is asked for, masked", await shows(dialog().getByLabel("Acme API key")) && await answer.getAttribute("type") === "password");
  await answer.fill("fixture-key");
  await click("Submit");
  check("OpenCode becomes Ready", await status("opencode", "Ready"));
  check("only the signed-in provider's models are listed", await row("opencode").locator("li.pill").count() === 2);
  check("the declared field reached the integration", log().includes("opencode tenant example-tenant"));
  check("every banner is gone", await banner().isHidden());

  step("Restart under an open Settings tab");
  const restart = async () => {
    output.push(lunar.output());
    await lunar.stop();
    lunar = await startLunar(data, env, address);
  };
  await page.evaluate(() => { window.sameDocument = true; });
  const refused = [];
  page.on("response", (r) => { if (r.status() === 403) refused.push(new URL(r.url()).pathname); });
  const reread = (path) => page.waitForResponse((r) => r.url().endsWith(path) && r.ok(), { timeout: 15000 }).then(() => true, () => false);
  await restart();
  const rereads = [reread("/api/runtimes/opencode/signin"), reread("/api/onboarding/runtimes/codex/models")];
  await click("Check again");
  check("both protected reads succeed again", (await Promise.all(rereads)).every(Boolean));
  check("they were first refused as stale", refused.length === 2, refused.join(", "));
  check("all three rows are Ready", await status("claude", "Ready") && await status("codex", "Ready") && await status("opencode", "Ready"));
  check("with their model pills", await row("claude").locator("li.pill").count() >= 9 && await shows(row("codex").getByText("GPT B", { exact: true })) && await row("opencode").locator("li.pill").count() === 2);

  rmSync(join(state, "codex.signed"));
  await click("Check again");
  check("Codex is signed out", await status("codex", "Signed out"));
  await restart();
  await click("Sign in Codex");
  await click("Open sign-in");
  check("a new action works with no check in between", await shows(link()));
  const first = await link().getAttribute("href");
  await restart();
  check("an interrupted sign-in says why and how to retry", await shows(dialog().getByText("Lunar restarted, so that sign-in ended. Start it again.")));
  await click("Open sign-in");
  check("the retry gets a new link", await until(async () => await link().count() === 1 && await link().getAttribute("href") !== first));
  const login = new URL(await link().getAttribute("href")).searchParams.get("login");
  writeFileSync(join(state, `callback-${login}`), "");
  check("and completes", await status("codex", "Ready"));
  check("the tab was never reloaded", await page.evaluate(() => window.sameDocument === true));

  step("Sign-in completed outside Lunar");
  rmSync(join(state, "codex.signed"));
  await land();
  check("a lost sign-in raises the banner", await shows(banner().getByText("Codex needs attention.")));
  await openSettings();
  check("Codex is signed out", await status("codex", "Signed out"));
  writeFileSync(join(state, "codex.signed"), ""); // `codex login` in a terminal
  await returnFromProvider();
  check("returning to the page makes it Ready", await status("codex", "Ready"));
  check("and clears the banner", await until(() => banner().isHidden()));

  step("Hygiene");
  output.push(lunar.output());
  check("no secret in Lunar's output or the CLI arguments", !/fixture-(code|key)/.test(output.join("") + log()));
  check("no user turn was sent", !log().includes("unexpected user turn"));
  check("no page errors", errors.length === 0, errors.join("; "));
  await lunar.stop();
  check("no fixture process outlives Lunar", await until(() => processesNaming(work).length === 0), String(processesNaming(work)));
} catch (error) {
  check("harness", false, error.stack ?? String(error));
} finally {
  await browser?.close().catch(() => {});
  await lunar?.stop();
  for (const pid of processesNaming(work)) { try { process.kill(pid, "SIGKILL"); } catch { /* gone */ } }
  rmSync(work, { recursive: true, force: true });
}
finish();

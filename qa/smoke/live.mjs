// Browser checks of the live Settings adapter (no ?runtimes fixture) against
// deterministic API responses, so no provider or CLI is contacted. The real
// binary serves the page and the board; /api/runtimes, /api/session,
// /api/onboarding/* and /signin are stubbed per scenario.
import { spawn } from "node:child_process";
import { existsSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
import { homedir, tmpdir } from "node:os";
import { dirname, join, resolve } from "node:path";
import { fileURLToPath } from "node:url";
import { chromium } from "playwright-core";

const root = resolve(dirname(fileURLToPath(import.meta.url)), "../..");
const binary = join(root, "bin", "lunar");
let passed = 0;
const failures = [];
function check(name, ok, detail = "") {
  if (ok) { passed++; console.log(`  ok   ${name}`); } else { failures.push(name); console.log(`  FAIL ${name}${detail ? ` — ${detail}` : ""}`); }
}
function findChrome() {
  const candidates = [process.env.CHROME_PATH];
  for (const base of [join(homedir(), "Library/Caches/ms-playwright"), join(homedir(), ".cache/ms-playwright")]) {
    if (!existsSync(base)) continue;
    for (const dir of readdirSync(base).filter((d) => /^chromium-\d+$/.test(d)).sort().reverse()) {
      for (const sub of ["chrome-mac-arm64/Chromium.app/Contents/MacOS/Chromium", "chrome-mac/Chromium.app/Contents/MacOS/Chromium", "chrome-linux/chrome"]) candidates.push(join(base, dir, sub));
    }
  }
  candidates.push("/Applications/Google Chrome.app/Contents/MacOS/Google Chrome");
  const found = candidates.find((p) => p && existsSync(p));
  if (!found) throw new Error("no Chromium found; set CHROME_PATH");
  return found;
}
if (!existsSync(binary)) throw new Error("bin/lunar missing; run tools/build.sh");
const data = mkdtempSync(join(tmpdir(), "lunar-live-"));
const child = spawn(binary, ["-addr", "127.0.0.1:0", "-data", data], { stdio: ["ignore", "pipe", "pipe"] });
const base = await new Promise((ok, fail) => {
  const timer = setTimeout(() => fail(new Error("lunar did not start")), 15000);
  let out = "";
  child.stdout.on("data", (d) => { out += d; const m = out.match(/https?:\/\/127\.0\.0\.1:\d+/); if (m) { clearTimeout(timer); ok(m[0]); } });
  child.once("exit", () => fail(new Error("lunar exited")));
});

const NAMES = { claude: "Claude Code", codex: "Codex", opencode: "OpenCode" };
const row = (id, auth, extra = {}) => ({
  id, name: NAMES[id], executable: id,
  install: { state: "installed", path: `/bin/${id}` },
  version: { state: "supported", value: "9.9.9", floor: "1.0.0" },
  auth: { state: auth },
  models: { state: "not_probed" },
  ...extra,
});
const missing = (id) => ({ id, name: NAMES[id], executable: id, install: { state: "missing" }, version: { state: "unavailable" }, auth: { state: "unknown" }, models: { state: "not_probed" } });
const json = (route, body, status = 200) => route.fulfill({ status, contentType: "application/json", body: JSON.stringify(body) });

// A stub of the runtime and onboarding APIs. `state` is mutated by scenarios.
async function stub(page, state) {
  state.log = [];
  await page.route("**/api/session", (route) => json(route, { token: "t" }));
  await page.route("**/api/runtimes", (route) => json(route, { runtimes: state.rows() }));
  await page.route("**/api/runtimes/opencode/signin", (route) => state.signin ? json(route, state.signin()) : json(route, { error: "internal" }, 500));
  await page.route("**/api/onboarding/runtimes/codex/models", async (route) => {
    state.log.push("codex-models");
    json(route, await state.codexModels());
  });
  await page.route("**/api/onboarding/*/start", async (route) => {
    const action = route.request().postDataJSON().action;
    state.log.push(`start:${action}`);
    if (state.holdStart) await state.holdStart;
    json(route, { flow: "f1", nonce: "n1", runtime: action.split(".")[0], done: false, event: state.first }, 201);
  });
  await page.route("**/api/onboarding/flows/f1", (route) => { state.log.push("poll"); json(route, state.status()); });
  await page.route("**/api/onboarding/flows/f1/input", (route) => { state.log.push(`input:${route.request().postData()}`); state.onInput?.(); route.fulfill({ status: 204 }); });
  await page.route("**/api/onboarding/flows/f1/cancel", (route) => { state.log.push(`cancel:${route.request().postData()}`); route.fulfill({ status: 204 }); });
}

let browser;
try {
  browser = await chromium.launch({ executablePath: findChrome() });
  const context = await browser.newContext({ viewport: { width: 1280, height: 800 } });
  const errors = [];
  const open = async (state) => {
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await stub(page, state);
    await page.goto(`${base}/`);
    await page.locator("#board .matrix").waitFor();
    return page;
  };
  const dialog = (page) => page.locator("dialog.settings[open]");
  const sleep = (page, ms = 300) => page.waitForTimeout(ms);

  console.log("\nClaude sign-in: manual authorization code");
  {
    let signedIn = false;
    const state = {
      rows: () => [row("claude", signedIn ? "signed_in" : "signed_out"), missing("codex"), missing("opencode")],
      first: { kind: "input", label: "Authorization code", masked: true, url: "https://claude.ai/oauth/authorize?x=1" },
      status: () => signedIn ? { flow: "f1", done: true, event: { kind: "success" } } : { flow: "f1", done: false, event: state.first },
      onInput: () => { signedIn = true; },
    };
    const page = await open(state);
    await dialog(page).waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    const input = dialog(page).locator("input.login-input");
    await input.waitFor();
    check("masked code input is rendered", await input.getAttribute("type") === "password");
    check("provider link is a clickable control", await dialog(page).getByRole("link", { name: "Open provider page" }).getAttribute("href") === "https://claude.ai/oauth/authorize?x=1");
    check("other methods are hidden while a flow runs", await dialog(page).getByRole("button", { name: "Anthropic Console" }).count() === 0);
    await input.fill("secret-code");
    await dialog(page).getByRole("button", { name: "Submit" }).click();
    await dialog(page).getByText("Ready").first().waitFor({ timeout: 8000 });
    check("code reaches the flow with its nonce", state.log.includes('input:{"nonce":"n1","value":"secret-code"}'), state.log.join(" | "));
    check("login resolves the blocking state to Ready", await dialog(page).locator('.runtime-row[data-id="claude"]').getByText("Ready").count() === 1);
    await page.close();
  }

  console.log("\nClaude sign-in: a late question and where the person is");
  for (const { where, height, go, settle = 800 } of [
    { where: "sign-in", height: 300 },
    { where: "Targets by the rail", height: 240, go: "rail" },
    { where: "Targets by the rail, still scrolling", height: 240, go: "rail", settle: 0 },
    { where: "Targets by the wheel", height: 240, go: "wheel" },
    // Targets' top stops 50px below the scroller's. The rail still marks
    // Summarization, the preceding section.
    { where: "partly into Targets by the wheel", height: 740, go: "partly" },
    { where: "back from Targets by the wheel", height: 240, go: "back" },
  ]) {
    let release;
    const state = {
      rows: () => [row("claude", "signed_out"), missing("codex"), missing("opencode")],
      first: { kind: "input", label: "Authorization code", masked: true, url: "https://claude.ai/oauth/authorize?x=1" },
      status: () => ({ flow: "f1", done: false, event: state.first }),
      holdStart: new Promise((r) => { release = r; }),
    };
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await stub(page, state);
    await page.route("**/api/settings", (route) => json(route, {
      instance: "i",
      permissionMode: "auto",
      summarization: { codex: "codex", claude: "claude", opencode: "disabled", openCodeModel: "" },
      folders: [{ id: 1, name: "repo", path: "/tmp/repo", available: true }],
    }));
    await page.goto(`${base}/`);
    await page.setViewportSize({ width: 1040, height });
    await dialog(page).waitFor();
    await dialog(page).locator(".folder-row").waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Claude Code" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    const at = () => page.evaluate(() => {
      const content = document.querySelector(".settings-content");
      const view = content.getBoundingClientRect();
      const top = (selector) => Math.round(document.querySelector(selector).getBoundingClientRect().top - view.top);
      const seen = (node) => { const r = node.getBoundingClientRect(); return r.top >= view.top && r.bottom <= view.bottom; };
      return {
        focus: document.activeElement.dataset.focus ?? document.activeElement.id, focusSeen: seen(document.activeElement),
        folders: top("#targets"), row: top(".folder-row"), rowSeen: seen(document.querySelector(".folder-row")), scrollTop: content.scrollTop,
        rail: document.querySelector(".settings-rail [aria-current]").dataset.section,
      };
    });
    if (go === "rail" || go === "back") await dialog(page).getByRole("link", { name: "Targets" }).click();
    if (go === "back") await sleep(page, 800);
    if (go && go !== "rail") {
      await dialog(page).locator(".settings-content").hover();
      await page.mouse.wheel(0, go === "back" ? -2000 : (await at()).folders - (go === "partly" ? 50 : 18));
    }
    await sleep(page, settle);
    const before = await at();
    release();
    await dialog(page).locator("input.login-input").waitFor({ state: "attached" });
    await sleep(page, 800);
    const after = await at();
    const detail = JSON.stringify({ before, after });
    if (where === "sign-in") check("the question takes focus in view", after.focus === "login-input" && after.focusSeen, detail);
    else {
      check(`${where}: the question leaves focus alone`, after.focus === before.focus && after.focus !== "login-input", detail);
      if (go === "back") check(`${where}: the page stays at the top`, before.scrollTop === 0 && after.scrollTop === 0, detail);
      else if (settle) check(`${where}: the folder row stays where it was`, before.rowSeen && Math.abs(after.row - before.row) <= 1, detail);
      else check(`${where}: the jump still ends at Targets`, Math.abs(after.folders - 18) <= 1 && after.rowSeen, detail);
      check(`${where}: the rail keeps its mark`, after.rail === (settle ? before.rail : "targets"), detail);
      if (go === "partly") check(`${where}: Targets began 50px down`, Math.abs(before.folders - 50) <= 1 && before.rail === "summarization", detail);
    }
    await page.close();
  }

  console.log("\nCodex: other methods and cancel racing Start");
  {
    let release;
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_out"), missing("opencode")],
      first: { kind: "browser", url: "https://auth.openai.com/oauth/authorize?a=1" },
      status: () => ({ flow: "f1", done: false, event: state.first }),
      holdStart: new Promise((r) => { release = r; }),
    };
    const page = await open(state);
    await dialog(page).waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
    for (const label of ["Device code", "API key"]) {
      check(`Codex offers ${label}`, await dialog(page).getByRole("button", { name: label }).count() === 1);
    }
    let popups = 0;
    context.on("page", () => { popups++; });
    const before = popups;
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await page.waitForFunction(() => true);
    await sleep(page, 150);
    await dialog(page).getByRole("button", { name: "Cancel" }).click();
    release();
    await sleep(page, 1500);
    check("a cancel POST with the nonce follows the late Start reply", state.log.includes('cancel:{"nonce":"n1"}'), state.log.join(" | "));
    check("no flow poll after cancellation", !state.log.includes("poll"), state.log.join(" | "));
    check("no provider popup after cancellation", popups === before);
    check("Settings left the login panel", await dialog(page).getByRole("heading", { name: "Sign in to Codex" }).count() === 0);
    await page.close();
  }

  console.log("\nCodex: cancel while a status request is in flight");
  {
    let releasePoll;
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_out"), missing("opencode")],
      first: { kind: "browser", url: "https://auth.openai.com/oauth/authorize?a=1" },
      status: () => ({ flow: "f1", done: false, event: { kind: "input", label: "Late question", question: "q9" } }),
    };
    const page = await open(state);
    await page.unroute("**/api/onboarding/flows/f1");
    const gate = new Promise((r) => { releasePoll = r; });
    await page.route("**/api/onboarding/flows/f1", async (route) => { state.log.push("poll"); await gate; json(route, state.status()); });
    await dialog(page).waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await page.waitForFunction(() => document.querySelector("dialog.settings a[href^='https://auth.openai.com']"));
    await page.waitForTimeout(1300);
    await dialog(page).getByRole("button", { name: "Cancel" }).click();
    releasePoll();
    await sleep(page, 400);
    check("cancel POST sent while polling", state.log.includes('cancel:{"nonce":"n1"}'));
    check("late status event is dropped", await page.locator("input.login-input").count() === 0 && !(await dialog(page).textContent()).includes("Late question"));
    await page.close();
  }

  console.log("\nOpenCode: a failed check on provider return keeps the sign-in");
  {
    let signedIn = false;
    let broken = false;
    const ok = () => signedIn
      ? { signedIn: true, providers: [{ id: "a", name: "Acme" }], free: false, models: { groups: [{ provider: "a", name: "Acme", models: [{ key: "a/x", name: "X" }] }], more: [] } }
      : { signedIn: false, providers: [], free: true, models: { groups: [], more: [] } };
    const input = { kind: "input", question: "q1", label: "Authorization code", masked: true };
    const state = {
      rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")],
      signin: () => ok(),
      first: input,
      status: () => signedIn ? { flow: "f1", done: true, event: { kind: "success" } } : { flow: "f1", done: false, event: input },
      onInput: () => { signedIn = true; },
    };
    const page = await open(state);
    await dialog(page).waitFor();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    await opencode.getByRole("button", { name: "Sign in OpenCode" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    const code = dialog(page).locator("input.login-input");
    await code.waitFor();
    await code.fill("draft-code");
    broken = true;
    await page.unroute("**/api/runtimes/opencode/signin");
    await page.route("**/api/runtimes/opencode/signin", (route) => broken ? json(route, { error: "internal" }, 500) : json(route, ok()));
    await page.evaluate(() => window.dispatchEvent(new Event("focus"))); // return from the provider
    await sleep(page, 800);
    check("input and draft survive a failed check", await code.count() === 1 && await code.inputValue() === "draft-code");
    check("the input keeps focus", await code.evaluate((el) => el === document.activeElement));
    check("no cancel was sent", !state.log.some((l) => l.startsWith("cancel")), state.log.join(" | "));
    broken = false;
    await code.press("Enter");
    check("the same question is then submitted", state.log.some((l) => l.startsWith("input:") && l.includes('"question":"q1"') && l.includes("draft-code")), state.log.join(" | "));
    await opencode.getByText("Ready", { exact: true }).waitFor({ timeout: 8000 });
    await page.close();
  }

  console.log("\nOpenCode: provider choice and provider-aware readiness");
  {
    let signedIn = false;
    const state = {
      rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")], // aggregate list says signed in
      signin: () => signedIn
        ? { signedIn: true, providers: [{ id: "a", name: "Acme" }], free: true, models: { groups: [{ provider: "a", name: "Acme", models: [{ key: "a/x", name: "Same" }, { key: "a/y", name: "Same" }] }], more: [] } }
        : { signedIn: false, providers: [], free: true, models: { groups: [], more: [] } },
      first: { kind: "choice", question: "q1", label: "Provider", choices: [{ action: "acme", label: "Acme" }, { action: "other", label: "Other" }] },
      status: () => signedIn ? { flow: "f1", done: true, event: { kind: "success" } } : { flow: "f1", done: false, event: state.first },
      onInput: () => { signedIn = true; },
    };
    const page = await open(state);
    await dialog(page).waitFor();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    check("free-only OpenCode is not Ready", await opencode.getByText("Signed out").count() === 1 && await opencode.getByText("Ready", { exact: true }).count() === 0);
    check("blocked board auto-opens Settings", await dialog(page).getByText("Log in to a runtime to continue.").count() === 1);
    await opencode.getByRole("button", { name: "Sign in OpenCode" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await dialog(page).getByRole("button", { name: "Acme", exact: true }).click();
    check("choice carries the nonce and question ID", state.log.includes('input:{"nonce":"n1","question":"q1","value":"acme"}'), state.log.join(" | "));
    await opencode.getByText("Ready", { exact: true }).waitFor({ timeout: 8000 });
    check("same-label models with distinct keys stay distinct", await opencode.locator("li.pill").count() === 2);
    await page.close();
  }

  console.log("\nOpenCode: providers sharing a display name stay separate groups");
  {
    const group = (id, from, to) => ({ provider: id, name: "Shared Gateway", models: Array.from({ length: to - from }, (_, i) => ({ key: `${id}/m${from + i}`, name: `${id} m${from + i}` })) });
    const state = {
      rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")],
      signin: () => ({ signedIn: true, providers: [{ id: "first", name: "Shared Gateway" }, { id: "second", name: "Shared Gateway" }], free: false, models: { groups: [group("first", 0, 6), group("second", 0, 3)], more: [group("second", 3, 6)] } }),
    };
    const page = await open(state);
    await page.getByRole("button", { name: "Settings", exact: true }).click();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    await opencode.getByText("Ready", { exact: true }).waitFor({ timeout: 5000 });
    const sizes = () => opencode.locator("ul.pills").evaluateAll((lists) => lists.map((l) => l.querySelectorAll("li.pill").length));
    check("two groups before disclosure", String(await sizes()) === "6,3" && await opencode.locator("p.provider").count() === 2, String(await sizes()));
    await opencode.getByRole("button", { name: /^\+\d+ more$/ }).press("Enter");
    check("two groups after disclosure", String(await sizes()) === "6,6" && await opencode.locator("p.provider").count() === 2, String(await sizes()));
    await page.close();
  }

  console.log("\nOpenCode: failed inspection is not signed out or Ready");
  {
    const state = { rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")] };
    const page = await open(state);
    await dialog(page).waitFor();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    check("failed inspection reads as a failed check", await opencode.getByText("Sign-in check failed").count() === 1);
    await page.close();
  }

  console.log("\nModel catalogs: stale responses and explicit rechecks");
  {
    let version = "Old catalog";
    const holds = [];
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_in"), missing("opencode")],
      codexModels: () => {
        const name = version;
        return new Promise((resolve) => { const done = () => resolve({ models: [{ id: name, name }] }); if (holds.length === 0 && state.hold) holds.push(done); else done(); });
      },
    };
    const page = await open(state);
    await page.getByRole("button", { name: "Settings" }).click();
    const codex = dialog(page).locator('.runtime-row[data-id="codex"]');
    await codex.getByText("Old catalog").waitFor();
    version = "New catalog";
    await dialog(page).getByRole("button", { name: "Check again" }).click();
    await codex.getByText("New catalog").waitFor({ timeout: 5000 });
    check("Check again rereads a catalog that changed without an auth change", true);
    // An overtaken response must not be cached.
    state.hold = true;
    version = "Stale catalog";
    await page.evaluate(() => window.dispatchEvent(new Event("focus"))); // held request
    await sleep(page, 150);
    version = "Newest catalog";
    state.hold = false;
    await dialog(page).getByRole("button", { name: "Check again" }).click();
    await codex.getByText("Newest catalog").waitFor({ timeout: 5000 });
    holds.shift()(); // release the stale response
    await sleep(page, 200);
    await page.evaluate(() => window.dispatchEvent(new Event("visibilitychange")));
    await sleep(page, 400);
    check("a stale response never replaces the newer catalog", await codex.getByText("Newest catalog").count() === 1 && await codex.getByText("Stale catalog").count() === 0);
    await page.close();
  }

  console.log("\nCodex: leaving sign-in through Back or Escape cancels the flow, after a rail jump that does not");
  for (const how of ["back", "escape"]) {
    let release;
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_out"), missing("opencode")],
      first: { kind: "browser", url: "https://auth.openai.com/oauth/authorize?a=1" },
      status: () => ({ flow: "f1", done: false, event: state.first }),
      holdStart: new Promise((r) => { release = r; }),
    };
    const page = await open(state);
    await dialog(page).waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await sleep(page, 150);
    await dialog(page).getByRole("link", { name: "Runtimes" }).click();
    check(`${how}: a rail jump keeps the sign-in panel`, await dialog(page).getByRole("heading", { name: "Sign in to Codex" }).count() === 1);
    if (how === "back") await dialog(page).getByRole("button", { name: "Back", exact: true }).click();
    else await page.keyboard.press("Escape");
    release();
    await sleep(page, 1500);
    check(`${how}: a cancel POST with the nonce follows the late Start reply`, state.log.includes('cancel:{"nonce":"n1"}'), state.log.join(" | "));
    check(`${how}: no flow poll after leaving`, !state.log.includes("poll"), state.log.join(" | "));
    await page.close();
  }

  console.log("\nCodex: a poll overlapping Check again's probe cannot hide its result");
  {
    let version = "Old catalog";
    let holdRuntimes = null;
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_in"), missing("opencode")],
      codexModels: async () => ({ models: [{ id: version, name: version }] }),
    };
    const page = await open(state);
    await page.getByRole("button", { name: "Settings" }).click();
    const codex = dialog(page).locator('.runtime-row[data-id="codex"]');
    await codex.getByText("Old catalog").waitFor();
    version = "New catalog";
    let release;
    holdRuntimes = new Promise((r) => { release = r; });
    let first = true;
    await page.unroute("**/api/runtimes");
    await page.route("**/api/runtimes", async (route) => {
      if (first) { first = false; await holdRuntimes; }
      json(route, { runtimes: state.rows() });
    });
    await dialog(page).getByRole("button", { name: "Check again" }).click(); // held probe
    await sleep(page, 150);
    await page.evaluate(() => window.dispatchEvent(new Event("focus"))); // overlapping passive check
    await sleep(page, 300);
    release();
    await codex.getByText("New catalog").waitFor({ timeout: 5000 });
    check("the explicit check's catalog reaches the UI without another poll", await codex.getByText("Old catalog").count() === 0);
    await page.close();
  }

  console.log("\nCodex: a provider return during Check again still refreshes the catalog");
  {
    let version = "Old catalog";
    let reads = 0;
    let release;
    const held = new Promise((r) => { release = r; });
    const state = {
      rows: () => [missing("claude"), row("codex", "signed_in"), missing("opencode")],
      codexModels: async () => {
        reads++;
        const captured = version;
        if (reads === 2) await held; // the explicit check's read
        return { models: [{ id: captured, name: captured }] };
      },
    };
    const page = await open(state);
    await page.getByRole("button", { name: "Settings" }).click();
    const codex = dialog(page).locator('.runtime-row[data-id="codex"]');
    await codex.getByText("Old catalog").waitFor();
    await dialog(page).getByRole("button", { name: "Check again" }).click();
    await sleep(page, 200);
    version = "New catalog";
    await page.evaluate(() => { window.dispatchEvent(new Event("focus")); document.dispatchEvent(new Event("visibilitychange")); });
    await sleep(page, 200);
    release();
    await codex.getByText("New catalog").waitFor({ timeout: 5000 });
    check("the return alone brings in the new catalog", await codex.getByText("Old catalog").count() === 0);
    check("the dialog stays open", await dialog(page).isVisible());
    await page.close();
  }

  console.log("\nOpenCode: sign-in stays actionable after an inconclusive check before Start");
  {
    let broken = false;
    const state = {
      rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")],
      signin: () => ({ signedIn: false, providers: [], free: true, models: { groups: [], more: [] } }),
      first: { kind: "browser", url: "https://auth.opencode.test/login" },
      status: () => ({ flow: "f1", done: false, event: state.first }),
    };
    const page = await open(state);
    await dialog(page).waitFor();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    await opencode.getByRole("button", { name: "Sign in OpenCode" }).click();
    await page.unroute("**/api/runtimes/opencode/signin");
    await page.route("**/api/runtimes/opencode/signin", (route) => json(route, { error: "internal" }, 500));
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    await sleep(page, 800);
    check("the panel stays open", await dialog(page).getByRole("heading", { name: "Sign in to OpenCode" }).count() === 1);
    await dialog(page).getByRole("button", { name: "Open sign-in" }).click();
    await sleep(page, 400);
    check("Open sign-in sends a Start", state.log.some((l) => l.startsWith("start:")), state.log.join(" | "));
    await page.close();
  }

  console.log("\nOpenCode: timed-out, failed and free-only inspections are distinct");
  for (const [name, status, body, text] of [
    ["timeout", 504, { error: "timeout" }, "Sign-in check timed out"],
    ["failure", 500, { error: "internal" }, "Sign-in check failed"],
    ["free-only", 200, { signedIn: false, providers: [], free: true, models: { groups: [], more: [] } }, "Signed out"],
  ]) {
    const state = { rows: () => [missing("claude"), missing("codex"), row("opencode", "signed_in")] };
    const page = await context.newPage();
    page.on("pageerror", (e) => errors.push(String(e)));
    await stub(page, state);
    await page.unroute("**/api/runtimes/opencode/signin");
    await page.route("**/api/runtimes/opencode/signin", (route) => json(route, body, status));
    await page.goto(`${base}/`);
    await dialog(page).waitFor();
    const opencode = dialog(page).locator('.runtime-row[data-id="opencode"]');
    check(`${name} reads "${text}" and not Ready`, await opencode.getByText(text, { exact: true }).count() === 1 && await opencode.getByText("Ready", { exact: true }).count() === 0);
    await page.close();
  }

  console.log("\nCodex: a refresh that ends sign-in leaves focus on controls still shown");
  for (const target of ["Close", "Runtimes", "Cancel"]) {
    let auth = "signed_out";
    const state = {
      rows: () => [missing("claude"), row("codex", auth), missing("opencode")],
      codexModels: async () => ({ models: [{ id: "m", name: "M" }] }),
    };
    const page = await open(state);
    await dialog(page).waitFor();
    await dialog(page).getByRole("button", { name: "Sign in Codex" }).click();
    const control = dialog(page).getByRole(target === "Runtimes" ? "link" : "button", { name: target === "Runtimes" ? /^Runtimes/ : target, exact: true });
    await control.focus();
    auth = "signed_in";
    await page.evaluate(() => window.dispatchEvent(new Event("focus")));
    const codex = dialog(page).locator('.runtime-row[data-id="codex"]');
    await codex.getByText("Ready", { exact: true }).waitFor({ timeout: 5000 });
    if (target === "Cancel") check("a removed control hands focus to the runtime row", await codex.evaluate((el) => el === document.activeElement));
    else check(`focus stays on ${target}`, await control.evaluate((el) => el === document.activeElement));
    await page.close();
  }

  check("no page errors", errors.length === 0, errors.join("; "));
} catch (error) {
  failures.push("harness error");
  console.log(`\nERROR ${error.stack ?? error}`);
} finally {
  await browser?.close().catch(() => {});
  child.kill("SIGINT");
  rmSync(data, { recursive: true, force: true });
}
console.log(`\n${passed} checks passed, ${failures.length} failed`);
if (failures.length) { console.log(failures.map((f) => `  - ${f}`).join("\n")); process.exit(1); }

// Opt-in directory completion timing. By default the only SSH destination is
// the disposable lab. The explicit live mode reads its destination from the
// environment and never passes it to the browser.
import assert from "node:assert/strict";
import { spawn } from "node:child_process";
import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { createInterface } from "node:readline";
import { chromium } from "../smoke/node_modules/playwright-core/index.mjs";
import { findChrome } from "../smoke/harness.mjs";
import { Lab, repo, run, settle } from "./harness.mjs";

const args = process.argv.slice(2);
const live = args.length === 1 && args[0] === "--live";
const target = process.env.LUNAR_COMPLETION_TARGET;
delete process.env.LUNAR_COMPLETION_TARGET;
if ((!live && args.length) || (live && !target)) {
  console.error("usage: node qa/remote/completion.mjs [--live with LUNAR_COMPLETION_TARGET set]");
  process.exit(2);
}
const base = mkdtempSync(join(tmpdir(), "lunar-completion-"));
const lab = live ? null : new Lab(join(base, "lab"));
const samples = 50;
const prefixes = ["~/work/al", "~/work/be"];
const expected = ["~/work/alpha", "~/work/beta"];
let bridge, closed, browser, interrupted;
for (const [signal, code] of [["SIGINT", 130], ["SIGTERM", 143]]) {
  process.on(signal, () => {
    interrupted ??= code;
    bridge?.stdin.end();
    void settle();
  });
}

function report(label, values, total) {
  const sorted = values.toSorted((a, b) => a - b);
  const median = (sorted[Math.floor((sorted.length - 1) / 2)] + sorted[Math.floor(sorted.length / 2)]) / 2;
  const show = (value) => Number.isFinite(value) ? value.toFixed(2) : "n/a";
  console.log(`${label}: samples=${total} dropped=${total - sorted.length} median=${show(median)} ms p95=${show(sorted[Math.ceil(sorted.length * 0.95) - 1])} ms max=${show(sorted.at(-1))} ms`);
}

try {
  const chrome = findChrome();
  const executable = join(base, "bridge");
  await run("go", ["build", "-o", executable, "./qa/remote/completion"], { seconds: 300 });
  await lab?.up();
  if (interrupted) throw new Error("interrupted");
  bridge = spawn(executable, [], {
    cwd: repo, detached: true, stdio: ["pipe", "pipe", "inherit"],
    env: {
      ...process.env,
      LUNAR_COMPLETION_TARGET: lab?.alias ?? target,
      LUNAR_COMPLETION_CONFIG: lab?.config ?? "",
      LUNAR_COMPLETION_LOCAL: base,
    },
  });
  bridge.stdin.on("error", () => {});
  closed = new Promise((resolve) => {
    bridge.once("error", () => resolve(1));
    bridge.once("close", resolve);
  });
  const url = await Promise.race([
    new Promise((resolve) => createInterface({ input: bridge.stdout }).on("line", (line) => {
      // Emit only the bridge's sanitized status lines, never its local address.
      if (line.startsWith("bridge ")) resolve(line.slice(7));
      else console.log(line);
    })),
    closed.then(() => { throw new Error("QA bridge did not start"); }),
  ]);

  async function complete(prefix) {
    const reply = await fetch(url + "/complete", {
      method: "POST", body: JSON.stringify({ prefix }), signal: AbortSignal.timeout(2000),
    });
    assert.equal(reply.status, 200, "relay completion failed");
    return reply.json();
  }
  const timing = [];
  for (let i = 0; i < samples; i++) {
    const index = i % prefixes.length;
    const reply = await complete(prefixes[index]);
    if (reply.dropped) continue;
    assert.deepEqual(reply.names, index === 0 ? ["alpha", "alpha two"] : ["beta"]);
    timing.push(reply.elapsedMS);
  }
  report("Warm relay request to decoded suggestions", timing, samples);
  assert.ok(timing.length > 0, "no usable warm relay responses");

  assert.equal((await fetch(url + "/missing", { signal: AbortSignal.timeout(2000) })).status, 204,
    "missing directory was not classified as absent");
  const absent = await complete("~/missing/a");
  assert.equal(absent.dropped, false);
  assert.equal(absent.names?.length ?? 0, 0);

  browser = await chromium.launch({ executablePath: chrome });
  const page = await browser.newPage();
  await page.route(url + "/", (route) => route.fulfill({ contentType: "text/html", body: `
    <!doctype html><title>Directory completion QA</title><link rel="stylesheet" href="/web/style.css">
    <script type="module">
      import { createRemoteAdd } from "/web/remote-add.js";
      window.qa = { delay: false, lateDelivered: false };
      createRemoteAdd({ client: {
        aliases: async () => [],
        machines: async () => [{ id: "qa", destination: "fixture", state: "reachable", connected: true }],
        async suggestDirectories(machine, prefix, { signal }) {
          // Deliberately deliver the late control even if the UI aborts it.
          const delayed = window.qa.delay;
          const res = await fetch("/complete", { method: "POST", body: JSON.stringify({ prefix }),
            signal: delayed ? undefined : signal });
          if (!res.ok) { window.qa.failed = true; throw Error("QA request failed"); }
          const reply = await res.json();
          if (delayed) {
            if (!reply.names?.length) { window.qa.failed = true; throw Error("late control has no names"); }
            await new Promise((done) => setTimeout(done, 240));
            window.qa.lateDelivered = true;
          }
          return reply.names ?? [];
        },
      }}).open();
      window.qa.ready = true;
    </script>` }));
  await page.goto(url);
  await page.waitForFunction(() => window.qa?.ready, undefined, { timeout: 5000 });
  await page.locator("#remote-destination").fill("fixture");

  // The same browser clock timestamps the input and observes the first usable
  // ghost. Tab must commit that suggestion in the dialog's real handler.
  const series = await page.evaluate(async ({ samples, prefixes, expected }) => {
    const input = document.querySelector("#remote-directory");
    const ghost = input.parentElement.querySelector(".remote-ghost");
    input.focus();

    function sample(prefix, timeout) {
      return new Promise((resolve) => {
        let typed;
        const observer = new MutationObserver(() => {
          if (ghost.textContent && getComputedStyle(ghost).visibility === "visible" && ghost.getClientRects().length) {
            finish({ text: ghost.textContent, elapsed: performance.now() - typed });
          }
        });
        function finish(value) {
          observer.disconnect();
          clearTimeout(timer);
          resolve(value);
        }
        observer.observe(ghost, { childList: true, subtree: true });
        const timer = setTimeout(() => finish(null), timeout);
        input.value = prefix;
        input.setSelectionRange(prefix.length, prefix.length);
        const event = new InputEvent("input", { bubbles: true });
        typed = event.timeStamp;
        input.dispatchEvent(event);
      });
    }

    const values = [];
    for (let i = 0; i < samples; i++) {
      const index = i % prefixes.length;
      const seen = await sample(prefixes[index], 230);
      if (seen) {
        if (seen.text !== expected[index]) throw Error("unexpected visible suggestion");
        const tab = new KeyboardEvent("keydown", { key: "Tab", bubbles: true, cancelable: true });
        if (input.dispatchEvent(tab) || input.value !== expected[index]) throw Error("Tab did not accept the suggestion");
        values.push(seen.elapsed);
      }
    }
    const missing = await sample("~/missing/a", 230);
    window.qa.delay = true;
    const late = await sample(prefixes[0], 600);
    return { values, missing, late, lateDelivered: window.qa.lateDelivered, failed: !!window.qa.failed };
  }, { samples, prefixes, expected });

  report("Browser input to visible, Tab-usable suggestion", series.values, samples);
  assert.ok(series.values.length > 0, "no usable browser suggestions");
  assert.ok(series.values.every((ms) => ms < 200), "a displayed suggestion reached 200 ms");
  assert.equal(series.failed, false, "browser QA bridge request failed");
  assert.equal(series.missing, null, "missing parent produced a ghost");
  assert.equal(series.late, null, "late response produced a ghost");
  assert.equal(series.lateDelivered, true, "late control never returned real suggestions");
  console.log("Missing directory rejected; deliberately late reply suppressed (1/1).");
  if (interrupted) throw new Error("interrupted");
} catch (error) {
  // Live mode publishes only the stage messages from the bridge and aggregates.
  console.error(live ? "Live completion benchmark failed or was interrupted." : error);
  process.exitCode = 1;
} finally {
  try {
    await browser?.close();
  } finally {
    bridge?.stdin.end();
    if (closed && await closed !== 0) process.exitCode = 1;
    try {
      await settle();
      await lab?.down();
    } finally {
      rmSync(base, { recursive: true, force: true });
      if (interrupted) process.exitCode = interrupted;
    }
  }
}

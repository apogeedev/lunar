// Focused proof for the guarded, packaged WKWebView. This entry point takes no
// flags and never enters the interactive harness path.
import assert from "node:assert/strict";
import { performance } from "node:perf_hooks";
import { Desktop, unsupported } from "./harness.mjs";
import { until } from "../smoke/harness.mjs";

const problem = process.argv.length !== 2 ? "the hidden probe takes no arguments" : unsupported();
if (problem) {
  console.error(`hidden probe unavailable: ${problem}`);
  process.exit(2);
}

const started = performance.now();
const desktop = Desktop.forHiddenProbe();
let failed = false;
let interrupted = false;
const fail = (name, _ok, detail) => {
  failed = true;
  console.error(desktop.sanitized(`${name}: ${detail}`));
};
const report = (name, since) => console.log(`${name}: ${Math.round(performance.now() - since)} ms`);

let cleanup;
function close() {
  cleanup ??= (async () => {
    const since = performance.now();
    await desktop.close(fail);
    const leftovers = desktop.leftovers();
    if (leftovers.files.length || desktop.processes().length) fail("teardown", false, JSON.stringify(leftovers));
    report("teardown", since);
  })();
  return cleanup;
}

for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
  process.on(signal, async () => {
    if (interrupted) return;
    interrupted = true;
    fail("hidden probe", false, `interrupted by ${signal}`);
    try {
      await close();
    } catch (error) {
      fail("teardown", false, error.stack);
    }
    process.exit(1);
  });
}

async function ready(app) {
  let page, error;
  assert.ok(await until(async () => {
    try {
      page = await app.probe("ready");
      return page.ready;
    } catch (problem) {
      error = problem;
      return false;
    }
  }, 12000), `WKWebView never became ready${error ? `: ${error.message}` : ""}`);
  assert.deepEqual(page, { ready: true, href: "wails://localhost/", secure: true, visibility: "hidden", webKit: true });
  assert.deepEqual(await app.window(), { window: 1, visible: 0, key: 0, miniaturized: 0, active: 0 });
  assert.equal(await app.panels(), 0);
  assert.equal(await app.probe("menuItems"), 0);
}

try {
  await desktop.build();
  report("packaged fixture and workspace observer build", started);

  let since = performance.now();
  let app = await desktop.launch();
  await ready(app);
  report("initial launch and page readiness", since);
  await assert.rejects(app.probe("unknown"), /unknown hidden probe step/);
  await assert.rejects(app.key("Enter"), /explicit operator opt-in/);
  await assert.rejects(app.evaluate(() => alert("unexpected")), /explicit operator opt-in/);
  await assert.rejects(desktop.reopen(), /explicit operator opt-in/);
  await assert.rejects(desktop.secondLaunch(), /explicit operator opt-in/);
  assert.deepEqual(await app.probe("read"), { status: 200, mode: "auto" });
  assert.equal(await app.probe("write"), 204);
  assert.deepEqual(await app.probe("read"), { status: 200, mode: "yolo" });
  await app.probe("armTimer");
  await new Promise((resolve) => setTimeout(resolve, 6500));
  const timer = await app.probe("timer");
  assert.equal(timer.visibility, "hidden");
  assert.equal(timer.boardReads, 0);
  // Hidden WebKit may coalesce or suspend page timers.
  console.log(`hidden timer delay is measurement-only (null means no callback during the sample): ${JSON.stringify(timer)}`);
  since = performance.now();
  await app.quit();
  await desktop.finishHidden();
  report("first quit", since);

  since = performance.now();
  app = await desktop.launch();
  await ready(app);
  assert.deepEqual(await app.probe("read"), { status: 200, mode: "yolo" });
  assert.equal(await app.probe("storage"), "stored");
  report("restart and stored state", since);
  since = performance.now();
  await app.quit();
  await desktop.finishHidden();
  report("second quit", since);

  since = performance.now();
  await desktop.probeStartupFailure();
  report("controlled startup failure", since);
} catch (error) {
  if (!interrupted) {
    fail("hidden probe", false, error.stack);
    console.error(await desktop.diagnose());
  }
} finally {
  await close();
}
report(failed ? "hidden probe failed" : "hidden probe passed with three observed launches", started);
process.exitCode = failed ? 1 : 0;

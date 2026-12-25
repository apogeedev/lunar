import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { mkdtempSync, readdirSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { test } from "node:test";
import { fileURLToPath } from "node:url";

const root = fileURLToPath(new URL("../..", import.meta.url));
const preload = new URL("./testdata/fake-launchers.mjs", import.meta.url).href;
const node = (args, env = {}) => spawnSync(process.execPath, ["--import", preload, ...args], {
  cwd: root, encoding: "utf8", timeout: 15000,
  env: { PATH: process.env.PATH, LUNAR_QA_SSH_TARGET: "fixture.invalid", ...env },
});

const sources = [
  ["all"], ["all", "--failures"], ["run"], ["run", "--fail=agent"], ["run", "--fail=page"],
  ["agent"], ["agent", "--fail=hidden"], ["agent", "--fail=interrupt"],
  ["parity"], ["parity", "--hardened"],
  ["profiles"], ["profiles", "--fail=timeout"], ["profiles", "--fail=interrupt"],
  ["transfers"], ["ssh"], ["ssh", "--hardened"],
];

function refused(result, message) {
  assert.equal(result.error, undefined);
  assert.equal(result.status, 2, result.stderr);
  assert.match(result.stderr, message);
  assert.doesNotMatch(result.stderr, /unexpected setup or launch/);
  assert.equal(result.stdout, "");
}

test("all foreground entry points refuse before setup by default", () => {
  for (const [script, ...args] of sources) {
    refused(node([`qa/desktop/${script}.mjs`, ...args], { LUNAR_QA_INTERACTIVE: "1" }), /explicit operator opt-in/);
  }
  for (const flag of ["--mac", "--installed"]) {
    refused(node(["qa/remote/host-readiness.mjs", flag]), /explicit operator opt-in/);
  }
  // No Mac mode should reach the existing destination validation.
  refused(node(["qa/remote/host-readiness.mjs"], { LUNAR_QA_SSH_TARGET: "" }), /Set LUNAR_QA_SSH_TARGET/);
});

test("malformed, duplicate, conflicting and unknown arguments refuse before setup", () => {
  for (const args of [
    ["qa/desktop/all.mjs", "--interactive=true"],
    ["qa/desktop/all.mjs", "--interactive", "--interactive"],
    ["qa/desktop/all.mjs", "--interactive", "--hidden"],
    ["qa/desktop/parity.mjs", "--interactive", "--hardened", "--fail=page"],
    ["qa/desktop/run.mjs", "--interactive", "--fail=agent", "--fail=page"],
    ["qa/desktop/transfers.mjs", "--interactive", "--unknown"],
    ["qa/remote/host-readiness.mjs", "--interactive", "--mac", "--installed"],
    ["qa/remote/host-readiness.mjs", "--interactive"],
  ]) refused(node(args), /invalid arguments or conflicting modes/);
});

test("direct variants accept the flag in either position and reach preflight", () => {
  const direct = sources.filter(([script]) => script !== "all")
    .map(([script, ...args]) => [`qa/desktop/${script}.mjs`, ...args]);
  direct.push(["qa/remote/host-readiness.mjs", "--mac"], ["qa/remote/host-readiness.mjs", "--installed"]);
  for (const [script, ...args] of direct) {
    for (const options of [["--interactive", ...args], [...args, "--interactive"]]) {
      refused(node([script, ...options], { QA_TEST_PREFLIGHT: "1" }), /needs macOS, not qa-test/);
    }
  }
});

test("interactive aggregate dispatches only requested jobs and accepts their complete proofs", () => {
  const script = "qa/desktop/all.mjs";
  const regular = ["run", "agent", "parity", "profiles", "transfers", "ssh"].map((name) => [`${name}.mjs`, "--interactive"]);
  const injections = [
    ["run", "agent"], ["run", "page"], ["agent", "hidden"], ["agent", "interrupt"],
    ["profiles", "timeout"], ["profiles", "interrupt"],
  ].map(([name, fail]) => [`${name}.mjs`, "--interactive", `--fail=${fail}`]);
  const env = { QA_TEST_AGGREGATE: "1" };
  for (const [args, expected] of [
    [["--interactive"], regular],
    [["--failures", "--interactive"], [...regular, ...injections]],
  ]) {
    const result = node([script, ...args], env);
    assert.equal(result.status, 0, result.stderr + result.stdout);
    const prefix = "fake job ";
    const jobs = result.stdout.split("\n").filter((line) => line.startsWith(prefix));
    assert.deepEqual(jobs.map((line) => JSON.parse(line.slice(prefix.length))), expected);
  }
});

test("aggregate rejects an incomplete or wrong injection even with a clean-looking summary", () => {
  for (const variant of [
    "setup failure", "refusal", "missing marker", "wrong failure", "wrong exit code", "extra failure",
    "missing cleanup", "missing process proof", "leaked socket", "leaked child",
    "missing file proof", "forced kill", "failed cleanup", "wrong totals", "missing totals",
  ]) {
    const result = node(["qa/desktop/all.mjs", "--interactive", "--failures"], {
      QA_TEST_AGGREGATE: "1", QA_TEST_BAD_RESULT: variant,
    });
    assert.equal(result.error, undefined, variant);
    assert.equal(result.status, 1, variant + result.stderr);
    assert.match(result.stdout, /^  FAIL run\.mjs --fail=page: exit /m, variant);
  }
});

test("aggregate forwards SIGINT, waits for child cleanup and skips later jobs", (t) => {
  const work = mkdtempSync(join(tmpdir(), "lunar-aggregate-test-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  const result = node(["qa/desktop/all.mjs", "--interactive", "--failures"], {
    QA_TEST_AGGREGATE: "1", QA_TEST_INTERRUPT_ROOT: work,
  });
  assert.equal(result.error, undefined);
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stdout, /stand-in cleaned up after SIGINT[\s\S]*=== qa\/desktop/);
  assert.deepEqual(result.stdout.split("\n").filter((line) => line.startsWith("fake job ")),
    ['fake job ["run.mjs","--interactive"]']);
  assert.deepEqual(readdirSync(work), []);
});

test("the harness refuses direct launch, sandbox, reopen, relaunch and driver requests", () => {
  const result = node(["--input-type=module", "-e", `
    import assert from "node:assert/strict";
    import { EventEmitter } from "node:events";
    import { rmSync } from "node:fs";
    import { App, Desktop } from "./qa/desktop/harness.mjs";

    const desktop = new Desktop({ mode: "interactive" });
    const denied = /requires explicit operator opt-in/;
    try {
      await assert.rejects(desktop.launch(), denied);
      await assert.rejects(desktop.launch({ sandbox: "(version 1)" }), denied);
      await assert.rejects(desktop.reopen(), denied);
      await assert.rejects(desktop.secondLaunch(), denied);
      assert.equal(desktop.log, undefined);
    } finally {
      for (const path of [desktop.work, desktop.link]) rmSync(path, { recursive: true, force: true });
    }

    const socket = new EventEmitter();
    socket.setEncoding = () => {};
    socket.write = () => assert.fail("driver sent a request");
    const driver = new App(socket);
    await assert.rejects(driver.notificationClick("card", "run"), denied);
    await assert.rejects(driver.key("Enter"), denied);
    await assert.rejects(driver.evaluate(() => window.focus()), denied);
  `], { QA_TEST_BOUNDARIES: "1" });
  assert.equal(result.status, 0, result.stderr);
  assert.equal(result.stderr, "");
});

import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { existsSync, mkdtempSync, readdirSync, rmSync } from "node:fs";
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
    ["qa/desktop/all.mjs", "--job=run", "--job=agent"],
    ["qa/desktop/all.mjs", "--job=run", "--failures"],
    ["qa/desktop/run.mjs", "--interactive"],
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

test("aggregate modes are disjoint and targeted jobs retain their mode", () => {
  const regular = ["agent", "parity", "profiles", "transfers", "ssh"].map((name) => [`${name}.mjs`, "--interactive"]);
  const injections = [
    ["agent", "hidden"], ["agent", "interrupt"], ["profiles", "timeout"], ["profiles", "interrupt"],
  ].map(([name, fail]) => [`${name}.mjs`, "--interactive", `--fail=${fail}`]);
  const hidden = [["run.mjs"], ["run.mjs", "--fail=agent"], ["run.mjs", "--fail=page"]];
  const env = { QA_TEST_AGGREGATE: "1" };
  for (const [args, expected] of [
    [[], hidden.slice(0, 1)],
    [["--failures"], hidden],
    [["--interactive"], regular],
    [["--failures", "--interactive"], [...regular, ...injections]],
    [["--job=run-page"], [hidden[2]]],
    [["--interactive", "--job=parity-hardened"], [["parity.mjs", "--interactive", "--hardened"]]],
    [["--job=ssh-hardened", "--interactive"], [["ssh.mjs", "--interactive", "--hardened"]]],
  ]) {
    const result = node(["qa/desktop/all.mjs", ...args], env);
    assert.equal(result.status, 0, result.stderr + result.stdout);
    const prefix = "fake job ";
    const jobs = result.stdout.split("\n").filter((line) => line.startsWith(prefix));
    assert.deepEqual(jobs.map((line) => JSON.parse(line.slice(prefix.length))), expected);
  }
  for (const args of [["--job=typo"], ["--job=agent"], ["--job=run", "--interactive"], ["--job=ssh-hardened"]]) {
    refused(node(["qa/desktop/all.mjs", ...args], env), /no matching job/);
  }
});

test("hidden aggregate and direct jobs refuse unsupported hosts before setup", () => {
  for (const [name, ...args] of [["all"], ["all", "--failures"], ["run"], ["run", "--fail=agent"], ["run", "--fail=page"]]) {
    refused(node([`qa/desktop/${name}.mjs`, ...args], { QA_TEST_PREFLIGHT: "1" }), /needs macOS, not qa-test/);
  }
});

test("aggregate rejects an incomplete or wrong injection even with a clean-looking summary", () => {
  for (const variant of [
    "setup failure", "refusal", "missing marker", "wrong failure", "wrong exit code", "extra failure",
    "missing cleanup", "missing process proof", "leaked socket", "leaked child",
    "missing file proof", "missing observer", "forced kill", "failed cleanup", "wrong totals", "missing totals",
  ]) {
    const result = node(["qa/desktop/all.mjs", "--job=run-page"], {
      QA_TEST_AGGREGATE: "1", QA_TEST_BAD_RESULT: variant,
    });
    assert.equal(result.error, undefined, variant);
    assert.equal(result.status, variant === "refusal" ? 2 : 1, variant + result.stderr);
    assert.match(result.stdout, /^  FAIL run\.mjs --fail=page: exit /m, variant);
  }
});

test("a failed hidden safeguard stops dispatch before another fixture launches", () => {
  const result = node(["qa/desktop/all.mjs", "--failures"], {
    QA_TEST_AGGREGATE: "1", QA_TEST_NO_MONITOR: "1",
  });
  assert.equal(result.status, 1, result.stderr);
  assert.match(result.stdout, /Skipping remaining hidden jobs: run-agent, run-page/);
  assert.deepEqual(result.stdout.split("\n").filter((line) => line.startsWith("fake job ")),
    ['fake job ["run.mjs"]']);
});

test("aggregate forwards each interrupt, waits for child cleanup and skips later jobs", (t) => {
  const work = mkdtempSync(join(tmpdir(), "lunar-aggregate-test-"));
  t.after(() => rmSync(work, { recursive: true, force: true }));
  for (const [signal, ...flags] of [["SIGINT", "--interactive"], ["SIGTERM"], ["SIGHUP"]]) {
    const result = node(["qa/desktop/all.mjs", ...flags, "--failures"], {
      QA_TEST_AGGREGATE: "1", QA_TEST_INTERRUPT_ROOT: work, QA_TEST_INTERRUPT_SIGNAL: signal,
    });
    assert.equal(result.error, undefined);
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stdout, new RegExp(`stand-in cleaned up after ${signal}[\\s\\S]*=== qa/desktop`));
    assert.deepEqual(result.stdout.split("\n").filter((line) => line.startsWith("fake job ")),
      [`fake job ${JSON.stringify([flags.length ? "agent.mjs" : "run.mjs", ...flags])}`]);
    assert.deepEqual(readdirSync(work), []);
  }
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

test("hidden harness refuses unsafe options, requires a monitor, and grades an unfinished attempt", () => {
  refused(node(["qa/desktop/hidden-probe.mjs", "--interactive"]), /takes no arguments/);
  for (const missingMonitor of ["0", "1"]) {
    const result = node(["--input-type=module", "-e", `
      import assert from "node:assert/strict";
      import { existsSync } from "node:fs";
      import { Desktop } from "./qa/desktop/harness.mjs";
      const desktop = Desktop.forHiddenProbe();
      const failures = [];
      try {
        await assert.rejects(desktop.launch(), /completed build/);
        for (const options of [{ doubles: true }, { version: "0.0.1" }, { to: "other.app" }]) {
          await assert.rejects(desktop.build(options), /unsupported hidden fixture build options/);
        }
        assert.equal(desktop.notices, undefined);
        desktop.hardened = true;
        await assert.rejects(desktop.build(), /unsupported hidden fixture build options/);
        desktop.hardened = false;
        await desktop.build();
        await assert.rejects(desktop.launch({ sandbox: "ignored" }), /unsupported hidden launch options/);
        await assert.rejects(desktop.launch({ env: { HOME: "/other" } }), /unsupported hidden launch environment/);
        await assert.rejects(desktop.launch({ env: { SHELL: "/other/zsh" } }), /unsupported hidden launch environment/);
        await assert.rejects(desktop.reopen(), /explicit operator opt-in/);
        await assert.rejects(desktop.secondLaunch(), /explicit operator opt-in/);
        assert.equal(desktop.log, undefined);
        const missingMonitor = process.env.QA_TEST_NO_MONITOR === "1";
        await assert.rejects(desktop.launch(), missingMonitor ? /monitor failed to arm/ : /exited during startup/);
        assert.equal(desktop.log === undefined, missingMonitor);
      } finally {
        await desktop.close((name, _ok, detail) => failures.push([name, detail]));
      }
      if (process.env.QA_TEST_NO_MONITOR === "1") {
        assert.match(failures[0][1], /workspace monitor failed/);
      } else {
        assert.equal(failures[0][0], "the hidden fixture exit is verified");
        assert.match(failures[0][1], /exited without proof/);
      }
      assert.equal(failures.length, 1);
      assert.ok(!existsSync(desktop.work) && !existsSync(desktop.link));
    `], { QA_TEST_HIDDEN: "1", QA_TEST_NO_MONITOR: missingMonitor });
    assert.equal(result.status, 0, result.stderr);
    assert.equal(result.stderr, "");
  }
});

test("each probe interrupt stops the detached build group and removes the run directories", () => {
  for (const signal of ["SIGINT", "SIGTERM", "SIGHUP"]) {
    const result = node(["qa/desktop/hidden-probe.mjs"], { QA_TEST_HIDDEN: "1", QA_TEST_BUILD_SIGNAL: signal });
    assert.equal(result.status, 1, result.stderr);
    assert.match(result.stderr, new RegExp(`interrupted by ${signal}`));
    assert.doesNotMatch(result.stderr, /unexpected setup or launch/);
    assert.match(result.stdout, /fake build group stopped/);
    assert.match(result.stdout, /teardown: /);
    const paths = JSON.parse(result.stdout.match(/^fake run paths (.*)$/m)[1]);
    assert.ok(paths.every((path) => !existsSync(path)));
  }
});
